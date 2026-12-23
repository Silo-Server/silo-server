import type { PersonalizedSorts } from "@/lib/querySortOptions";
import type { Ref } from "react";
import { Loader2, SlidersHorizontal } from "lucide-react";

import type { GuidedFormState } from "@/components/collections/CollectionGuidedRulesEditor";
import { Badge } from "@/components/ui/badge";
import { Button } from "@/components/ui/button";
import {
  Select,
  SelectContent,
  SelectItem,
  SelectTrigger,
  SelectValue,
} from "@/components/ui/select";
import { getCollectionSortOptions } from "@/components/collections/collectionBuilderFields";
import { useShownRatingSources } from "@/hooks/queries/ratingsCapability";
import { numberText, useT, type MessageKey } from "@/i18n";
import {
  getDefaultQuerySortOrder,
  getQuerySortOptions,
  normalizeQuerySortForScope,
  querySortScopeForMediaScope,
  type QuerySortRelevanceScope,
} from "@/lib/querySortOptions";

interface CatalogFilterBarProps {
  state: GuidedFormState;
  onUpdate: (patch: Partial<GuidedFormState>) => void;
  activeFilterCount: number;
  onOpenFilters: () => void;
  /** The Filters button, so the sheet can return focus to it on close. */
  filtersButtonRef?: Ref<HTMLButtonElement>;
  showMediaScopeSelector?: boolean;
  allowPersonalizedSorts?: PersonalizedSorts;
  sortRelevanceScope?: QuerySortRelevanceScope;
  resultCountLabel?: string;
  resultCountLoading?: boolean;
  sourceOrderLabel?: string;
  collectionDefaultSort?: CollectionDefaultSort;
  allowEpisodeMediaScope?: boolean;
}

/** The sort menu's Default choice on a collection page. */
export interface CollectionDefaultSort {
  /** The collection's sort_config, which names the default; absent while unknown. */
  sortConfig?: Record<string, unknown>;
  onSelect: () => void;
}

export const CATALOG_SOURCE_ORDER_SORT_FIELD = "__source_order";
// An action, never the selected value: the menu keeps showing the sort applied.
const COLLECTION_DEFAULT_SORT = "__collection_default";

const CATALOG_MEDIA_SCOPE_OPTIONS = [
  { value: "all", label: "web.catalog.mediaType.allMedia" },
  { value: "video", label: "web.catalog.mediaType.moviesAndSeries" },
  { value: "movie", label: "web.catalog.mediaType.movies" },
  { value: "series", label: "web.catalog.mediaType.series" },
  { value: "episode", label: "web.catalog.mediaType.episodes" },
  { value: "audiobook", label: "web.catalog.mediaType.audiobooks" },
  { value: "ebook", label: "web.catalog.mediaType.ebooks" },
  { value: "manga", label: "web.catalog.mediaType.manga" },
] as const satisfies ReadonlyArray<{ value: string; label: MessageKey }>;

