import type { components } from "@/api/v2/schema";
import { t, type MessageKey } from "@/i18n";
import type { ProfileSectionBaseline } from "@/lib/homeLayoutBaseline";
import { collectionRefsOf } from "@/lib/homeRows/collectionList";
import {
  libraryChoiceValue,
  OLDER_INCLUDE_KEYS,
  storedLibraryChoice,
} from "@/lib/homeRows/libraryChoice";
import { FILTER_SECTION_TYPES } from "@/lib/sectionTypes";

// Home layout export and import: a profile's saved section overrides for the
// home page and each library page, written to a JSON file that another
// profile, on this server or another one, can load.
//
// An override can point at things only one server knows: admin section IDs
// (minted randomly per server), library IDs, collection IDs and profile IDs.
// The file records the exporting server's identity and library names. On the
// same server every reference still resolves, so an import skips only what the
// importing profile can't use; on another server it maps libraries by name and
// type and skips what cannot carry over.

type SectionOverrideRead = components["schemas"]["SectionOverride"];
export type SectionOverrideWrite = components["schemas"]["SectionOverrideWrite"];

export const HOME_LAYOUT_FORMAT = "silo-home-layout";
export const HOME_LAYOUT_VERSION = 1;
/**
 * The largest export, in bytes. Export refuses to write a larger file and
 * import refuses to read one, so every export can be imported.
 */
export const HOME_LAYOUT_MAX_LENGTH = 5 * 1024 * 1024;

export type HomeLayoutScope = "home" | "library";

export interface HomeLayoutLibrary {
  id: number;
  name: string;
  type: string;
}

export interface HomeLayoutPage {
  scope: HomeLayoutScope;
  /** Set on a library page: the exporting server's library ID. */
  library_id?: number;
  overrides: SectionOverrideWrite[];
  /**
   * Opaque server-keyed tokens for every server row on this page at export
   * time. Absent on older v1 exports; ignored on cross-server imports.
   */
  server_section_tokens?: string[];
}

export interface HomeLayoutFile {
  format: typeof HOME_LAYOUT_FORMAT;
  version: typeof HOME_LAYOUT_VERSION;
  exported_at: string;
  server_id: string;
  /** The exporting profile's libraries, so another server can map them by name. */
  libraries: HomeLayoutLibrary[];
  hide_watched_items?: boolean;
  pages: HomeLayoutPage[];
}

export interface HomeLayoutSourcePage {
  scope: HomeLayoutScope;
  libraryId?: number;
  overrides: SectionOverrideRead[];
  serverSectionTokens?: string[];
}

/** The write shape of a stored override, without its ID and timestamps. */
export function overrideToWrite(override: SectionOverrideRead): SectionOverrideWrite {
  const write: SectionOverrideWrite = {};
  if (override.section_id) write.section_id = override.section_id;
  if (override.position != null) write.position = override.position;
  if (override.hidden) write.hidden = true;
  if (override.removed) write.removed = true;
  if (override.section_type) write.section_type = override.section_type;
  if (override.title) write.title = override.title;
  if (override.featured != null) write.featured = override.featured;
  if (override.item_limit != null) write.item_limit = override.item_limit;
  if (override.config !== undefined) write.config = override.config;
  if (override.is_user_added) write.is_user_added = true;
  if (override.user_section_type) write.user_section_type = override.user_section_type;
  if (override.user_config !== undefined) write.user_config = override.user_config;
  if (override.user_title) write.user_title = override.user_title;
  return write;
}

/**
 * Builds the export file. Every page is written, including one without saved
 * overrides: an empty page records that the profile shows the server's rows
 * there, so importing it on the same server restores them.
 */
export function buildHomeLayoutFile(input: {
  serverId: string;
  exportedAt: Date;
  libraries: HomeLayoutLibrary[];
  hideWatchedItems?: boolean;
  pages: HomeLayoutSourcePage[];
}): HomeLayoutFile {
  return {
    format: HOME_LAYOUT_FORMAT,
    version: HOME_LAYOUT_VERSION,
    exported_at: input.exportedAt.toISOString(),
    server_id: input.serverId,
    libraries: input.libraries.map(({ id, name, type }) => ({ id, name, type })),
    ...(input.hideWatchedItems !== undefined ? { hide_watched_items: input.hideWatchedItems } : {}),
    pages: input.pages.map((page) => ({
      scope: page.scope,
      ...(page.scope === "library" ? { library_id: page.libraryId } : {}),
      overrides: page.overrides.map(overrideToWrite),
      ...(page.serverSectionTokens ? { server_section_tokens: page.serverSectionTokens } : {}),
    })),
  };
}

