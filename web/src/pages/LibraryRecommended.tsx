import { buildLibraryCollectionCatalogHref } from "./catalogSearchParams";
import { useEffect, useMemo, useRef, useState } from "react";
import { useSectionTitle } from "@/lib/sectionTitle";
import { useQueryClient } from "@tanstack/react-query";
import { Link } from "react-router";
import { LayoutDashboard } from "lucide-react";
import type { BookFormat, HomeSectionItemsResponse, ResolvedSection } from "@/api/types";
import { useBooksHome } from "@/hooks/queries/booksHome";
import { useLibraryHasItems } from "@/hooks/queries/catalog";
import { useLibraryCollectionItems } from "@/hooks/queries/libraryCollections";
import { fetchLibrarySectionItems, useLibraryLayout } from "@/hooks/queries/sections";
import { useSidebarPins } from "@/hooks/queries/sidebarPins";
import { usePinLabel } from "@/hooks/queries/pinLabels";
import MediaCarousel from "@/components/MediaCarousel";
import ItemCard from "@/components/ItemCard";
import { useOverlayPrefs } from "@/hooks/useOverlayPrefs";
import HeroBanner from "@/components/HeroBanner";
import LibraryEmptyState from "@/components/LibraryEmptyState";
import NoMatchingItems from "@/components/NoMatchingItems";
import { loadErrorDescription } from "@/components/loadErrorDescription";
import PageUnavailable from "@/components/PageUnavailable";
import RefreshFailedNotice from "@/components/RefreshFailedNotice";
import SectionRow from "@/components/SectionRow";
import { Skeleton } from "@/components/ui/skeleton";
import { isBooksPageKind } from "@/lib/bookFormats";
import { HERO_BANNER_SIZE_TALL } from "@/lib/design-system";
import { cn } from "@/lib/utils";
import { sectionKeys } from "@/hooks/queries/keys";
import { planNextHomeSectionBatch } from "./homeSectionQueue";
import { buildHomeSectionViewModel, type HomeSectionSlot } from "./homeSectionState";
import BooksHome from "./booksHome/BooksHome";
import { collectCachedHomeSections } from "./homeSectionCache";
import { useDedupedSections } from "./sectionDedupe";
import { useUICustomization } from "@/hooks/useUICustomization";
import { carouselCardWidthClasses } from "@/lib/uiCustomization";
import { useHoldCatalogRefreshWhile, useSectionRefreshSignal } from "./homeSurfaceRefresh";
import { useIsActingAdmin } from "@/hooks/useIsActingAdmin";
import { useT, type Translate } from "@/i18n";

interface LibraryRecommendedProps {
  libraryId: number;
  /** The library's libraryPageKind ("movies", "series", "books", ...); drives the hero style. */
  libraryType?: string;
  /** The one format that the page of a books library shows, or both. */
  bookFormat?: BookFormat;
  onShowAllFormats?: () => void;
  /**
   * Reports whether the page is currently rendering a hero banner (i.e. a
   * featured section resolved with items). Parent uses this to decide whether
   * to apply transparent-overlay styling to the sticky marquee header.
   */
  onHeroStateChange?: (hasRenderedHero: boolean) => void;
}

/** The rows of a books library whose books its BooksHome shows. */
const BOOKS_HOME_SECTIONS: ReadonlySet<string> = new Set(["continue_watching", "next_in_series"]);

const SECTION_STALE_TIME = 5 * 60 * 1000;
const MAX_CONCURRENT_SECTION_REQUESTS = 4;

