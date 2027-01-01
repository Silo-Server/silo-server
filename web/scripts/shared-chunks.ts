import type { Rollup } from "vite";

/**
 * What saving one request is worth, in characters of module source. Silo's
 * modules shrink to about a seventh of that once minified and compressed, so
 * this stands for roughly 4 KB: what a slow mobile link carries in the time a
 * request holds one of the six connections HTTP/1.1 gives a page. A higher
 * number means fewer files, and more code that a page downloads without using.
 */
const REQUEST_WORTH = 30_000;

/**
 * What a stylesheet counts as, in the same unit: more than any join can save,
 * so no page loads one it doesn't use. It would make the browser work out the
 * style of everything on screen again, which takes a second on a slow device.
 */
const STYLESHEET_SIZE = 1_000_000_000;

/** Its code never shares a chunk with code it doesn't use: people wait for it before anything else. */
const SIGN_IN_PAGE = "/src/pages/Login.tsx";

interface SharedChunk {
  /** The lazy entries (routes, dialogs, warm-ups) that load this chunk. */
  entries: Set<string>;
  /** Whether the sign-in page is one of them. */
  signIn: boolean;
  modules: string[];
  size: number;
  /** The shared chunks that load with this one. Every entry of this chunk is an entry of theirs. */
  imports: Set<SharedChunk>;
}

type ModuleGraph = Pick<Rollup.PluginContext, "getModuleIds" | "getModuleInfo">;

/** A name one module takes from another; "*" is all of them. */
interface Link {
  from: string;
  name: string;
}

interface ModuleLinks {
  imports: Link[];
  /** Exported names that another module defines. */
  passedOn: Map<string, Link>;
  /** Modules it passes on whole with `export *`. */
  passedOnWhole: string[];
}

/**
 * Follows static imports to the modules that define the imported names.
 * `importedIds` alone would say that a page showing one icon loads all 1,700,
 * because it stops at the index file it imports the icon from.
 *
 * It counts every import statement, also where Rollup drops the code that uses
 * it. The launch bundle holds a few small modules for that reason alone.
 */
class StaticImports {
  private readonly graph: ModuleGraph;
  private readonly links = new Map<string, ModuleLinks>();
  private readonly direct = new Map<string, Set<string>>();

  constructor(graph: ModuleGraph) {
    this.graph = graph;
  }

  /** `roots` and everything they load with them, directly or not. */
  closure(roots: Iterable<string>): Set<string> {
    const seen = new Set(roots);
    for (const id of seen) for (const imported of this.of(id)) seen.add(imported);
    return seen;
  }

  private of(id: string): Set<string> {
    let direct = this.direct.get(id);
    if (!direct) {
      const { imports, passedOn, passedOnWhole } = this.linksOf(id);
      const links = [...imports, ...passedOn.values()];
      direct = new Set([...links.map((link) => this.definedIn(link)), ...passedOnWhole]);
      this.direct.set(id, direct);
    }
    return direct;
  }

  /** The module a link ends at, past index files that only pass the name on. */
  private definedIn(link: Link): string {
    // A module with side effects runs whatever is taken from it.
    if (link.name === "*" || this.graph.getModuleInfo(link.from)?.moduleSideEffects !== false) {
      return link.from;
    }
    const { passedOn, passedOnWhole } = this.linksOf(link.from);
    const next = passedOn.get(link.name);
    if (next) return this.definedIn(next);
    const whole = passedOnWhole.find((id) =>
      this.graph.getModuleInfo(id)?.exports?.includes(link.name),
    );
    return whole ? this.definedIn({ from: whole, name: link.name }) : link.from;
  }

  private linksOf(id: string): ModuleLinks {
    let links = this.links.get(id);
    if (!links) {
      links = readLinks(this.graph.getModuleInfo(id));
      this.links.set(id, links);
    }
    return links;
  }
}