export type HomeLayoutParseResult =
  | { ok: true; file: HomeLayoutFile }
  | { ok: false; error: string };

function isRecord(value: unknown): value is Record<string, unknown> {
  return typeof value === "object" && value !== null && !Array.isArray(value);
}

function isPositiveInteger(value: unknown): value is number {
  return typeof value === "number" && Number.isInteger(value) && value > 0;
}

function boundedString(value: unknown, max: number): value is string {
  return typeof value === "string" && value.length <= max;
}

// Keeps the members the write contract accepts, each only when its type
// matches, so a hand-edited file cannot smuggle other keys into the request.
function sanitizeOverride(raw: unknown): SectionOverrideWrite | null {
  if (!isRecord(raw)) return null;
  const write: SectionOverrideWrite = {};
  if (boundedString(raw.section_id, 128) && raw.section_id) write.section_id = raw.section_id;
  if (typeof raw.position === "number" && Number.isInteger(raw.position) && raw.position >= 0) {
    write.position = raw.position;
  }
  if (raw.hidden === true) write.hidden = true;
  if (raw.removed === true) write.removed = true;
  if (boundedString(raw.section_type, 64) && raw.section_type) {
    write.section_type = raw.section_type;
  }
  if (boundedString(raw.title, 200) && raw.title) write.title = raw.title;
  if (typeof raw.featured === "boolean") write.featured = raw.featured;
  if (isPositiveInteger(raw.item_limit)) write.item_limit = raw.item_limit;
  if (isRecord(raw.config)) write.config = raw.config;
  if (raw.is_user_added === true) write.is_user_added = true;
  if (boundedString(raw.user_section_type, 64) && raw.user_section_type) {
    write.user_section_type = raw.user_section_type;
  }
  if (isRecord(raw.user_config)) write.user_config = raw.user_config;
  if (boundedString(raw.user_title, 200) && raw.user_title) write.user_title = raw.user_title;
  return write;
}

// Validates the optional server baseline token list on a page. Absent means an
// export from before tokens existed (undefined); a malformed or oversized list
// becomes [], so the import offers no rows to hide on that page.
function sanitizeServerSectionTokens(raw: unknown): string[] | undefined {
  if (raw === undefined) return undefined;
  if (!Array.isArray(raw) || raw.length > HOME_LAYOUT_MAX_PAGE_TOKENS) return [];
  const seen = new Set<string>();
  const tokens: string[] = [];
  for (const item of raw) {
    if (!boundedString(item, 128) || item === "") return [];
    if (seen.has(item)) continue;
    seen.add(item);
    tokens.push(item);
  }
  return tokens;
}

/** Parses and validates the text of an export file. */
export function parseHomeLayoutFile(text: string): HomeLayoutParseResult {
  if (text.length > HOME_LAYOUT_MAX_LENGTH) {
    return { ok: false, error: t("web.home.layout.tooLarge") };
  }
  let data: unknown;
  try {
    data = JSON.parse(text);
  } catch {
    return { ok: false, error: t("web.home.layout.transfer.invalidJson") };
  }
  if (!isRecord(data) || data.format !== HOME_LAYOUT_FORMAT) {
    return { ok: false, error: t("web.home.layout.transfer.notExport") };
  }
  if (typeof data.version === "number" && data.version > HOME_LAYOUT_VERSION) {
    return { ok: false, error: t("web.home.layout.transfer.newerVersion") };
  }
  if (
    data.version !== HOME_LAYOUT_VERSION ||
    typeof data.server_id !== "string" ||
    !Array.isArray(data.pages)
  ) {
    return { ok: false, error: t("web.home.layout.transfer.damaged") };
  }

  const libraries: HomeLayoutLibrary[] = [];
  for (const raw of Array.isArray(data.libraries) ? data.libraries : []) {
    if (
      isRecord(raw) &&
      isPositiveInteger(raw.id) &&
      typeof raw.name === "string" &&
      typeof raw.type === "string"
    ) {
      libraries.push({ id: raw.id, name: raw.name, type: raw.type });
    }
  }

  const pages: HomeLayoutPage[] = [];
  const seenPages = new Set<string>();
  for (const raw of data.pages) {
    if (!isRecord(raw) || !Array.isArray(raw.overrides)) continue;
    let page: HomeLayoutPage;
    if (raw.scope === "home") {
      page = { scope: "home", overrides: [] };
    } else if (raw.scope === "library" && isPositiveInteger(raw.library_id)) {
      page = { scope: "library", library_id: raw.library_id, overrides: [] };
    } else {
      continue;
    }
    const key = `${page.scope}:${page.library_id ?? ""}`;
    if (seenPages.has(key)) continue;
    seenPages.add(key);
    for (const override of raw.overrides) {
      const write = sanitizeOverride(override);
      if (write) page.overrides.push(write);
    }
    // An empty page restores the server's rows on import, so a page emptied
    // by dropping damaged entries is left out rather than read as one.
    if (raw.overrides.length > 0 && page.overrides.length === 0) continue;
    const serverSectionTokens = sanitizeServerSectionTokens(raw.server_section_tokens);
    if (serverSectionTokens !== undefined) page.server_section_tokens = serverSectionTokens;
    pages.push(page);
  }

  return {
    ok: true,
    file: {
      format: HOME_LAYOUT_FORMAT,
      version: HOME_LAYOUT_VERSION,
      exported_at: typeof data.exported_at === "string" ? data.exported_at : "",
      server_id: data.server_id,
      libraries,
      ...(typeof data.hide_watched_items === "boolean"
        ? { hide_watched_items: data.hide_watched_items }
        : {}),
      pages,
    },
  };
}