export default function LibraryRecommended({
  libraryId,
  libraryType = "",
  bookFormat,
  onShowAllFormats,
  onHeroStateChange,
}: LibraryRecommendedProps) {
  const t = useT();
  const queryClient = useQueryClient();
  const {
    data,
    isLoading,
    isError,
    error,
    refetch,
    isFetching: layoutFetching,
    // The library page owns this read and starts it on its own mount (see
    // LibraryPage). A failure that landed while the page waited for its saved
    // state is shown as it is, rather than starting a second deadline here.
  } = useLibraryLayout(libraryId, { retryOnMount: false });
  const { data: sectionRefreshSignal = 0 } = useSectionRefreshSignal();
  const sectionTitle = useSectionTitle();
  const [loadedSections, setLoadedSections] = useState<Map<string, ResolvedSection>>(new Map());
  const [failedIds, setFailedIds] = useState<Set<string>>(new Set());
  const [inFlightIds, setInFlightIds] = useState<Set<string>>(new Set());
  const [completedIds, setCompletedIds] = useState<Set<string>>(new Set());
  // Every reset below starts a new load generation. A request only reports
  // back into the generation that started it.
  const loadGenerationRef = useRef(0);

  const isBooks = isBooksPageKind(libraryType);
  const booksHome = useBooksHome(libraryId, bookFormat, isBooks);
  const nextInSeries = data?.sections.find(({ section_type }) => section_type === "next_in_series");
  // A server without this read, or one that fails it, still has the rows that it replaces.
  const showsBooksRows = isBooks && booksHome.isError && !booksHome.data;
  const layout = useMemo(() => {
    const sections = data?.sections ?? [];
    if (!isBooks) return sections;
    // Books have no backdrops for the hero that a featured row would be.
    if (showsBooksRows) return sections.map((section) => ({ ...section, featured: false }));
    return sections.filter(({ section_type }) => !BOOKS_HOME_SECTIONS.has(section_type));
  }, [data?.sections, isBooks, showsBooksRows]);
  const layoutResetKey = layout
    .map(
      (section) =>
        `${section.id}:${section.section_type}:${section.title}:${section.featured ? "featured" : "row"}:${section.item_limit}:${section.is_custom ? "custom" : "default"}:${section.customized ? "customized" : "clean"}`,
    )
    .join("|");

  useEffect(() => {
    const activeIds = layout.map((section) => section.id);
    setLoadedSections(
      collectCachedHomeSections(layout, (sectionId) =>
        queryClient.getQueryData<HomeSectionItemsResponse>(
          sectionKeys.libraryItems(libraryId, sectionId, bookFormat),
        ),
      ),
    );
    setFailedIds(new Set());
    setInFlightIds(new Set());
    setCompletedIds(new Set());

    return () => {
      // Cancelling settles each in-flight request with its pre-fetch data, or
      // a CancelledError when there was none. Neither answers the next
      // generation, which re-requests these sections itself.
      loadGenerationRef.current += 1;
      activeIds.forEach((sectionId) => {
        void queryClient.cancelQueries({
          queryKey: sectionKeys.libraryItems(libraryId, sectionId, bookFormat),
        });
      });
    };
  }, [bookFormat, libraryId, layout, layoutResetKey, queryClient, sectionRefreshSignal]);

  useEffect(() => {
    if (layout.length === 0) return;

    const nextIds = planNextHomeSectionBatch({
      layout,
      loadedIds: completedIds,
      inFlightIds,
      maxConcurrentRequests: MAX_CONCURRENT_SECTION_REQUESTS,
    });

    if (nextIds.length === 0) return;

    const generation = loadGenerationRef.current;
    setInFlightIds((prev) => {
      const next = new Set(prev);
      nextIds.forEach((id) => next.add(id));
      return next;
    });

    nextIds.forEach((sectionId) => {
      const featured = layout.some((section) => section.id === sectionId && section.featured);
      void queryClient
        .fetchQuery<HomeSectionItemsResponse>({
          queryKey: sectionKeys.libraryItems(libraryId, sectionId, bookFormat),
          queryFn: ({ signal }) =>
            fetchLibrarySectionItems(libraryId, sectionId, {
              signal,
              featured,
              books: isBooks,
              format: bookFormat,
            }),
          staleTime: SECTION_STALE_TIME,
        })
        .then((response) => {
          if (loadGenerationRef.current !== generation) return;

          setLoadedSections((prev) => {
            const next = new Map(prev);
            next.set(sectionId, response.section);
            return next;
          });
          setFailedIds((prev) => {
            if (!prev.has(sectionId)) return prev;
            const next = new Set(prev);
            next.delete(sectionId);
            return next;
          });
          setCompletedIds((prev) => {
            const next = new Set(prev);
            next.add(sectionId);
            return next;
          });
        })
        .catch(() => {
          if (loadGenerationRef.current !== generation) return;

          setFailedIds((prev) => {
            const next = new Set(prev);
            next.add(sectionId);
            return next;
          });
          setCompletedIds((prev) => {
            const next = new Set(prev);
            next.add(sectionId);
            return next;
          });
        })
        .finally(() => {
          if (loadGenerationRef.current !== generation) return;

          setInFlightIds((prev) => {
            if (!prev.has(sectionId)) return prev;
            const next = new Set(prev);
            next.delete(sectionId);
            return next;
          });
        });
    });
  }, [bookFormat, completedIds, inFlightIds, isBooks, layout, libraryId, queryClient]);
  useHoldCatalogRefreshWhile(isLoading || layout.some(({ id }) => !completedIds.has(id)));

  const visibleSections = useDedupedSections(layout, loadedSections);
  const viewModel = buildHomeSectionViewModel({
    layout,
    loadedSections: visibleSections,
    failedIds,
  });

  // Tell the parent whether a hero is actually rendered — i.e. a featured
  // section resolved with at least one item. Error and empty states are NOT
  // considered a rendered hero, so the marquee header can drop back to its
  // glass variant (which is legible on any theme).
  const hasRenderedHero =
    viewModel.hero?.state === "ready" && (viewModel.hero.section?.items.length ?? 0) > 0;
  useEffect(() => {
    onHeroStateChange?.(hasRenderedHero);
  }, [hasRenderedHero, onHeroStateChange]);

  // Every section resolving empty is not proof on its own (watch-state rows are
  // empty for a new viewer), so confirm the library holds nothing before
  // replacing the blank page with the empty-library state.
  const layoutUnavailable = isError && !data;
  const sectionsSettledEmpty =
    !isLoading &&
    !layoutUnavailable &&
    !(isBooks && (booksHome.isPending || booksHomeShows(booksHome.data))) &&
    (viewModel.hero === null || viewModel.hero.state === "empty") &&
    viewModel.rows.every((slot) => slot.state === "empty");
  const { data: libraryHasItems } = useLibraryHasItems(libraryId, {
    enabled: sectionsSettledEmpty,
  });

  // Refetches one section in place through the regular loader, keeping its
  // current items on screen; the Featured hero uses it while an on-view
  // translation runs.
  const refreshSection = (sectionId: string) => {
    void queryClient
      .invalidateQueries({
        queryKey: sectionKeys.libraryItems(libraryId, sectionId, bookFormat),
        refetchType: "none",
      })
      .then(() =>
        setCompletedIds((prev) => {
          if (!prev.has(sectionId)) return prev;
          const next = new Set(prev);
          next.delete(sectionId);
          return next;
        }),
      );
  };

  const retrySection = (sectionId: string) => {
    queryClient.removeQueries({
      queryKey: sectionKeys.libraryItems(libraryId, sectionId, bookFormat),
    });
    setFailedIds((prev) => {
      if (!prev.has(sectionId)) return prev;
      const next = new Set(prev);
      next.delete(sectionId);
      return next;
    });
    setCompletedIds((prev) => {
      if (!prev.has(sectionId)) return prev;
      const next = new Set(prev);
      next.delete(sectionId);
      return next;
    });
  };

  if (isLoading && layout.length === 0) {
    return null;
  }

  // Without a layout there are no sections to show, so a failed layout read
  // would otherwise leave the tab blank. A failed refetch keeps the cached one.
  if (layoutUnavailable) {
    return (
      <PageUnavailable
        title={t("web.library.recommended.loadFailed")}
        description={loadErrorDescription(error)}
        onRetry={() => void refetch()}
        retrying={layoutFetching}
      />
    );
  }

  if (sectionsSettledEmpty && libraryHasItems === false) {
    return (
      <div className="px-4 py-4 sm:px-6 sm:py-6 lg:px-10 xl:px-12">
        <LibraryEmptyState libraryId={libraryId} />
      </div>
    );
  }

  return (
    <div className="space-y-10 sm:space-y-12">
      {renderHeroSlot(t, viewModel.hero, retrySection, refreshSection, libraryId)}
      {booksHome.data ? (
        // Until the chosen format is there, the last one holds the place, and does nothing.
        <div
          inert={booksHome.isPlaceholderData}
          className={cn("transition-opacity", booksHome.isPlaceholderData && "opacity-40")}
        >
          <BooksHome
            home={booksHome.data}
            libraryId={libraryId}
            seriesTitle={nextInSeries ? sectionTitle(nextInSeries) : ""}
            format={bookFormat}
          />
        </div>
      ) : null}
      {isBooks && booksHome.isPending ? (
        <div className="px-4 pt-4 sm:px-6 lg:px-10 xl:px-12">
          <Skeleton className="h-96 w-full rounded-3xl" />
        </div>
      ) : null}
      {/* A layout refetch (after playback, a library change, a reconnect)
          failed: the cached layout stays, and the layout can be retried. */}
      {isError ? (
        <div className="px-4 sm:px-6 lg:px-10 xl:px-12">
          <RefreshFailedNotice
            message={t("web.library.recommended.refreshFailed")}
            error={error}
            onRetry={() => void refetch()}
            retrying={layoutFetching}
          />
        </div>
      ) : null}
      {bookFormat && sectionsSettledEmpty && libraryHasItems ? (
        <NoMatchingItems onClearFilters={onShowAllFormats} />
      ) : null}
      {layout.length === 0 && libraryHasItems ? (
        <div className="px-4 py-4 sm:px-6 sm:py-6 lg:px-10 xl:px-12">
          <NoSectionsState />
        </div>
      ) : null}
      {viewModel.rows.map((slot) => {
        if (slot.state === "empty") {
          return null;
        }
        if (slot.state === "ready" && slot.section) {
          return (
            <SectionRow
              key={slot.layout.id}
              section={slot.section}
              libraryId={libraryId}
              bookFormat={bookFormat}
              pinLabel={slot.layout.title}
            />
          );
        }
        if (slot.state === "error") {
          return (
            <SectionErrorRow
              key={slot.layout.id}
              title={sectionTitle(slot.layout)}
              onRetry={() => retrySection(slot.layout.id)}
            />
          );
        }
        return <SectionLoadingRow key={slot.layout.id} title={sectionTitle(slot.layout)} />;
      })}

      {/* Pinned Collections */}
      <PinnedCollections libraryId={libraryId} />
    </div>
  );
}

