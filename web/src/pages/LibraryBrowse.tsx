import { useCallback, useEffect, useRef, useState, type ReactNode } from "react";
import { BookOpen, Headphones, type LucideIcon } from "lucide-react";
import { RadioGroup } from "radix-ui";

import { normalizeQueryDefinition, type QueryDefinition } from "@/api/types";
import AudiobookGroupsView from "@/components/audiobooks/AudiobookGroupsView";
import CatalogFiltersPanel from "@/components/catalog/CatalogFiltersPanel";
import LetterBar from "@/components/catalog/LetterBar";
import { useLetterBarColumns } from "@/components/catalog/letterBarLayout";
import { letterAtIndex } from "@/components/catalog/letterIndex";
import ItemGrid, { type ItemGridHandle } from "@/components/ItemGrid";
import LibraryEmptyState from "@/components/LibraryEmptyState";
import { loadErrorDescription } from "@/components/loadErrorDescription";
import PageUnavailable from "@/components/PageUnavailable";
import RefreshFailedNotice from "@/components/RefreshFailedNotice";
import ScrollToTopButton from "@/components/ScrollToTopButton";
import {
  useCatalogCount,
  useCatalogLetters,
  useCatalogWindow,
  useLibraryHasItems,
} from "@/hooks/queries/catalog";
import { useCatalogVisibleRange } from "@/hooks/useCatalogVisibleRange";
import type { AudiobookGroupBy } from "@/hooks/queries/audiobookGroups";
import { useT, type MessageKey, type Translate } from "@/i18n";
import { formatLocale } from "@/lib/appLocale";
import { withoutNarratorRules } from "@/lib/narratorRules";
import { isBooksLibraryType } from "@/lib/bookFormats";
import { cn } from "@/lib/utils";
import { normalizeQuerySortForScope } from "@/lib/querySortOptions";
import type { CatalogSearchState } from "@/pages/catalogSearchParams";
import {
  Select,
  SelectContent,
  SelectItem,
  SelectTrigger,
  SelectValue,
} from "@/components/ui/select";
import {
  bookBrowseAxes,
  getLibrarySortRelevanceScope,
  isEbookLibraryType,
  libraryMediaScope,
  type BookBrowseAxis,
  type LibraryBrowseType,
} from "./libraryPageSearchParams";

interface LibraryBrowseProps {
  libraryId: number;
  libraryType: string;
  browseType: LibraryBrowseType;
  queryDefinition: QueryDefinition;
  onBrowseTypeChange: (
    browseType: LibraryBrowseType,
    nextQueryDefinition?: QueryDefinition,
  ) => void;
  onQueryDefinitionChange: (queryDefinition: QueryDefinition) => void;
}

const AXIS_LABELS: Record<BookBrowseAxis, MessageKey> = {
  books: "web.library.browse.axisBooks",
  series: "web.library.browse.axisSeries",
  authors: "web.library.browse.axisAuthors",
  narrators: "web.library.browse.axisNarrators",
};

const AXIS_GROUP_BY: Record<Exclude<BookBrowseAxis, "books">, AudiobookGroupBy> = {
  series: "series",
  authors: "author",
  narrators: "narrator",
};

const AXIS_FILTER_FIELD: Record<Exclude<BookBrowseAxis, "books">, string> = {
  series: "series",
  authors: "author",
  narrators: "narrator",
};

function BookAxisTabs({
  axes,
  value,
  onChange,
}: {
  axes: readonly BookBrowseAxis[];
  value: BookBrowseAxis;
  onChange: (axis: BookBrowseAxis) => void;
}) {
  const t = useT();
  return (
    <RadioGroup.Root
      value={value}
      onValueChange={(axis) => onChange(axis as BookBrowseAxis)}
      orientation="horizontal"
      aria-label={t("web.library.browse.axisLabel")}
      className="surface-panel inline-flex max-w-full items-center gap-1 overflow-x-auto rounded-full p-1 [scrollbar-width:none] [&::-webkit-scrollbar]:hidden"
    >
      {axes.map((axis) => {
        const isActive = axis === value;
        return (
          <RadioGroup.Item
            key={axis}
            value={axis}
            className={cn(
              "shrink-0 rounded-full px-3 py-1.5 text-sm font-medium transition-colors sm:px-4",
              isActive
                ? "bg-foreground/15 text-foreground"
                : "text-muted-foreground hover:text-foreground",
            )}
          >
            {t(AXIS_LABELS[axis])}
          </RadioGroup.Item>
        );
      })}
    </RadioGroup.Root>
  );
}

type BookFormatScope = "book" | "audiobook" | "ebook";

