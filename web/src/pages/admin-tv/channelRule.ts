/**
 * What a channel plays, as the builder holds it, and its translation to and
 * from the wire. A rule is the titles of its sources (library collections and
 * series), or of the whole catalog when it names none, that its filter keeps,
 * and an order to play them in. The filter is the catalog's rule language, the
 * one Smart collections are written in, so the builder holds it as the shared
 * rule builder does and drops what a channel has no use for (sort and limit).
 */
import type { QueryDefinition, QueryGroup } from "@/api/types";
import type { AdminTvScheduleRule, AdminTvScheduleRuleBody } from "@/api/v2/adminTv";
import type { V2Body } from "@/api/v2/request";
import { numberText } from "@/i18n";
import { QUERY_SORT_OPTIONS } from "@/lib/querySortOptions";

export type TvOrdering = AdminTvScheduleRule["ordering"];
/** In the order the builder offers them. */
export const TV_ORDERINGS: readonly TvOrdering[] = [
  "shuffle",
  "shuffle_shows",
  "oldest_first",
  "newest_first",
  "added",
  "collection_order",
];
/** The orders a new seed changes. */
export const SHUFFLED_ORDERINGS: ReadonlySet<TvOrdering> = new Set(["shuffle", "shuffle_shows"]);

/** Which movies and episodes play by the versions they have, in the order the builder offers them. */
export type TvVersions = NonNullable<AdminTvScheduleRule["versions"]>;
export const TV_VERSIONS: readonly TvVersions[] = ["any", "skip_4k_only", "has_4k"];

export type TvMediaScope = "video" | "movie" | "series";
export const TV_MEDIA_SCOPES: readonly TvMediaScope[] = ["video", "movie", "series"];

/** What the server lets one rule name. */
export const TV_RULE_LIMITS = { collections: 20, series: 50 } as const;

export interface RuleDraft {
  /** Library collections of any kind (manual, Smart, synced from a list) whose titles play. */
  collectionIds: string[];
  /** Series whose episodes play. */
  seriesIds: string[];
  /** With several sources: a title any of them holds, or only titles all of them hold. */
  sourcesMatch: "any" | "all";
  /**
   * Which of the sources' titles play (or of the whole catalog, with no
   * source), as the shared rule builder edits it. Its sort is never sent.
   */
  filter: QueryDefinition;
  versions: TvVersions;
  ordering: TvOrdering;
  /** A shuffle order the admin asked for; null keeps the stored rule's own. */
  seed: number | null;
  /** The seasons that play of a picked series, by its id; one not here plays them all. */
  seasons: Record<string, number[]>;
  skipSpecials: boolean;
  /** Words and phrases, separated by commas as typed: only episodes with one of them play. */
  mentions: string;
  /** The words as the rule was stored: a stored phrase can hold a comma, which typing cannot say. */
  storedMentions: readonly string[];
  /** How "Shuffle shows" takes turns. Kept while another order is chosen. */
  balance: TvBalance;
  episodesPerTurn: number;
  start: TvShowStart;
}

export type TvBalance = "equal" | "by_length";
export type TvShowStart = "first" | "random";
/** The most episodes of a show in a row. */
export const MAX_EPISODES_PER_TURN = 10;

/** The words and phrases of a typed list. */
export const mentionList = (typed: string): string[] => [
  ...new Set(
    typed
      .split(/[,،、，]/)
      .map((words) => words.trim())
      .filter(Boolean),
  ),
];

const mentionText = (words: readonly string[]) => words.join(", ");

/** The words of a draft: the stored ones, whole, until the field is edited. */
export const draftMentions = (draft: Pick<RuleDraft, "mentions" | "storedMentions">): string[] =>
  draft.mentions === mentionText(draft.storedMentions)
    ? [...draft.storedMentions]
    : mentionList(draft.mentions);

/** Whether a stored rule repeats one fixed shuffle, as rules did before turns could be set. */
export const repeatsOneOrder = (
  stored: Pick<AdminTvScheduleRule, "ordering" | "rotation"> | undefined,
): boolean => stored !== undefined && SHUFFLED_ORDERINGS.has(stored.ordering) && !stored.rotation;