function booksHomeShows(home: ReturnType<typeof useBooksHome>["data"]): boolean {
  return (
    home !== undefined &&
    (home.suggested !== undefined ||
      home.inProgress.length + home.nextInSeries.length + home.watchlist.length > 0 ||
      home.finished.items.length > 0)
  );
}

function renderHeroSlot(
  t: Translate,
  hero: HomeSectionSlot | null,
  retrySection: (sectionId: string) => void,
  refreshSection: (sectionId: string) => void,
  libraryId: number,
) {
  if (!hero) return null;

  if (hero.state === "ready" && hero.section) {
    return (
      <HeroBanner
        items={hero.section.items}
        maxSlides={hero.layout.item_limit}
        heightClassName={HERO_BANNER_SIZE_TALL}
        bleed
        reserveHeaderSpace
        libraryId={libraryId}
        onRefreshItems={() => refreshSection(hero.layout.id)}
      />
    );
  }

  if (hero.state === "error") {
    return (
      <section className="px-4 pt-24 sm:px-6 lg:px-10 xl:px-12">
        <div className="surface-panel flex items-center justify-between rounded-[1.8rem] border-0 px-5 py-6">
          <p className="text-muted-foreground text-sm">{t("web.library.recommended.heroFailed")}</p>
          <button
            type="button"
            onClick={() => retrySection(hero.layout.id)}
            className="border-border hover:bg-muted/40 rounded-lg border px-4 py-2 text-sm font-medium"
          >
            {t("web.library.recommended.retrySection")}
          </button>
        </div>
      </section>
    );
  }

  if (hero.state === "empty") {
    return null;
  }

  return <Skeleton className={`w-full rounded-none ${HERO_BANNER_SIZE_TALL}`} />;
}

