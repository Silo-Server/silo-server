import { GUIDE_COLOR_BY, type GuideColorBy } from "./guideColor";
import { storage } from "@/utils/storage";

/** The two ways Live TV lists what is on: the On Now cards and the time grid. */
export type GuideView = "on-now" | "grid";

/**
 * The view Live TV opens in the first time, before the viewer has chosen
 * one. Change this one line to open in the Full Guide instead.
 */
export const DEFAULT_GUIDE_VIEW: GuideView = "on-now";

/** How On Now lists the channels: cards, shelves of cards by collection, or a dense list. */
export type OnNowLayout = "cards" | "shelves" | "list";

/**
 * The channels the viewer narrowed the page to: one collection, or their
 * favorites. Another way to narrow the page (a source's group, say) is one
 * more shape here and one more branch where it is read: what is kept is
 * checked field by field, so an older browser's value still reads.
 */
export type GuideFilter = { collection: string } | { favorites: true } | { personal: true };

const GUIDE_VIEWS: readonly GuideView[] = ["on-now", "grid"];
const ON_NOW_LAYOUTS: readonly OnNowLayout[] = ["cards", "shelves", "list"];
// A lineup longer than this opens in shelves: a wall of cards that long is
// slow to find a channel in.
const LONG_LINEUP_CHANNELS = 40;
/** How many profiles' choices one browser keeps; the oldest goes first. */
const KEPT_PROFILES = 12;

/**
 * How one profile left Live TV on this browser: the view, how On Now lists
 * its channels, the Full Guide's compact rows and details panel, and the
 * collection or favorites the page was narrowed to. Each is absent until the
 * viewer chooses it. A browser that keeps nothing starts from the defaults
 * each time; everything works either way.
 */
interface GuidePrefs {
  view?: GuideView;
  layout?: OnNowLayout;
  compact?: boolean;
  inspector?: boolean;
  filter?: GuideFilter;
  /** The group the page was narrowed to, by the name the server lists it under; beside a filter or alone. */
  group?: string;
  /** The player's channel list was last browsed by group: it opens on the playing channel's. */
  listByGroup?: boolean;
  /** What the viewer chose the guide's program cells to be tinted by. Absent until they choose. */
  colorBy?: GuideColorBy;
}

/** A profile's id, as the page holds it; null where there is no profile. */
type Profile = string | null;

function readAll(): Record<string, GuidePrefs> {
  try {
    const parsed: unknown = JSON.parse(storage.get(storage.KEYS.TV_GUIDE_PREFS) ?? "{}");
    return parsed && typeof parsed === "object" && !Array.isArray(parsed)
      ? (parsed as Record<string, GuidePrefs>)
      : {};
  } catch {
    return {};
  }
}

/** One profile's choices out of what is kept, with anything that is not a choice left out. */
function choicesOf(kept: unknown): GuidePrefs {
  if (!kept || typeof kept !== "object") return {};
  const { view, layout, compact, inspector, filter, group, listByGroup, colorBy } = kept as Record<
    string,
    unknown
  >;
  const prefs: GuidePrefs = {};
  if (GUIDE_VIEWS.includes(view as GuideView)) prefs.view = view as GuideView;
  if (ON_NOW_LAYOUTS.includes(layout as OnNowLayout)) prefs.layout = layout as OnNowLayout;
  if (typeof compact === "boolean") prefs.compact = compact;
  if (typeof inspector === "boolean") prefs.inspector = inspector;
  if (typeof group === "string" && group.trim()) prefs.group = group;
  if (typeof listByGroup === "boolean") prefs.listByGroup = listByGroup;
  if (GUIDE_COLOR_BY.includes(colorBy as GuideColorBy)) prefs.colorBy = colorBy as GuideColorBy;
  if (filter && typeof filter === "object") {
    const { collection, favorites, personal } = filter as Record<string, unknown>;
    if (favorites === true) prefs.filter = { favorites: true };
    else if (personal === true) prefs.filter = { personal: true };
    else if (typeof collection === "string" && collection) prefs.filter = { collection };
  }
  return prefs;
}

