import { useThemeMusic } from "./useThemeMusic";
import { lazy, Suspense, useEffect, useState } from "react";
import { Navigate, useLocation, useParams, useSearchParams } from "react-router";
import { useCatalogItemDetail, useCatalogSeriesSeasons } from "@/hooks/queries/catalogRead";
import { useAvailableUserLibraries, useUserLibraries } from "@/hooks/queries/libraries";
import type { ItemDetail } from "@/api/types";
import { isNotFoundProblem } from "@/api/v2/request";
import { useDocumentTitle } from "@/hooks/useDocumentTitle";
import { Button } from "@/components/ui/button";
import { loadErrorDescription } from "@/components/loadErrorDescription";
import PageBack from "@/components/PageBack";
import PageUnavailable from "@/components/PageUnavailable";
import ViewTransitionLink from "@/components/ViewTransitionLink";
import { toast } from "sonner";
import ItemDetailSkeleton from "./ItemDetailSkeleton";
import {
  useSidebarItemDetailsReady,
  useSidebarItemEnteredFromHome,
} from "@/components/sidebarItemNavigationContext";
import { parseOptionalLibraryId } from "@/components/sidebarItemNavigation";
import { useShowAdvisoryAge } from "@/hooks/useShowAdvisoryAge";
import { holdsBookFormat } from "@/lib/bookFormats";
import { episodeName } from "@/lib/episodeCardLabels";
import { markItemDetailShown } from "@/lib/itemNavigationTiming";
import { useShowTitleArt } from "@/hooks/useTitleArt";
import { ITEM_CONTENT_IMPORTS } from "@/pages/itemDetailRoute";
import { useT } from "@/i18n";

// Each item type's view is its own chunk. Item links prefetch the one they
// open (see prefetchItemDetail), so a first visit need not wait for the
// item's data before it starts the download.
const MovieContent = lazy(ITEM_CONTENT_IMPORTS.movie);
const SeriesContent = lazy(ITEM_CONTENT_IMPORTS.series);
const BookContent = lazy(ITEM_CONTENT_IMPORTS.book);
const MangaContent = lazy(ITEM_CONTENT_IMPORTS.manga);
const AudiobookDetailSkeleton = lazy(() => import("./AudiobookDetailSkeleton"));

interface HomeItemTransitionShape {
  hidePoster: boolean;
  hasLogo: boolean;
}

const NEUTRAL_HOME_ITEM_TRANSITION_SHAPE: HomeItemTransitionShape = {
  hidePoster: false,
  hasLogo: false,
};

function getHomeItemTransitionShape(
  item: ItemDetail | undefined,
  showTitleArt: boolean | undefined,
): HomeItemTransitionShape {
  if (!item) return NEUTRAL_HOME_ITEM_TRANSITION_SHAPE;

  return {
    hidePoster: item.type === "episode" || item.type === "series" || item.type === "season",
    // An unknown choice reserves the logo box, as the hero itself does.
    hasLogo: showTitleArt !== false && Boolean(item.logo_url),
  };
}

function HomeItemTransitionShell({ item }: { item?: ItemDetail }) {
  const t = useT();
  const showTitleArt = useShowTitleArt();
  const [shape] = useState(() => getHomeItemTransitionShape(item, showTitleArt));
  const { hidePoster, hasLogo } = shape;

  return (
    <div
      data-testid="home-item-transition-shell"
      className="bg-background min-h-screen"
      aria-busy="true"
    >
      <span className="sr-only">{t("web.detail.page.loadingDetails")}</span>
      <section aria-hidden="true" className="border-border/10 border-b">
        <div className="page-shell-wide flex min-h-[60dvh] flex-col justify-end pt-28 pb-8 lg:min-h-[72dvh]">
          <div className={`flex flex-col gap-6 ${!hidePoster ? "lg:flex-row lg:items-end" : ""}`}>
            {!hidePoster && (
              <div
                data-testid="home-item-transition-poster"
                className="home-item-transition-block aspect-[2/3] w-[170px] shrink-0 rounded-lg border border-solid shadow-[var(--shadow-md)] sm:w-[220px]"
              />
            )}

            <div className="max-w-3xl flex-1">
              <div className="home-item-transition-block mb-4 h-3 w-16 rounded-full" />
              <div
                data-testid="home-item-transition-title"
                className={`home-item-transition-block mb-4 rounded-lg ${
                  hasLogo
                    ? "h-20 w-full max-w-[420px] lg:h-28 lg:max-w-[480px]"
                    : "h-12 w-full max-w-lg sm:h-14 lg:h-16"
                }`}
              />
              <div className="home-item-transition-block mb-4 h-5 w-52 max-w-full rounded-md" />
              <div className="home-item-transition-block mb-4 h-4 w-36 rounded-md" />
              <div className="max-w-2xl space-y-2">
                <div className="home-item-transition-block h-4 w-full rounded-md" />
                <div className="home-item-transition-block h-4 w-4/5 rounded-md" />
              </div>
              <div className="home-item-transition-block mt-6 h-10 w-32 rounded-full" />
            </div>
          </div>
        </div>
      </section>
    </div>
  );
}

