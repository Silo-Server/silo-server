import {
  createEmptyQueryDefinition,
  normalizeQueryDefinition,
  type BookFormat,
  type QueryDefinition,
  type QueryGroup,
  type QueryRule,
} from "@/api/types";
import { parseRuleValueParam } from "@/components/collections/collectionBuilderFields";
import { isBooksLibraryType } from "@/lib/bookFormats";
import { withoutNarratorRules } from "@/lib/narratorRules";
import {
  normalizeQuerySortField,
  normalizeQuerySortForScope,
  type QuerySortRelevanceScope,
} from "@/lib/querySortOptions";

export type LibraryPageTab = "recommended" | "library" | "collections";
// "series" | "episode" are the series-library browse modes; "books" |
// "series" | "authors" | "narrators" are the tabs of a books library
// ("series" is shared — its meaning follows the library type).
export type LibraryBrowseType = "series" | "episode" | "books" | "authors" | "narrators";

export type BookBrowseAxis = "books" | "series" | "authors" | "narrators";

/**
 * The tabs of a books library's page, none for another library. Only audiobooks have narrators,
 * so a page that shows ebooks has no tab for them.
 */
export function bookBrowseAxes(
  libraryType: string,
  mediaScope?: QueryDefinition["media_scope"],
): readonly BookBrowseAxis[] {
  if (
    isEbookLibraryType(libraryType) ||
    (isBooksLibraryType(libraryType) && mediaScope === "ebook")
  ) {
    return ["books", "series", "authors"];
  }
  return isAudiobookLibraryType(libraryType) || isBooksLibraryType(libraryType)
    ? ["books", "series", "authors", "narrators"]
    : [];
}

export interface LibraryPageState {
  activeTab: LibraryPageTab;
  browseType: LibraryBrowseType;
  queryDefinition: QueryDefinition;
}

/** The media scopes the address can name. */
const MEDIA_SCOPE_PARAMS = ["movie", "series", "episode", "book", "audiobook", "ebook"] as const;

const GROUP_MATCH_PATTERN = /^groups\[(\d+)\]\[match\]$/;
const GROUP_RULE_PATTERN = /^groups\[(\d+)\]\[rules\]\[(\d+)\]\[(field|op|value)\]$/;
const GROUP_RULE_VALUE_PATTERN = /^groups\[(\d+)\]\[rules\]\[(\d+)\]\[value\]\[(\d+)\]$/;

const LIBRARY_QUERY_KEYS = new Set([
  "tab",
  "type",
  "format",
  "sort",
  "order",
  "match",
  "genre",
  "year_min",
  "year_max",
  "content_rating",
]);

interface GroupBuilder {
  match?: "all" | "any";
  rules: Map<number, RuleBuilder>;
}

interface RuleBuilder {
  field?: string;
  op?: string;
  value?: string;
  values?: Map<number, string>;
}

function createDefaultLibraryQueryDefinition(): QueryDefinition {
  return normalizeQueryDefinition({
    ...createEmptyQueryDefinition(),
    sort: { field: "title", order: "asc" },
  });
}

function parseSeriesLibraryBrowseType(value: string | undefined): LibraryBrowseType {
  return value === "episode" ? "episode" : "series";
}

function parseBrowseType(
  value: string | undefined,
  libraryType: string,
  mediaScope: QueryDefinition["media_scope"],
): LibraryBrowseType {
  if (libraryType === "series") return parseSeriesLibraryBrowseType(value);
  const axes = bookBrowseAxes(libraryType, mediaScope);
  return axes.length > 0 ? (axes.find((axis) => axis === value) ?? "books") : "series";
}

/**
 * What the library lists: the media type a mixed library narrows itself to, the format a books
 * library is filtered by (`book` for all of them), or the one kind the library holds.
 */
export function libraryMediaScope(
  libraryType: string,
  chosen: QueryDefinition["media_scope"],
): QueryDefinition["media_scope"] {
  if (libraryType === "mixed") return chosen;
  if (isBooksLibraryType(libraryType)) {
    return chosen === "audiobook" || chosen === "ebook" ? chosen : "book";
  }
  if (isAudiobookLibraryType(libraryType)) return "audiobook";
  if (isEbookLibraryType(libraryType)) return "ebook";
  return isMangaLibraryType(libraryType) ? "manga" : undefined;
}

/** The one format that the page of a books library with both is shown in, or undefined for both. */
export function libraryBookFormat(
  libraryType: string,
  mediaScope: QueryDefinition["media_scope"],
): BookFormat | undefined {
  const isOne = mediaScope === "audiobook" || mediaScope === "ebook";
  return isBooksLibraryType(libraryType) && isOne ? mediaScope : undefined;
}

