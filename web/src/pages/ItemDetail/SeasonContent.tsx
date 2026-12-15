import { useEffect, useState } from "react";
import { useQueryClient } from "@tanstack/react-query";
import { episodeSubtitle } from "@/lib/episodeCardLabels";
import { useNavigate } from "react-router";
import type { ItemDetail } from "@/api/types";
import { isNotFoundProblem } from "@/api/v2/request";
import { useStartShuffle } from "@/hooks/queries/shuffles";
import { useItemEpisodes } from "@/hooks/queries/episodes";
import { catalogKeys } from "@/hooks/queries/keys";
import { useRefreshItemMetadata } from "@/hooks/queries/items";
import { useAmbientColor } from "@/hooks/useAmbientColor";
import { useAuth } from "@/hooks/useAuth";
import { useIsActingAdmin } from "@/hooks/useIsActingAdmin";
import { useCurrentProfile } from "@/hooks/useCurrentProfile";
import { useOnViewTranslation } from "@/hooks/useOnViewTranslation";
import CastCarousel from "@/components/CastCarousel";
import CrewList from "@/components/CrewList";
import PageBack from "@/components/PageBack";
import { loadErrorDescription } from "@/components/loadErrorDescription";
import { Button } from "@/components/ui/button";
import DetailHero from "./DetailHero";
import { useDetailWatchTogether } from "@/pages/watchtogether/DetailWatchTogether";
import MetadataBadges from "./components/MetadataBadges";
import WatchedActionBar from "./components/WatchedActionBar";
import DetailBreadcrumb from "./components/DetailBreadcrumb";
import SeasonEpisodeGrid from "./components/SeasonEpisodeGrid";
import { seasonDisplayName, type EpisodeNavigationState } from "./itemDetailLayout";
import { canCurateMetadata as canCurateMetadataForUser } from "@/lib/permissions";
import { buildItemHref } from "@/lib/mediaNavigation";
import { hasMachineTranslation } from "./components/machineTranslation";
import EpisodesTranslationAction from "./components/EpisodesTranslationAction";
import { useEpisodePlaybackList } from "./useEpisodePlaybackList";
import { useAppLanguage, useT } from "@/i18n";
import { ItemMetadataDialogLoader } from "@/components/admin/libraries/metadata/ItemMetadataDialogLoader";