export interface HomeLayoutReferences {
  personalCollections: boolean;
  profiles: boolean;
}

/** Which kinds of account-scoped references the file's sections make. */
export function fileReferences(file: HomeLayoutFile): HomeLayoutReferences {
  const refs = { personalCollections: false, profiles: false };
  for (const page of file.pages) {
    for (const override of page.overrides) {
      for (const config of [override.config, override.user_config]) {
        if (!config) continue;
        if (
          nonEmptyString(config.user_collection_id) ||
          collectionRefsOf(config).some((ref) => ref.source === "user")
        )
          refs.personalCollections = true;
        if (nonEmptyString(config.profile_id)) refs.profiles = true;
      }
    }
  }
  return refs;
}

export type HomeLayoutSkipReason =
  | "unknown_recipe"
  | "custom_disabled"
  | "library"
  | "library_choice"
  | "collection"
  | "profile";

export const HOME_LAYOUT_SKIP_REASON_LABELS: Record<HomeLayoutSkipReason, MessageKey> = {
  unknown_recipe: "web.home.layout.transfer.skip.unknownRecipe",
  custom_disabled: "web.home.layout.transfer.skip.customDisabled",
  library: "web.home.layout.transfer.skip.library",
  library_choice: "web.home.layout.transfer.skip.libraryChoice",
  collection: "web.home.layout.transfer.skip.collection",
  profile: "web.home.layout.transfer.skip.profile",
};

export interface HomeLayoutImportTarget {
  serverId: string;
  libraries: HomeLayoutLibrary[];
  /** Recipe types the server's gallery lists, with whether each is admin-only. */
  recipes: ReadonlyMap<string, { adminOnly: boolean }>;
  /** The importing account is an admin, so admin-only kinds (Editor's picks) may be added. */
  allowAdminOnlyRecipes: boolean;
  /** The server reads a row's library_choice; one that doesn't would drop or refuse it. */
  supportsLibraryChoice: boolean;
  /** Personal collections the importing profile can see. */
  personalCollectionIds: ReadonlySet<string>;
  /** The importing account's profiles. */
  profileIds: ReadonlySet<string>;
}

export interface HomeLayoutPlannedPage {
  scope: HomeLayoutScope;
  /** The importing server's library ID, on a library page. */
  libraryId?: number;
  label: string;
  overrides: SectionOverrideWrite[];
  /**
   * False when every file override on this same-server page was skipped, so
   * checking rows to hide merges those hides into existing destination
   * overrides without clearing unrelated customizations.
   */
  replaceExisting?: boolean;
  /** Baseline tokens from the file on a same-server import; absent on legacy or cross-server files. */
  serverSectionTokens?: string[];
}

export interface HomeLayoutSkippedSection {
  page: string;
  title: string;
  reason: HomeLayoutSkipReason;
}

