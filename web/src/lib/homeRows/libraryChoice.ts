/**
 * Which libraries a Home row of titles draws from. The server reads the
 * config's `library_choice` and, when it is there, ignores the older include
 * keys; without it those keys keep working, and read here as "Only these".
 */
import { sectionLibraryFilterIds } from "@/lib/sectionLibraryFilter";
import { holdsCollections } from "@/lib/sectionTypes";
import { libraryKind } from "./bulkCopy";
import type { PageRef } from "./types";

type Config = Record<string, unknown>;

export type LibraryChoiceMode = "all" | "except" | "only";

export interface LibraryChoice {
  mode: LibraryChoiceMode;
  /** Empty for "all". */
  library_ids: number[];
}

export interface ChoiceLibrary {
  id: number;
  name: string;
  /** The library's type, such as "movies". */
  type?: string;
}

const ALL: LibraryChoice = { mode: "all", library_ids: [] };

/** Every config key that says which libraries a row uses, and which one owns a generated row. */
const LIBRARY_KEYS = [
  "library_choice",
  "filter_library_id",
  "filter_library_ids",
  "library_ids",
  "generated_library_id",
] as const;

function libraryIds(value: unknown): number[] {
  if (!Array.isArray(value)) return [];
  return [
    ...new Set(value.filter((id): id is number => Number.isInteger(id) && (id as number) > 0)),
  ];
}

/** Whether the row's libraries can be chosen: any Home row whose cards are titles. */
export function takesLibraryChoice(sectionType: string, page: PageRef["kind"]): boolean {
  return page === "home" && !holdsCollections(sectionType);
}

/** The config's own `library_choice`, or null when it has none it can use. */
export function storedLibraryChoice(config: Config | undefined): LibraryChoice | null {
  const raw = config?.library_choice;
  if (typeof raw !== "object" || raw === null) return null;
  const { mode, library_ids } = raw as Config;
  if (mode === "all") return ALL;
  if (mode !== "except" && mode !== "only") return null;
  return { mode, library_ids: libraryIds(library_ids) };
}

/** The choice a row has now, from `library_choice` or the older include keys. */
export function libraryChoiceOf(config: Config): LibraryChoice {
  const stored = storedLibraryChoice(config);
  if (stored) return stored;
  const ids = sectionLibraryFilterIds(config);
  return ids.length > 0 ? { mode: "only", library_ids: ids } : ALL;
}

export function sameLibraryChoice(a: LibraryChoice, b: LibraryChoice): boolean {
  const key = ({ mode, library_ids }: LibraryChoice) =>
    `${mode}:${[...library_ids].sort((x, y) => x - y).join()}`;
  return key(a) === key(b);
}

/** The config without anything about libraries. */
export function withoutLibraryKeys(config: Config): Config {
  const rest = { ...config };
  for (const key of LIBRARY_KEYS) delete rest[key];
  return rest;
}

function libraryKeysOf(config: Config): Config {
  return Object.fromEntries(
    LIBRARY_KEYS.filter((key) => config[key] !== undefined).map((key) => [key, config[key]]),
  );
}

/** `config` with the libraries of `source`. */
export function withLibrariesOf(config: Config, source: Config): Config {
  return { ...withoutLibraryKeys(config), ...libraryKeysOf(source) };
}

/** A choice as the config stores it: "all" names no libraries. */
export function libraryChoiceValue({ mode, library_ids }: LibraryChoice): Config {
  return mode === "all" ? { mode } : { mode, library_ids };
}

/** The library a generated row belongs to, in the server's order. */
function generatedOwner(config: Config): number | undefined {
  if (typeof config.generated_source !== "string" || config.generated_source === "") return;
  return [config.generated_library_id, config.filter_library_id].find(
    (id): id is number => Number.isInteger(id) && (id as number) > 0,
  );
}

/**
 * A draft config with a new choice, which replaces the older include keys. The
 * choice may still be unfinished (no library ticked); a generated row keeps
 * its owner until `settleLibraryChoice`, so an unticked library can come back.
 */
export function withLibraryChoice(config: Config, choice: LibraryChoice): Config {
  const owner = generatedOwner(config);
  // An older rule config stores its sort as a string, and the server tells that
  // format by its filter keys, so one stays, empty.
  const olderFormat =
    typeof config.sort === "string" &&
    (config.filter_library_id !== undefined || config.filter_library_ids !== undefined);
  return {
    ...withoutLibraryKeys(config),
    ...(olderFormat ? { filter_library_ids: [] } : {}),
    ...(owner === undefined ? {} : { generated_library_id: owner }),
    library_choice: libraryChoiceValue(choice),
  };
}

/**
 * The config a save or preview sends. "All except" with nothing ticked is all
 * libraries, a choice that ends up as `stored` had it leaves its keys alone,
 * and a generated row detaches from a library it no longer shows.
 */
export function settleLibraryChoice(config: Config, stored?: Config): Config {
  const draft = storedLibraryChoice(config);
  if (!draft) return config;
  const choice = draft.mode === "except" && draft.library_ids.length === 0 ? ALL : draft;
  if (stored && sameLibraryChoice(choice, libraryChoiceOf(stored))) {
    return withLibrariesOf(config, stored);
  }
  const next = withLibraryChoice(config, choice);
  const owner = generatedOwner(config);
  return owner !== undefined && !choiceIncludes(choice, owner)
    ? { ...next, generated_library_id: null }
    : next;
}

function choiceIncludes({ mode, library_ids }: LibraryChoice, id: number): boolean {
  return mode === "all" || library_ids.includes(id) === (mode === "only");
}