export default function SeasonContent({
  item,
  libraryId,
}: {
  item: ItemDetail & { type: "season" };
  /** The page's ?libraryId= scope; series and episode links keep it. */
  libraryId?: number;
}) {
  const t = useT();
  // The episode error text comes from a plain helper (loadErrorDescription).
  useAppLanguage();
  const { translating: overviewTranslating, onTranslate: onTranslateOverview } =
    useOnViewTranslation(item);
  const navigate = useNavigate();
  const queryClient = useQueryClient();
  const { startShuffle } = useStartShuffle();
  useAmbientColor(item.backdrop_thumbhash);
  const { user } = useAuth();
  const isAdmin = useIsActingAdmin();
  const { profile: currentProfile } = useCurrentProfile();
  const canCurateMetadata = canCurateMetadataForUser(user, currentProfile);
  const [editOpen, setEditOpen] = useState(false);
  const refreshMetadataMutation = useRefreshItemMetadata();

  const {
    data: cachedEpisodes,
    // Pending, not isLoading: a retry queued while offline is pending but
    // not fetching, and must not read as a season with no episodes.
    isPending: episodesLoading,
    fetchStatus: episodesFetchStatus,
    error: episodesError,
    refetch: refetchEpisodes,
  } = useItemEpisodes(item.content_id, libraryId);
  // Keep visible episodes through transient failures. After a 404, even a
  // failed retry can carry the old data, so only a success can restore it.
  const [shown, setShown] = useState<typeof cachedEpisodes>();
  const keepShown =
    shown?.episodes.length && cachedEpisodes === shown && !isNotFoundProblem(episodesError);
  const episodesData = !episodesError || keepShown ? cachedEpisodes : undefined;
  if (shown !== episodesData) setShown(episodesData);

  // A 404 on the episodes means the season itself is gone or out of reach.
  // Read the season again so the item page's own 404 rule replaces the page,
  // rather than leaving its actions up next to a retry that cannot succeed.
  useEffect(() => {
    if (!isNotFoundProblem(episodesError)) return;
    void queryClient.invalidateQueries({
      queryKey: catalogKeys.itemDetail(item.content_id, libraryId),
      exact: true,
    });
  }, [episodesError, queryClient, item.content_id, libraryId]);

  const episodes = episodesData?.episodes ?? [];
  // The season's pending language also covers its episodes. While an episode
  // is the thing missing, or the season has no overview of its own, the
  // translation status and action sit with the episode list; otherwise the
  // hero offers them under the overview.
  const episodesPending = episodes.some((episode) => episode.pending_translation_language);
  const translationWithEpisodes = !item.overview || episodesPending;
  const translationInHero = !translationWithEpisodes && !episodesLoading;
  const seasonNumber = item.season_number ?? 0;
  const label = item.is_specials
    ? t("web.detail.seasons.specials")
    : seasonDisplayName(seasonNumber, item.title);
  const seriesTitle = item.series_title ?? t("web.detail.hero.typeSeries");
  const seriesId = item.series_id;
  const seriesHref = seriesId ? buildItemHref({ contentId: seriesId, libraryId }) : "/";
  const firstEpisode = episodes[0];
  const { episodes: playbackEpisodes, pending: unscopedPending } = useEpisodePlaybackList(
    item.content_id,
    libraryId,
    episodes,
  );
  const playableEpisodes = playbackEpisodes.filter((episode) => (episode.files?.length ?? 0) > 0);
  // Until the unscoped list arrives (or if it fails), an episode with no file
  // here may still play from another library, so the season's episode count
  // stands in.
  const canShuffle = playableEpisodes.length > 1 || (unscopedPending && episodes.length > 1);
  // The scoped list can't name the first unwatched playable episode, so Watch
  // Party gets no target (its sheet asks for one) until the unscoped list does.
  const firstUnwatched = unscopedPending
    ? undefined
    : (playableEpisodes.find((episode) => !episode.user_data?.played) ?? playableEpisodes[0]);
  const watchTogether = useDetailWatchTogether({
    item,
    target: firstUnwatched
      ? {
          content_id: firstUnwatched.content_id,
          title: firstUnwatched.title,
          subtitle: episodeSubtitle(
            item.episode_labels,
            firstUnwatched.air_date,
            firstUnwatched.season_number,
            firstUnwatched.episode_number,
            firstUnwatched.episode_number_end,
          ),
          poster_url: item.poster_url,
          poster_thumbhash: item.poster_thumbhash,
        }
      : null,
    seriesId: item.series_id,
    initialSeasonNumber: item.season_number ?? undefined,
  });
  const episodeLinkState: EpisodeNavigationState = {
    parentSeasonHref: buildItemHref({ contentId: item.content_id, libraryId }),
    parentSeasonLabel: label,
  };

  const seasonIndicator =
    item.is_specials || seasonNumber === 0
      ? t("web.detail.seasons.specials")
      : t("web.detail.seasons.numbered", { season: seasonNumber });

  const breadcrumb = (
    <DetailBreadcrumb
      segments={[
        { label: seriesTitle, href: seriesHref, itemType: "series" },
        { label: seasonIndicator },
      ]}
    />
  );

  const yearStr = item.air_date?.slice(0, 4);

  return (
    <div>
      <div className="episode-detail-viewport series-detail-viewport">
        <DetailHero
          variant="season"
          title={seriesTitle}
          subtitle={label !== seasonIndicator ? label : undefined}
          topNav={<PageBack />}
          context={breadcrumb}
          backdropUrl={item.backdrop_url}
          backdropThumbhash={item.backdrop_thumbhash}
          posterUrl={item.poster_url}
          posterThumbhash={item.poster_thumbhash}
          logoUrl={item.logo_url}
          metadata={
            <MetadataBadges
              year={yearStr || undefined}
              seasonLabel={seasonIndicator}
              episodeCount={item.episode_count ?? episodes.length}
            />
          }
          overview={item.overview}
          overviewTranslating={translationInHero && overviewTranslating}
          onTranslateOverview={translationInHero ? onTranslateOverview : undefined}
          overviewMachineTranslated={hasMachineTranslation(item.machine_translated_fields)}
          actions={
            <WatchedActionBar
              compactMobile
              item={item}
              contentId={item.content_id}
              reportKind="season"
              canAddToCollection={false}
              watchTogether={watchTogether.menu}
              playHref={firstEpisode ? `/watch/${firstEpisode.content_id}` : undefined}
              playLabel={t("web.detail.actions.playFirstEpisode")}
              onRefresh={
                canCurateMetadata
                  ? (mode) =>
                      refreshMetadataMutation.mutate({
                        item: { ...item, library_id: libraryId },
                        mode,
                        onReplaced: (contentID) =>
                          navigate(buildItemHref({ contentId: contentID, libraryId }), {
                            replace: true,
                          }),
                      })
                  : undefined
              }
              isRefreshing={refreshMetadataMutation.isPending}
              isAdmin={isAdmin}
              canCurateMetadata={canCurateMetadata}
              onEditMetadata={canCurateMetadata ? () => setEditOpen(true) : undefined}
              onShuffle={
                canShuffle ? () => startShuffle({ kind: "season", id: item.content_id }) : undefined
              }
            />
          }
        />

        <div
          className="page-shell series-detail-navigation"
          role="region"
          aria-label={t("web.detail.seasons.episodesRegion")}
        >
          <section>
            <div className="mb-5 flex items-center justify-between gap-3">
              <h2 className="text-xl font-semibold tracking-tight">
                {t("web.detail.episodes.heading")}
              </h2>
              <div className="flex items-center gap-3">
                {/* Mounted while the episodes load too, so a translation that
                  starts before the list arrives is still announced here. */}
                <EpisodesTranslationAction
                  translating={translationWithEpisodes && overviewTranslating}
                  onTranslate={translationWithEpisodes ? onTranslateOverview : undefined}
                />
                <span className="text-muted-foreground text-sm">
                  {t("web.detail.seasons.totalCount", {
                    count: item.episode_count ?? episodes.length,
                  })}
                </span>
              </div>
            </div>

            {episodesError && !episodesData ? (
              <div
                role="alert"
                className="border-border bg-surface flex flex-wrap items-center justify-between gap-3 rounded-lg border p-5"
              >
                <p className="text-muted-foreground text-sm">
                  {loadErrorDescription(episodesError, t("detail.error.loadEpisodes"))}
                </p>
                <Button
                  type="button"
                  variant="outline"
                  size="sm"
                  disabled={episodesFetchStatus !== "idle"}
                  onClick={() => void refetchEpisodes({ cancelRefetch: false })}
                >
                  {t("common.tryAgain")}
                </Button>
              </div>
            ) : (
              <SeasonEpisodeGrid
                episodes={episodes}
                playbackEpisodes={playbackEpisodes}
                isLoading={episodesLoading}
                episodeLinkState={episodeLinkState}
                libraryId={libraryId}
                episodeLabels={item.episode_labels}
              />
            )}
          </section>
        </div>
      </div>
      <div className="page-shell detail-supporting-content space-y-10 py-8 sm:py-10">
        {item.cast && item.cast.length > 0 && (
          <div>
            <h2 className="mb-4 text-xl font-semibold tracking-tight">
              {t("web.detail.sections.cast")}
            </h2>
            <CastCarousel cast={item.cast} prefetchPeople />
          </div>
        )}

        {item.crew && item.crew.length > 0 && (
          <div>
            <CrewList crew={item.crew} />
          </div>
        )}
      </div>
      {canCurateMetadata && editOpen && (
        <ItemMetadataDialogLoader
          libraryId={libraryId}
          item={item}
          onClose={() => setEditOpen(false)}
        />
      )}
      {watchTogether.sheet}
    </div>
  );
}