export function getLibrarySortRelevanceScope(
  libraryType: string,
  mediaScope?: QueryDefinition["media_scope"],
): QuerySortRelevanceScope {
  if (libraryType === "movie" || libraryType === "series") {
    return libraryType;
  }
  // Manga series rows are file-less containers with their own sort universe
  // (no Duration/Bitrate, reading-verb labels).
  const scope = libraryMediaScope(libraryType, mediaScope);
  return scope && scope !== "video" ? scope : "all";
}

// Here and on the library's pages, libraryType is its libraryPageKind: a books
// library that holds one format goes by that format.
export function isAudiobookLibraryType(libraryType: string): boolean {
  return libraryType === "audiobook";
}

export function isEbookLibraryType(libraryType: string): boolean {
  return libraryType === "ebook";
}

export function isMangaLibraryType(libraryType: string): boolean {
  return libraryType === "manga";
}

const SHUFFLE_LIBRARY_TYPES = new Set([
  "movie",
  "movies",
  "series",
  "tv",
  "show",
  "tvshows",
  "mixed",
]);

/** Whether a library holds movies or episodes, the media a shuffle plays. */
export function isShuffleLibraryType(libraryType: string): boolean {
  return SHUFFLE_LIBRARY_TYPES.has(libraryType.trim().toLowerCase());
}

function readString(value: string | null): string | undefined {
  const normalized = value?.trim();
  return normalized ? normalized : undefined;
}

function parsePositiveInt(value: string | null): number | null {
  if (!value) {
    return null;
  }
  const parsed = Number(value);
  return Number.isInteger(parsed) && parsed > 0 ? parsed : null;
}

function ensureGroup(groups: Map<number, GroupBuilder>, index: number): GroupBuilder {
  let group = groups.get(index);
  if (!group) {
    group = { rules: new Map<number, RuleBuilder>() };
    groups.set(index, group);
  }
  return group;
}

function ensureRule(
  groups: Map<number, GroupBuilder>,
  groupIndex: number,
  ruleIndex: number,
): RuleBuilder {
  const group = ensureGroup(groups, groupIndex);
  let rule = group.rules.get(ruleIndex);
  if (!rule) {
    rule = {};
    group.rules.set(ruleIndex, rule);
  }
  return rule;
}

function parseGroups(searchParams: URLSearchParams): QueryGroup[] {
  const groups = new Map<number, GroupBuilder>();

  searchParams.forEach((rawValue, key) => {
    const groupMatch = key.match(GROUP_MATCH_PATTERN);
    if (groupMatch) {
      const groupIndex = Number(groupMatch[1]);
      ensureGroup(groups, groupIndex).match = rawValue === "any" ? "any" : "all";
      return;
    }

    const ruleMatch = key.match(GROUP_RULE_PATTERN);
    if (ruleMatch) {
      const groupIndex = Number(ruleMatch[1]);
      const ruleIndex = Number(ruleMatch[2]);
      const fieldName = ruleMatch[3];
      const rule = ensureRule(groups, groupIndex, ruleIndex);
      if (fieldName === "field") {
        rule.field = rawValue;
      } else if (fieldName === "op") {
        rule.op = rawValue;
      } else {
        rule.value = rawValue;
      }
      return;
    }

    const indexedValueMatch = key.match(GROUP_RULE_VALUE_PATTERN);
    if (indexedValueMatch) {
      const groupIndex = Number(indexedValueMatch[1]);
      const ruleIndex = Number(indexedValueMatch[2]);
      const valueIndex = Number(indexedValueMatch[3]);
      const rule = ensureRule(groups, groupIndex, ruleIndex);
      rule.values ??= new Map<number, string>();
      rule.values.set(valueIndex, rawValue);
    }
  });

  return Array.from(groups.entries())
    .sort(([left], [right]) => left - right)
    .map(([, group]) => ({
      match: group.match ?? "all",
      rules: Array.from(group.rules.entries())
        .sort(([left], [right]) => left - right)
        .map(([, rule]) => {
          // The field may follow its value in the URL, so values are typed
          // once the whole rule is read.
          const field = rule.field ?? "genre";
          return {
            field,
            op: rule.op ?? "is",
            value:
              rule.values && rule.values.size > 0
                ? (Array.from(rule.values.entries())
                    .sort(([left], [right]) => left - right)
                    .map(([, value]) => parseRuleValueParam(field, value)) as QueryRule["value"])
                : (parseRuleValueParam(field, rule.value ?? "") as QueryRule["value"]),
          };
        }),
    }))
    .filter((group) => group.rules.length > 0);
}