// The library has media but this page has no sections. Settings > Home Screen
// edits a library page once that library is picked as its scope.
function NoSectionsState() {
  const t = useT();
  const actingAdmin = useIsActingAdmin();

  return (
    <div className="surface-panel flex min-h-64 flex-col items-center justify-center gap-3 rounded-[1.8rem] border-0 px-6 py-10 text-center">
      <LayoutDashboard className="text-muted-foreground h-10 w-10" aria-hidden="true" />
      <div className="space-y-1">
        <p className="text-sm font-medium">{t("web.library.recommended.noSections")}</p>
        <p className="text-muted-foreground max-w-sm text-sm">
          {actingAdmin
            ? t("web.library.recommended.noSectionsAdmin")
            : t("web.library.recommended.noSectionsBody")}
        </p>
      </div>
      <div className="flex flex-wrap items-center justify-center gap-4">
        {actingAdmin ? (
          <Link to="/admin/sections" className="text-primary text-sm font-medium hover:underline">
            {t("web.library.recommended.manageSections")}
          </Link>
        ) : null}
        <Link
          to="/settings/home-screen"
          className="text-primary text-sm font-medium hover:underline"
        >
          {t("web.library.recommended.customize")}
        </Link>
      </div>
    </div>
  );
}

function SectionLoadingRow({ title }: { title: string }) {
  return (
    <MediaCarousel title={title} loading>
      {null}
    </MediaCarousel>
  );
}

