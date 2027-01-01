import type { Rollup } from "vite";

// Moving to Vite 8? Replace this file. Vite 8 builds with Rolldown, whose
// `manualChunks` gets no `getModuleIds` and which has no
// `onlyExplicitManualChunks`. Try its own `codeSplitting.groups` first.

/**
 * What saving one request is worth, in characters of module source. Silo's
 * modules shrink to about a seventh of that once minified and compressed, so
 * this stands for roughly 3 KB. A higher number means fewer files, and more
 * code that a page downloads without using.
 */
const REQUEST_WORTH = 20_000;

/** More than any join can save, so no page loads a stylesheet it doesn't use. */
const STYLESHEET_SIZE = 1_000_000_000;

/**
 * Imports from the packages whose index file passes on every part they have.
 * `importedIds` stops there, as if a page with one icon loaded all 1,700.
 */
const INDEX_IMPORT = /\bimport\s*\{([^}]*)\}\s*from\s*["'](lucide-react|radix-ui)["']/g;

type ModuleGraph = Pick<Rollup.PluginContext, "getModuleIds" | "getModuleInfo">;
type ImportsOf = (id: string) => Iterable<string>;

interface SharedChunk {
  /** The lazy entries (routes, dialogs, warm-ups) that load this chunk. */
  entries: Set<string>;
  modules: string[];
  size: number;
}

/** `roots` and everything `next` leads to from them. */
function closure<T>(roots: Iterable<T>, next: (item: T) => Iterable<T>): Set<T> {
  const seen = new Set(roots);
  for (const item of seen) for (const found of next(item)) seen.add(found);
  return seen;
}

function memoize<T>(read: (id: string) => T): (id: string) => T {
  const known = new Map<string, T>();
  return (id) => {
    if (!known.has(id)) known.set(id, read(id));
    return known.get(id)!;
  };
}

/** Reads what a module imports: its `importedIds`, but single parts of the INDEX_IMPORT packages. */
function importReader(graph: ModuleGraph): ImportsOf {
  const partsOf = memoize((index) => {
    const { code, importedIds } = graph.getModuleInfo(index)!;
    // Both files have one statement per imported module, each on its own line.
    const statements = code!.match(/^(?:import|export) .* from /gm) ?? [];
    if (statements.length !== importedIds.length) {
      throw new Error(`${index} has a new layout: update importReader in shared-chunks.ts`);
    }
    return new Map(
      statements.flatMap((line, at) =>
        line.match(/\w+/g)!.map((name) => [name, importedIds[at]!] as const),
      ),
    );
  });
  return memoize((id) => {
    const { code, importedIds = [] } = graph.getModuleInfo(id) ?? {};
    const imports = new Set(importedIds);
    for (const [, names, name] of code?.matchAll(INDEX_IMPORT) ?? []) {
      const index = importedIds.find((imported) => imported.includes(`/${name}/dist/`));
      if (!index) continue;
      imports.delete(index);
      for (const [part] of names!.matchAll(/\w+(?: as \w+)?/g)) {
        imports.add(partsOf(index).get(part.split(" ")[0]!) ?? index);
      }
    }
    return imports;
  });
}

/**
 * Puts the modules that several lazy entries share into chunks.
 *
 * Rollup alone gives every distinct set of entries its own chunk. With about
 * 200 lazy entries that is hundreds of small files, and dozens of them for one
 * page. This takes those sets, most used first, and adds each to the chunk where
 * that saves the most. It starts a new chunk when the entries that don't need
 * the code would pay more for it than the others save.
 */
function planSharedChunks(sets: SharedChunk[], importsOf: ImportsOf): SharedChunk[] {
  const chunks: SharedChunk[] = [];
  const chunkOf = new Map<string, SharedChunk>();
  /** A chunk and every chunk that loads with it. */
  const loads = (chunk: SharedChunk) =>
    closure([chunk], ({ modules }) =>
      modules.flatMap((id) =>
        [...importsOf(id)].flatMap((imported) => chunkOf.get(imported) ?? []),
      ),
    );
  /** What the entries of `chunk` would download without using if it also held `added`. */
  const waste = (chunk: SharedChunk, added: SharedChunk, addedLoads: Set<SharedChunk>) => {
    let size = 0;
    for (const entry of chunk.entries) {
      if (added.entries.has(entry)) continue;
      for (const loaded of addedLoads) if (!loaded.entries.has(entry)) size += loaded.size;
    }
    return size;
  };

  // What a set imports has at least its entries, so it comes first and has a chunk by now.
  for (const set of sets.sort((a, b) => b.entries.size - a.entries.size)) {
    const setLoads = loads(set);
    let best: SharedChunk | undefined;
    let bestWorth = 0;
    for (const chunk of chunks) {
      const both = [...set.entries].filter((entry) => chunk.entries.has(entry)).length;
      if (both * REQUEST_WORTH <= bestWorth) continue;
      // Joined, they would import a chunk that imports them.
      const between = [...setLoads].filter((other) => other !== set && other !== chunk);
      if (between.some((other) => loads(other).has(chunk))) continue;
      const worth =
        both * REQUEST_WORTH - waste(chunk, set, setLoads) - waste(set, chunk, loads(chunk));
      if (worth > bestWorth) [best, bestWorth] = [chunk, worth];
    }
    if (!best) chunks.push((best = { entries: new Set(), modules: [], size: 0 }));
    best.modules.push(...set.modules);
    best.size += set.size;
    for (const id of set.modules) chunkOf.set(id, best);
    for (const loaded of loads(best)) {
      for (const entry of [...best.entries, ...set.entries]) loaded.entries.add(entry);
    }
  }
  return chunks;
}

/**
 * Rollup's `manualChunks`: `vendorPackages` with their dependencies in
 * `vendor-react`, the rest of the launch bundle in `index`, and the code lazy
 * entries share in the chunks `planSharedChunks` picks.
 *
 * Every launch module is named because Rollup counts each manual chunk as an
 * entry of its own, and would split what a shared chunk imports out of the
 * launch bundle. Needs `onlyExplicitManualChunks`: without it Rollup moves a
 * module's dependencies into its chunk too.
 */
function nameChunks(graph: ModuleGraph, vendorPackages: RegExp): Map<string, string> {
  const importsOf = importReader(graph);
  // Sorted, so the same source always gives the same chunks.
  const ids = [...graph.getModuleIds()].sort();
  const entry = ids.filter((id) => graph.getModuleInfo(id)?.isEntry);
  const launch = closure(entry, importsOf);

  const lazyEntries = ids.filter((id) => graph.getModuleInfo(id)?.dynamicImporters.length);
  const lazyLoads = lazyEntries.map((id) => [id, closure([id], importsOf)] as const);
  const sets = new Map<string, SharedChunk>();
  for (const id of ids) {
    if (launch.has(id)) continue;
    const entries = lazyLoads.filter(([, loaded]) => loaded.has(id)).map(([lazy]) => lazy);
    if (entries.length < 2) continue;
    const key = entries.join("\n");
    const set = sets.get(key) ?? { entries: new Set(entries), modules: [], size: 0 };
    set.modules.push(id);
    set.size += id.endsWith(".css")
      ? STYLESHEET_SIZE
      : (graph.getModuleInfo(id)?.code?.length ?? 0);
    sets.set(key, set);
  }

  const names = new Map<string, string>();
  planSharedChunks([...sets.values()], importsOf).forEach(({ modules }, index) => {
    for (const id of modules) names.set(id, `shared-${index}`);
  });
  for (const id of launch) names.set(id, "index");
  const vendor = ids.filter((id) => vendorPackages.test(id));
  for (const id of closure(vendor, importsOf)) names.set(id, "vendor-react");
  return names;
}

/** See nameChunks. */
export function chunkNames(vendorPackages: RegExp): Rollup.GetManualChunk {
  // Rollup asks for one module at a time, with one graph object per build.
  let planned: { graph: ModuleGraph; names: Map<string, string> } | undefined;
  return (id, graph) => {
    if (planned?.graph !== graph) {
      planned = { graph, names: nameChunks(graph, vendorPackages) };
    }
    return planned.names.get(id);
  };
}
