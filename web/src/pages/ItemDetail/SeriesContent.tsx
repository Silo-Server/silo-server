import { lazy, Suspense, useMemo, useRef, useState } from "react";
import { useLocation, useNavigate } from "react-router";
import type { EpisodesResponse, ItemDetail } from "@/api/types";
import { useQueryClient } from "@tanstack/react-query";
import { catalogKeys } from "@/hooks/queries/keys";
import { buildFieldFilterHref } from "@/pages/catalogSearchParams";
import { useStartShuffle } from "@/hooks/queries/shuffles";
import { useRefreshItemMetadata } from "@/hooks/queries/items";
import { useSimilarItems } from "@/hooks/queries/recommendations";
import { useSeasonEpisodes, useSeasons } from "@/hooks/queries/episodes";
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
import EpisodeContent from "./EpisodeContent";
import EpisodeCarousel from "./components/EpisodeCarousel";
import SeasonPicker, { type SeasonAnchor } from "./components/SeasonPicker";
import { selectSeason, rowForEpisode } from "./seriesNavigation";
import { DialogPortalsSuspended } from "@/components/ui/portal-container-context";
import { Button } from "@/components/ui/button";
import { useEpisodeTargetLabel } from "./useEpisodeTargetLabel";
import { useCatalogItemDetail } from "@/hooks/queries/catalogRead";
import { useEpisodePlaybackList } from "./useEpisodePlaybackList";
import MetadataBadges from "./components/MetadataBadges";
import TrailersSection from "./components/TrailersSection";
import ExtrasSection from "./components/ExtrasSection";
import ScoreRow from "./components/ScoreRow";
import HeroCrewLine from "./components/HeroCrewLine";
import MediaUserActionBar from "./components/MediaUserActionBar";
import { EpisodeCarouselSkeleton, RecommendationGridSkeleton } from "./components/SectionSkeletons";
import { resolveLeafPrimaryAction, resolveSeriesPrimaryAction } from "./itemDetailLayout";
import { canCurateMetadata as canCurateMetadataForUser } from "@/lib/permissions";
import { hasMachineTranslation } from "./components/machineTranslation";
import { useT } from "@/i18n";
import { useOpenedOnce } from "@/hooks/useOpenedOnce";
import { ItemMetadataDialogLoader } from "@/components/admin/libraries/metadata/ItemMetadataDialogLoader";
import { HeroBackdropArtwork } from "@/components/HeroBackdropArtwork";
import { useEpisodeSpoilerPrefs } from "@/hooks/useEpisodeSpoilerPrefs";
import { episodeName } from "@/lib/episodeCardLabels";
import { isEpisodeUnwatched, isEpisodeStill } from "@/lib/episodeSpoilers";
import { countRegularSeasons } from "@/lib/seasonLabels";
import CrewList from "@/components/CrewList";
import MediaLocations from "@/components/MediaLocations";

