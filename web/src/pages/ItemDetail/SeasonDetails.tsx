import { useState } from "react";
import { episodeSubtitle } from "@/lib/episodeCardLabels";
import { useNavigate } from "react-router";
import type { EpisodeListItem, ItemDetail, Season } from "@/api/types";
import { useStartShuffle } from "@/hooks/queries/shuffles";
import { useRefreshItemMetadata } from "@/hooks/queries/items";
import { useAuth } from "@/hooks/useAuth";
import { useIsActingAdmin } from "@/hooks/useIsActingAdmin";
import { useCurrentProfile } from "@/hooks/useCurrentProfile";
import { useOnViewTranslation } from "@/hooks/useOnViewTranslation";
import CastCarousel from "@/components/CastCarousel";
import CrewList from "@/components/CrewList";
import { useDetailWatchTogether } from "@/pages/watchtogether/DetailWatchTogether";
import MetadataBadges from "./components/MetadataBadges";
import WatchedActionBar from "./components/WatchedActionBar";
import { canCurateMetadata as canCurateMetadataForUser } from "@/lib/permissions";
import { buildItemHref } from "@/lib/mediaNavigation";
import { hasMachineTranslation } from "./components/machineTranslation";
import { useT } from "@/i18n";
import { ItemMetadataDialogLoader } from "@/components/admin/libraries/metadata/ItemMetadataDialogLoader";
import { useCatalogItemDetail } from "@/hooks/queries/catalogRead";
import { useOverlayPrefs } from "@/hooks/useOverlayPrefs";
import { overlayDataFromSeason } from "@/lib/overlays";
import CardOverlays from "@/components/overlays/CardOverlays";
import { getSeasonDisplayTitle } from "./itemDetailLayout";
import DetailOverview from "./components/DetailOverview";
import { Button } from "@/components/ui/button";

interface Props {
  season: Season;
  playbackEpisodes: EpisodeListItem[];
  libraryId?: number;
  unscopedPending: boolean;
}

// Only fetch the full season (including its cast and edit information) when opened.
export default function SeasonDetails(props: Props) {
  const t = useT();
  const query = useCatalogItemDetail(props.season.content_id, props.libraryId);
  if (query.isLoading) return <p role="status">{t("web.detail.page.loadingDetails")}</p>;
  if (query.isError || query.data?.type !== "season") {
    return (
      <div role="alert" className="flex items-center gap-3 text-sm">
        {t("web.detail.page.itemLoadFailed")}
        <Button variant="outline" size="sm" onClick={() => void query.refetch()}>
          {t("common.retry")}
        </Button>
      </div>
    );
  }
  return <SeasonInfo {...props} item={query.data} />;
}

function SeasonInfo({
  item,
  libraryId,
  season,
  playbackEpisodes,
  unscopedPending,
}: Props & { item: ItemDetail }) {
  const { prefs } = useOverlayPrefs();
  const t = useT();
  const { translating: overviewTranslating, onTranslate: onTranslateOverview } =
    useOnViewTranslation(item);
  const navigate = useNavigate();
  const { startShuffle } = useStartShuffle();

  const { user } = useAuth();
  const isAdmin = useIsActingAdmin();
  const { profile: currentProfile } = useCurrentProfile();
  const canCurateMetadata = canCurateMetadataForUser(user, currentProfile);
  const [editOpen, setEditOpen] = useState(false);
  const refreshMetadataMutation = useRefreshItemMetadata();

  const label = getSeasonDisplayTitle(season);
  const playableEpisodes = playbackEpisodes.filter((episode) =>
    episode.files.some((file) => !file.unreadable),
  );
  // Until the unscoped list arrives (or if it fails), an episode with no file
  // here may still play from another library, so the season's episode count
  // stands in.
  const canShuffle =
    playableEpisodes.length > 1 || (unscopedPending && playbackEpisodes.length > 1);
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
  const firstEpisode = playableEpisodes[0];
  return (
    <div className="bg-surface border-border mb-5 space-y-5 rounded-xl border p-4">
      <div className="flex flex-wrap gap-4">
        {season.poster_url && (
          <div className="relative w-24 shrink-0 self-start overflow-hidden rounded-lg">
            <img className="aspect-[2/3] w-full object-cover" alt="" src={season.poster_url} />
            {prefs && <CardOverlays data={overlayDataFromSeason(season)} prefs={prefs} />}
          </div>
        )}
        <div className="min-w-0 flex-1 basis-64 space-y-3">
          <h3 className="text-lg font-semibold">{label}</h3>
          <MetadataBadges year={item.air_date?.slice(0, 4)} episodeCount={season.episode_count} />
          {item.overview && (
            <DetailOverview
              overview={item.overview}
              clamp
              translating={overviewTranslating}
              onTranslate={onTranslateOverview}
              machineTranslated={hasMachineTranslation(item.machine_translated_fields)}
            />
          )}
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
        </div>
      </div>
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