export interface HomeLayoutImportPlan {
  sameServer: boolean;
  pages: HomeLayoutPlannedPage[];
  /**
   * Same-server pages whose library matched, where every file override was
   * skipped. Shown in the dialog only if the user selects server rows to hide
   * on them, preserving existing overrides there.
   */
  unappliedPages: HomeLayoutPlannedPage[];
  /** Library pages with no matching library here, by their exported name. */
  skippedPages: string[];
  skippedSections: HomeLayoutSkippedSection[];
  /** Changes to the exporting server's own sections, which another server doesn't have. */
  skippedServerSectionChanges: number;
  hideWatchedItems?: boolean;
}

// Config members holding library IDs, read the way the backend reads them.
const LIBRARY_ID_KEYS = ["filter_library_id", "generated_library_id", "library_id"] as const;
const LIBRARY_ID_LIST_KEYS = ["filter_library", "filter_library_ids", "library_ids"] as const;

function normalizeLibraryName(name: string): string {
  return name.trim().toLocaleLowerCase();
}

// Maps each exported library ID to the importing server's library. The same
// server keeps the ID when the importing profile can open that library;
// another server needs a one-to-one match on name and type.
function buildLibraryMap(
  file: HomeLayoutFile,
  target: HomeLayoutImportTarget,
  sameServer: boolean,
): Map<number, HomeLayoutLibrary> {
  const map = new Map<number, HomeLayoutLibrary>();
  if (sameServer) {
    for (const library of target.libraries) map.set(library.id, library);
    return map;
  }
  const key = (library: HomeLayoutLibrary) =>
    `${library.type}\u0000${normalizeLibraryName(library.name)}`;
  const count = (libraries: HomeLayoutLibrary[]) => {
    const counts = new Map<string, number>();
    for (const library of libraries) counts.set(key(library), (counts.get(key(library)) ?? 0) + 1);
    return counts;
  };
  const sourceCounts = count(file.libraries);
  const targetCounts = count(target.libraries);
  for (const source of file.libraries) {
    const match = target.libraries.find((library) => key(library) === key(source));
    if (match && sourceCounts.get(key(source)) === 1 && targetCounts.get(key(match)) === 1) {
      map.set(source.id, match);
    }
  }
  return map;
}

// Rewrites the library IDs in a config through the map, or returns null when
// one of them has no library here.
function remapConfigLibraries(
  config: Record<string, unknown>,
  libraries: Map<number, HomeLayoutLibrary>,
): Record<string, unknown> | null {
  const next = { ...config };
  const choice = storedLibraryChoice(config);
  if (choice) {
    // The server reads the choice alone, so the older keys only named libraries it ignores.
    for (const key of OLDER_INCLUDE_KEYS) delete next[key];
    const ids = choice.library_ids.map((id) => libraries.get(id)?.id);
    // A library with no match here has nothing to leave out; one to show does.
    if (choice.mode === "only" && ids.includes(undefined)) return null;
    const known = ids.filter((id) => id !== undefined);
    next.library_choice = libraryChoiceValue(
      known.length > 0
        ? { mode: choice.mode, library_ids: known }
        : { mode: "all", library_ids: [] },
    );
  }
  for (const key of LIBRARY_ID_KEYS) {
    const value = next[key];
    if (!isPositiveInteger(value)) continue;
    const mapped = libraries.get(value);
    if (!mapped) return null;
    next[key] = mapped.id;
  }
  for (const key of LIBRARY_ID_LIST_KEYS) {
    const value = next[key];
    if (!Array.isArray(value)) continue;
    const ids: unknown[] = [];
    for (const id of value) {
      if (!isPositiveInteger(id)) {
        ids.push(id);
        continue;
      }
      const mapped = libraries.get(id);
      if (!mapped) return null;
      ids.push(mapped.id);
    }
    next[key] = ids;
  }
  return next;
}

// The config the server validates and resolves for a profile-built section.
function effectiveConfig(override: SectionOverrideWrite): Record<string, unknown> {
  return override.user_config ?? override.config ?? {};
}

function hasUnsupportedChoice(
  config: Record<string, unknown> | undefined,
  target: HomeLayoutImportTarget,
): boolean {
  return !target.supportsLibraryChoice && config?.library_choice !== undefined;
}

function nonEmptyString(value: unknown): value is string {
  return typeof value === "string" && value.trim() !== "";
}