function readLinks(info: Rollup.ModuleInfo | null): ModuleLinks {
  const links: ModuleLinks = { imports: [], passedOn: new Map(), passedOnWhole: [] };
  const locals = new Map<string, Link>();
  // importedIds lists the import sources in the order they first appear.
  const ids = new Map<unknown, string>();
  const idOf = (source: unknown) => {
    const id = ids.get(source) ?? info!.importedIds[ids.size]!;
    ids.set(source, id);
    return id;
  };
  const nameOf = (node: { name: string } | { value?: unknown }) =>
    "name" in node ? node.name : String(node.value);

  for (const node of info?.ast?.body ?? []) {
    if (node.type === "ImportDeclaration") {
      const from = idOf(node.source.value);
      if (node.specifiers.length === 0) links.imports.push({ from, name: "*" });
      for (const specifier of node.specifiers) {
        let name = "*";
        if (specifier.type === "ImportSpecifier") name = nameOf(specifier.imported);
        else if (specifier.type === "ImportDefaultSpecifier") name = "default";
        locals.set(specifier.local.name, { from, name });
        links.imports.push({ from, name });
      }
    } else if (node.type === "ExportAllDeclaration") {
      const from = idOf(node.source.value);
      if (node.exported) links.passedOn.set(nameOf(node.exported), { from, name: "*" });
      else links.passedOnWhole.push(from);
    } else if (node.type === "ExportNamedDeclaration") {
      const from = node.source ? idOf(node.source.value) : undefined;
      for (const specifier of node.specifiers) {
        const name = nameOf(specifier.local);
        const link = from ? { from, name } : locals.get(name);
        if (link) links.passedOn.set(nameOf(specifier.exported), link);
      }
    }
  }
  if (info && ids.size !== info.importedIds.length) {
    throw new Error(`${info.id}: its import statements don't match its importedIds`);
  }
  return links;
}

/**
 * What joining two chunks saves over all entries, in module source. Entries of
 * only one of them pay for code they have no use for, and for the chunks it
 * imports. Zero or less: leave them apart.
 */
function worthOfJoining(a: SharedChunk, b: SharedChunk): number {
  if (a.signIn !== b.signIn) return 0;
  let both = 0;
  for (const entry of a.entries) if (b.entries.has(entry)) both++;
  let worth =
    both * REQUEST_WORTH - (a.entries.size - both) * b.size - (b.entries.size - both) * a.size;
  for (const [chunk, other] of [
    [a, b],
    [b, a],
  ] as const) {
    if (other.entries.size === both) continue;
    for (const imported of chunk.imports) {
      if (worth <= 0) return 0;
      if (imported === other) continue;
      for (const entry of other.entries) {
        if (!chunk.entries.has(entry) && !imported.entries.has(entry)) {
          worth -= imported.size + REQUEST_WORTH;
        }
      }
    }
  }
  return worth;
}

/** Whether `from` imports `to` through a third chunk. Joined, the two would import that chunk and it them. */
function importsThroughAnother(from: SharedChunk, to: SharedChunk): boolean {
  for (const chunk of from.imports) if (chunk.imports.has(to)) return true;
  return false;
}

/** Makes one chunk of two, and lets the others know. Returns every chunk whose worth to others changed. */
function join(chunks: Set<SharedChunk>, a: SharedChunk, b: SharedChunk): Set<SharedChunk> {
  const joined: SharedChunk = {
    entries: new Set([...a.entries, ...b.entries]),
    signIn: a.signIn,
    modules: [...a.modules, ...b.modules],
    size: a.size + b.size,
    imports: new Set([...a.imports, ...b.imports].filter((chunk) => chunk !== a && chunk !== b)),
  };
  chunks.delete(a);
  chunks.delete(b);
  const changed = new Set([joined, ...joined.imports]);
  for (const chunk of joined.imports) for (const entry of joined.entries) chunk.entries.add(entry);
  for (const chunk of chunks) {
    const importedA = chunk.imports.delete(a);
    if (!chunk.imports.delete(b) && !importedA) continue;
    for (const imported of changed) chunk.imports.add(imported);
  }
  // Whoever imports a changed chunk is priced by it too.
  for (const chunk of chunks) {
    if ([...chunk.imports].some((imported) => changed.has(imported))) changed.add(chunk);
  }
  chunks.add(joined);
  return changed;
}

/**
 * Assigns the modules that several lazy entries share to chunks, and returns
 * each module's chunk name.
 *
 * Rollup alone gives every distinct set of entries its own chunk. With about
 * 200 lazy entries that is hundreds of small files, some 80 of them for one
 * page. This starts from those sets and keeps joining the two chunks that save
 * the most until no pair is worth joining. No module is listed by name: a new
 * page counts as one more entry, and a chunk stops growing when the entries that
 * don't need the next part would pay more for it than the others save.
 *
 * `launch` modules and modules only one entry needs are left out.
 */
