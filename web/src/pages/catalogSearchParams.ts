import {
  createEmptyQueryDefinition,
  normalizeQueryDefinition,
  type CatalogSource,
  type QueryDefinition,
  type QueryGroup,
  type QueryRule,
} from "@/api/types";
import { parseRuleValueParam } from "@/components/collections/collectionBuilderFields";
import { normalizeQuerySortField, normalizeQuerySortForScope } from "@/lib/querySortOptions";

const GROUP_MATCH_PATTERN = /^groups\[(\d+)\]\[match\]$/;
const GROUP_RULE_PATTERN = /^groups\[(\d+)\]\[rules\]\[(\d+)\]\[(field|op|value)\]$/;
const GROUP_RULE_VALUE_PATTERN = /^groups\[(\d+)\]\[rules\]\[(\d+)\]\[value\]\[(\d+)\]$/;

export interface CatalogSearchState {
  source: CatalogSource;
  title?: string;
  q?: string;
  scope?: "home" | "library";
  section_id?: string;
  library_id?: number;
  collection_id?: string;
  person_id?: string;
  type_override?: string;
  uses_source_order?: boolean;
  // True when the UI is displaying a collection sort resolved by the server,
  // rather than an explicit sort read from the URL or chosen by the viewer.
  sort_from_server?: boolean;
  // True when the sort was read from the URL or chosen by the viewer. Without
  // it the client default sort is a placeholder and a query-source request
  // leaves ordering to the server (relevance for text search).
  explicit_sort?: boolean;
  query_definition: QueryDefinition;
}

export interface SectionCatalogDestination {
  scope: "home" | "library";
  sectionId: string;
  libraryId?: number;
  title?: string;
}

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

const overlaySources = new Set<CatalogSource>([
  "query",
  "favorites",
  "watchlist",
  "history",
  "person",
  "library_collection",
  "user_collection",
]);

function isCollectionSource(source: CatalogSource): boolean {
  return source === "library_collection" || source === "user_collection";
}

// Sources whose default ordering is the stored list order rather than a sort
// field. The watchlist's stored order can mirror a watch provider's list
// order (e.g. MDBList) via sort_index; favorites use their entry order.
export function catalogSourceSupportsSourceOrder(source: CatalogSource): boolean {
  return (
    isCollectionSource(source) ||
    source === "watchlist" ||
    source === "favorites" ||
    source === "history"
  );
}

/**
 * Whether a text search ranks by relevance: the server's default for a query
 * until the viewer picks another sort, and `sort=relevance` itself.
 */
export function searchSortsByRelevance(state: CatalogSearchState): boolean {
  return state.query_definition.sort.field === "relevance" || !state.explicit_sort;
}

export function catalogSourceAllowsOverlay(source: CatalogSource): boolean {
  return overlaySources.has(source);
}

export function parseCatalogSearchParams(searchParams: URLSearchParams): CatalogSearchState {
  const source = parseCatalogSource(searchParams.get("source"));
  const title = readString(searchParams.get("title"));

  const baseState: CatalogSearchState = {
    source,
    title,
    q: readString(searchParams.get("q")),
    scope: undefined,
    section_id: undefined,
    library_id: parsePositiveInt(searchParams.get("library_id")) ?? undefined,
    collection_id: readString(searchParams.get("collection_id")),
    person_id: readPersonId(searchParams.get("person_id")),
    query_definition: createEmptyQueryDefinition(),
  };

  if (source === "section") {
    baseState.scope = searchParams.get("scope") === "home" ? "home" : "library";
    baseState.section_id = readString(searchParams.get("section_id"));
  }

  if (!catalogSourceAllowsOverlay(source)) {
    return baseState;
  }

  const groups = parseCatalogGroups(searchParams);
  const implicitGroups: QueryGroup[] = [];
  const type = readString(searchParams.get("type"));
  const genre = readString(searchParams.get("genre"));
  const yearMin = parsePositiveInt(searchParams.get("year_min"));
  const yearMax = parsePositiveInt(searchParams.get("year_max"));
  const contentRating = readString(searchParams.get("content_rating"));

  if (genre) {
    implicitGroups.push({
      match: "all",
      rules: [{ field: "genre", op: "contains", value: genre }],
    });
  }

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

  if (contentRating) {
    implicitGroups.push({
      match: "all",
      rules: [{ field: "content_rating", op: "is", value: contentRating }],
    });
  }

  // Relevance ranks search text, and the server rejects it without any. A URL
  // that kept it after the search was cleared gets the default sort instead.
  const sortWithoutText =
    normalizeQuerySortField(readString(searchParams.get("sort"))) === "relevance" &&
    !baseState.q?.trim();
  const rawSort = sortWithoutText ? undefined : readString(searchParams.get("sort"));
  const rawOrder = sortWithoutText ? undefined : readString(searchParams.get("order"));
  const sort = normalizeQuerySortField(rawSort);
  const hasExplicitSort = Boolean(rawSort || rawOrder);
  const queryLimit = parsePositiveInt(searchParams.get("query_limit")) ?? undefined;
  const mediaScope =
    type === "movie" ||
    type === "series" ||
    type === "episode" ||
    type === "audiobook" ||
    type === "ebook" ||
    type === "video"
      ? type
      : undefined;

  baseState.query_definition = normalizeQueryDefinition({
    library_ids: baseState.library_id ? [baseState.library_id] : [],
    media_scope: mediaScope === "episode" && isCollectionSource(source) ? undefined : mediaScope,
    match: searchParams.get("match") === "any" ? "any" : "all",
    groups: [...implicitGroups, ...groups],
    sort:
      sort || hasExplicitSort
        ? {
            field: sort ?? "added_at",
            order: rawOrder === "asc" || rawOrder === "desc" ? rawOrder : undefined,
          }
        : undefined,
    limit: queryLimit,
  });
  baseState.uses_source_order = catalogSourceSupportsSourceOrder(source) && !hasExplicitSort;
  baseState.explicit_sort = hasExplicitSort;

  return baseState;
}