function sectionSkipReason(
  override: SectionOverrideWrite,
  target: HomeLayoutImportTarget,
  sameServer: boolean,
  libraries: Map<number, HomeLayoutLibrary>,
): HomeLayoutSkipReason | null {
  const recipeType = override.user_section_type || override.section_type || "";
  const isFilterType = FILTER_SECTION_TYPES.has(recipeType);
  const recipe = target.recipes.get(recipeType);
  // The server refuses a new next_up row: it adds the only one itself.
  if (recipeType === "next_up") return "unknown_recipe";
  // The gallery omits hidden recipes the server still resolves (award_winners),
  // so on the same server a saved row's type is trusted.
  if (!recipe && !isFilterType && !sameServer) return "unknown_recipe";
  if (recipe?.adminOnly && !target.allowAdminOnlyRecipes) return "custom_disabled";

  const config = effectiveConfig(override);
  if (hasUnsupportedChoice(config, target)) return "library_choice";
  if (sameServer) return sameServerReferenceProblem(config, target, libraries);
  if (
    nonEmptyString(config.library_collection_id) ||
    nonEmptyString(config.user_collection_id) ||
    collectionRefsOf(config).length > 0
  ) {
    return "collection";
  }
  if (nonEmptyString(config.profile_id)) return "profile";
  return null;
}

/**
 * What in a section config the importing profile can't use on the same
 * server: a library filter with no library it can open, a personal
 * collection it can't see, or a pinned activity profile outside its account.
 * The feed reads a pinned profile's history by profile ID alone, so a profile
 * from another account would expose that account's viewing. Library
 * collections are left alone: sections resolve them by ID, including ones the
 * Collections tab hides, so the client has no list to check them against.
 */
function sameServerReferenceProblem(
  config: Record<string, unknown>,
  target: HomeLayoutImportTarget,
  libraries: Map<number, HomeLayoutLibrary>,
): "library" | "collection" | "profile" | null {
  if (!libraryFiltersReachable(config, libraries)) return "library";
  if (
    nonEmptyString(config.user_collection_id) &&
    !target.personalCollectionIds.has(config.user_collection_id)
  ) {
    return "collection";
  }
  // A row of collections, like a collection row, needs every personal
  // collection it lists to be one the profile sees.
  if (
    collectionRefsOf(config).some(
      (ref) => ref.source === "user" && !target.personalCollectionIds.has(ref.id),
    )
  ) {
    return "collection";
  }
  if (nonEmptyString(config.profile_id) && !target.profileIds.has(config.profile_id)) {
    return "profile";
  }
  return null;
}

function positiveIds(value: unknown): number[] {
  if (isPositiveInteger(value)) return [value];
  return Array.isArray(value) ? value.filter(isPositiveInteger) : [];
}

// Whether each library filter in a config names at least one library the
// profile can open, read the way the server reads it: library_choice alone when
// there is one (only "only" names libraries to show), else filter_library_ids
// together with filter_library_id, else library_ids; plus a custom filter's
// filter_library and an editorial section's library_id. An empty filter
// means every library. The server limits a section to the libraries the
// profile can open, so one reachable library is enough.
function libraryFiltersReachable(
  config: Record<string, unknown>,
  libraries: Map<number, HomeLayoutLibrary>,
): boolean {
  const flat = [
    ...positiveIds(config.filter_library_ids),
    ...positiveIds(config.filter_library_id),
  ];
  const choice = storedLibraryChoice(config);
  const included = choice
    ? choice.mode === "only"
      ? choice.library_ids
      : []
    : flat.length > 0
      ? flat
      : positiveIds(config.library_ids);
  const filters = [included, positiveIds(config.filter_library), positiveIds(config.library_id)];
  return filters.every((ids) => ids.length === 0 || ids.some((id) => libraries.has(id)));
}

function sectionTitle(override: SectionOverrideWrite): string {
  return (
    override.user_title ||
    override.title ||
    override.user_section_type ||
    override.section_type ||
    t("web.home.layout.transfer.untitledSection")
  );
}

/**
 * Works out what an import applies on this server: which pages it replaces,
 * with which overrides, and what it skips and why. `newId` names each
 * profile-built section, as the editor does when it adds one.
 */
