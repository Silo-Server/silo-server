/* eslint-disable react-hooks/set-state-in-effect -- section state resets when the layout or cache changes, and the reveal gates follow sidebar transitions */
import { memo, startTransition, useCallback, useEffect, useMemo, useRef, useState } from "react";
import { useSectionTitle } from "@/lib/sectionTitle";
import { useT, type Translate } from "@/i18n";
import { isCancelledError, useQueryClient, type QueryClient } from "@tanstack/react-query";
import { Link } from "react-router";
import { LayoutDashboard } from "lucide-react";
import { SeasonalWrapped } from "@/components/wrapped/SeasonalWrapped";
import HeroBanner from "@/components/HeroBanner";
import { loadErrorDescription } from "@/components/loadErrorDescription";
import SectionRow from "@/components/SectionRow";
import { Skeleton } from "@/components/ui/skeleton";
import type { HomeSectionItemsResponse, ResolvedSection, ResolvedSectionLayout } from "@/api/types";
import { useDocumentTitle } from "@/hooks/useDocumentTitle";
import { HERO_BANNER_SIZE } from "@/lib/design-system";
import { sectionKeys } from "@/hooks/queries/keys";
import {
  fetchHomeSectionItems,
  HOME_SECTION_GC_TIME,
  HOME_SECTION_STALE_TIME,
  useHomeLayout,
} from "@/hooks/queries/sections";
import { completeHomeRow, homeRowItemLimit, homeRowShownCount } from "@/hooks/queries/homeRowLimit";
import { planNextHomeSectionBatch } from "./homeSectionQueue";
import { buildHomeSectionViewModel, type HomeSectionSlot } from "./homeSectionState";
import { collectCachedHomeSections } from "./homeSectionCache";
import { useDedupedSections } from "./sectionDedupe";
import { useHoldCatalogRefreshWhile, useSectionRefreshSignal } from "./homeSurfaceRefresh";
import { useUICustomization } from "@/hooks/useUICustomization";
import {
  carouselCardWidthClasses,
  WIDE_CAROUSEL_CARD_WIDTH_CLASSES,
  type PosterSize,
} from "@/lib/uiCustomization";
import { visibleCarouselSlideCount } from "@/lib/carouselWindow";
import { sectionRowHeight, sectionRowShape } from "@/lib/sectionRowShape";
import { titledWithItems } from "@/lib/sectionTypes";
import { isFirefoxEngine, isWebKitEngine } from "@/hooks/useImmediateSidebarCollapse";
import { prefersReducedMotion } from "@/hooks/usePrefersReducedMotion";
import { SIDEBAR_DETAILS_REVEAL_DEADLINE_MS } from "@/components/sidebarItemNavigation";
import { prefetchRoutes, type RouteChunkImport } from "@/lib/routeChunkPrefetch";
import { markCriticalContentLoaded, useCriticalContentLoaded } from "@/lib/startupPriority";
import { HomeOnNowPlace } from "@/components/tv/HomeOnNowPlace";
import { useHomeOnNowRows } from "@/hooks/useHomeOnNowRows";
import { withOnNowRows } from "@/lib/homeRows/onNowRows";
import { homeBannerHint, storage } from "@/utils/storage";

const MAX_CONCURRENT_SECTION_REQUESTS = 5;
const EAGER_HOME_ROW_COUNT = 2;
const HOME_ROW_RENDER_MARGIN = "100% 0px";
const HOME_ROW_RESTORE_DELAY_MS = 360;
const HOME_ROW_RESTORE_STAGGER_MS = 70;
const HOME_ROW_RESTORE_MAX_DELAY_MS = 900;
const DESKTOP_SIDEBAR_QUERY = "(min-width: 64rem)";