/** The filter's sort is the rule builder's to carry; a channel has its own orders. */
const NO_SORT: QueryDefinition["sort"] = { field: "title", order: "asc" };

const scopeOf = (scope: string | undefined): TvMediaScope =>
  scope === "movie" || scope === "series" ? scope : "video";

export function emptyRuleDraft(): RuleDraft {
  return {
    collectionIds: [],
    seriesIds: [],
    sourcesMatch: "any",
    filter: { library_ids: [], media_scope: "video", match: "all", groups: [], sort: NO_SORT },
    versions: "any",
    ordering: "shuffle_shows",
    seed: null,
    seasons: {},
    skipSpecials: false,
    mentions: "",
    storedMentions: [],
    balance: "equal",
    episodesPerTurn: 1,
    start: "first",
  };
}

/**
 * The draft of a stored rule. Every rule's read carries `sources` and
 * `filter`, also one stored in the earlier shape, so a rule read and written
 * back becomes the new shape without changing what the channel plays.
 */
export function ruleDraftOf(rule: AdminTvScheduleRule | undefined): RuleDraft {
  return draftFromSchedule(rule, repeatsOneOrder(rule));
}

type ScheduleFields = Pick<
  AdminTvScheduleRuleBody,
  "sources" | "filter" | "versions" | "episodes" | "rotation"
> & {
  ordering: TvOrdering;
};

export function draftFromSchedule(rule: ScheduleFields | undefined, fixedOrder = false): RuleDraft {
  if (!rule) return emptyRuleDraft();
  return {
    collectionIds: [...(rule.sources?.library_collection_ids ?? [])],
    seriesIds: [...(rule.sources?.series_ids ?? [])],
    sourcesMatch: rule.sources?.match === "all" ? "all" : "any",
    filter: {
      library_ids: (rule.filter?.library_ids ?? []).map(Number).filter(Number.isFinite),
      media_scope: scopeOf(rule.filter?.media_scope),
      match: rule.filter?.match === "any" ? "any" : "all",
      groups: (rule.filter?.groups ?? []).map((group) => ({
        match: group.match,
        rules: group.rules.map((item) => ({ ...item })) as QueryGroup["rules"],
      })),
      sort: NO_SORT,
    },
    versions: rule.versions ?? "any",
    ordering: rule.ordering,
    seed: null,
    seasons: Object.fromEntries(
      (rule.episodes?.seasons ?? []).map((show) => [show.series_id, [...show.seasons]]),
    ),
    skipSpecials: rule.episodes?.skip_specials ?? false,
    mentions: mentionText(rule.episodes?.mentions ?? []),
    storedMentions: rule.episodes?.mentions ?? [],
    // A rule from before turns could be set plays longer shows more often.
    balance: rule.rotation?.balance ?? (fixedOrder ? "by_length" : "equal"),
    episodesPerTurn: rule.rotation?.episodes_per_turn ?? 1,
    start: rule.rotation?.start ?? "first",
  };
}

/** A rule's value is filled in: a blank text value or an open range end filters nothing yet. */
function filled(value: unknown): boolean {
  if (Array.isArray(value)) return value.length > 0 && value.every(filled);
  if (typeof value === "string") return value.trim() !== "";
  return value !== null && value !== undefined;
}

/**
 * The filter's groups with every unfinished rule left out, and every group
 * that leaves empty: a line the admin has not filled in yet is not part of
 * the rule, in the preview or in the save.
 */
export function completeGroups(filter: QueryDefinition): QueryGroup[] {
  return filter.groups
    .map((group) => ({
      match: group.match,
      rules: group.rules.filter(
        (rule) => rule.field !== "" && rule.op !== "" && filled(rule.value),
      ),
    }))
    .filter((group) => group.rules.length > 0);
}

/** How many rule lines are still unfinished. */
export function unfinishedRuleCount(filter: QueryDefinition): number {
  const total = filter.groups.reduce((count, group) => count + group.rules.length, 0);
  return total - completeGroups(filter).reduce((count, group) => count + group.rules.length, 0);
}