/**
 * Compares the stable destination identity represented by two catalog URLs.
 * Presentation overlays such as title, sort, order, filters, and pagination
 * intentionally do not participate in navigation active state.
 */
export function sameCatalogDestination(
  left: CatalogSearchState,
  right: CatalogSearchState,
): boolean {
  if (left.source !== right.source) return false;
  if (left.source === "section" && right.source === "section") {
    return (
      left.scope === right.scope &&
      left.library_id === right.library_id &&
      left.section_id === right.section_id
    );
  }
  if (left.source === "library_collection" && right.source === "library_collection") {
    return left.library_id === right.library_id && left.collection_id === right.collection_id;
  }
  if (left.source === "user_collection" && right.source === "user_collection") {
    return left.collection_id === right.collection_id;
  }
  return false;
}

export function buildCatalogHref(state: CatalogSearchState): string {
  const params = buildCatalogApiSearchParams(state);
  return `/catalog?${params.toString()}`;
}

// Interactive query filters need an explicit `all` sentinel. Internally an
// unscoped query is represented by an undefined media_scope, but omitting the
// URL type makes Catalog reapply the user's saved default (normally `video`).
// Keep this behavior scoped to filter updates so fresh search URLs can still
// inherit that preference.
export function buildCatalogFilterSearchParams(state: CatalogSearchState): URLSearchParams {
  const params = buildCatalogApiSearchParams(state);
  if (state.source === "query" && !state.type_override && !state.query_definition.media_scope) {
    params.set("type", "all");
  }
  // A library browse requests its Date Added default, but nobody chose it:
  // in the URL it would read back as a choice, and a search typed from the
  // browse would keep it instead of ranking by relevance.
  if (
    state.source === "query" &&
    !state.explicit_sort &&
    state.query_definition.sort.field === "added_at"
  ) {
    params.delete("sort");
    params.delete("order");
  }
  return params;
}

/**
 * The same browse narrowed to episodes, as picking Episodes in the media type
 * filter would: every other filter stays, and a sort episodes don't have falls
 * back to the default.
 */
export function catalogEpisodesState(state: CatalogSearchState): CatalogSearchState {
  const query = state.query_definition;
  return {
    ...state,
    query_definition: {
      ...query,
      media_scope: "episode",
      sort: state.uses_source_order
        ? query.sort
        : normalizeQuerySortForScope(query.sort, { relevanceScope: "episode" }),
    },
  };
}

export function buildCatalogQueryUpdateHref(state: CatalogSearchState, q: string): string {
  const params = buildCatalogFilterSearchParams({
    ...state,
    source: "query",
    q,
  });
  return `/catalog?${params.toString()}`;
}

/**
 * The search URL parameter holding the Request to add grid's page, so Back,
 * a reload, and a shared link return to it. Filter and query changes build
 * fresh params without it, which starts the grid over.
 */
export const CATALOG_REQUEST_PAGE_PARAM = "request_page";

/** The Request to add page a search URL asks for; 1 when absent or invalid. */
export function readCatalogRequestPage(searchParams: URLSearchParams): number {
  return parsePositiveInt(searchParams.get(CATALOG_REQUEST_PAGE_PARAM)) ?? 1;
}

