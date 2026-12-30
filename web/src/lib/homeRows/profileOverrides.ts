/**
 * The override set a profile saves for one page (`PUT /api/v2/profile/sections`)
 * and the page state it is built from. Pure, so the Home Screen hook and every
 * test build it the same way.
 */
import type { SectionOverride, SettingsSectionEntry } from "@/api/types";
import { V2ProblemError } from "@/api/v2/request";
import { t } from "@/i18n";
import { randomUUID } from "@/lib/uuid";
import {
  libraryChoiceValue,
  sameLibraryChoice,
  storedLibraryChoice,
  withoutLibraryKeys,
} from "./libraryChoice";
import { stableJson } from "./stableJson";

export interface RemovedSystemOverride {
  id: string;
  /** The row's config when it was removed in this draft. */
  config?: Record<string, unknown>;
}

export interface SectionOverrideIds {
  /** The profile's saved overrides for the page. */
  savedOverrides?: SectionOverride[];
  /** An ID for an admin section the profile has no saved override for. */
  newId?: (sectionId: string) => string;
  /**
   * The page as it was read. With it, a save stores only what the profile
   * changed (see `buildSectionOverrides`); without it every field of every
   * row counts as changed.
   */
  baseline?: SettingsSectionEntry[];
  /**
   * The ids of the rows this save lists (see `SaveOverridesRequest.listed_ids`).
   * With it, a `removed` marker goes out only for a listed row: a saved marker
   * for a row the editor never read stays as stored. Without it every removal
   * the page holds is sent.
   */
  listed?: ReadonlySet<string>;
  /** The locked row this save unlocks: it stores nothing but its place. */
  unlocked?: string;
  /** The rows that lost the hero banner to another row since `baseline` was read. */
  displacedHeroes?: readonly string[];
}

type ServerRowFields = Pick<SectionOverride, "title" | "featured" | "item_limit" | "config">;

/**
 * What an override stores for a server row: each field the profile changed
 * since `base` was read, else what its saved override already stores (an
 * earlier save may have pinned it), else nothing. The server compares the
 * fields with its own row and locks the row on any difference left, so a field
 * the profile didn't change must not go out as one. A name changed back to the
 * server's own clears the rename.
 */
function serverRowFields(
  s: SettingsSectionEntry,
  base: SettingsSectionEntry | undefined,
  saved: SectionOverride | undefined,
  displaced: boolean,
): ServerRowFields {
  const fields: ServerRowFields = {};
  if (!base || s.title !== base.title) {
    if (s.title !== s.default_title) fields.title = s.title;
  } else if (saved?.title) {
    fields.title = saved.title;
  }
  const featured = lostHero(s, base, saved?.featured, displaced)
    ? undefined
    : storedHero(s, base, saved?.featured);
  if (featured !== undefined) fields.featured = featured;
  const itemLimit = !base || s.item_limit !== base.item_limit ? s.item_limit : saved?.item_limit;
  if (itemLimit !== undefined) fields.item_limit = itemLimit;
  const config = serverRowConfig(s, base, saved?.config);
  if (config !== undefined) fields.config = config;
  return fields;
}

/** Whether an override config holds nothing but a library choice, which the server lays over the row's own. */
function onlyLibraryChoice(config: Record<string, unknown> | undefined): boolean {
  const keys = Object.keys(config ?? {});
  return keys.length === 1 && keys[0] === "library_choice";
}

/**
 * The config an override stores for a server row. A profile that changed only
 * the row's libraries stores only that choice, which the server lays over the
 * row as it was when it locked; any other change stores the whole config.
 * Either one locks the row.
 */
function serverRowConfig(
  s: SettingsSectionEntry,
  base: SettingsSectionEntry | undefined,
  saved: Record<string, unknown> | undefined,
): Record<string, unknown> | undefined {
  if (!base) return s.config;
  if (stableJson(s.config) === stableJson(base.config)) return saved;
  const choice = s.config?.library_choice;
  const restUnchanged =
    stableJson(withoutLibraryKeys(s.config ?? {})) ===
    stableJson(withoutLibraryKeys(base.config ?? {}));
  return choice !== undefined && restUnchanged && (!saved || onlyLibraryChoice(saved))
    ? { library_choice: choice }
    : s.config;
}

/**
 * The library choice this profile made for a server row it removed, kept on
 * the removal marker: a separate Next Up row still follows a removed Continue
 * Watching row. The admin's own choice is not stored.
 */