export default function CatalogFilterBar({
  state,
  onUpdate,
  activeFilterCount,
  onOpenFilters,
  filtersButtonRef,
  showMediaScopeSelector = true,
  allowPersonalizedSorts = false,
  sortRelevanceScope,
  resultCountLabel,
  resultCountLoading = false,
  sourceOrderLabel,
  collectionDefaultSort,
  allowEpisodeMediaScope = true,
}: CatalogFilterBarProps) {
  const t = useT();
  const shownRatingSources = useShownRatingSources();
  const sortOptions = getCollectionSortOptions(
    allowPersonalizedSorts,
    sortRelevanceScope,
    shownRatingSources,
  );
  const mediaScopeOptions = allowEpisodeMediaScope
    ? CATALOG_MEDIA_SCOPE_OPTIONS
    : CATALOG_MEDIA_SCOPE_OPTIONS.filter((option) => option.value !== "episode");
  const usesSourceOrder = Boolean(
    sourceOrderLabel && state.sortField === CATALOG_SOURCE_ORDER_SORT_FIELD,
  );
  const selectedSort = usesSourceOrder
    ? { field: CATALOG_SOURCE_ORDER_SORT_FIELD, order: state.sortOrder }
    : normalizeQuerySortForScope(
        { field: state.sortField, order: state.sortOrder },
        {
          includePersonalized: allowPersonalizedSorts,
          relevanceScope: sortRelevanceScope,
          shownRatingSources,
        },
      );

  // A default this menu doesn't offer (none set, or a rating the server hides)
  // leaves the collection in its own order.
  const defaultSortConfig = collectionDefaultSort?.sortConfig;
  const defaultSortName =
    defaultSortConfig &&
    (sortOptions.find((option) => option.value === defaultSortConfig.field)?.label ??
      sourceOrderLabel);

  return (
    <div data-nav-group="toolbar" className="flex flex-wrap items-center gap-3">
      {showMediaScopeSelector ? (
        <Select
          value={state.mediaScope}
          onValueChange={(v) => {
            if (usesSourceOrder) {
              onUpdate({ mediaScope: v as GuidedFormState["mediaScope"] });
              return;
            }
            const nextSort = normalizeQuerySortForScope(
              { field: state.sortField, order: state.sortOrder },
              {
                includePersonalized: allowPersonalizedSorts,
                relevanceScope: querySortScopeForMediaScope(v),
              },
            );
            onUpdate({
              mediaScope: v as GuidedFormState["mediaScope"],
              sortField: nextSort.field,
              sortOrder: nextSort.order,
            });
          }}
        >
          <SelectTrigger>
            <SelectValue />
          </SelectTrigger>
          <SelectContent>
            {mediaScopeOptions.map((option) => (
              <SelectItem key={option.value} value={option.value}>
                {t(option.label)}
              </SelectItem>
            ))}
          </SelectContent>
        </Select>
      ) : null}

      {/* Sort By */}
      <Select
        value={selectedSort.field}
        onValueChange={(v) => {
          if (v === COLLECTION_DEFAULT_SORT) {
            collectionDefaultSort?.onSelect();
            return;
          }
          if (v === CATALOG_SOURCE_ORDER_SORT_FIELD) {
            onUpdate({ sortField: CATALOG_SOURCE_ORDER_SORT_FIELD });
            return;
          }
          const sortOption = getQuerySortOptions({
            includePersonalized: allowPersonalizedSorts,
          }).find((opt) => opt.value === v);
          const patch: Partial<GuidedFormState> = {
            sortField: v,
            sortOrder: getDefaultQuerySortOrder(v),
          };
          if (showMediaScopeSelector && sortOption && allowEpisodeMediaScope) {
            const scopeTypes: Array<Exclude<QuerySortRelevanceScope, "all">> | null =
              state.mediaScope === "all"
                ? null
                : state.mediaScope === "video"
                  ? ["movie", "series"]
                  : // Manga has no dedicated sort scope; it reuses the ebook
                    // sort universe (its chapters are ebook items).
                    state.mediaScope === "manga"
                    ? ["ebook"]
                    : [state.mediaScope];
            const currentApplicable =
              !scopeTypes ||
              scopeTypes.some((scope) => sortOption.applicableMediaScopes.includes(scope));
            if (
              sortOption.preferredMediaScope &&
              state.mediaScope !== sortOption.preferredMediaScope
            ) {
              patch.mediaScope = sortOption.preferredMediaScope as GuidedFormState["mediaScope"];
            } else if (!currentApplicable) {
              patch.mediaScope = sortOption
                .applicableMediaScopes[0] as GuidedFormState["mediaScope"];
            }
          }
          onUpdate(patch);
        }}
      >
        <SelectTrigger>
          <SelectValue />
        </SelectTrigger>
        <SelectContent>
          {collectionDefaultSort ? (
            <SelectItem value={COLLECTION_DEFAULT_SORT}>
              {defaultSortName
                ? t("web.catalog.sort.defaultNamed", { sort: defaultSortName })
                : t("web.catalog.sort.default")}
            </SelectItem>
          ) : null}
          {sourceOrderLabel ? (
            <SelectItem value={CATALOG_SOURCE_ORDER_SORT_FIELD}>{sourceOrderLabel}</SelectItem>
          ) : null}
          {sortOptions.map((opt) => (
            <SelectItem key={opt.value} value={opt.value}>
              {opt.label}
            </SelectItem>
          ))}
        </SelectContent>
      </Select>

      {/* Order */}
      {usesSourceOrder ? null : (
        <Select
          value={state.sortOrder}
          onValueChange={(v) => onUpdate({ sortOrder: v as "asc" | "desc" })}
        >
          <SelectTrigger>
            <SelectValue />
          </SelectTrigger>
          <SelectContent>
            <SelectItem value="desc">{t("web.catalog.sort.descending")}</SelectItem>
            <SelectItem value="asc">{t("web.catalog.sort.ascending")}</SelectItem>
          </SelectContent>
        </Select>
      )}

      {/* Filters button */}
      <Button
        ref={filtersButtonRef}
        variant="outline"
        size="sm"
        onClick={onOpenFilters}
        className="gap-2"
      >
        <SlidersHorizontal className="h-4 w-4" />
        {t("web.catalog.filters.open")}
        {activeFilterCount > 0 && (
          <Badge variant="default" className="ms-1 px-1.5 py-0 text-[0.625rem]">
            {numberText(activeFilterCount)}
          </Badge>
        )}
      </Button>
      {resultCountLoading ? (
        <Loader2
          className="text-muted-foreground size-4 animate-spin"
          aria-label={t("web.catalog.filters.loadingCount")}
        />
      ) : resultCountLabel ? (
        <span className="text-muted-foreground text-sm tabular-nums" aria-live="polite">
          {resultCountLabel}
        </span>
      ) : null}
    </div>
  );
}