function planSharedChunks(
  graph: ModuleGraph,
  staticImports: StaticImports,
  launch: ReadonlySet<string>,
): Map<string, string> {
  // Sorted, so the same source always gives the same chunks.
  const ids = [...graph.getModuleIds()].sort();
  const signInPage = ids.find((id) => id.endsWith(SIGN_IN_PAGE));
  if (!signInPage) throw new Error(`SIGN_IN_PAGE: the build has no ${SIGN_IN_PAGE}`);
  const entriesOf = new Map<string, string[]>();
  for (const entry of ids) {
    if (!graph.getModuleInfo(entry)?.dynamicImporters.length) continue;
    for (const id of staticImports.closure([entry])) {
      if (launch.has(id)) continue;
      const entries = entriesOf.get(id);
      if (entries) entries.push(entry);
      else entriesOf.set(id, [entry]);
    }
  }

  const byEntries = new Map<string, SharedChunk>();
  const chunkOf = new Map<string, SharedChunk>();
  for (const id of ids) {
    const entries = entriesOf.get(id);
    if (!entries || entries.length < 2) continue;
    const key = entries.join("\n");
    let chunk = byEntries.get(key);
    if (!chunk) {
      const signIn = entries.includes(signInPage);
      chunk = { entries: new Set(entries), signIn, modules: [], size: 0, imports: new Set() };
      byEntries.set(key, chunk);
    }
    chunk.modules.push(id);
    const size = graph.getModuleInfo(id)?.code?.length ?? 0;
    chunk.size += id.endsWith(".css") ? STYLESHEET_SIZE : size;
    chunkOf.set(id, chunk);
  }
  for (const [id, chunk] of chunkOf) {
    for (const imported of staticImports.closure([id])) {
      const other = chunkOf.get(imported);
      if (other && other !== chunk) chunk.imports.add(other);
    }
  }
  // A chunk also loads what the other modules in those chunks import.
  for (const chunk of byEntries.values()) {
    for (const imported of chunk.imports) {
      for (const next of imported.imports) chunk.imports.add(next);
    }
  }

  const chunks = new Set(byEntries.values());
  let pairs: { a: SharedChunk; b: SharedChunk; worth: number }[] = [];
  let changed = new Set(chunks);
  while (changed.size > 0) {
    pairs = pairs.filter(({ a, b }) => {
      return chunks.has(a) && chunks.has(b) && !changed.has(a) && !changed.has(b);
    });
    const priced = new Set<SharedChunk>();
    for (const a of changed) {
      priced.add(a);
      for (const b of chunks) {
        const worth = priced.has(b) ? 0 : worthOfJoining(a, b);
        if (worth > 0) pairs.push({ a, b, worth });
      }
    }
    let best: (typeof pairs)[number] | undefined;
    for (const pair of pairs) {
      if (pair.worth <= (best?.worth ?? 0)) continue;
      if (importsThroughAnother(pair.a, pair.b) || importsThroughAnother(pair.b, pair.a)) continue;
      best = pair;
    }
    changed = best ? join(chunks, best.a, best.b) : new Set();
  }

  return new Map(
    [...chunks].flatMap(({ modules }, index) =>
      modules.map((id) => [id, `shared-${index}`] as const),
    ),
  );
}

/**
 * Rollup's `manualChunks`: `vendorPackages` with their dependencies in
 * `vendor-react`, the rest of the launch bundle in `index`, and shared lazy
 * code in the chunks `planSharedChunks` picks.
 *
 * Every launch module is named because Rollup counts each manual chunk as an
 * entry of its own, and would split what a shared chunk imports out of the
 * launch bundle. Needs `onlyExplicitManualChunks`: without it Rollup moves a
 * module's dependencies into its chunk too.
 */
export function chunkNames(vendorPackages: RegExp): Rollup.GetManualChunk {
  let planned: { graph: ModuleGraph; names: Map<string, string> } | undefined;
  return (id, graph) => {
    // Rollup passes one graph object per build.
    if (planned?.graph !== graph) {
      const ids = [...graph.getModuleIds()];
      const entries = ids.filter((module) => graph.getModuleInfo(module)?.isEntry);
      const staticImports = new StaticImports(graph);
      const launch = staticImports.closure(entries);
      const names = planSharedChunks(graph, staticImports, launch);
      for (const module of launch) names.set(module, "index");
      const vendor = ids.filter((module) => vendorPackages.test(module));
      for (const module of staticImports.closure(vendor)) names.set(module, "vendor-react");
      planned = { graph, names };
    }
    return planned.names.get(id);
  };
}