const FORMAT_OPTIONS: ReadonlyArray<{
  scope: BookFormatScope;
  label: MessageKey;
  icon?: LucideIcon;
}> = [
  { scope: "book", label: "web.catalog.mediaType.all" },
  { scope: "audiobook", label: "web.catalog.mediaType.audiobooks", icon: Headphones },
  { scope: "ebook", label: "web.catalog.mediaType.ebooks", icon: BookOpen },
];

/** The filter of a books library that holds both formats. */
function BookFormatFilter({
  value,
  onChange,
}: {
  value: BookFormatScope;
  onChange: (scope: BookFormatScope) => void;
}) {
  const t = useT();
  return (
    <RadioGroup.Root
      value={value}
      onValueChange={(scope) => onChange(scope as BookFormatScope)}
      orientation="horizontal"
      aria-label={t("web.library.browse.formatLabel")}
      className="surface-panel inline-flex max-w-full items-center gap-0.5 overflow-x-auto rounded-full p-1 [scrollbar-width:none] [&::-webkit-scrollbar]:hidden"
    >
      {FORMAT_OPTIONS.map(({ scope, label, icon: Icon }) => {
        const isActive = scope === value;
        return (
          <RadioGroup.Item
            key={scope}
            value={scope}
            className={cn(
              "flex shrink-0 items-center gap-1.5 rounded-full px-3 py-1.5 text-sm font-medium transition-colors sm:px-4",
              isActive
                ? "bg-primary text-primary-foreground"
                : "text-muted-foreground hover:text-foreground",
            )}
          >
            {Icon ? <Icon className="size-4 shrink-0" aria-hidden="true" /> : null}
            {t(label)}
          </RadioGroup.Item>
        );
      })}
    </RadioGroup.Root>
  );
}

type CountNoun = "movies" | "series" | "episodes" | "books" | "titles";

/** What the browse lists, for its count: the library's kind, narrowed by the type picker. */
function countNoun(
  libraryType: string,
  browseType: LibraryBrowseType,
  mediaScope?: string,
): CountNoun {
  if (libraryType === "series") {
    return browseType === "episode" ? "episodes" : "series";
  }
  if (libraryType === "movie" || libraryType === "movies") return "movies";
  if (bookBrowseAxes(libraryType).length > 0) return "books";
  switch (mediaScope) {
    case "movie":
      return "movies";
    case "series":
      return "series";
    case "episode":
      return "episodes";
    case "book":
    case "audiobook":
    case "ebook":
      return "books";
    default:
      return "titles";
  }
}

function countLabel(t: Translate, noun: CountNoun, count: number): string {
  const values = { count, shown: count.toLocaleString(formatLocale()) };
  switch (noun) {
    case "movies":
      return t("web.library.browse.countMovies", values);
    case "series":
      return t("web.library.browse.countSeries", values);
    case "episodes":
      return t("web.library.browse.countEpisodes", values);
    case "books":
      return t("web.library.browse.countBooks", values);
    case "titles":
      return t("web.catalog.page.titleCount", values);
  }
}

function NoMatchingItems({ onClearFilters }: { onClearFilters?: () => void }) {
  const t = useT();
  return (
    <div className="text-muted-foreground flex flex-col items-center gap-3 py-12 text-center">
      <p>{t("web.library.browse.noMatches")}</p>
      {onClearFilters ? (
        <button
          type="button"
          onClick={onClearFilters}
          className="text-primary text-sm font-medium hover:underline"
        >
          {t("web.library.browse.clearFilters")}
        </button>
      ) : null}
    </div>
  );
}