function removedRowConfig(
  removed: RemovedSystemOverride,
  base: SettingsSectionEntry | undefined,
  saved: SectionOverride | undefined,
): Pick<SectionOverride, "config"> {
  const now = storedLibraryChoice(removed.config);
  const before = storedLibraryChoice(base?.config);
  const changed = now !== null && (before === null || !sameLibraryChoice(now, before));
  const choice = changed ? now : storedLibraryChoice(saved?.config);
  return choice ? { config: { library_choice: libraryChoiceValue(choice) } } : {};
}

/**
 * The hero choice a save stores for a row, or undefined to store none: the
 * row's value when the profile changed it since `base` was read, else the
 * saved choice stored again as the row shows it. A page has one hero banner,
 * so an own row that lost it to another stores false; a server row then stores
 * nothing (see lostHero). A row hidden now or when the
 * page was read is never shown as the hero, so it keeps its saved choice,
 * also when this save shows it again.
 */
function storedHero(
  s: SettingsSectionEntry,
  base: SettingsSectionEntry | undefined,
  saved: boolean | undefined,
): boolean | undefined {
  if (!base || s.featured !== base.featured) return s.featured;
  if (saved === undefined) return undefined;
  return s.hidden || base.hidden ? saved : s.featured;
}

/**
 * Whether a server row stopped being the hero only because another row on the
 * page took it, also if that row has given it up since (`displaced`). That is
 * no choice about this row, so nothing is stored and it is the hero again once
 * the other row isn't. A row the profile turned off itself in an earlier save
 * stays off.
 */
function lostHero(
  s: SettingsSectionEntry,
  base: SettingsSectionEntry | undefined,
  saved: boolean | undefined,
  displaced: boolean,
): boolean {
  if (s.featured || !displaced || saved === false) return false;
  return saved === true ? !s.hidden && !base?.hidden : base?.featured === true;
}

/** The ids of `a` in order, keeping only the ids `b` also has. */
function sharedOrder(a: SettingsSectionEntry[], b: SettingsSectionEntry[]): string[] {
  const ids = new Set(b.map((s) => s.id));
  return a.filter((s) => ids.has(s.id)).map((s) => s.id);
}

/**
 * Whether a row added since `baseline` was read has moved: rows are added at
 * the bottom with rising positions, so any other placement is the profile's.
 */
function movedNewRow(sections: SettingsSectionEntry[], baseline: SettingsSectionEntry[]): boolean {
  const known = new Set(baseline.map((s) => s.id));
  const firstNew = sections.findIndex((s) => !known.has(s.id));
  if (firstNew === -1) return false;
  const tail = sections.slice(firstNew);
  return tail.some(
    (s, index) => known.has(s.id) || (index > 0 && s.position < tail[index - 1]!.position),
  );
}

/**
 * The override set to save for one page. A change to an admin section keeps
 * the ID of the profile's saved override for that section, or gets one from
 * `newId`.
 *
 * With a `baseline`, an admin section's override stores only what the
 * profile changed: whether it is hidden, the fields it edited (or an earlier
 * save stored), and positions only once the profile has ordered the page
 * itself. Admin sections it left alone get no override, so they stay unlocked
 * and an admin's later edit still reaches them. Rows the profile added always store every field.
 *
 * With `listed`, the save names the rows it covers and the server keeps every
 * other saved override, so the set carries a removal marker only for a listed
 * row.
 */