/**
 * The server answers the same 404 for a missing item and one outside the
 * viewer's libraries, so this says neither. The link's library is offered only
 * when the viewer can still open it.
 */
function ItemUnavailable({ libraryId }: { libraryId?: number }) {
  const t = useT();
  const { data: libraries, dataUpdatedAt, isFetching, isError, refetch } = useUserLibraries();
  const [shownAt] = useState(() => Date.now());
  // The 404 may mean the viewer just lost this library, which a cached list
  // would still offer. Only a read that succeeded after this page appeared
  // can vouch for it; a failed read leaves the old list, so it fails closed.
  useEffect(() => {
    if (libraryId !== undefined) void refetch();
  }, [libraryId, refetch]);
  const confirmed = !isFetching && !isError && dataUpdatedAt >= shownAt;
  const library =
    libraryId === undefined || !confirmed
      ? undefined
      : libraries?.find((entry) => entry.id === libraryId);

  return (
    <PageUnavailable
      title={t("web.detail.page.unavailableTitle")}
      description={t("web.detail.page.unavailableBody")}
    >
      {library && (
        <Button asChild variant="outline">
          <ViewTransitionLink to={`/library/${library.id}`}>
            {t("web.detail.page.browseLibrary")}
          </ViewTransitionLink>
        </Button>
      )}
    </PageUnavailable>
  );
}

/** An item's page with what else the address asks for, but no chosen edition. */
function bookAddress(contentId: string, searchParams: URLSearchParams) {
  const params = new URLSearchParams(searchParams);
  params.delete("edition");
  return { pathname: `/item/${encodeURIComponent(contentId)}`, search: params.toString() };
}

/** The page of an edition's book with that edition selected. */
function editionAddress(bookId: string, editionId: string, searchParams: URLSearchParams) {
  const params = new URLSearchParams(searchParams);
  params.set("edition", editionId);
  return { pathname: `/item/${encodeURIComponent(bookId)}`, search: params.toString() };
}