/** A copy of the params that shows the Request to add grid at this page. */
export function withCatalogRequestPage(
  searchParams: URLSearchParams,
  page: number,
): URLSearchParams {
  const next = new URLSearchParams(searchParams);
  if (page > 1) {
    next.set(CATALOG_REQUEST_PAGE_PARAM, String(page));
  } else {
    next.delete(CATALOG_REQUEST_PAGE_PARAM);
  }
  return next;
}

export function buildQueryCatalogHref(q?: string): string {
  const params = new URLSearchParams({ source: "query" });
  if (q) params.set("q", q);
  return `/catalog?${params.toString()}`;
}

export function buildPersonalCatalogHref(source: "favorites" | "watchlist" | "history"): string {
  return buildCatalogHref({
    source,
    uses_source_order: catalogSourceSupportsSourceOrder(source),
    query_definition: createEmptyQueryDefinition(),
  });
}

export function buildPersonCatalogHref(personId: string): string {
  return `/person/${encodeURIComponent(personId)}`;
}

/**
 * The titles whose `field` (an exact-match rule field such as studio, network,
 * or series) is `value`, limited to mediaType. With a library, the library's
 * own browse; without one, a catalog query across the viewer's libraries,
 * headed by the value.
 */
export function buildFieldFilterHref(
  field: "studio" | "network" | "series",
  value: string,
  scope: { libraryId?: number; mediaType?: "movie" | "series" },
): string {
  const rule = new URLSearchParams({
    "groups[0][rules][0][field]": field,
    "groups[0][rules][0][op]": "is",
    "groups[0][rules][0][value]": value,
  });
  // A mixed library honors the type too, so a movie's studio lists only movies.
  const params = new URLSearchParams(
    scope.libraryId !== undefined ? { tab: "library" } : { source: "query" },
  );
  if (scope.mediaType) params.set("type", scope.mediaType);
  if (scope.libraryId !== undefined) {
    return `/library/${scope.libraryId}?${params.toString()}&${rule.toString()}`;
  }
  params.set("title", value);
  return `/catalog?${params.toString()}&${rule.toString()}`;
}

export function buildSectionCatalogHref(destination: SectionCatalogDestination): string {
  return buildCatalogHref({
    source: "section",
    scope: destination.scope,
    section_id: destination.sectionId,
    library_id: destination.scope === "library" ? destination.libraryId : undefined,
    title: destination.title,
    query_definition: createEmptyQueryDefinition(),
  });
}

export function buildLibraryCollectionCatalogHref(
  collectionId: string,
  title?: string,
  libraryId?: number,
): string {
  return buildCatalogHref({
    source: "library_collection",
    collection_id: collectionId,
    library_id: libraryId,
    title,
    uses_source_order: true,
    query_definition: createEmptyQueryDefinition(),
  });
}

export function buildUserCollectionCatalogHref(collectionId: string, title?: string): string {
  return buildCatalogHref({
    source: "user_collection",
    collection_id: collectionId,
    title,
    uses_source_order: true,
    query_definition: createEmptyQueryDefinition(),
  });
}

/** The catalog page of a personal collection, or of a server collection in libraryId. */
export function buildCollectionCatalogHref(
  collection: { id: string; title?: string },
  personal: boolean,
  libraryId?: number,
): string {
  return personal
    ? buildUserCollectionCatalogHref(collection.id, collection.title)
    : buildLibraryCollectionCatalogHref(collection.id, collection.title, libraryId);
}

export function buildLegacyBrowseCatalogHref(searchParams: URLSearchParams): string | null {
  const source = searchParams.get("source");

  if (source === "collection") {
    const collectionId = readString(searchParams.get("collection_id"));
    if (!collectionId) {
      return null;
    }

    return buildLibraryCollectionCatalogHref(collectionId, readString(searchParams.get("title")));
  }

  if (source !== "section") {
    return null;
  }

  const sectionId = readString(searchParams.get("section_id"));
  if (!sectionId) {
    return null;
  }

  const scope = searchParams.get("scope") === "home" ? "home" : "library";
  if (scope === "library") {
    const libraryId = parsePositiveInt(searchParams.get("library_id"));
    if (!libraryId) {
      return null;
    }

    return buildSectionCatalogHref({
      scope,
      sectionId,
      libraryId,
      title: readString(searchParams.get("title")),
    });
  }

  return buildSectionCatalogHref({
    scope,
    sectionId,
    title: readString(searchParams.get("title")),
  });
}