/**
 * Whether the draft names nothing to play: no source, no library and no
 * finished rule. The server refuses it: nothing means nothing, never the
 * whole catalog.
 */
export function selectsNothing(draft: RuleDraft): boolean {
  return (
    draft.collectionIds.length === 0 &&
    draft.seriesIds.length === 0 &&
    draft.filter.library_ids.length === 0 &&
    completeGroups(draft.filter).length === 0
  );
}

/**
 * The draft without the libraries in `gone`, which were deleted: the server
 * refuses a rule that names one. A draft that names no other library is left
 * as it is, since a rule without a library plays from all of them.
 */
export function withoutGoneLibraries(draft: RuleDraft, gone: readonly number[]): RuleDraft {
  const left = draft.filter.library_ids.filter((id) => !gone.includes(id));
  if (left.length === 0 || left.length === draft.filter.library_ids.length) return draft;
  return { ...draft, filter: { ...draft.filter, library_ids: left } };
}

/** A library collection as the order choice needs to know it. */
export interface SourceCollection {
  id: string;
  /** "manual", "smart", or the list source it is synced from. */
  type: string;
}

/** The rule fields that are different for each viewer; a channel plays the same for everyone. */
const PER_VIEWER_FIELDS = new Set([
  "watched",
  "favorited",
  "in_watchlist",
  "in_progress",
  "last_watched",
]);

/**
 * Whether a library collection can be a channel's source, as far as its list
 * entry tells. The server refuses a Smart collection that collects anything
 * but movies and series, or whose rules or order differ by viewer; those are
 * not offered. Anything
 * the entry cannot tell is left to the server, which says why on save.
 */
export function usableAsSource(collection: {
  collection_type: string;
  query_definition?: {
    media_scope?: string;
    groups?: readonly { rules?: readonly { field: string }[] }[];
    sort?: { field?: string };
  } | null;
}): boolean {
  if (collection.collection_type !== "smart") return true;
  const query = collection.query_definition;
  if (!query) return true;
  // Movies and series play; a collection of anything else (episodes, audiobooks, books) is refused.
  if (query.media_scope && !["movie", "series", "video"].includes(query.media_scope)) return false;
  if (query.groups?.some((group) => group.rules?.some((rule) => PER_VIEWER_FIELDS.has(rule.field))))
    return false;
  const sort = query.sort?.field;
  return !QUERY_SORT_OPTIONS.some((option) => option.value === sort && option.personalized);
}

/** Library collections as the order choice needs to know them; undefined while they load. */
export const sourceCollections = (
  collections: readonly { id: string; collection_type: string }[] | undefined,
): SourceCollection[] | undefined =>
  collections?.map((collection) => ({ id: collection.id, type: collection.collection_type }));

/**
 * Whether "the collection's own order" can be chosen: the rule's only source
 * is one manual or list-synced library collection. A Smart collection has no
 * order of its own, and the server refuses the order with any other sources.
 */
export function collectionOrderAllowed(
  draft: Pick<RuleDraft, "collectionIds" | "seriesIds">,
  collections: readonly SourceCollection[] | undefined,
): boolean {
  if (draft.collectionIds.length !== 1 || draft.seriesIds.length > 0) return false;
  const only = collections?.find((collection) => collection.id === draft.collectionIds[0]);
  // Unknown while the list loads, or a collection deleted since: not offered.
  return only !== undefined && only.type !== "smart";
}

/** The episodes the draft narrows its series to, or undefined for all of them. */
function wireEpisodes(draft: RuleDraft) {
  if (draft.filter.media_scope === "movie") return undefined;
  const mentions = draftMentions(draft);
  const seasons = draft.seriesIds.flatMap((id) => {
    const chosen = draft.seasons[id];
    return chosen?.length ? [{ series_id: id, seasons: chosen }] : [];
  });
  if (!draft.skipSpecials && mentions.length === 0 && seasons.length === 0) return undefined;
  return {
    ...(draft.skipSpecials ? { skip_specials: true } : {}),
    ...(mentions.length > 0 ? { mentions } : {}),
    ...(seasons.length > 0 ? { seasons } : {}),
  };
}