const MediaInfoDialog = lazy(() => import("./components/MediaInfoDialog"));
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
  selection,
  pendingEpisodeId,
  libraryId,
  showAdvisoryAge,
}: {
  item: ItemDetail;
  pendingEpisodeId?: string;
  selection?: ItemDetail | { type: "season"; season_number: number };
  /**
   * The page's ?libraryId= scope. Season and episode links keep it, and the
   * match and split dialogs search in it.
   */
  libraryId?: number;
  showAdvisoryAge?: boolean;
}) {
  const t = useT();
  const { translating: overviewTranslating, onTranslate: onTranslateOverview } =
    useOnViewTranslation(selection?.type === "episode" ? undefined : item);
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

  const seasonAnchor = useRef<SeasonAnchor | null>(null);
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
    isError: seasonsError,
    refetch: retrySeasons,
  } = useSeasons(item.content_id, libraryId);
  const { data: similarData, isLoading: similarLoading } = useSimilarItems(item.content_id);
  const seasons = useMemo(() => seasonsData?.seasons ?? [], [seasonsData?.seasons]);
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
  const seasonCount = countRegularSeasons(seasons);
  const episodeCount = seasons.reduce((sum, s) => sum + s.episode_count, 0);
  const episode = selection?.type === "episode" ? selection : undefined;
  const switchingEpisode = pendingEpisodeId !== undefined;
  const { hideImages } = useEpisodeSpoilerPrefs();
  const hideBackdrop =
    episode &&
    hideImages &&
    isEpisodeUnwatched(episode.user_data) &&
    isEpisodeStill(episode.backdrop_is_episode_still);
  const artwork = episode?.backdrop_url && !hideBackdrop ? episode : item;
  const [mediaInfo, setMediaInfo] = useState<{
    id: string;
    fileId: number | null;
    open: boolean;
  }>();
  if (mediaInfo && mediaInfo.id !== episode?.content_id) setMediaInfo(undefined);
  const openMediaInfo = (fileId: number | null) => {
    if (episode) setMediaInfo({ id: episode.content_id, fileId, open: true });
  };
  // Keep the series Resume label when leaving its season. A direct link may
  // need a detail read, but a pill switch can reuse the row we just showed.
  const queryClient = useQueryClient();
  const otherSeason =
    selection?.type === "season" && selection.season_number !== item.play_season_number;
  const cachedPlayRow =
    otherSeason && item.play_season_number != null
      ? rowForEpisode(
          queryClient.getQueryData<EpisodesResponse>(
            catalogKeys.seasonEpisodes(item.content_id, item.play_season_number, libraryId),
          )?.episodes ?? [],
          item.play_content_id,
        )
      : undefined;
  const { data: playDetail } = useCatalogItemDetail(
    (otherSeason && !cachedPlayRow) ||
      (!selection && item.play_season_number == null && seasons.length > 1)
      ? item.play_content_id
      : undefined,
    libraryId,
  );
  const season = selectSeason(
    seasons,
    item,
    selection?.season_number ?? playDetail?.season_number ?? undefined,
  );
  // Some episodes have a season number before they are linked to a season ID.
  const seasonNumber = season?.season_number ?? -1;
  const query = useSeasonEpisodes(item.content_id, seasonNumber, libraryId);
  const episodes = query.data?.episodes ?? [];
  const playback = useEpisodePlaybackList(item.content_id, seasonNumber, libraryId, episodes);
  const row = rowForEpisode(episodes, episode?.content_id);
  const playRow = rowForEpisode(episodes, item.play_content_id);
  const playTarget = playRow ?? cachedPlayRow ?? playDetail;
  const playCode = useEpisodeTargetLabel(
    playTarget,
    item.play_content_id,
    item.episode_labels,
    libraryId,
  );
  const primaryAction = resolveSeriesPrimaryAction(item, playCode);
  const navigation = seasonsPending ? (
    <div className="page-shell">
      <EpisodeCarouselSkeleton />
    </div>
  ) : seasonsError || (!season && selection) ? (
    <div className="page-shell flex items-center gap-4 py-4" role="alert">
      {seasonsError ? t("web.detail.page.itemLoadFailed") : t("web.detail.seasons.notFound")}
      <Button variant="outline" onClick={() => void retrySeasons()}>
        {t("common.tryAgain")}
      </Button>
    </div>
  ) : (
    season && (
      <EpisodeCarousel
        season={season}
        seriesId={item.content_id}
        episodes={episodes}
        playbackEpisodes={playback.episodes}
        unscopedPending={playback.pending}
        retryPlayback={playback.retry}
        selectedId={pendingEpisodeId ?? episode?.content_id}
        playId={playRow ? item.play_content_id : season.play_content_id}
        libraryId={libraryId}
        episodeLabels={item.episode_labels}
        controls={
          <SeasonPicker
            anchorRef={seasonAnchor}
            seriesId={item.content_id}
            seasons={seasons}
            current={season}
            libraryId={libraryId}
          />
        }
        loading={query.isPending}
        error={query.isError}
        retry={() => void query.refetch()}
      />
    )
  );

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
        <>
          <div className="episode-detail-viewport series-detail-viewport">
            <span className="sr-only" role="status">
              {switchingEpisode ? t("web.detail.page.loadingDetails") : null}
            </span>
            <DialogPortalsSuspended.Provider value={switchingEpisode}>
              <div
                className="relative isolate overflow-hidden"
                inert={switchingEpisode}
                aria-busy={switchingEpisode}
              >
                <HeroBackdropArtwork
                  backdropUrl={artwork.backdrop_url}
                  backdropThumbhash={artwork.backdrop_thumbhash}
                  className="absolute inset-x-0 top-0 bottom-px"
                />
                {episode ? (
                  <EpisodeContent
                    key={episode.content_id}
                    item={episode}
                    series={item}
                    libraryId={libraryId}
                    seasonId={season?.content_id}
                    row={row}
                    onShowMediaInfo={openMediaInfo}
                  />
                ) : (
                  <>
                    <DetailHero
                      variant="series"
                      title={title}
                      topNav={<PageBack />}
                      context={t("web.detail.hero.typeSeries")}
                      studioLabel={firstNetwork}
                      studioHref={
                        firstNetwork
                          ? buildFieldFilterHref("network", firstNetwork, {
                              libraryId,
                              mediaType: "series",
                            })
                          : undefined
                      }
                      hidePoster
                      logoUrl={item.logo_url}
                      tagline={item.tagline || undefined}
                      metadata={
                        <MetadataBadges
                          year={yearDisplay || undefined}
                          contentRating={item.content_rating || undefined}
                          advisoryAge={
                            showAdvisoryAge ? (item.advisory_age ?? undefined) : undefined
                          }
                          advisorySource={item.advisory_source || undefined}
                          seasonCount={seasonCount || undefined}
                          episodeCount={episodeCount || undefined}
                        />
                      }
                      scoreRow={<ScoreRow ratings={item.ratings} />}
                      overview={item.overview}
                      overviewTranslating={overviewTranslating}
                      onTranslateOverview={onTranslateOverview}
                      overviewMachineTranslated={hasMachineTranslation(
                        item.machine_translated_fields,
                      )}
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
                          playProgress={
                            playTarget ? resolveLeafPrimaryAction(playTarget).progress : undefined
                          }
                          onRefresh={
                            canCurateMetadata
                              ? (mode) =>
                                  refreshMetadataMutation.mutate({
                                    item: scopedItem,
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
                          onRequestSeasons={
                            canRequestSeasons ? () => setRequestSeasonsOpen(true) : undefined
                          }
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
                  </>
                )}
              </div>
            </DialogPortalsSuspended.Provider>
            {navigation}
          </div>
          {episode && (
            <div
              inert={switchingEpisode}
              className="page-shell detail-supporting-content space-y-12 pt-8 empty:hidden sm:space-y-14"
            >
              {canCurateMetadata && (
                <MediaLocations
                  title={t("web.detail.sections.mediaLocations")}
                  versions={episode.versions}
                  onShowMediaInfo={openMediaInfo}
                />
              )}

              {episode.cast && episode.cast.length > 0 && (
                <div>
                  <h2 className="mb-5 text-xl font-semibold tracking-tight">
                    {t("web.detail.sections.cast")}
                  </h2>
                  <CastCarousel cast={episode.cast} prefetchPeople />
                </div>
              )}

              {episode.crew && episode.crew.length > 0 && <CrewList crew={episode.crew} />}
            </div>
          )}
        </>
      }
      overlays={
        <>
          {episode && mediaInfo?.id === episode.content_id && (
            <Suspense fallback={null}>
              <DialogPortalsSuspended.Provider value={switchingEpisode}>
                <MediaInfoDialog
                  open={mediaInfo.open}
                  onOpenChange={(open) => {
                    setMediaInfo({ ...mediaInfo, open });
                  }}
                  versions={episode.versions ?? []}
                  title={episodeName(t, episode.episode_number, episode.title)}
                  initialFileId={mediaInfo.fileId}
                />
              </DialogPortalsSuspended.Provider>
            </Suspense>
          )}
          {canCurateMetadata && editOpen && (
            <ItemMetadataDialogLoader
              libraryId={libraryId}
              item={item}
              onClose={() => setEditOpen(false)}
            />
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
              <DialogPortalsSuspended.Provider value={switchingEpisode}>
                <EpisodeOrderDialog
                  contentId={item.content_id}
                  title={title}
                  open={orderOpen}
                  onOpenChange={setOrderOpen}
                />
              </DialogPortalsSuspended.Provider>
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
      {canCurateMetadata && !seasonsLoading && (
        <EpisodeOrderSummary
          disabled={switchingEpisode}
          contentId={item.content_id}
          onChange={() => setOrderOpen(true)}
        />
      )}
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
