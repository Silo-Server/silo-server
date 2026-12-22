/**
 * Which libraries a Home row of titles draws from. The server reads the
 * config's `library_choice` and, when it is there, ignores the older include
 * keys; without it those keys keep working, and read here as "Only these".
 */
import type { MessageKey } from "@/i18n";
import { joinNames } from "@/lib/collections/nameList";
import { generatedOwnerId, positiveIds, sectionLibraryFilterIds } from "@/lib/sectionLibraryFilter";
import { continueScope, libraryKind } from "./bulkCopy";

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

/** The older include keys, which a `library_choice` replaces. */
export const OLDER_INCLUDE_KEYS = [
  "filter_library_id",
  "filter_library_ids",
  "library_ids",
] as const;

/** Every config key that says which libraries a row uses, and which one owns a generated row. */
const LIBRARY_KEYS = ["library_choice", ...OLDER_INCLUDE_KEYS, "generated_library_id"] as const;

/** The libraries' names as one list. */
export function libraryNames(libraries: readonly ChoiceLibrary[]): string {
  return joinNames(libraries.map((library) => library.name));
}

/** The config's own `library_choice`, or null when it has none it can use. */
export function storedLibraryChoice(config: Config | undefined): LibraryChoice | null {
  const raw = config?.library_choice;
  if (typeof raw !== "object" || raw === null) return null;
  const { mode, library_ids } = raw as Config;
  if (mode === "all") return ALL;
  if (mode !== "except" && mode !== "only") return null;
  return { mode, library_ids: positiveIds(library_ids) };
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
  const keys = libraryKeysOf(source);
  // The server reads a config with a filter key in its older format, which has
  // no place for the sort of a query with rules.
  if (typeof config.sort === "object" && config.sort !== null) {
    const ids = sectionLibraryFilterIds(source);
    delete keys.filter_library_id;
    delete keys.filter_library_ids;
    if (ids.length > 0) keys.library_ids = ids;
  }
  return { ...withoutLibraryKeys(config), ...keys };
}

/** A choice as the config stores it: "all" names no libraries. */
export function libraryChoiceValue({ mode, library_ids }: LibraryChoice): Config {
  return mode === "all" ? { mode } : { mode, library_ids };
}

/**
 * A draft config with a new choice, which replaces the older include keys. The
 * choice may still be unfinished (no library ticked); a generated row keeps
 * its owner until `settleLibraryChoice`, so an unticked library can come back.
 */
export function withLibraryChoice(config: Config, choice: LibraryChoice): Config {
  const owner = generatedOwnerId(config);
  // An older rule config stores its sort as a string, and the server tells that
  // format by its filter keys, so one stays, empty.
  const olderFormat =
    typeof config.sort === "string" &&
    (config.filter_library_id !== undefined || config.filter_library_ids !== undefined);
  return {
    ...withoutLibraryKeys(config),
    ...(olderFormat ? { filter_library_ids: [] } : {}),
    ...(owner === null ? {} : { generated_library_id: owner }),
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
  const owner = generatedOwnerId(config);
  return owner !== null && !choiceIncludes(choice, owner)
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
interface RowContent {
  sectionType: string;
  config: Config;
}

/** The one media scope a row is limited to, or "" when nothing limits it. */
function rowMediaScope({ sectionType, config }: RowContent): string {
  const text = (value: unknown) => (typeof value === "string" ? value.trim().toLowerCase() : "");
  const filterType = text(config.filter_type);
  const scope = text(config.media_scope);
  switch (sectionType) {
    case "continue_watching":
      return continueScope(config);
    case "next_up":
      return "episode";
    case "next_in_series":
      return "audiobook";
    case "returning_shows":
      return "series";
    case "short_watches":
    case "anniversaries":
      return "movie";
    case "mood_collection":
    case "genre_roulette":
      return "video";
    case "trending_discover":
      return filterType || "video";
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
 * config set no limit. The server's rowItemTypes must agree with it:
 * docs/design/schemas/home-row-libraries/v1/vectors.json holds the cases both are tested with.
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
type RowLibraryState = { showing: true } | { showing: false; leftOutOfHome: ChoiceLibrary[] };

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

export const LIBRARY_CHOICE_PROBLEM_TEXT: Record<LibraryChoiceProblem, MessageKey> = {
  "pick-one": "web.home.addRow.libraryChoice.pickOne",
  "all-left-out": "web.home.addRow.libraryChoice.allLeftOut",
};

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

/**
 * Whether the separate Next Up row follows the choice of the row being edited,
 * or added when `id` is undefined: it follows the page's first Watching row.
 */
export function leadsNextUp(
  row: RowContent,
  id: string | undefined,
  rows: readonly (RowContent & { id: string })[],
): boolean {
  const isWatching = ({ sectionType, config }: RowContent) =>
    sectionType === "continue_watching" && continueScope(config) === "video";
  const first = rows.find(isWatching);
  return isWatching(row) && (first === undefined || first.id === id);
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
    ? positiveIds((value as Config).exclude_library_ids)
    : [];
}

/** Libraries ticked (true) or unticked (false) since a list was read. */
export type LibraryIdChanges = ReadonlyMap<number, boolean>;

/** `ids` with the changes made over it, keeping every other id. */
export function withLibraryIdChanges(ids: readonly number[], changes: LibraryIdChanges): number[] {
  return [...changes].reduce((list, [id, on]) => toggledLibraryIds(list, id, on), [...ids]);
}

/** The changes that turn `from` into `to`. */
export function libraryIdChanges(from: readonly number[], to: readonly number[]): LibraryIdChanges {
  return new Map([
    ...from.filter((id) => !to.includes(id)).map((id) => [id, false] as const),
    ...to.filter((id) => !from.includes(id)).map((id) => [id, true] as const),
  ]);
}

/** The ids with one ticked or unticked, keeping ids that aren't on screen. */
export function toggledLibraryIds(ids: readonly number[], id: number, on: boolean): number[] {
  const rest = ids.filter((entry) => entry !== id);
  return on ? [...rest, id] : rest;
}