function write(profile: string, prefs: GuidePrefs) {
  const all = readAll();
  // The profile that chose last is kept longest.
  delete all[profile];
  all[profile] = prefs;
  const keys = Object.keys(all);
  for (const old of keys.slice(0, Math.max(0, keys.length - KEPT_PROFILES))) delete all[old];
  // Storage that refuses the write changes nothing else.
  storage.set(storage.KEYS.TV_GUIDE_PREFS, JSON.stringify(all));
}

/** The profile's choices. A visitor with no profile has none, and keeps none. */
function read(profile: Profile): GuidePrefs {
  return profile ? choicesOf(readAll()[profile]) : {};
}

function remember(profile: Profile, change: Partial<Record<keyof GuidePrefs, unknown>>) {
  if (!profile) return;
  write(profile, { ...read(profile), ...change } as GuidePrefs);
}

/** The view the profile showed last on this browser; the default until they pick one. */
export function readGuideView(profile: Profile): GuideView {
  return read(profile).view ?? DEFAULT_GUIDE_VIEW;
}

/** Remembers the view for the next visit. */
export function rememberGuideView(profile: Profile, view: GuideView) {
  remember(profile, { view });
}

/** The view an address asks for (`?view=grid`), which stands over the one remembered. */
export function guideViewFromAddress(value: string | null): GuideView | null {
  return GUIDE_VIEWS.find((view) => view === value) ?? null;
}

/** The layout the viewer picked, or null before they pick one. */
export function readOnNowLayout(profile: Profile): OnNowLayout | null {
  return read(profile).layout ?? null;
}

export function rememberOnNowLayout(profile: Profile, layout: OnNowLayout) {
  remember(profile, { layout });
}

/** The layout On Now opens in until the viewer picks one: by the size of the lineup. */
export function defaultOnNowLayout(channelCount: number | undefined): OnNowLayout {
  return (channelCount ?? 0) > LONG_LINEUP_CHANNELS ? "shelves" : "cards";
}

/** Whether the profile last showed the Full Guide's rows short. */
export function readCompactRows(profile: Profile): boolean {
  return read(profile).compact ?? false;
}

export function rememberCompactRows(profile: Profile, compact: boolean) {
  remember(profile, { compact });
}

/** Whether the Full Guide's details panel is open: it is, until the viewer closes it. */
export function readGuideInspector(profile: Profile): boolean {
  return read(profile).inspector ?? true;
}

export function rememberGuideInspector(profile: Profile, open: boolean) {
  remember(profile, { inspector: open });
}

/** The collection or favorites the page was narrowed to when the profile left it; null for every channel. */
export function readGuideFilter(profile: Profile): GuideFilter | null {
  return read(profile).filter ?? null;
}

export function rememberGuideFilter(profile: Profile, filter: GuideFilter | null) {
  remember(profile, { filter: filter ?? undefined });
}

/** The group the page was narrowed to when the profile left it; null for every group. */
export function readGuideGroup(profile: Profile): string | null {
  return read(profile).group ?? null;
}

export function rememberGuideGroup(profile: Profile, group: string | null) {
  remember(profile, { group: group ?? undefined });
}

/** What the profile chose the guide's cells to be tinted by; null until it has chosen. */
export function readGuideColorBy(profile: Profile): GuideColorBy | null {
  const chosen = read(profile).colorBy;
  return GUIDE_COLOR_BY.find((value) => value === chosen) ?? null;
}

export function rememberGuideColorBy(profile: Profile, colorBy: GuideColorBy) {
  remember(profile, { colorBy });
}

/** Whether the profile last narrowed the player's channel list by a group. */
export function readListByGroup(profile: Profile): boolean {
  return read(profile).listByGroup ?? false;
}

export function rememberListByGroup(profile: Profile, byGroup: boolean) {
  remember(profile, { listByGroup: byGroup });
}