export function planHomeLayoutImport(
  file: HomeLayoutFile,
  target: HomeLayoutImportTarget,
  newId: () => string,
): HomeLayoutImportPlan {
  const sameServer = file.server_id !== "" && file.server_id === target.serverId;
  const libraries = buildLibraryMap(file, target, sameServer);
  const exportedLibraryNames = new Map(file.libraries.map((library) => [library.id, library.name]));

  const plan: HomeLayoutImportPlan = {
    sameServer,
    pages: [],
    unappliedPages: [],
    skippedPages: [],
    skippedSections: [],
    skippedServerSectionChanges: 0,
    ...(file.hide_watched_items !== undefined ? { hideWatchedItems: file.hide_watched_items } : {}),
  };

  for (const page of file.pages) {
    let planned: HomeLayoutPlannedPage;
    let sourceLabel = t("web.home.rows.pages.home");
    if (page.scope === "library") {
      sourceLabel =
        exportedLibraryNames.get(page.library_id!) ??
        t("web.home.layout.transfer.libraryFallback", { id: String(page.library_id) });
      const library = libraries.get(page.library_id!);
      if (!library) {
        plan.skippedPages.push(sourceLabel);
        continue;
      }
      planned = { scope: "library", libraryId: library.id, label: library.name, overrides: [] };
    } else {
      planned = { scope: "home", label: t("web.home.rows.pages.home"), overrides: [] };
    }
    if (sameServer && page.server_section_tokens !== undefined) {
      planned.serverSectionTokens = page.server_section_tokens;
    }

    for (const override of page.overrides) {
      if (override.section_id) {
        if (!sameServer) {
          plan.skippedServerSectionChanges += 1;
          continue;
        }
        const write: SectionOverrideWrite = { ...override };
        // The editor saves an admin section's config with the profile's other
        // changes. One the importing profile can't use is dropped, so the
        // section falls back to the admin's own config.
        if (hasUnsupportedChoice(write.config, target)) {
          // The row's other changes still apply.
          delete write.config;
          plan.skippedSections.push({
            page: sourceLabel,
            title: sectionTitle(override),
            reason: "library_choice",
          });
        } else if (write.config && sameServerReferenceProblem(write.config, target, libraries)) {
          delete write.config;
        }
        planned.overrides.push(write);
        continue;
      }
      // A removed profile-built section never renders; nothing to carry.
      if (override.removed) continue;

      const write: SectionOverrideWrite = { ...override };
      const reason =
        sectionSkipReason(override, target, sameServer, libraries) ??
        (sameServer || remapProfileBuiltLibraries(write, libraries) ? null : "library");
      if (reason) {
        plan.skippedSections.push({ page: sourceLabel, title: sectionTitle(override), reason });
        continue;
      }
      // The server never reads the config beside user_config, so it goes quietly.
      if (hasUnsupportedChoice(write.config, target)) delete write.config;
      write.id = newId();
      planned.overrides.push(write);
    }

    // A page exported without overrides showed the server's rows. On the same
    // server importing it restores them; another server's rows differ, so
    // there it carries nothing.
    const restoresServerRows = sameServer && page.overrides.length === 0;
    if (planned.overrides.length > 0 || restoresServerRows) {
      plan.pages.push(planned);
    } else if (sameServer) {
      plan.unappliedPages.push({ ...planned, replaceExisting: false });
    }
  }

  return plan;
}

// Rewrites a profile-built section's library IDs for another server, in the
// config the server uses (user_config when present, else config); false when
// one has no match. The unused config is rewritten too, or dropped when it
// can't be, since the server never reads it.
function remapProfileBuiltLibraries(
  write: SectionOverrideWrite,
  libraries: Map<number, HomeLayoutLibrary>,
): boolean {
  const used = write.user_config !== undefined ? "user_config" : "config";
  const config = write[used];
  if (!config) return true;
  const remapped = remapConfigLibraries(config, libraries);
  if (!remapped) return false;
  write[used] = remapped;
  const unused = used === "user_config" ? "config" : "user_config";
  const other = write[unused];
  if (other) {
    const otherRemapped = remapConfigLibraries(other, libraries);
    if (otherRemapped) write[unused] = otherRemapped;
    else delete write[unused];
  }
  return true;
}

function keepExisting(override: SectionOverrideRead): SectionOverrideWrite {
  return { ...overrideToWrite(override), ...(override.id ? { id: override.id } : {}) };
}

/**
 * The override set to save for one imported page, given the importing
 * profile's saved overrides for it.
 *
 * On another server the file says nothing about this server's own sections,
 * so the profile's saved changes to them stay and only its profile-built
 * sections are replaced.
 *
 * On the same server the file describes the whole page and replaces what the
 * profile saved. A change to an admin section keeps the ID of the profile's
 * saved override for that section, or gets a new one.
 */