export function buildCatalogApiSearchParams(state: CatalogSearchState): URLSearchParams {
  const params = new URLSearchParams();
  params.set("source", state.source);

  if (state.source === "section") {
    if (state.scope) {
      params.set("scope", state.scope);
    }
    if (state.section_id) {
      params.set("section_id", state.section_id);
    }
    if (state.scope === "library" && state.library_id) {
      params.set("library_id", String(state.library_id));
    }
    if (state.title) {
      params.set("title", state.title);
    }
    return params;
  }

  if (state.collection_id) {
    params.set("collection_id", state.collection_id);
  }
  if (state.source === "person" && state.person_id) {
    params.set("person_id", String(state.person_id));
  }
  if (state.title) {
    params.set("title", state.title);
  }
  if (state.q) {
    params.set("q", state.q);
  }
  const stateIsCollectionSource = isCollectionSource(state.source);
  if (state.type_override && !(stateIsCollectionSource && state.type_override === "episode")) {
    params.set("type", state.type_override);
  } else if (
    state.query_definition.media_scope &&
    !(stateIsCollectionSource && state.query_definition.media_scope === "episode")
  ) {
    params.set("type", state.query_definition.media_scope);
  }
  const effectiveLibraryID = state.library_id ?? state.query_definition.library_ids[0];
  if (state.library_id) {
    params.set("library_id", String(state.library_id));
  } else if (effectiveLibraryID) {
    params.set("library_id", String(effectiveLibraryID));
  }

  if (state.query_definition.sort.field === "relevance") {
    params.set("sort", "relevance");
    params.set("order", state.query_definition.sort.order);
  } else if (
    !state.uses_source_order &&
    !state.sort_from_server &&
    state.query_definition.sort.field &&
    (state.query_definition.sort.field !== "added_at" ||
      // A library browse defaults to Date Added; a text search, in a library
      // or not, only sends it when the viewer or an editor chose it, so it
      // keeps the server's relevance ranking.
      (state.source === "query" &&
        ((effectiveLibraryID != null && !state.q?.trim()) || state.explicit_sort)) ||
      // These sources default to source order, so an explicit Date Added pick
      // must be sent to distinguish it (the server maps it to list added-at).
      // Dropping it would round-trip back through parse as source order and
      // save the wrong browse preference.
      catalogSourceSupportsSourceOrder(state.source))
  ) {
    params.set("sort", state.query_definition.sort.field);
    if (state.query_definition.sort.order) {
      params.set("order", state.query_definition.sort.order);
    }
  }
  if (state.query_definition.limit != null && state.query_definition.limit > 0) {
    params.set("query_limit", String(state.query_definition.limit));
  }

  state.query_definition.groups.forEach((group, groupIndex) => {
    params.set(`groups[${groupIndex}][match]`, group.match);
    group.rules.forEach((rule, ruleIndex) => {
      params.set(`groups[${groupIndex}][rules][${ruleIndex}][field]`, rule.field);
      params.set(`groups[${groupIndex}][rules][${ruleIndex}][op]`, rule.op);
      if (Array.isArray(rule.value)) {
        rule.value.forEach((entry, valueIndex) => {
          params.set(
            `groups[${groupIndex}][rules][${ruleIndex}][value][${valueIndex}]`,
            String(entry),
          );
        });
      } else {
        params.set(`groups[${groupIndex}][rules][${ruleIndex}][value]`, String(rule.value));
      }
    });
  });

  return params;
}

function parseCatalogSource(value: string | null): CatalogSource {
  switch (value) {
    case "section":
    case "library_collection":
    case "user_collection":
    case "favorites":
    case "watchlist":
    case "history":
    case "person":
      return value;
    default:
      return "query";
  }
}

function readString(value: string | null): string | undefined {
  const normalized = value?.trim();
  return normalized ? normalized : undefined;
}

function readPersonId(value: string | null): string | undefined {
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

function parseCatalogGroups(searchParams: URLSearchParams): QueryGroup[] {
  const groups = new Map<number, GroupBuilder>();

  searchParams.forEach((rawValue, key) => {
    const groupMatch = key.match(GROUP_MATCH_PATTERN);
    if (groupMatch) {
      const groupIndex = Number(groupMatch[1]);
      const group = ensureGroup(groups, groupIndex);
      group.match = rawValue === "any" ? "any" : "all";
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

/**
 * Whether the catalog has nothing to list yet, so it opens on the search page.
 * A query with a library or filters (a studio, a genre) lists its matches
 * without search text.
 */
export function isCatalogSearchLanding(state: ReturnType<typeof parseCatalogSearchParams>) {
  return (
    state.source === "query" &&
    !state.q &&
    !state.library_id &&
    state.query_definition.groups.length === 0
  );
}