export default function Home({
  routesToPrefetch,
}: {
  routesToPrefetch?: readonly RouteChunkImport[];
}) {
  const queryClient = useQueryClient();
  const { data, isLoading, isFetching, isError, error, refetch } = useHomeLayout();
  const { data: homeRefreshSignal = 0 } = useSectionRefreshSignal();
  const { cardPresentation } = useUICustomization();
  const sectionTitle = useSectionTitle();
  const t = useT();
  const { items: onNowItems, isPending: onNowPending } = useHomeOnNowRows();
  const [rowRestorationReady, setRowRestorationReady] = useState(
    () => !shouldWaitForSidebarReturn(),
  );

  useDocumentTitle(t("web.home.page.title"));

  const layout = useMemo(() => data?.sections ?? [], [data?.sections]);
  const layoutResetKey = layout
    .map(
      (section) =>
        `${section.id}:${section.section_type}:${section.title}:${section.featured ? "featured" : "row"}:${section.item_limit}:${section.is_custom ? "custom" : "default"}:${section.customized ? "customized" : "clean"}`,
    )
    .join("|");
  const cacheResetKey = `${homeRefreshSignal}:${layoutResetKey}`;
  const [initialCachedSections] = useState(() => readCachedHomeSections(queryClient, layout));
  // DeferredHomeSection delays cached rows only while the sidebar reopens
  // after a title's details. Rows loaded by the profile picker draw at once.
  const [sidebarReturning] = useState(sidebarVisuallyCollapsed);
  const cacheResetKeyRef = useRef(cacheResetKey);

  const [loadedSections, setLoadedSections] = useState(initialCachedSections);
  const [failedIds, setFailedIds] = useState<Set<string>>(new Set());
  const [inFlightIds, setInFlightIds] = useState<Set<string>>(new Set());
  const [completedIds, setCompletedIds] = useState<Set<string>>(() =>
    freshCachedHomeSectionIds(queryClient, layout),
  );
  // Rows that loaded the rest of their cards, in the order they did, each with
  // how many cards it showed before (see dropCrossSectionDuplicates). Cached
  // rows bring theirs back, so a return to Home filters as it did before.
  const [shownCounts, setShownCounts] = useState<ReadonlyMap<string, number>>(() =>
    cachedShownCounts(queryClient, layout),
  );
  // Rows the layout brought are cached by the time it arrives. Read them, with
  // the cards each showed, in the render that first draws the layout, not in
  // the effect below, which runs after the browser may have painted those
  // rows as loading and then removed the empty ones, moving every row below.
  const [readCacheFor, setReadCacheFor] = useState(cacheResetKey);
  if (readCacheFor !== cacheResetKey) {
    setReadCacheFor(cacheResetKey);
    const cachedSections = readCachedHomeSections(queryClient, layout);
    setLoadedSections((current) =>
      mapsHaveSameEntries(current, cachedSections) ? current : cachedSections,
    );
    const cachedCounts = cachedShownCounts(queryClient, layout);
    setShownCounts((current) => {
      let next = current;
      for (const [sectionId, shown] of cachedCounts) next = withShownCount(next, sectionId, shown);
      return next;
    });
  }
  // Every reset below starts a new load generation. A request only reports
  // back into the generation that started it.
  const loadGenerationRef = useRef(0);

  useEffect(() => {
    if (rowRestorationReady) return;
    const stage = document.querySelector<HTMLElement>(".sidebar-main-stage");
    if (!stage) {
      setRowRestorationReady(true);
      return;
    }

    let revealed = false;
    const reveal = (event?: Event) => {
      if (revealed) return;
      if (
        event instanceof TransitionEvent &&
        (event.target !== stage || event.propertyName !== "transform")
      ) {
        return;
      }
      revealed = true;
      stage.removeEventListener("transitionend", reveal);
      stage.removeEventListener("transitioncancel", reveal);
      window.clearTimeout(deadline);
      startTransition(() => setRowRestorationReady(true));
    };

    stage.addEventListener("transitionend", reveal);
    stage.addEventListener("transitioncancel", reveal);
    const deadline = window.setTimeout(reveal, SIDEBAR_DETAILS_REVEAL_DEADLINE_MS);
    return () => {
      revealed = true;
      stage.removeEventListener("transitionend", reveal);
      stage.removeEventListener("transitioncancel", reveal);
      window.clearTimeout(deadline);
    };
  }, [rowRestorationReady]);

  useEffect(() => {
    const activeIds = layout.map((section) => section.id);
    const cachedSections = readCachedHomeSections(queryClient, layout);
    const cacheReset = cacheResetKeyRef.current !== cacheResetKey;
    cacheResetKeyRef.current = cacheResetKey;
    setLoadedSections((current) =>
      mapsHaveSameEntries(current, cachedSections) ? current : cachedSections,
    );
    const cachedCounts = cachedShownCounts(queryClient, layout);
    setShownCounts((current) => {
      let next = current;
      for (const [sectionId, shown] of cachedCounts) next = withShownCount(next, sectionId, shown);
      return next;
    });
    setFailedIds((current) => (current.size === 0 ? current : new Set()));
    setInFlightIds((current) => (current.size === 0 ? current : new Set()));
    const nextCompletedIds = cacheReset
      ? new Set<string>()
      : freshCachedHomeSectionIds(queryClient, layout);
    setCompletedIds((current) =>
      setsHaveSameEntries(current, nextCompletedIds) ? current : nextCompletedIds,
    );

    return () => {
      // Cancelling settles each in-flight request with the data last written
      // to the cache, which keeps an edit made while it ran (a dismissal), or
      // a CancelledError when there was none. Neither answers the next
      // generation, which re-requests these sections itself.
      loadGenerationRef.current += 1;
      activeIds.forEach((sectionId) => {
        void queryClient.cancelQueries({ queryKey: sectionKeys.homeItems(sectionId) });
      });
    };
  }, [cacheResetKey, layout, queryClient]);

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

    const featuredIds = new Set(
      layout.filter((section) => section.featured).map((section) => section.id),
    );
    nextIds.forEach((sectionId) => {
      const queryKey = sectionKeys.homeItems(sectionId);
      const featured = featuredIds.has(sectionId);
      void queryClient
        .fetchQuery<HomeSectionItemsResponse>({
          queryKey,
          queryFn: async ({ signal }) => {
            const cached = queryClient.getQueryData<HomeSectionItemsResponse>(queryKey);
            const response = await fetchHomeSectionItems(sectionId, {
              signal,
              featured,
              itemLimit: homeRowItemLimit(featured, cached),
            });
            // A row the viewer extended comes back whole; the duplicate
            // filter keeps comparing the cards it showed before.
            return cached?.shown === undefined || response.partial
              ? response
              : { ...response, shown: cached.shown, shownAt: cached.shownAt };
          },
          staleTime: HOME_SECTION_STALE_TIME,
          gcTime: HOME_SECTION_GC_TIME,
        })
        .then((response) => {
          if (loadGenerationRef.current !== generation) return;

          setLoadedSections((prev) => {
            const next = new Map(prev);
            next.set(sectionId, response.section);
            return next;
          });
          const shown = homeRowShownCount(featured, response);
          setShownCounts((prev) => withShownCount(prev, sectionId, shown));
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
        .catch((error: unknown) => {
          if (loadGenerationRef.current !== generation || isCancelledError(error)) return;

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
  }, [completedIds, inFlightIds, layout, queryClient]);
  const rowsSettled = layout.every(({ id }) => completedIds.has(id));
  useHoldCatalogRefreshWhile(isLoading || !rowsSettled);

  // An idle callback can run while the browser is waiting for rows. A single
  // route import can then fill every HTTP/1.1 connection with its dependencies.
  // On Now rows read as they approach the viewport, so a Home with some leaves
  // the admin downloads and the route chunks to the startup deadline. Each
  // chunk still waits for the reads in flight.
  const initialRowsSettled =
    data !== undefined && !isFetching && rowsSettled && !onNowPending && onNowItems.length === 0;
  const startupOver = useCriticalContentLoaded("rows-settled");
  const canPrefetch =
    startupOver &&
    !isFetching &&
    rowsSettled &&
    (layout.length > 0 || onNowItems.length > 0) &&
    !isError;
  useEffect(() => {
    if (!canPrefetch || !routesToPrefetch) return;
    // A lazy destination can keep Home mounted after the URL has changed.
    return prefetchRoutes(routesToPrefetch, queryClient, () => window.location.pathname === "/");
  }, [canPrefetch, queryClient, routesToPrefetch]);

  const visibleSections = useDedupedSections(layout, loadedSections, shownCounts);

  const viewModel = buildHomeSectionViewModel({
    layout,
    loadedSections: visibleSections,
    failedIds,
  });

  // An empty row or a row below the fold can finish before the first cards.
  // Only the rows that render eagerly can release background reads early.
  const hasFirstContent =
    isError ||
    viewModel.hero?.state === "ready" ||
    viewModel.rows
      .filter((row) => row.state !== "empty")
      .slice(0, EAGER_HOME_ROW_COUNT)
      .some((row) => row.state === "ready") ||
    (data !== undefined && rowsSettled);
  useEffect(() => {
    if (isError || initialRowsSettled) markCriticalContentLoaded("rows-settled");
    else if (hasFirstContent) markCriticalContentLoaded();
  }, [hasFirstContent, initialRowsSettled, isError]);

  // Refetches one section in place through the regular loader, keeping its
  // current items on screen; the Featured hero uses it while an on-view
  // translation runs.
  const refreshSection = (sectionId: string) => {
    void queryClient
      .invalidateQueries({ queryKey: sectionKeys.homeItems(sectionId), refetchType: "none" })
      .then(() =>
        setCompletedIds((prev) => {
          if (!prev.has(sectionId)) return prev;
          const next = new Set(prev);
          next.delete(sectionId);
          return next;
        }),
      );
  };

  // Reads the whole of a row loaded in part, one the server said holds more
  // cards than it answered (see homeRowResponse), once its carousel nears the
  // last card, keeping the cards it shows in place. On failure the row keeps
  // what it has, and scrolling near its end again retries.
  const completingIdsRef = useRef(new Set<string>());
  const completeSection = useCallback(
    (sectionId: string) => {
      const queryKey = sectionKeys.homeItems(sectionId);
      const shown = queryClient.getQueryData<HomeSectionItemsResponse>(queryKey);
      if (!shown?.partial || completingIdsRef.current.has(sectionId)) return;
      completingIdsRef.current.add(sectionId);
      const generation = loadGenerationRef.current;
      void queryClient
        .fetchQuery<HomeSectionItemsResponse>({
          queryKey,
          queryFn: ({ signal }) =>
            fetchHomeSectionItems(sectionId, { signal }).then((whole) =>
              completeHomeRow(
                shown,
                whole,
                queryClient.getQueryData<HomeSectionItemsResponse>(queryKey) ?? shown,
              ),
            ),
          staleTime: 0,
          gcTime: HOME_SECTION_GC_TIME,
        })
        .then((response) => {
          if (loadGenerationRef.current !== generation) return;
          setLoadedSections((prev) => new Map(prev).set(sectionId, response.section));
          setShownCounts((prev) => withShownCount(prev, sectionId, response.shown));
        })
        .catch(() => undefined)
        .finally(() => completingIdsRef.current.delete(sectionId));
    },
    [queryClient],
  );

  // A row loaded in part that shows no cards, because the duplicate filter
  // took every one or the viewer dismissed them, is hidden and has no
  // carousel to report its end; it reads the rest at once, which may hold
  // cards to show. A row the server answered empty is never loaded in part.
  useEffect(() => {
    for (const [sectionId, section] of visibleSections) {
      if (section.items.length === 0) completeSection(sectionId);
    }
  }, [completeSection, visibleSections]);

  const retrySection = (sectionId: string) => {
    queryClient.removeQueries({ queryKey: sectionKeys.homeItems(sectionId) });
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
  const heroSlot = renderHeroSlot(viewModel.hero, retrySection, refreshSection, sectionTitle, t);
  const hasHeroSlot = heroSlot !== null;
  // Remember whether this profile's Home has a banner once that is settled,
  // so the next cold load's skeleton reserves one only when it will be drawn.
  // The profile is the one Home opened with: the active one can change while
  // this Home is still loading.
  const [profileId] = useState(() => storage.get(storage.KEYS.PROFILE_ID));
  const heroSettled = data !== undefined && viewModel.hero?.state !== "loading";
  useEffect(() => {
    if (heroSettled) homeBannerHint.set(profileId, hasHeroSlot);
  }, [heroSettled, hasHeroSlot, profileId]);
  const posterSize = cardPresentation.poster_size;
  // Rows count toward the eager budget by layout position: a loading or
  // failed row still holds its place on screen, a row that came back empty
  // does not.
  let layoutRowIndex = 0;

  if (isLoading && !data) {
    return <HomePageSkeleton banner={homeBannerHint.get(profileId)} posterSize={posterSize} />;
  }

  if (isError && !data) {
    return (
      <div className="page-shell flex min-h-[50vh] items-center justify-center py-12">
        <div className="surface-panel max-w-md rounded-[1.8rem] border-0 p-6 text-center shadow-none">
          <p className="text-lg font-semibold">{t("web.home.page.loadFailedTitle")}</p>
          <p className="text-muted-foreground mt-2 text-sm">
            {loadErrorDescription(error, t("web.home.page.loadFailedBody"))}
          </p>
          <button
            type="button"
            onClick={() => void refetch()}
            className="border-border hover:bg-muted/40 mt-4 rounded-lg border px-4 py-2 text-sm font-medium"
          >
            {t("common.retry")}
          </button>
        </div>
      </div>
    );
  }

  return (
    <>
      <h1 className="sr-only">{t("web.home.page.title")}</h1>
      <div
        className={`space-y-10 ${hasHeroSlot ? "pb-2" : "first-row-clears-activity-button pt-6 pb-2 lg:pt-14"}`}
      >
        {heroSlot}
        <SeasonalWrapped ready={hasFirstContent && rowRestorationReady} />

        {withOnNowRows(viewModel.rows, (slot) => slot.layout.id, onNowItems).map((place) => {
          if (place.kind === "onNow") {
            return <HomeOnNowPlace key={`on-now:${place.row.id}`} row={place.row} />;
          }
          const slot = place.section;
          if (slot.state === "empty") {
            return null;
          }
          const rowIndex = layoutRowIndex++;
          if (slot.state === "ready" && slot.section) {
            return (
              <DeferredHomeSection
                key={slot.layout.id}
                section={slot.section}
                eager={rowIndex < EAGER_HOME_ROW_COUNT}
                deferFirstCommit={sidebarReturning && initialCachedSections.has(slot.layout.id)}
                priority={rowIndex === 0 && !hasHeroSlot}
                onNearEnd={completeSection}
                restorationReady={rowRestorationReady}
                placeholderHeight={sectionRowHeight(sectionRowShape(slot.section, posterSize))}
                restoreDelayMs={Math.min(
                  HOME_ROW_RESTORE_DELAY_MS +
                    Math.max(0, rowIndex - EAGER_HOME_ROW_COUNT) * HOME_ROW_RESTORE_STAGGER_MS,
                  HOME_ROW_RESTORE_MAX_DELAY_MS,
                )}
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
          return (
            <SectionLoadingRow
              key={slot.layout.id}
              layout={slot.layout}
              title={
                titledWithItems(slot.layout.section_type) ? undefined : sectionTitle(slot.layout)
              }
              posterSize={posterSize}
            />
          );
        })}

        {layout.length === 0 && onNowItems.length === 0 && !isLoading && (
          <div className="surface-panel flex h-64 flex-col items-center justify-center gap-3 rounded-[1.8rem] border-0 px-6 text-center">
            <LayoutDashboard className="text-muted-foreground h-10 w-10" />
            <p className="text-muted-foreground text-sm">{t("web.home.page.emptyLayout")}</p>
            <Link
              to="/settings/home-screen"
              className="text-primary text-sm font-medium hover:underline"
            >
              {t("web.home.page.customize")}
            </Link>
          </div>
        )}
      </div>
    </>
  );
}

const DeferredHomeSection = memo(function DeferredHomeSection({
  section,
  eager,
  deferFirstCommit,
  priority,
  onNearEnd,
  restorationReady,
  placeholderHeight,
  restoreDelayMs,
}: {
  section: ResolvedSection;
  eager: boolean;
  /** The row's data was already cached when Home first rendered. */
  deferFirstCommit: boolean;
  /** The first row, on screen at first paint. */
  priority: boolean;
  /** Loads the rest of a row loaded in part. */
  onNearEnd: (sectionId: string) => void;
  restorationReady: boolean;
  placeholderHeight: string;
  restoreDelayMs: number;
}) {
  // Rows in Home's first commit start as fixed-size opaque space, even visible
  // ones. This keeps a cold Home return small enough for the sidebar handoff
  // to begin before card trees and cached poster load events are mounted. An
  // above-fold row whose data arrives later renders in that same commit: the
  // handoff is long under way, and a placeholder would only delay first paint.
  const [rendered, setRendered] = useState(
    () => prefersReducedMotion() || (eager && !deferFirstCommit),
  );
  const placeholderRef = useRef<HTMLDivElement>(null);

  useEffect(() => {
    // Restore the bounded above-fold budget as soon as the lightweight Home
    // commit has painted. WebKit and Firefox keep lower rows behind the sidebar
    // return gate, but the visible Home surface must travel with that motion
    // instead of waiting for transitionend (or its 760 ms safety deadline).
    if (rendered || (!eager && !restorationReady)) return;
    if (eager) {
      startTransition(() => setRendered(true));
      return;
    }
    const placeholder = placeholderRef.current;
    if (!placeholder || typeof IntersectionObserver === "undefined") {
      setRendered(true);
      return;
    }

    let revealed = false;
    const reveal = () => {
      if (revealed) return;
      revealed = true;
      observer.disconnect();
      window.clearTimeout(restoreTimer);
      startTransition(() => setRendered(true));
    };
    const observer = new IntersectionObserver(
      (entries) => {
        if (!entries.some((entry) => entry.isIntersecting)) return;
        reveal();
      },
      { rootMargin: HOME_ROW_RENDER_MARGIN },
    );
    observer.observe(placeholder);
    // IntersectionObserver keeps the first Home commit and near-viewport work
    // small. It is not permanent virtualization: every row is restored just
    // after the sidebar carry so browser Find and assistive technology
    // can reach the complete page without requiring visual scrolling.
    const restoreTimer = window.setTimeout(reveal, restoreDelayMs);
    return () => {
      revealed = true;
      observer.disconnect();
      window.clearTimeout(restoreTimer);
    };
  }, [eager, rendered, restorationReady, restoreDelayMs]);

  if (rendered) return <SectionRow section={section} priority={priority} onNearEnd={onNearEnd} />;

  return (
    <div
      ref={placeholderRef}
      data-home-section-placeholder={section.id}
      aria-hidden="true"
      style={{ minHeight: placeholderHeight }}
    />
  );
});

function shouldWaitForSidebarReturn(): boolean {
  const userAgent = typeof navigator === "undefined" ? "" : navigator.userAgent;
  return (
    typeof window !== "undefined" &&
    typeof window.matchMedia === "function" &&
    (isWebKitEngine(userAgent) || isFirefoxEngine(userAgent)) &&
    window.matchMedia(DESKTOP_SIDEBAR_QUERY).matches &&
    !prefersReducedMotion() &&
    sidebarVisuallyCollapsed()
  );
}

/** The sidebar is collapsed for a title's details (Layout publishes this). */
function sidebarVisuallyCollapsed(): boolean {
  return (
    typeof document !== "undefined" &&
    document.documentElement.dataset.sidebarVisualCollapsed === "true"
  );
}

function readCachedHomeSections(queryClient: QueryClient, layout: ResolvedSectionLayout[]) {
  return collectCachedHomeSections(layout, (sectionId) =>
    queryClient.getQueryData<HomeSectionItemsResponse>(sectionKeys.homeItems(sectionId)),
  );
}

function freshCachedHomeSectionIds(
  queryClient: QueryClient,
  layout: ResolvedSectionLayout[],
): Set<string> {
  const freshAfter = Date.now() - HOME_SECTION_STALE_TIME;
  return new Set(
    layout
      .filter((section) => {
        const state = queryClient.getQueryState<HomeSectionItemsResponse>(
          sectionKeys.homeItems(section.id),
        );
        return Boolean(
          state?.data !== undefined && !state.isInvalidated && state.dataUpdatedAt > freshAfter,
        );
      })
      .map((section) => section.id),
  );
}

// The cached rows' shownCounts entries, in the order they were completed. A
// row read whole without a completion counts from its last write, which any
// cache edit moves. Ties keep layout order.
function cachedShownCounts(
  queryClient: QueryClient,
  layout: ResolvedSectionLayout[],
): Map<string, number> {
  const rows = layout.flatMap((section) => {
    const state = queryClient.getQueryState<HomeSectionItemsResponse>(
      sectionKeys.homeItems(section.id),
    );
    const shown = homeRowShownCount(section.featured, state?.data);
    if (!state || shown === undefined) return [];
    return [{ id: section.id, shown, at: state.data?.shownAt ?? state.dataUpdatedAt }];
  });
  return new Map(rows.sort((a, b) => a.at - b.at).map((row) => [row.id, row.shown]));
}

// counts with sectionId's entry set to shown, or removed when shown is
// undefined. A new entry goes at the end; one it already has keeps its place,
// so a cache edit that removes shown cards moves the count without
// reordering the rows.
function withShownCount(
  counts: ReadonlyMap<string, number>,
  sectionId: string,
  shown: number | undefined,
): ReadonlyMap<string, number> {
  if (shown !== undefined) {
    return counts.get(sectionId) === shown ? counts : new Map(counts).set(sectionId, shown);
  }
  if (!counts.has(sectionId)) return counts;
  const next = new Map(counts);
  next.delete(sectionId);
  return next;
}

function mapsHaveSameEntries<K, V>(left: Map<K, V>, right: Map<K, V>): boolean {
  if (left.size !== right.size) return false;
  for (const [key, value] of left) {
    if (right.get(key) !== value) return false;
  }
  return true;
}

function setsHaveSameEntries<T>(left: Set<T>, right: Set<T>): boolean {
  if (left.size !== right.size) return false;
  for (const value of left) {
    if (!right.has(value)) return false;
  }
  return true;
}

function renderHeroSlot(
  hero: HomeSectionSlot | null,
  retrySection: (sectionId: string) => void,
  refreshSection: (sectionId: string) => void,
  sectionTitle: (section: ResolvedSectionLayout) => string,
  t: Translate,
) {
  if (!hero) return null;

  if (hero.state === "ready" && hero.section) {
    return (
      <HeroBanner
        items={hero.section.items}
        libraryId={hero.section.library_id}
        maxSlides={hero.layout.item_limit}
        onRefreshItems={() => refreshSection(hero.layout.id)}
      />
    );
  }

  if (hero.state === "error") {
    return (
      <div
        className={`bg-muted relative flex flex-col ${HERO_BANNER_SIZE} w-full overflow-hidden rounded-[1.8rem]`}
      >
        <div className="from-background via-background/70 absolute inset-0 bg-gradient-to-t to-transparent" />
        <div className="relative flex flex-1 items-end px-4 pb-10 sm:px-6 sm:pb-12 lg:px-12 lg:pb-16">
          <div className="max-w-xl space-y-3">
            <p className="text-3xl font-bold">{sectionTitle(hero.layout)}</p>
            <p className="text-muted-foreground text-sm">{t("web.home.page.heroFailed")}</p>
            <button
              type="button"
              onClick={() => retrySection(hero.layout.id)}
              className="border-border hover:bg-muted/40 rounded-lg border px-4 py-2 text-sm font-medium"
            >
              {t("web.home.page.retrySection")}
            </button>
          </div>
        </div>
      </div>
    );
  }

  if (hero.state === "empty") {
    return null;
  }

  return <Skeleton className={`${HERO_BANNER_SIZE} w-full rounded-[1.8rem]`} />;
}

function HomePageSkeleton({ banner, posterSize }: { banner: boolean; posterSize: PosterSize }) {
  return (
    <div className={`space-y-10 ${banner ? "pb-2" : "pt-6 pb-2 lg:pt-14"}`}>
      {banner && <Skeleton className={`${HERO_BANNER_SIZE} w-full rounded-[1.8rem]`} />}
      {Array.from({ length: 3 }).map((_, i) => (
        <SectionLoadingRow key={i} posterSize={posterSize} />
      ))}
    </div>
  );
}

const LOADING_ARTWORK_ASPECT = {
  poster: "aspect-[2/3]",
  square: "aspect-square",
  wide: "aspect-video",
};

/**
 * A row whose items haven't loaded. It has the heading, card size and height
 * of the row SectionRow will draw, so nothing moves when that replaces it.
 */
function SectionLoadingRow({
  layout,
  title,
  posterSize,
}: {
  /** Absent while the layout itself loads. */
  layout?: ResolvedSectionLayout;
  /** Absent while the row's final heading isn't known. */
  title?: string;
  posterSize: PosterSize;
}) {
  const shape = sectionRowShape(layout ?? { section_type: "" }, posterSize);
  const widthClasses =
    shape.cardSize === "wide"
      ? WIDE_CAROUSEL_CARD_WIDTH_CLASSES
      : carouselCardWidthClasses(shape.cardSize);
  return (
    <section
      className="overflow-hidden px-4 sm:px-6 lg:px-10 xl:px-12"
      style={{ height: sectionRowHeight(shape) }}
    >
      <div className="mb-5 h-lh text-xl">
        {title === undefined ? (
          <Skeleton className="h-full w-48" />
        ) : (
          <h2 className="text-foreground truncate font-semibold tracking-tight">{title}</h2>
        )}
      </div>
      <div className="flex gap-4 lg:gap-5">
        {Array.from({ length: visibleCarouselSlideCount(shape.cardSize) }).map((_, index) => (
          <div key={index} className={widthClasses}>
            <Skeleton className={`w-full rounded-xl ${LOADING_ARTWORK_ASPECT[shape.artwork]}`} />
            <Skeleton className="mt-3 h-4 w-3/4" />
            <Skeleton className="mt-2 h-3 w-1/2" />
          </div>
        ))}
      </div>
    </section>
  );
}

function SectionErrorRow({ title, onRetry }: { title: string; onRetry: () => void }) {
  const t = useT();
  return (
    <section className="space-y-3 px-4 sm:px-6 lg:px-12">
      <h2 className="text-foreground h-6 text-sm font-semibold">{title}</h2>
      <div className="surface-panel flex items-center justify-between rounded-[1.4rem] border-0 px-5 py-4">
        <p className="text-muted-foreground text-sm">{t("web.home.page.sectionFailed")}</p>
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
