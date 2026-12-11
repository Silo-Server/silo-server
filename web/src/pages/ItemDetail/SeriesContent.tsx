import { lazy, Suspense, useMemo, useState } from "react";
import { useLocation, useNavigate } from "react-router";
import type { ItemDetail } from "@/api/types";
import { buildFieldFilterHref } from "@/pages/catalogSearchParams";
import { useStartShuffle } from "@/hooks/queries/shuffles";
import { useRefreshItemMetadata } from "@/hooks/queries/items";
import { useSimilarItems } from "@/hooks/queries/recommendations";
import { useItemEpisodes, useSeasons } from "@/hooks/queries/episodes";
import { useCatalogSeriesUnavailableSeasons } from "@/hooks/queries/catalogRead";
import { useLibraryCapabilities } from "@/hooks/queries/admin/libraries";
import { useAmbientColor } from "@/hooks/useAmbientColor";
import { useAuth } from "@/hooks/useAuth";
import { useIsActingAdmin } from "@/hooks/useIsActingAdmin";
import { useCurrentProfile } from "@/hooks/useCurrentProfile";
import { useMissingSeasonsRequestable } from "@/hooks/useCanRequest";
import CastCarousel from "@/components/CastCarousel";
import { buildCrewGroups } from "@/components/castCrewGroups";
import EpisodeOrderSummary from "@/components/EpisodeOrderSummary";
import PageBack from "@/components/PageBack";
import RecommendationGrid from "@/components/RecommendationGrid";
import ItemCollectionsRow from "@/components/collections/ItemCollectionsRow";
import DetailHero from "./DetailHero";
import DetailLayout, { DetailSection } from "./DetailLayout";
import { useSeriesDetailWatchTogether } from "@/pages/watchtogether/DetailWatchTogether";
import { useOnViewTranslation } from "@/hooks/useOnViewTranslation";
import SeasonCarousel from "./SeasonCarousel";
import { useUnavailableEpisodeCards } from "./useUnavailableEpisodeCards";
import SeasonEpisodeGrid from "./components/SeasonEpisodeGrid";
import { useEpisodePlaybackList } from "./useEpisodePlaybackList";
import MetadataBadges from "./components/MetadataBadges";
import TrailersSection from "./components/TrailersSection";
import ExtrasSection from "./components/ExtrasSection";
import ScoreRow from "./components/ScoreRow";
import HeroCrewLine from "./components/HeroCrewLine";
import MediaUserActionBar from "./components/MediaUserActionBar";
import { SeasonCarouselSkeleton, RecommendationGridSkeleton } from "./components/SectionSkeletons";
import { getSeasonDisplayTitle, resolveSeriesPrimaryAction } from "./itemDetailLayout";
import { canCurateMetadata as canCurateMetadataForUser } from "@/lib/permissions";
import { buildItemHref } from "@/lib/mediaNavigation";
import { findInlineSeason } from "@/lib/upcomingSeasons";
import { cn } from "@/lib/utils";
import { hasMachineTranslation } from "./components/machineTranslation";
import EpisodesTranslationAction from "./components/EpisodesTranslationAction";
import { useT } from "@/i18n";
import { useOpenedOnce } from "@/hooks/useOpenedOnce";
import { ItemMetadataDialogLoader } from "@/components/admin/libraries/metadata/ItemMetadataDialogLoader";

const EpisodeOrderDialog = lazy(() => import("@/components/EpisodeOrderDialog"));
const MatchItemDialog = lazy(() => import("@/components/MatchItemDialog"));
const SplitItemDialog = lazy(() => import("@/components/SplitItemDialog"));
const RequestSeasonsDialog = lazy(() =>
  import("@/components/RequestSeasonsDialog").then((module) => ({
    default: module.RequestSeasonsDialog,
  })),
);

/** Series lead with their creators; one without Creator credits keeps showing its directors. */
const SERIES_LEAD_JOBS = ["Creator", "Director"] as const;