export function wireRule(draft: RuleDraft): ScheduleFields {
  const groups = completeGroups(draft.filter);
  const episodes = wireEpisodes(draft);
  const hasSources = draft.collectionIds.length > 0 || draft.seriesIds.length > 0;
  return {
    ...(hasSources
      ? {
          sources: {
            ...(draft.collectionIds.length > 0
              ? { library_collection_ids: draft.collectionIds }
              : {}),
            ...(draft.seriesIds.length > 0 ? { series_ids: draft.seriesIds } : {}),
            // How sources combine says something only with more than one.
            ...(draft.collectionIds.length + draft.seriesIds.length > 1
              ? { match: draft.sourcesMatch }
              : {}),
          },
        }
      : {}),
    filter: {
      media_scope: scopeOf(draft.filter.media_scope),
      ...(draft.filter.library_ids.length > 0
        ? { library_ids: draft.filter.library_ids.map(String) }
        : {}),
      ...(groups.length > 0 ? { match: draft.filter.match, groups } : {}),
    },
    ...(episodes ? { episodes } : {}),
    ...(draft.versions !== "any" ? { versions: draft.versions } : {}),
    ordering: draft.ordering,
    ...(draft.ordering === "shuffle_shows"
      ? {
          rotation: {
            balance: draft.balance,
            episodes_per_turn: draft.episodesPerTurn,
            start: draft.start,
          },
        }
      : draft.ordering === "shuffle"
        ? { rotation: {} }
        : {}),
  } satisfies AdminTvScheduleRuleBody;
}

/**
 * The seed a draft plays with: the one the admin asked for, else the stored
 * rule's, else `firstSeed`, which the editor drew for a channel that has no
 * rule yet. The preview and the save both use it, so the order previewed is
 * the order saved.
 */
function seedOf(draft: RuleDraft, stored: AdminTvScheduleRule | undefined, firstSeed: number) {
  return draft.seed ?? stored?.seed ?? firstSeed;
}

/**
 * The body that stores the draft. The seed goes when the admin asked for a
 * new order, and with a channel's first rule, so the server does not draw a
 * different one from the order just previewed. Omitted otherwise: the server
 * keeps the rule's own.
 */
export function ruleWriteBody(
  draft: RuleDraft,
  stored: AdminTvScheduleRule | undefined,
  firstSeed: number,
): AdminTvScheduleRuleBody {
  return {
    ...wireRule(draft),
    ...(draft.seed !== null || !stored ? { seed: seedOf(draft, stored, firstSeed) } : {}),
  };
}

export type RulePreviewBody = V2Body<"POST /api/v2/admin/tv/schedule-rule-preview">;

/**
 * The body that previews the draft as the channel's guide row: it always
 * carries the seed the save would leave the rule with (the preview reads an
 * omitted seed as 0), an existing rule's timeline anchor and the channel's
 * minimum guide duration so short programs merge as they do in the guide.
 */
export function rulePreviewBody(
  draft: RuleDraft,
  stored: AdminTvScheduleRule | undefined,
  firstSeed: number,
  guideMinSeconds: number,
  resaving = false,
): RulePreviewBody {
  const { rotation, ...rule } = wireRule(draft);
  return {
    ...rule,
    // A stored rule that repeats one order is shown so until it is changed, or
    // the page offers to store it again as it stands (playsNothingUntilSaved).
    ...(rotation && (resaving || !repeatsOneOrder(stored) || ruleChanged(draft, stored))
      ? { rotation }
      : {}),
    seed: seedOf(draft, stored, firstSeed),
    ...(stored ? { anchor_at: stored.anchor_at } : {}),
    guide_min_duration_seconds: guideMinSeconds,
  };
}

/** The cheap count a form shows while it is being edited: titles only, no schedule. */
export function ruleCountBody(draft: RuleDraft): RulePreviewBody {
  return { ...wireRule(draft), count_only: true };
}