function SectionErrorRow({ title, onRetry }: { title: string; onRetry: () => void }) {
  const t = useT();
  return (
    <section className="space-y-3 px-4 sm:px-6 lg:px-10 xl:px-12">
      <h2 className="text-foreground text-xl font-semibold tracking-tight">{title}</h2>
      <div className="surface-panel flex items-center justify-between rounded-[1.4rem] border-0 px-5 py-4">
        <p className="text-muted-foreground text-sm">
          {t("web.library.recommended.sectionFailed")}
        </p>
        <button
          type="button"
          onClick={onRetry}
          className="border-border hover:bg-muted/40 rounded-lg border px-4 py-2 text-sm font-medium"
        >
          {t("common.retry")}
        </button>
      </div>
    </section>
  );
}

function PinnedCollections({ libraryId }: { libraryId: number }) {
  const { pins } = useSidebarPins();
  const pinnedCollections = useMemo(
    () =>
      (pins[String(libraryId)] ?? []).flatMap((pin) =>
        pin.type === "collection" ? [{ ...pin, libraryId }] : [],
      ),
    [libraryId, pins],
  );
  // Named like the sidebar names the pin: by the collection's current title.
  const pinLabel = usePinLabel(pinnedCollections);

  return (
    <>
      {pinnedCollections.map((collection) => (
        <PinnedCollectionCarousel
          key={collection.id}
          libraryId={libraryId}
          collectionId={collection.id}
          name={pinLabel(collection)}
        />
      ))}
    </>
  );
}

function PinnedCollectionCarousel({
  libraryId,
  collectionId,
  name,
}: {
  libraryId: number;
  collectionId: string;
  name: string;
}) {
  const { data, isLoading } = useLibraryCollectionItems(libraryId, collectionId);
  const items = data?.items ?? [];
  const { prefs: overlayPrefs, quickActionMode } = useOverlayPrefs();
  const { cardPresentation } = useUICustomization();
  const posterWidthClasses = carouselCardWidthClasses(cardPresentation.poster_size);

  if (items.length === 0 && !isLoading && !data?.has_more) return null;

  return (
    <MediaCarousel
      title={name}
      titleHref={buildLibraryCollectionCatalogHref(collectionId, name, libraryId)}
      loading={isLoading}
    >
      {items.map((item) => (
        <div key={item.content_id} className={posterWidthClasses}>
          <ItemCard item={item} overlayPrefs={overlayPrefs} quickActionMode={quickActionMode} />
        </div>
      ))}
    </MediaCarousel>
  );
}