export default function SeriesContent({
  item,
  libraryId,
  showAdvisoryAge,
}: {
  item: ItemDetail & { type: "series" };
  /**
   * The page's ?libraryId= scope. Season and episode links keep it, and the
   * match and split dialogs search in it.
   */
  libraryId?: number;
  showAdvisoryAge?: boolean;
}) {
  const t = useT();
  const { translating: overviewTranslating, onTranslate: onTranslateOverview } =
    useOnViewTranslation(item);
  const navigate = useNavigate();
  const { startShuffle } = useStartShuffle();
  const { search } = useLocation();
  // Follow the item to its new content ID, keeping the query string (such as
  // ?libraryId=) so the page keeps its library scope.
  const followReplacedItem = (contentID: string) =>
    navigate({ pathname: `/item/${contentID}`, search }, { replace: true });
  useAmbientColor(item.backdrop_thumbhash);
  const { user } = useAuth();
  const isAdmin = useIsActingAdmin();
  const capabilities = useLibraryCapabilities(isAdmin).data;
  const canManageTrickplay =
    capabilities?.trickplay === true && capabilities.trickplay_supported === true;
  const { profile: currentProfile } = useCurrentProfile();
  const canCurateMetadata = canCurateMetadataForUser(user, currentProfile);

  const refreshMetadataMutation = useRefreshItemMetadata();

  const scopedItem = useMemo(
    () => (libraryId === undefined ? item : { ...item, library_id: libraryId }),
    [item, libraryId],
  );

  const [editOpen, setEditOpen] = useState(false);
  const [matchOpen, setMatchOpen] = useState(false);
  const [splitOpen, setSplitOpen] = useState(false);
  const [orderOpen, setOrderOpen] = useState(false);
  const [requestSeasonsOpen, setRequestSeasonsOpen] = useState(false);
  // Lazy dialogs mount on first open and stay mounted (see useOpenedOnce).
  const matchMounted = useOpenedOnce(matchOpen);
  const splitMounted = useOpenedOnce(splitOpen);
  const orderMounted = useOpenedOnce(orderOpen);
  const requestSeasonsMounted = useOpenedOnce(requestSeasonsOpen);
  const tmdbID = Number(item.tmdb_id) || 0;
  const canRequestSeasons = useMissingSeasonsRequestable(Boolean(currentProfile?.id) && tmdbID > 0);
  const {
    data: seasonsData,
    isLoading: seasonsLoading,
    isPending: seasonsPending,
    isFetching: seasonsFetching,
  } = useSeasons(item.content_id, libraryId);
  const { data: similarData, isLoading: similarLoading } = useSimilarItems(item.content_id);
  const seasons = useMemo(() => seasonsData?.seasons ?? [], [seasonsData?.seasons]);
  // Seasons the library has none of (missing or upcoming), for the season row.
  const { seasons: unavailableSeasons, pending: unavailableSeasonsPending } =
    useCatalogSeriesUnavailableSeasons(item.content_id, libraryId);
  const crewGroups = useMemo(() => buildCrewGroups(item.crew ?? [], "Creator"), [item.crew]);

  const title = item.title ?? "";
  const firstYear = item.first_air_date?.slice(0, 4) ?? (item.year ? String(item.year) : undefined);
  const lastYear = item.last_air_date?.slice(0, 4);
  const yearDisplay = firstYear
    ? lastYear && lastYear !== firstYear
      ? `${firstYear}\u2013${lastYear}`
      : firstYear
    : "";

  const firstNetwork = (item.networks ?? [])[0];
  const episodeCount = seasons.reduce((sum, s) => sum + s.episode_count, 0);
  // With missing or upcoming seasons to show, even a one-season library lists
  // its seasons in the row instead of the episodes in place.
  const singleSeason = findInlineSeason(seasons, unavailableSeasons);
  // Until that list is in, a one-season library waits on the row's skeleton
  // rather than showing its episodes and then swapping them for the row.
  const seasonRowLoading = seasonsLoading || (seasons.length === 1 && unavailableSeasonsPending);

  const primaryAction = resolveSeriesPrimaryAction(item);
  const singleSeasonEpisodesQuery = useItemEpisodes(singleSeason?.content_id, libraryId);
  const singleSeasonEpisodes = singleSeasonEpisodesQuery.data?.episodes ?? [];
  // A single-season show lists its episodes here, so its upcoming and missing
  // episodes show here too. Without a single season nothing is fetched.
  const singleSeasonUnavailableCards = useUnavailableEpisodeCards(
    singleSeason ? { ...singleSeason, series_id: item.content_id } : { content_id: "" },
    singleSeasonEpisodes,
    // A failed episode list keeps its "No episodes" fallback rather than a
    // grid of gaps alone, as the season page holds them behind its error.
    singleSeasonEpisodesQuery.isLoading || singleSeasonEpisodesQuery.error != null,
    libraryId,
    item.episode_labels,
  );
  const { episodes: singleSeasonPlaybackEpisodes } = useEpisodePlaybackList(
    singleSeason?.content_id,
    libraryId,
    singleSeasonEpisodes,
  );
  // A single-season show lists its episodes here rather than on a season
  // page, so this page starts the season's on-view translation (the season
  // job covers its episodes) when an episode reports a missing description.
  // Not while the season row is loading: missing seasons may still turn the
  // page into a season picker that never shows these episodes.
  const singleSeasonPendingLanguage = singleSeasonEpisodesQuery.data?.episodes.find(
    (episode) => episode.pending_translation_language,
  )?.pending_translation_language;
  const { translating: episodesTranslating, onTranslate: onTranslateEpisodes } =
    useOnViewTranslation(
      singleSeason && !seasonRowLoading
        ? {
            content_id: singleSeason.content_id,
            pending_translation_language: singleSeasonPendingLanguage,
          }
        : undefined,
    );
  const singleSeasonEpisodeLinkState = singleSeason
    ? {
        parentSeasonHref: buildItemHref({ contentId: singleSeason.content_id, libraryId }),
        parentSeasonLabel: getSeasonDisplayTitle(singleSeason),
      }
    : undefined;

  const watchTogether = useSeriesDetailWatchTogether({
    item,
    libraryId,
    seasons,
    seasonsPending,
    seasonsFetching,
  });

  return (
    <DetailLayout
      hero={
        <div className="episode-detail-viewport series-detail-viewport">
          <DetailHero
            variant="series"
            title={title}
            topNav={<PageBack />}
            context={t("web.detail.hero.typeSeries")}
            studioLabel={firstNetwork}
            studioHref={
              firstNetwork
                ? buildFieldFilterHref("network", firstNetwork, { libraryId, mediaType: "series" })
                : undefined
            }
            backdropUrl={item.backdrop_url}
            backdropThumbhash={item.backdrop_thumbhash}
            posterUrl={item.poster_url}
            posterThumbhash={item.poster_thumbhash}
            logoUrl={item.logo_url}
            tagline={item.tagline || undefined}
            metadata={
              <MetadataBadges
                year={yearDisplay || undefined}
                contentRating={item.content_rating || undefined}
                advisoryAge={showAdvisoryAge ? (item.advisory_age ?? undefined) : undefined}
                advisorySource={item.advisory_source || undefined}
                seasonCount={seasons.length || undefined}
                episodeCount={episodeCount || undefined}
              />
            }
            scoreRow={<ScoreRow ratings={item.ratings} />}
            overview={item.overview}
            overviewTranslating={overviewTranslating}
            onTranslateOverview={onTranslateOverview}
            overviewMachineTranslated={hasMachineTranslation(item.machine_translated_fields)}
            taglineMachineTranslated={hasMachineTranslation(
              item.machine_translated_fields,
              "tagline",
            )}
            crewLine={
              <HeroCrewLine
                crew={item.crew ?? []}
                genres={item.genres}
                jobLabel={t("web.detail.overview.createdBy")}
                leadJobs={SERIES_LEAD_JOBS}
              />
            }
            actions={
              <MediaUserActionBar
                compactMobile
                item={item}
                contentId={item.content_id}
                reportKind="series"
                watchTogether={watchTogether.menu}
                playHref={primaryAction.href}
                playLabel={primaryAction.label}
                onRefresh={
                  canCurateMetadata
                    ? (mode) =>
                        refreshMetadataMutation.mutate({
                          item,
                          mode,
                          onReplaced: followReplacedItem,
                        })
                    : undefined
                }
                isRefreshing={refreshMetadataMutation.isPending}
                isAdmin={isAdmin}
                canManageTrickplay={canManageTrickplay}
                canCurateMetadata={canCurateMetadata}
                onEditMetadata={canCurateMetadata ? () => setEditOpen(true) : undefined}
                onMatchItem={canCurateMetadata ? () => setMatchOpen(true) : undefined}
                onSplitItem={canCurateMetadata ? () => setSplitOpen(true) : undefined}
                onArrangeSeries={canCurateMetadata ? () => setOrderOpen(true) : undefined}
                onRequestSeasons={canRequestSeasons ? () => setRequestSeasonsOpen(true) : undefined}
                onShuffle={
                  episodeCount > 1
                    ? () => startShuffle({ kind: "series", id: item.content_id })
                    : undefined
                }
              />
            }
          />
          {canRequestSeasons && requestSeasonsMounted ? (
            <Suspense fallback={null}>
              <RequestSeasonsDialog
                open={requestSeasonsOpen}
                onOpenChange={setRequestSeasonsOpen}
                tmdbID={tmdbID}
                title={title}
              />
            </Suspense>
          ) : null}

          {/* The row also shows missing seasons alone, when the library's seasons read failed. */}
          {(seasonsLoading || seasons.length > 0 || unavailableSeasons.length > 0) && (
            <div
              className={cn(
                "page-shell series-detail-navigation",
                (seasonRowLoading || !singleSeason) && "series-detail-rail",
              )}
              role="region"
              aria-label={t("web.detail.seasons.navigationRegion")}
            >
              {seasonRowLoading ? (
                <SeasonCarouselSkeleton />
              ) : singleSeason ? (
                <section>
                  <div className="mb-5 flex items-center justify-between gap-3">
                    <h2 className="text-xl font-semibold tracking-tight">
                      {t("web.detail.episodes.heading")}
                    </h2>
                    <div className="flex items-center gap-3">
                      <EpisodesTranslationAction
                        translating={episodesTranslating}
                        onTranslate={onTranslateEpisodes}
                      />
                      <span className="text-muted-foreground text-sm">
                        {t("web.detail.seasons.totalCount", {
                          count: singleSeason.episode_count,
                        })}
                      </span>
                    </div>
                  </div>
                  <SeasonEpisodeGrid
                    episodes={singleSeasonEpisodes}
                    playbackEpisodes={singleSeasonPlaybackEpisodes}
                    isLoading={singleSeasonEpisodesQuery.isLoading}
                    episodeLinkState={singleSeasonEpisodeLinkState}
                    libraryId={libraryId}
                    episodeLabels={item.episode_labels}
                    extras={singleSeasonUnavailableCards}
                  />
                </section>
              ) : (
                <SeasonCarousel
                  seriesId={item.content_id}
                  seasons={seasons}
                  seasonsKnown={seasonsData !== undefined}
                  libraryId={libraryId}
                  unavailable={unavailableSeasons}
                  seriesPosterUrl={item.poster_url}
                />
              )}
              {canCurateMetadata && !seasonsLoading && (
                <div className="mt-4">
                  <EpisodeOrderSummary
                    contentId={item.content_id}
                    onChange={() => setOrderOpen(true)}
                  />
                </div>
              )}
            </div>
          )}
        </div>
      }
      overlays={
        <>
          {canCurateMetadata && editOpen && (
            <ItemMetadataDialogLoader item={item} onClose={() => setEditOpen(false)} />
          )}
          {canCurateMetadata && matchMounted && (
            <Suspense fallback={null}>
              <MatchItemDialog
                key={item.content_id}
                item={scopedItem}
                open={matchOpen}
                onOpenChange={setMatchOpen}
                onReplaced={followReplacedItem}
              />
            </Suspense>
          )}
          {canCurateMetadata && orderMounted && (
            <Suspense fallback={null}>
              <EpisodeOrderDialog
                contentId={item.content_id}
                title={title}
                open={orderOpen}
                onOpenChange={setOrderOpen}
              />
            </Suspense>
          )}
          {canCurateMetadata && splitMounted && (
            <Suspense fallback={null}>
              <SplitItemDialog
                key={`split-${item.content_id}`}
                item={scopedItem}
                open={splitOpen}
                onOpenChange={setSplitOpen}
              />
            </Suspense>
          )}
          {watchTogether.sheet}
        </>
      }
    >
      {/* Local extras play in Silo, so they lead; YouTube videos follow. */}
      {item.extras && item.extras.length > 0 && <ExtrasSection extras={item.extras} />}

      {item.videos && item.videos.length > 0 && <TrailersSection videos={item.videos} />}

      {((item.cast?.length ?? 0) > 0 || crewGroups.some((g) => g.members.length > 0)) && (
        <DetailSection title={t("web.detail.sections.castAndCrew")}>
          <CastCarousel cast={item.cast ?? []} crewGroups={crewGroups} limit={12} prefetchPeople />
        </DetailSection>
      )}

      <ItemCollectionsRow contentId={item.content_id} libraryId={libraryId} />

      {similarLoading ? (
        <RecommendationGridSkeleton />
      ) : (
        similarData?.items &&
        similarData.items.length > 0 && <RecommendationGrid items={similarData.items} />
      )}
    </DetailLayout>
  );
}