function hasRuleForField(groups: QueryGroup[], field: string): boolean {
  return groups.some((group) => group.rules.some((rule) => rule.field === field));
}

function buildLegacyImplicitGroups(
  searchParams: URLSearchParams,
  groups: QueryGroup[],
): QueryGroup[] {
  const implicitGroups: QueryGroup[] = [];
  const genre = readString(searchParams.get("genre"));
  const yearMin = parsePositiveInt(searchParams.get("year_min"));
  const yearMax = parsePositiveInt(searchParams.get("year_max"));
  const contentRating = readString(searchParams.get("content_rating"));

  if (genre && !hasRuleForField(groups, "genre")) {
    implicitGroups.push({
      match: "all",
      rules: [{ field: "genre", op: "contains", value: genre }],
    });
  }

  if (!hasRuleForField(groups, "year")) {
    if (yearMin != null && yearMax != null) {
      implicitGroups.push({
        match: "all",
        rules: [{ field: "year", op: "between", value: [yearMin, yearMax] }],
      });
    } else if (yearMin != null) {
      implicitGroups.push({
        match: "all",
        rules: [{ field: "year", op: "gte", value: yearMin }],
      });
    } else if (yearMax != null) {
      implicitGroups.push({
        match: "all",
        rules: [{ field: "year", op: "lte", value: yearMax }],
      });
    }
  }

  if (contentRating && !hasRuleForField(groups, "content_rating")) {
    implicitGroups.push({
      match: "all",
      rules: [{ field: "content_rating", op: "is", value: contentRating }],
    });
  }

  return implicitGroups;
}

export function parseLibraryPageState(
  searchParams: URLSearchParams,
  libraryType: string,
): LibraryPageState {
  const activeTab: LibraryPageTab =
    searchParams.get("tab") === "library"
      ? "library"
      : searchParams.get("tab") === "collections"
        ? "collections"
        : "recommended";

  // In a books library `type` is the tab, so the format has a parameter of its own.
  const chosen = readString(searchParams.get(isBooksLibraryType(libraryType) ? "format" : "type"));
  const mediaScope = libraryMediaScope(
    libraryType,
    MEDIA_SCOPE_PARAMS.find((scope) => scope === chosen),
  );
  const browseType = parseBrowseType(readString(searchParams.get("type")), libraryType, mediaScope);
  const defaultQueryDefinition = createDefaultLibraryQueryDefinition();
  if (activeTab !== "library") {
    return {
      activeTab,
      browseType,
      // Every tab of a books library keeps the format, and nothing else of the filters.
      queryDefinition: isBooksLibraryType(libraryType)
        ? { ...defaultQueryDefinition, media_scope: mediaScope }
        : defaultQueryDefinition,
    };
  }

  const parsedGroups = parseGroups(searchParams);
  const groups = [...buildLegacyImplicitGroups(searchParams, parsedGroups), ...parsedGroups];
  const sortRelevanceScope =
    libraryType === "series" && browseType === "episode"
      ? "all"
      : getLibrarySortRelevanceScope(libraryType, mediaScope);
  const sortField = normalizeQuerySortField(readString(searchParams.get("sort")));
  const orderParam = readString(searchParams.get("order"));
  const normalizedSort = normalizeQuerySortForScope(
    {
      field: sortField ?? defaultQueryDefinition.sort.field,
      order: orderParam === "asc" || orderParam === "desc" ? orderParam : undefined,
    },
    { includePersonalized: true, relevanceScope: sortRelevanceScope },
  );

  return {
    activeTab,
    browseType,
    queryDefinition: normalizeQueryDefinition({
      ...defaultQueryDefinition,
      media_scope: mediaScope,
      match: searchParams.get("match") === "any" ? "any" : "all",
      groups: mediaScope === "ebook" ? withoutNarratorRules(groups) : groups,
      sort: normalizedSort,
    }),
  };
}

export function hasLibraryPageSearchParams(searchParams: URLSearchParams): boolean {
  for (const key of searchParams.keys()) {
    if (
      LIBRARY_QUERY_KEYS.has(key) ||
      GROUP_MATCH_PATTERN.test(key) ||
      GROUP_RULE_PATTERN.test(key) ||
      GROUP_RULE_VALUE_PATTERN.test(key)
    ) {
      return true;
    }
  }
  return false;
}