export default function ItemDetail() {
  const t = useT();
  const { id } = useParams<{ id: string }>();
  const [searchParams] = useSearchParams();
  const libraryId = parseOptionalLibraryId(searchParams.get("libraryId"));
  const { state } = useLocation();
  // A pill keeps its real season URL. While the series is open, resolve that
  // URL from its scoped list so the existing series query stays mounted.
  // Direct links and reloads without the list still resolve through the catalog.
  const seriesId = typeof state?.seasonSeriesId === "string" ? state.seasonSeriesId : undefined;
  const { data: knownSeasons } = useCatalogSeriesSeasons(seriesId, libraryId, { enabled: false });
  const pickedSeason = knownSeasons?.seasons.find((season) => season.content_id === id);
  const {
    data: cachedItem,
    isPlaceholderData: switchingEpisode,
    isLoading: loading,
    isFetching,
    isFetchedAfterMount,
    error: itemError,
    refetch,
  } = useCatalogItemDetail(pickedSeason ? seriesId : id, libraryId, state?.episodeSeriesId);
  const itemNotFound = isNotFoundProblem(itemError);
  // A 404 outranks cached detail. A refetch that finds the item gone, or out
  // of the viewer's reach, leaves the old item in the cache, and that page
  // must not stay up.
  const item = itemNotFound ? undefined : cachedItem;
  // A season or episode URL is a selection within the same series screen.
  // Resolve through the catalog so old bookmarks work without router state.
  const child = item?.type === "episode" || item?.type === "season" ? item : undefined;
  const parentId = child?.series_id && child.series_id !== id ? child.series_id : undefined;
  const parent = useCatalogItemDetail(parentId, libraryId);
  const series =
    item?.type === "series" ? item : parentId && !parent.isError ? parent.data : undefined;
  const itemDetailsReady = useSidebarItemDetailsReady();
  // Resolved once here rather than in each content component: the badge is a
  // display choice, and a leaf component should not have to fetch to render.
  // Items without an advisory skip the lookup, which is most of them.
  const showAdvisoryAge = useShowAdvisoryAge((series ?? item)?.advisory_age != null);
  const enteredItemFromHome = useSidebarItemEnteredFromHome();
  // While the item loads, its library (from the link) or a cached copy says
  // whether the page will be a book, so the placeholder can take its layout.
  // The sidebar has already read the library list; this only looks at that copy.
  const { data: availableLibraries } = useAvailableUserLibraries({ enabled: false });
  const linkedLibrary =
    libraryId !== undefined
      ? availableLibraries?.find((library) => library.id === libraryId)
      : undefined;
  const loadingBookKind: "audiobook" | "ebook" | undefined =
    item?.type === "audiobook"
      ? "audiobook"
      : item?.type === "ebook" || item?.type === "book"
        ? "ebook"
        : linkedLibrary && holdsBookFormat(linkedLibrary, "ebook")
          ? "ebook"
          : linkedLibrary && holdsBookFormat(linkedLibrary, "audiobook")
            ? "audiobook"
            : undefined;

  const tabTitle =
    item?.type === "season"
      ? (series?.title ?? item.series_title)
      : item && episodeName(t, item.episode_number, item.title);
  useDocumentTitle(
    itemNotFound
      ? t("web.detail.page.notFoundTitle")
      : (tabTitle ?? t("web.detail.page.itemTabFallback")),
  );
  useThemeMusic(child ? series : item, loading || parent.isLoading);

  useEffect(() => {
    // A 404 has the page to itself; a toast would only repeat it.
    if (itemError && !isNotFoundProblem(itemError)) {
      toast.error(
        loadErrorDescription(
          itemError,
          itemError instanceof Error ? itemError.message : t("web.detail.page.loadFailedToast"),
        ),
      );
    }
  }, [itemError, t]);

  // An edition's own address, as in a notification or the history, opens its book. The edition can
  // have moved to another book since it was cached, so it is read again first.
  const bookId = item?.work_id;
  const askForBook = bookId !== undefined && !isFetchedAfterMount;
  useEffect(() => {
    if (askForBook && !isFetching) void refetch();
  }, [askForBook, isFetching, refetch]);
  // The book that turned out to be gone, when this address was opened to ask where an edition is.
  const missingBook = typeof state?.missingBook === "string" ? state.missingBook : undefined;

  const loadingFallback = loadingBookKind ? (
    <div
      data-testid={enteredItemFromHome ? "home-item-transition-shell" : undefined}
      className={enteredItemFromHome ? "bg-background relative min-h-screen" : "relative"}
      aria-busy="true"
    >
      <span className="sr-only">{t("web.detail.page.loadingDetails")}</span>
      <PageBack />
      <Suspense fallback={<ItemDetailSkeleton />}>
        <AudiobookDetailSkeleton solid={enteredItemFromHome} kind={loadingBookKind} />
      </Suspense>
    </div>
  ) : enteredItemFromHome ? (
    <HomeItemTransitionShell key={id} item={item} />
  ) : (
    <ItemDetailSkeleton />
  );

  if (loading || parent.isLoading || !itemDetailsReady || askForBook) {
    return loadingFallback;
  }

  if (bookId && !itemError && bookId !== missingBook) {
    return (
      <Navigate
        to={editionAddress(bookId, item.content_id, searchParams)}
        state={missingBook ? { missingBook } : undefined}
        replace
      />
    );
  }

  if (!item || bookId) {
    // A book can get another ID, as when a refresh finds it in a catalog. Its editions know it.
    // They are asked once: the next book that is gone is not found, unless this page showed it.
    const edition = searchParams.get("edition") ?? cachedItem?.book?.editions[0]?.content_id;
    if (itemNotFound && edition && edition !== id && (!missingBook || cachedItem)) {
      return (
        <Navigate to={bookAddress(edition, searchParams)} state={{ missingBook: id }} replace />
      );
    }
    if (itemError && !itemNotFound) {
      return (
        <PageUnavailable
          title={t("web.detail.page.itemLoadFailed")}
          description={loadErrorDescription(itemError, t("web.detail.page.loadFailedBody"))}
          onRetry={() => void refetch()}
          retrying={isFetching}
        />
      );
    }
    // Keyed by the URL so a new item or library starts a new confirmation
    // window; a cached 404 lets navigation reuse this view without a remount.
    return <ItemUnavailable key={`${id}:${libraryId ?? ""}`} libraryId={libraryId} />;
  }

  let content;
  switch (item.type) {
    case "movie":
      content = (
        <MovieContent
          key={`${item.content_id}:${libraryId ?? ""}`}
          item={item as ItemDetail & { type: "movie" }}
          libraryId={libraryId}
          showAdvisoryAge={showAdvisoryAge}
        />
      );
      break;
    case "series":
    case "season":
    case "episode":
      if (parent.isError && !isNotFoundProblem(parent.error)) {
        return (
          <PageUnavailable
            title={t("web.detail.page.itemLoadFailed")}
            description={loadErrorDescription(parent.error, t("web.detail.page.loadFailedBody"))}
            onRetry={() => void parent.refetch()}
            retrying={parent.isFetching}
          />
        );
      }
      if (series?.type !== "series" || isNotFoundProblem(parent.error)) {
        return <ItemUnavailable key={`${id}:${libraryId ?? ""}`} libraryId={libraryId} />;
      }
      content = (
        <SeriesContent
          key={`${series.content_id}:${libraryId ?? ""}`}
          item={series}
          pendingEpisodeId={switchingEpisode ? id : undefined}
          selection={
            switchingEpisode && !child && typeof state?.episodeSeasonNumber === "number"
              ? { type: "season", season_number: state.episodeSeasonNumber }
              : pickedSeason
                ? { type: "season", season_number: pickedSeason.season_number }
                : child
          }
          libraryId={libraryId}
          showAdvisoryAge={showAdvisoryAge}
        />
      );
      break;
    case "book":
    case "audiobook":
    case "ebook":
      content = (
        <BookContent
          key={item.content_id}
          item={item as ItemDetail & { type: "book" | "audiobook" | "ebook" }}
          libraryId={libraryId}
          showAdvisoryAge={showAdvisoryAge}
        />
      );
      break;
    case "manga":
      content = (
        <MangaContent
          item={item as ItemDetail & { type: "manga" }}
          libraryId={libraryId}
          showAdvisoryAge={showAdvisoryAge}
        />
      );
      break;
    case "podcast":
      // Podcasts are listed in libraries, but no web page shows one yet.
      content = (
        <PageUnavailable
          title={t("web.detail.page.podcastUnsupportedTitle")}
          description={t("web.detail.page.podcastUnsupportedBody", { title: item.title })}
        >
          {libraryId !== undefined && (
            <Button asChild variant="outline">
              <ViewTransitionLink to={`/library/${libraryId}`}>
                {t("web.detail.page.browseLibrary")}
              </ViewTransitionLink>
            </Button>
          )}
        </PageUnavailable>
      );
      break;
    default:
      content = (
        <div className="page-shell text-muted-foreground py-8">
          {t("web.detail.page.unsupportedType", { type: item.type })}
        </div>
      );
  }

  return (
    <Suspense fallback={loadingFallback}>
      {content}
      {id && !switchingEpisode && <DetailShown id={id} />}
    </Suspense>
  );
}

/**
 * Ends the item navigation's timing. It commits with the content beside it, so
 * the measure includes the content chunk's download on a first visit.
 */
function DetailShown({ id }: { id: string }) {
  useEffect(() => {
    markItemDetailShown(id);
  }, [id]);
  return null;
}