export function buildSectionOverrides(
  sections: SettingsSectionEntry[],
  removedSystemSections: RemovedSystemOverride[] = [],
  {
    savedOverrides = [],
    newId = () => randomUUID(),
    baseline,
    listed,
    unlocked,
    displacedHeroes = [],
  }: SectionOverrideIds = {},
): SectionOverride[] {
  // The server resolves the last saved override for a section. One saved
  // without an ID still holds the profile's changes; it gets a new ID below.
  const saved = new Map<string, SectionOverride>();
  for (const override of savedOverrides) {
    if (override.section_id) saved.set(override.section_id, override);
  }
  const savedId = (sectionId: string) => saved.get(sectionId)?.id || newId(sectionId);
  const baseById = new Map(baseline?.map((s) => [s.id, s]));
  // Positions follow the list once the profile orders the page; until then
  // admin sections keep the admin order and only added rows store a position.
  const ordered =
    !baseline ||
    savedOverrides.some((o) => o.section_id && o.position !== undefined) ||
    stableJson(sharedOrder(sections, baseline)) !== stableJson(sharedOrder(baseline, sections)) ||
    movedNewRow(sections, baseline);
  const hero = sections.find((s) => s.featured && !s.hidden);
  const overrides: SectionOverride[] = [];
  for (const [listPosition, s] of sections.entries()) {
    if (s.is_custom) {
      const savedOwn = savedOverrides.find((o) => !o.section_id && o.id === s.id);
      overrides.push({
        section_id: undefined,
        id: s.id,
        position: ordered ? listPosition : s.position,
        hidden: s.hidden,
        title: s.title,
        featured: storedHero(s, baseById.get(s.id), savedOwn?.featured) ?? s.featured,
        item_limit: s.item_limit,
        section_type: s.section_type,
        config: s.config,
      });
      continue;
    }
    const savedOverride = saved.get(s.id);
    const id = savedId(s.id);
    if (!baseline) {
      overrides.push({
        section_id: s.id,
        id,
        position: listPosition,
        hidden: s.hidden,
        title: s.title,
        featured: s.featured,
        item_limit: s.item_limit,
        section_type: undefined,
        config: s.config,
      });
      continue;
    }
    if (unlocked === s.id) {
      // Leaving the override out would give up the row's place too.
      if (ordered) overrides.push({ section_id: s.id, id, position: listPosition });
      continue;
    }
    const fields = serverRowFields(
      s,
      baseById.get(s.id),
      savedOverride,
      (hero !== undefined && hero !== s) || displacedHeroes.includes(s.id),
    );
    if (!ordered && !savedOverride && !s.hidden && Object.keys(fields).length === 0) continue;
    overrides.push({
      section_id: s.id,
      id,
      ...(ordered ? { position: listPosition } : {}),
      hidden: s.hidden,
      ...fields,
    });
  }
  for (const section of removedSystemSections) {
    if (listed && !listed.has(section.id)) continue;
    overrides.push({
      section_id: section.id,
      id: savedId(section.id),
      removed: true,
      ...removedRowConfig(section, baseById.get(section.id), saved.get(section.id)),
    });
  }
  return overrides;
}

/**
 * Gives each admin section one new override ID and returns the same one on
 * later calls, so a quick second save on a page reuses the IDs of the first
 * before the saved overrides refetch.
 */
export function createOverrideIdSource(): (sectionId: string) => string {
  const ids = new Map<string, string>();
  return (sectionId) => {
    const id = ids.get(sectionId) ?? randomUUID();
    ids.set(sectionId, id);
    return id;
  };
}

export function applySectionDeletion(
  sections: SettingsSectionEntry[],
  removedSystemSections: RemovedSystemOverride[],
  id: string,
): { sections: SettingsSectionEntry[]; removedSystemSections: RemovedSystemOverride[] } {
  const target = sections.find((section) => section.id === id);
  if (!target) {
    return { sections, removedSystemSections };
  }

  const nextSections = sections.filter((section) => section.id !== id);
  if (target.is_custom) {
    return { sections: nextSections, removedSystemSections };
  }

  if (removedSystemSections.some((section) => section.id === id)) {
    return { sections: nextSections, removedSystemSections };
  }

  return {
    sections: nextSections,
    removedSystemSections: [
      ...removedSystemSections,
      target.config?.library_choice === undefined ? { id } : { id, config: target.config },
    ],
  };
}

export function hydrateRemovedSystemSections(
  overrides: SectionOverride[] = [],
): RemovedSystemOverride[] {
  return Array.from(
    new Set(
      overrides
        .filter((override) => override.removed && Boolean(override.section_id))
        .map((override) => override.section_id as string),
    ),
  ).map((id) => ({ id }));
}

interface ReadyQueryState {
  isSuccess: boolean;
  isError: boolean;
}

export function canMutateSectionSettings(
  settingsQuery?: ReadyQueryState,
  rawOverridesQuery?: ReadyQueryState,
): boolean {
  return Boolean(
    settingsQuery?.isSuccess &&
    !settingsQuery.isError &&
    rawOverridesQuery?.isSuccess &&
    !rawOverridesQuery.isError,
  );
}

/**
 * A permission denial carries its cause in the detail: the custom-sections
 * refusal and the demo-mode gate both answer 403 permission_denied.
 */
export function sectionSaveErrorMessage(error: unknown): string {
  const detail =
    error instanceof V2ProblemError && error.problemType === "permission_denied"
      ? error.problem.detail?.trim()
      : undefined;
  return detail
    ? t("web.home.rows.draft.saveFailedDetail", { detail })
    : t("web.home.rows.draft.saveFailed");
}