function deleteLibraryQueryParams(nextSearchParams: URLSearchParams) {
  for (const key of Array.from(nextSearchParams.keys())) {
    if (
      LIBRARY_QUERY_KEYS.has(key) ||
      GROUP_MATCH_PATTERN.test(key) ||
      GROUP_RULE_PATTERN.test(key) ||
      GROUP_RULE_VALUE_PATTERN.test(key)
    ) {
      nextSearchParams.delete(key);
    }
  }
}

export function serializeLibraryPageSearchParams(searchParams: URLSearchParams): string {
  const librarySearchParams = new URLSearchParams(searchParams);
  for (const key of Array.from(librarySearchParams.keys())) {
    if (
      !LIBRARY_QUERY_KEYS.has(key) &&
      !GROUP_MATCH_PATTERN.test(key) &&
      !GROUP_RULE_PATTERN.test(key) &&
      !GROUP_RULE_VALUE_PATTERN.test(key)
    ) {
      librarySearchParams.delete(key);
    }
  }
  return librarySearchParams.toString();
}

export function applySavedLibraryPageSearchParams(
  currentSearchParams: URLSearchParams,
  savedSearch: string,
): URLSearchParams {
  const nextSearchParams = new URLSearchParams(currentSearchParams);
  deleteLibraryQueryParams(nextSearchParams);
  const savedSearchParams = new URLSearchParams(savedSearch);
  savedSearchParams.forEach((value, key) => {
    nextSearchParams.append(key, value);
  });
  return nextSearchParams;
}

export function updateLibraryPageSearchParams(
  currentSearchParams: URLSearchParams,
  state: LibraryPageState,
  libraryType: string,
): URLSearchParams {
  const nextSearchParams = new URLSearchParams(currentSearchParams);
  deleteLibraryQueryParams(nextSearchParams);

  const format = libraryBookFormat(libraryType, state.queryDefinition.media_scope);
  if (state.activeTab !== "library") {
    if (state.activeTab === "collections") {
      nextSearchParams.set("tab", "collections");
    }
    if (format) nextSearchParams.set("format", format);
    return nextSearchParams;
  }

  const defaultQueryDefinition = createDefaultLibraryQueryDefinition();
  const sortRelevanceScope =
    libraryType === "series" && state.browseType === "episode"
      ? "all"
      : getLibrarySortRelevanceScope(libraryType, state.queryDefinition.media_scope);
  const queryDefinition = normalizeQueryDefinition({
    ...state.queryDefinition,
    sort: normalizeQuerySortForScope(state.queryDefinition.sort, {
      includePersonalized: true,
      relevanceScope: sortRelevanceScope,
    }),
  });

  nextSearchParams.set("tab", "library");

  if (libraryType === "series") {
    if (state.browseType === "episode") {
      nextSearchParams.set("type", "episode");
    }
  } else if (bookBrowseAxes(libraryType).length > 0) {
    if (parseBrowseType(state.browseType, libraryType, format) !== "books") {
      nextSearchParams.set("type", state.browseType);
    }
    if (format) nextSearchParams.set("format", format);
  } else if (libraryType === "mixed" && queryDefinition.media_scope) {
    nextSearchParams.set("type", queryDefinition.media_scope);
  }

  if (queryDefinition.match !== "all") {
    nextSearchParams.set("match", queryDefinition.match);
  }

  if (queryDefinition.sort.field !== defaultQueryDefinition.sort.field) {
    nextSearchParams.set("sort", queryDefinition.sort.field);
  }
  if (
    queryDefinition.sort.order &&
    (queryDefinition.sort.field !== defaultQueryDefinition.sort.field ||
      queryDefinition.sort.order !== defaultQueryDefinition.sort.order)
  ) {
    nextSearchParams.set("order", queryDefinition.sort.order);
  }

  queryDefinition.groups.forEach((group, groupIndex) => {
    nextSearchParams.set(`groups[${groupIndex}][match]`, group.match);
    group.rules.forEach((rule, ruleIndex) => {
      nextSearchParams.set(`groups[${groupIndex}][rules][${ruleIndex}][field]`, rule.field);
      nextSearchParams.set(`groups[${groupIndex}][rules][${ruleIndex}][op]`, rule.op);
      if (Array.isArray(rule.value)) {
        rule.value.forEach((entry, valueIndex) => {
          nextSearchParams.set(
            `groups[${groupIndex}][rules][${ruleIndex}][value][${valueIndex}]`,
            String(entry),
          );
        });
      } else {
        nextSearchParams.set(
          `groups[${groupIndex}][rules][${ruleIndex}][value]`,
          String(rule.value),
        );
      }
    });
  });

  return nextSearchParams;
}