export default function LibraryBrowse({
  libraryId,
  libraryType,
  browseType,
  queryDefinition,
  onBrowseTypeChange,
  onQueryDefinitionChange,
}: LibraryBrowseProps) {
  const t = useT();
  const limit = 60;
  const sortRelevanceScope =
    browseType === "episode"
      ? "all"
      : getLibrarySortRelevanceScope(libraryType, queryDefinition.media_scope);
  const scopedQueryDefinition = normalizeQueryDefinition({
    ...queryDefinition,
    library_ids: [libraryId],
    media_scope:
      libraryType === "movie"
        ? libraryType
        : libraryMediaScope(libraryType, queryDefinition.media_scope),
    sort: normalizeQuerySortForScope(queryDefinition.sort, {
      includePersonalized: true,
      relevanceScope: sortRelevanceScope,
    }),
  });
  const showMediaScopeSelector = libraryType === "mixed";
  const filtersKey = JSON.stringify(scopedQueryDefinition);

  const [visibleRange, handleVisibleRangeChange] = useCatalogVisibleRange(filtersKey, limit);

  const bookAxes = bookBrowseAxes(libraryType);
  const bookAxis =
    bookAxes.length > 0 ? (bookAxes.find((axis) => axis === browseType) ?? "books") : null;
  const unfilteredScope = libraryMediaScope(libraryType, undefined);
  const isGroupedAxis = bookAxis != null && bookAxis !== "books";

  const state: CatalogSearchState = {
    source: "query",
    library_id: libraryId,
    type_override: libraryType === "series" ? browseType : undefined,
    query_definition: scopedQueryDefinition,
  };

  const catalogQuery = useCatalogWindow(state, {
    limit,
    includeTotal: false,
    visibleRange,
    enabled: !isGroupedAxis,
  });
  const totalItems = catalogQuery.data?.totalItems ?? 0;
  const pages = catalogQuery.data?.pages ?? new Map();
  // Title order gets an A–Z bar. The letter index carries each letter's list
  // position and the exact total, so the grid can size itself to the whole
  // result and a jump lands on the letter's first title without loading the
  // titles before it.
  // A capped result (query_limit) has no index: the letters count the whole
  // library.
  const titleOrdered =
    !isGroupedAxis &&
    scopedQueryDefinition.sort.field === "title" &&
    scopedQueryDefinition.limit === undefined;
  const lettersQuery = useCatalogLetters(state, { enabled: titleOrdered });
  const letterIndex = titleOrdered && totalItems > 0 ? lettersQuery.data : undefined;
  const showLetterBar = letterIndex !== undefined && letterIndex.total > 0;
  // The index's exact total replaces the pager's estimated runway. The index
  // and the pages are separate reads, so a scan between them can leave either
  // one a few titles behind; the larger count never hides a title the pages
  // return.
  const gridTotalItems = showLetterBar
    ? Math.max(letterIndex.total, catalogQuery.data?.knownItems ?? 0)
    : totalItems;
  const gridRef = useRef<ItemGridHandle>(null);
  // The last title in the top row: a jump scrolls the letter's first title
  // into that row, often after titles of the letter before it.
  const [topRowEnd, setTopRowEnd] = useState(0);
  const handleTopRowChange = useCallback((_first: number, last: number) => setTopRowEnd(last), []);
  // A letter near the end can't scroll to the top of the viewport, so the top
  // row still belongs to an earlier letter. Keep the chosen letter current
  // while the page stays scrolled to the bottom; any scroll away from it, by
  // hand or by the scroll-to-top button, hands back to the top row.
  const [jumpedLetter, setJumpedLetter] = useState<string>();
  useEffect(() => {
    if (!jumpedLetter) return;
    const releaseUnlessAtBottom = () => {
      const bottomGap =
        document.documentElement.scrollHeight - (window.scrollY + window.innerHeight);
      if (bottomGap > 2) setJumpedLetter(undefined);
    };
    window.addEventListener("scroll", releaseUnlessAtBottom, { passive: true });
    return () => window.removeEventListener("scroll", releaseUnlessAtBottom);
  }, [jumpedLetter]);
  // An empty result only says the current view matched nothing. Ask whether
  // the library holds anything at all before calling it empty, so an
  // over-filtered view keeps pointing at its filters.
  const browseCameBackEmpty =
    !isGroupedAxis &&
    !catalogQuery.isLoading &&
    !catalogQuery.isError &&
    !catalogQuery.isPaused &&
    totalItems === 0;
  // The bar holds its place from the first render of a title-ordered browse,
  // greyed until the index lands, so the grid doesn't reflow and the bar
  // doesn't pop in. It steps aside only when there is nothing to index or the
  // index can't be read at all.
  const lettersReadable = !(lettersQuery.isError && !lettersQuery.data);
  const reservesLetterBar = titleOrdered && !browseCameBackEmpty && lettersReadable;
  const letterBarColumns = useLetterBarColumns();
  // The count beside the filters, from the cheapest read that already knows
  // it: the letter index in title order, else a first page that holds the
  // whole result, else a count of its own, read only once the first page shows
  // there is more.
  const firstPageComplete = catalogQuery.data?.firstPageComplete;
  const lettersGiveCount = titleOrdered && lettersReadable;
  const countQuery = useCatalogCount(state, {
    enabled: !isGroupedAxis && !lettersGiveCount && firstPageComplete === false,
  });
  let resultCount: number | undefined;
  if (showLetterBar) {
    resultCount = gridTotalItems;
  } else if (firstPageComplete) {
    resultCount = catalogQuery.data.knownItems;
  } else if (!lettersGiveCount) {
    resultCount = countQuery.count;
  }
  const resultCountLabel = resultCount
    ? countLabel(t, countNoun(libraryType, browseType, queryDefinition.media_scope), resultCount)
    : undefined;
  const resultCountLoading =
    resultCount === undefined &&
    (catalogQuery.isLoading ||
      (lettersGiveCount && lettersQuery.isLoading && totalItems > 0) ||
      countQuery.isLoading);
  const libraryHasItemsQuery = useLibraryHasItems(libraryId, { enabled: browseCameBackEmpty });
  const isLoading =
    catalogQuery.isLoading || (browseCameBackEmpty && libraryHasItemsQuery.isLoading);
  const hasClearableFilters =
    queryDefinition.groups.length > 0 || scopedQueryDefinition.media_scope !== unfilteredScope;
  let emptyState: ReactNode;
  if (browseCameBackEmpty && libraryHasItemsQuery.data === false) {
    emptyState = <LibraryEmptyState libraryId={libraryId} />;
  } else if (browseCameBackEmpty && libraryHasItemsQuery.data === true) {
    emptyState = (
      <NoMatchingItems
        onClearFilters={
          hasClearableFilters
            ? () =>
                onQueryDefinitionChange({
                  ...queryDefinition,
                  library_ids: [],
                  media_scope: unfilteredScope,
                  match: "all",
                  groups: [],
                })
            : undefined
        }
      />
    );
  }
  // A failed refresh of the letter index keeps the bar on its cached
  // positions, which may now land a little off, so say so like a failed page.
  const lettersRefreshFailed = showLetterBar && lettersQuery.isRefetchError;
  const [retrying, setRetrying] = useState(false);
  const retryBrowse = () => {
    setRetrying(true);
    void Promise.all([
      catalogQuery.isError || catalogQuery.isPagePaused || !lettersRefreshFailed
        ? catalogQuery.refetch()
        : null,
      lettersRefreshFailed ? lettersQuery.refetch() : null,
    ]).finally(() => setRetrying(false));
  };
  // The first page carries the result window, so without it (or with only an
  // empty one) a failure leaves nothing to show: the browse failed outright
  // and must not read as an empty library. Neither must a first page paused
  // while the browser is offline; it loads by itself on reconnect. A failed
  // background refetch or a failed later page keeps the loaded grid and the
  // viewer's place in it.
  const browseFailed =
    catalogQuery.isPaused || (catalogQuery.isError && (!pages.has(0) || totalItems === 0));
  const browsePartlyFailed = (catalogQuery.isError || catalogQuery.isPagePaused) && !browseFailed;
  let refreshFailedMessage: string | undefined;
  if (browsePartlyFailed) {
    refreshFailedMessage = catalogQuery.sourceError
      ? t("web.library.browse.refreshFailed")
      : t("web.library.browse.someItemsFailed");
  } else if (lettersRefreshFailed) {
    refreshFailedMessage = t("web.library.browse.lettersRefreshFailed");
  }

  const besideLetterBar = reservesLetterBar
    ? letterBarColumns === 1
      ? "pe-6 sm:pe-9"
      : "pe-14"
    : undefined;

  if (isGroupedAxis) {
    const groupedAxis = bookAxis as Exclude<BookBrowseAxis, "books">;
    return (
      <div className="space-y-5 py-2 sm:space-y-6">
        <div key="axes">
          <BookAxisTabs
            axes={bookAxes}
            value={groupedAxis}
            onChange={(axis) => onBrowseTypeChange(axis)}
          />
        </div>
        <AudiobookGroupsView
          key={groupedAxis}
          libraryId={libraryId}
          groupBy={AXIS_GROUP_BY[groupedAxis]}
          hasAudiobooks={!isEbookLibraryType(libraryType)}
          onSelectGroup={(name) =>
            // Drop into the Books grid filtered to the selected group. The
            // group name round-trips through the matching filter field, which
            // the backend matches case-insensitively. A group counts books in
            // either format, so the grid shows both.
            onBrowseTypeChange("books", {
              ...queryDefinition,
              library_ids: [],
              media_scope: unfilteredScope,
              groups: [
                {
                  match: "all",
                  rules: [{ field: AXIS_FILTER_FIELD[groupedAxis], op: "is", value: name }],
                },
              ],
            })
          }
        />
        <ScrollToTopButton />
      </div>
    );
  }

  return (
    <div className="space-y-5 py-2 sm:space-y-6">
      {libraryType === "series" ? (
        <div className="flex flex-wrap items-center gap-3">
          <span className="text-muted-foreground text-sm font-medium">
            {t("web.library.browse.typeLabel")}
          </span>
          <Select
            value={browseType}
            onValueChange={(value) => onBrowseTypeChange(value as LibraryBrowseType)}
          >
            <SelectTrigger className="w-[180px]">
              <SelectValue />
            </SelectTrigger>
            <SelectContent>
              <SelectItem value="series">{t("web.catalog.mediaType.series")}</SelectItem>
              <SelectItem value="episode">{t("web.catalog.mediaType.episodes")}</SelectItem>
            </SelectContent>
          </Select>
        </div>
      ) : null}
      {bookAxis != null && (
        // The same key as above the groups, so that arrow keys keep their focus from tab to tab.
        <div key="axes" className={besideLetterBar}>
          <BookAxisTabs
            axes={bookAxes}
            value={bookAxis}
            onChange={(axis) => onBrowseTypeChange(axis)}
          />
        </div>
      )}
      <div className={bookAxis != null ? besideLetterBar : undefined}>
        <CatalogFiltersPanel
          state={state}
          onStateChange={(nextState) =>
            onQueryDefinitionChange({
              ...nextState.query_definition,
              library_ids: [],
            })
          }
          allowLibrarySelection={false}
          showMediaScopeSelector={showMediaScopeSelector}
          allowPersonalizedFilters
          allowPersonalizedSorts
          sortRelevanceScope={sortRelevanceScope}
          libraryType={libraryType}
          leading={
            isBooksLibraryType(libraryType) ? (
              <BookFormatFilter
                value={(scopedQueryDefinition.media_scope ?? "book") as BookFormatScope}
                onChange={(scope) =>
                  onQueryDefinitionChange({
                    ...queryDefinition,
                    media_scope: scope,
                    groups:
                      scope === "ebook"
                        ? withoutNarratorRules(queryDefinition.groups)
                        : queryDefinition.groups,
                  })
                }
              />
            ) : undefined
          }
          resultCountLabel={resultCountLabel}
          resultCountLoading={resultCountLoading}
        />
      </div>
      {refreshFailedMessage ? (
        <RefreshFailedNotice
          message={refreshFailedMessage}
          error={browsePartlyFailed ? catalogQuery.error : lettersQuery.error}
          onRetry={retryBrowse}
          sticky={browsePartlyFailed ? "library" : undefined}
          // Stay clear of the letter rail, as the grid below does; a stuck
          // notice would otherwise sit under it.
          className={
            reservesLetterBar ? (letterBarColumns === 1 ? "me-6 sm:me-9" : "me-14") : undefined
          }
          // A retry while offline pauses and settles only on reconnect, so the
          // button is busy only while a read really runs.
          retrying={retrying && (catalogQuery.isFetching || lettersQuery.isFetching)}
        />
      ) : null}
      {/* A failed browse is not an empty one: it must never reach the grid's
          empty state. */}
      {browseFailed ? (
        <PageUnavailable
          title={t("web.library.browse.loadFailed")}
          description={loadErrorDescription(catalogQuery.error)}
          onRetry={retryBrowse}
          // A retry while offline pauses and settles only on reconnect, so
          // keep the button usable until a fetch really runs.
          retrying={retrying && catalogQuery.isFetching}
        />
      ) : (
        <div
          // The library header reserves the same 3.5rem for the two-column
          // rail at the end of its tab strip (app.css, .library-marquee-header).
          className={besideLetterBar}
        >
          <ItemGrid
            gridRef={gridRef}
            totalItems={gridTotalItems}
            // The letter index's total is exact.
            knownItems={showLetterBar ? gridTotalItems : catalogQuery.data?.knownItems}
            pages={pages}
            pageSize={limit}
            libraryId={libraryId}
            loading={isLoading}
            onVisibleRangeChange={handleVisibleRangeChange}
            onTopRowChange={showLetterBar ? handleTopRowChange : undefined}
            stickyInsetKey={browsePartlyFailed}
            sortField={scopedQueryDefinition.sort.field}
            emptyState={emptyState}
          />
        </div>
      )}
      {reservesLetterBar && !browseFailed ? (
        <LetterBar
          letters={showLetterBar ? letterIndex.letters : undefined}
          activeLetter={
            showLetterBar ? (jumpedLetter ?? letterAtIndex(letterIndex.runs, topRowEnd)) : undefined
          }
          onJump={(letter) => {
            setJumpedLetter(letter.letter);
            gridRef.current?.scrollToItem(letter.position);
          }}
          columns={letterBarColumns}
        />
      ) : null}
      <ScrollToTopButton />
    </div>
  );
}