export function mergeImportedPage(
  page: HomeLayoutPlannedPage,
  existing: SectionOverrideRead[],
  sameServer: boolean,
  newId: () => string,
  hideSectionIds: readonly string[] = [],
): SectionOverrideWrite[] {
  if (!sameServer) {
    return [
      ...existing.filter((override) => override.section_id).map(keepExisting),
      ...page.overrides,
    ];
  }

  // The server resolves the last saved override for a section.
  const existingBySection = new Map<string, SectionOverrideRead>();
  for (const override of existing) {
    if (override.section_id) existingBySection.set(override.section_id, override);
  }

  if (page.replaceExisting === false) {
    // Hiding a row keeps the profile's saved changes to it, so showing it
    // again later brings them back. A removed row stays removed.
    const hideSet = new Set(hideSectionIds.filter(Boolean));
    const merged: SectionOverrideWrite[] = existing.map((override) => {
      const kept = keepExisting(override);
      if (!override.section_id || !hideSet.has(override.section_id) || override.removed) {
        return kept;
      }
      return { ...kept, hidden: true };
    });
    for (const sectionId of hideSet) {
      if (existingBySection.has(sectionId)) continue;
      merged.push({ id: newId(), section_id: sectionId, hidden: true });
    }
    return merged;
  }

  const imported = new Set<string>();
  const merged: SectionOverrideWrite[] = [];
  for (const override of page.overrides) {
    const sectionId = override.section_id;
    if (!sectionId) {
      merged.push(override);
      continue;
    }
    // One override per section; a second would repeat the saved ID.
    if (imported.has(sectionId)) continue;
    imported.add(sectionId);
    merged.push({ ...override, id: existingBySection.get(sectionId)?.id || newId() });
  }
  for (const sectionId of hideSectionIds) {
    if (!sectionId || imported.has(sectionId)) continue;
    imported.add(sectionId);
    merged.push({
      id: existingBySection.get(sectionId)?.id || newId(),
      section_id: sectionId,
      hidden: true,
    });
  }
  return merged;
}

/**
 * The most server-row tokens one page of a file may carry. A page's server
 * rows aren't capped like its overrides, and the file's length limit still
 * bounds the whole file.
 */
const HOME_LAYOUT_MAX_PAGE_TOKENS = 10_000;

/** The most overrides one page's save accepts (SectionOverrideSet in the v2 contract). */
export const HOME_LAYOUT_MAX_PAGE_OVERRIDES = 500;

/** The requests that import one page, bound to the importing profile. */
export interface HomeLayoutPageApi {
  listSaved(): Promise<SectionOverrideRead[]>;
  save(overrides: SectionOverrideWrite[]): Promise<unknown>;
  /** Fresh baseline read used to keep only checked rows still present on the server. */
  getBaseline?(): Promise<ProfileSectionBaseline>;
}

/** Saves one planned page over the profile's saved overrides. */
export async function importPage(
  page: HomeLayoutPlannedPage,
  sameServer: boolean,
  api: HomeLayoutPageApi,
  newId: () => string,
  hideSectionIds: readonly string[] = [],
): Promise<void> {
  let effectiveHideIds = sameServer ? hideSectionIds : [];
  if (effectiveHideIds.length > 0 && api.getBaseline) {
    // The fresh read only drops rows removed since the preview; when it
    // fails, the preview's choices stand rather than failing the page.
    const baseline = await api.getBaseline().catch(() => null);
    if (baseline) {
      const visibleIds = new Set(baseline.visible_sections.map((row) => row.id));
      effectiveHideIds = effectiveHideIds.filter((id) => visibleIds.has(id));
    }
  }
  // A hide-only page with nothing left to hide has nothing to save.
  if (page.replaceExisting === false && effectiveHideIds.length === 0) return;
  const overrides = mergeImportedPage(
    page,
    await api.listSaved(),
    sameServer,
    newId,
    effectiveHideIds,
  );
  if (overrides.length > HOME_LAYOUT_MAX_PAGE_OVERRIDES) {
    throw new Error(
      t("web.home.layout.transfer.pageTooLarge", { max: HOME_LAYOUT_MAX_PAGE_OVERRIDES }),
    );
  }
  await api.save(overrides);
}