/**
 * Whether a stored rule is one that plays nothing until it is saved again: a
 * rule kept in the earlier shape that names a Smart library collection. That
 * shape reads a collection's stored members, and a Smart collection stores
 * none. The builder holds every rule in the new shape, so saving it as it
 * stands makes the channel play what the collection matches. This is the one
 * place the web reads the earlier shape's `selector`; it goes when that does.
 */
export function playsNothingUntilSaved(
  stored: AdminTvScheduleRule | undefined,
  collections: readonly SourceCollection[] | undefined,
): boolean {
  const named = stored?.selector?.library_collection_id;
  if (!named) return false;
  return collections?.find((collection) => collection.id === named)?.type === "smart";
}

/** JSON with sorted object keys, so key order never reads as a change. */
function stable(value: unknown): string {
  return JSON.stringify(value, (_key, item: unknown) =>
    item && typeof item === "object" && !Array.isArray(item)
      ? Object.fromEntries(Object.entries(item).sort(([a], [b]) => a.localeCompare(b)))
      : item,
  );
}

/** What of a draft a save would store, in a form two drafts can be compared by. */
function fingerprint(draft: RuleDraft): string {
  const { sources, filter, versions, ordering, episodes, rotation } = wireRule(draft);
  return stable({
    collections: [...(sources?.library_collection_ids ?? [])].sort(),
    series: [...(sources?.series_ids ?? [])].sort(),
    match: sources?.match ?? "any",
    filter: { ...filter, library_ids: [...(filter?.library_ids ?? [])].sort() },
    versions,
    ordering,
    rotation,
    episodes: episodes && {
      ...episodes,
      seasons: episodes.seasons?.map((show) => ({
        ...show,
        seasons: [...show.seasons].sort((a, b) => a - b),
      })),
    },
  });
}

/** Whether saving the draft would change the stored rule. */
export function ruleChanged(draft: RuleDraft, stored: AdminTvScheduleRule | undefined): boolean {
  // Also a choice that plays nothing by itself yet: an order, the episodes, a rule half filled in.
  if (!stored) return JSON.stringify(draft) !== JSON.stringify(emptyRuleDraft());
  return draft.seed !== null || fingerprint(draft) !== fingerprint(ruleDraftOf(stored));
}

/** A new shuffle order: a seed within what the server takes (0 to 2^53 - 1). */
export function randomSeed(): number {
  const words = crypto.getRandomValues(new Uint32Array(2));
  return (words[0]! & 0x1fffff) * 0x1_0000_0000 + words[1]!;
}

/**
 * The library kinds a channel can schedule from: it plays movies and episodes
 * only. These are the spellings the server reads as a movie, TV or mixed
 * library (`internal/librarykind`), which it compares trimmed and lowercased.
 */
const VIDEO_LIBRARY_KINDS = new Set([
  "movie",
  "movies",
  "series",
  "tv",
  "show",
  "tvshows",
  "mixed",
]);

/** The libraries to offer: those that hold video, and any the rule already names. */
export function videoLibraries<T extends { id: number; type: string }>(
  libraries: readonly T[],
  picked: readonly (string | number)[],
): T[] {
  const named = new Set(picked.map(String));
  return libraries.filter(
    (library) =>
      VIDEO_LIBRARY_KINDS.has(library.type.trim().toLowerCase()) || named.has(String(library.id)),
  );
}

/** Season numbers as they are said: "1–3, 5". */
export function seasonRanges(seasons: readonly number[]): string {
  const sorted = [...new Set(seasons)].sort((a, b) => a - b);
  const parts: string[] = [];
  for (let start = 0; start < sorted.length; ) {
    let end = start;
    while (sorted[end + 1] === sorted[end]! + 1) end++;
    const [from, to] = [numberText(sorted[start]!), numberText(sorted[end]!)];
    parts.push(end === start ? from : end === start + 1 ? `${from}, ${to}` : `${from}–${to}`);
    start = end + 1;
  }
  return parts.join(", ");
}