/** The libraries a choice keeps before anything is left out of Home. */
function keptBy<T extends ChoiceLibrary>(choice: LibraryChoice, libraries: readonly T[]): T[] {
  return libraries.filter((library) => choiceIncludes(choice, library.id));
}

/** The library kinds that can hold each media scope. A manga library's chapters are ebooks. */
const SCOPE_KINDS: Record<string, readonly string[]> = {
  movie: ["movie"],
  series: ["tv"],
  episode: ["tv"],
  video: ["movie", "tv"],
  audiobook: ["audiobook"],
  ebook: ["ebook", "manga"],
  manga: ["manga"],
};

const DEDICATED_KINDS = new Set([...Object.values(SCOPE_KINDS).flat(), "podcast"]);

/** What a row's type and config say about the row. */
export interface RowContent {
  sectionType: string;
  config: Config;
}

/** The one media scope a row is limited to, or "" when nothing limits it. */
function rowMediaScope({ sectionType, config }: RowContent): string {
  const text = (value: unknown) => (typeof value === "string" ? value.trim().toLowerCase() : "");
  const filterType = text(config.filter_type);
  const scope = text(config.media_scope);
  switch (sectionType) {
    case "continue_watching": {
      const continueType = text(config.continue_type);
      if (continueType === "listening") return "audiobook";
      if (continueType === "reading") return "ebook";
      if (continueType === "") {
        for (const type of [filterType, scope])
          if (type === "audiobook" || type === "ebook") return type;
      }
      return "video";
    }
    case "returning_shows":
      return "series";
    case "trending_discover":
      return filterType;
    case "recently_added":
    case "recently_released":
    case "watchlist":
    case "favorites":
    case "genre":
    case "custom_filter":
    case "random":
      // The server reads no media_scope from a config in its older format.
      return filterType !== "" ||
        (Array.isArray(config.filter_library_ids) && config.filter_library_ids.length > 0) ||
        typeof config.filter_library_id === "number" ||
        text(config.order) !== "" ||
        typeof config.sort === "string"
        ? filterType
        : scope;
    default:
      return "";
  }
}

/**
 * The library kinds a row's titles can come from, or null when its type and
 * config set no limit. The server's rowItemTypes must agree with it.
 */
function rowLibraryKinds(row: RowContent): readonly string[] | null {
  return SCOPE_KINDS[rowMediaScope(row)] ?? null;
}

/** Only a dedicated library is known not to hold a kind; a mixed or unknown one may hold any. */
function mayHold(library: ChoiceLibrary, kinds: readonly string[]): boolean {
  const kind = libraryKind(library.type);
  return kind === undefined || !DEDICATED_KINDS.has(kind) || kinds.includes(kind);
}

/** `showing`, or why a row has nothing to show, with the libraries Home leaves out of it. */
export type RowLibraryState =
  | { showing: true }
  | { showing: false; leftOutOfHome: ChoiceLibrary[] };

/**
 * Whether a row still has a library to show once Home's own left-out libraries
 * are taken away. `libraries` are the ones the viewer can open. As on the
 * server, a library that can't hold the row's kind of title counts only while
 * neither the row nor Home leaves anything out.
 */
export function rowLibraryState(
  row: RowContent,
  libraries: readonly ChoiceLibrary[],
  homeExcluded: readonly number[],
): RowLibraryState {
  const leavesOut =
    homeExcluded.length > 0 || (storedLibraryChoice(row.config)?.library_ids.length ?? 0) > 0;
  const kinds = leavesOut ? rowLibraryKinds(row) : null;
  const kept = keptBy(libraryChoiceOf(row.config), libraries).filter(
    (library) => !kinds || mayHold(library, kinds),
  );
  return kept.some((library) => !homeExcluded.includes(library.id))
    ? { showing: true }
    : { showing: false, leftOutOfHome: kept };
}

export type LibraryChoiceProblem = "pick-one" | "all-left-out";

/**
 * Why a choice can't be saved. One the user hasn't changed never blocks a
 * save, so a row can be renamed while its libraries are left out of Home.
 */
export function libraryChoiceProblem(
  config: Config,
  libraries: readonly ChoiceLibrary[],
  homeExcluded: readonly number[],
  stored?: Config,
): LibraryChoiceProblem | null {
  const choice = libraryChoiceOf(config);
  if (choice.mode === "all" || (stored && sameLibraryChoice(choice, libraryChoiceOf(stored))))
    return null;
  if (choice.library_ids.length === 0) return choice.mode === "only" ? "pick-one" : null;
  if (choice.mode === "only") {
    return keptBy(choice, libraries).length === 0 ? "pick-one" : null;
  }
  return keptBy(choice, libraries).some((library) => !homeExcluded.includes(library.id))
    ? null
    : "all-left-out";
}

/** The libraries a rule's value lists look in; empty means all of them. */
export function libraryScopeIds(config: Config, libraries: readonly ChoiceLibrary[]): number[] {
  const choice = libraryChoiceOf(config);
  if (choice.mode !== "except") return choice.library_ids;
  return keptBy(choice, libraries).map((library) => library.id);
}

/** The library ids in the "Libraries on Home" setting's value. */
export function homeExcludedLibraryIds(value: unknown): number[] {
  return typeof value === "object" && value !== null
    ? libraryIds((value as Config).exclude_library_ids)
    : [];
}

/** The ids with one ticked or unticked, keeping ids that aren't on screen. */
export function toggledLibraryIds(ids: readonly number[], id: number, on: boolean): number[] {
  const rest = ids.filter((entry) => entry !== id);
  return on ? [...rest, id] : rest;
}
