import { lazy, Suspense, useCallback, useMemo, useState } from "react";
import {
  episodeAirDateLabel,
  episodeName,
  episodeOwnTitle,
  episodeSubtitle,
  formatEpisodeCode,
} from "@/lib/episodeCardLabels";
import { useNavigate } from "react-router";
import { leafUserData, type FileVersion, type ItemDetail, type EpisodeListItem } from "@/api/types";
import type { PlayerSubtitleTrackSignature } from "@/player/types";
import { usePrePlayAudioSelection, usePrePlaySubtitleSelection } from "./usePrePlayTrackSelection";
import { useEpisodeSpoilerPrefs } from "@/hooks/useEpisodeSpoilerPrefs";
import { useAuth } from "@/hooks/useAuth";
import { useIsActingAdmin } from "@/hooks/useIsActingAdmin";
import { useCurrentProfile } from "@/hooks/useCurrentProfile";
import { useOnViewTranslation } from "@/hooks/useOnViewTranslation";
import {
  useRedetectEpisodeIntro,
  useRedetectItemMarkers,
  useRefreshItemMetadata,
} from "@/hooks/queries/items";
import { useAdminMarkerCapabilities } from "@/hooks/queries/admin/markers";
import { useLibraryCapabilities } from "@/hooks/queries/admin/libraries";
import EpisodeParts from "./components/EpisodeParts";
import EpisodeRangeBadge from "@/components/EpisodeRangeBadge";
import ViewTransitionLink from "@/components/ViewTransitionLink";
import {
  episodeRangeCount,
  episodePartsDiffer,
  episodeRangeEnd,
  formatEpisodeRangeCode,
} from "@/lib/episodeRange";
import DetailHero from "./DetailHero";
import { useDetailWatchTogether } from "@/pages/watchtogether/DetailWatchTogether";
import MetadataBadges from "./components/MetadataBadges";
import QualityBadges from "./components/QualityBadges";
import ScoreRow from "./components/ScoreRow";
import HeroCrewLine from "./components/HeroCrewLine";
import WatchedActionBar from "./components/WatchedActionBar";
import {
  selectDefaultPlaybackVariantVersion,
  selectedDownloadVersions,
  selectedStartVersion,
} from "./components/versionRankingUtils";
import { resolveSelectedMediaSummary } from "./components/selectedMediaSummary";
import { resolveLeafPrimaryAction } from "./itemDetailLayout";
import {
  canCurateMetadata as canCurateMetadataForUser,
  canEditMarkers as canEditMarkersForUser,
} from "@/lib/permissions";
import { isEpisodeUnwatched } from "@/lib/episodeSpoilers";
import { buildItemHref } from "@/lib/mediaNavigation";
import { formatDate } from "@/lib/datetime";
import { formatRuntimeMinutes } from "@/lib/mediaFormat";
import { useQualityPreferenceState } from "@/hooks/queries/qualityPreference";
import { hasMachineTranslation } from "./components/machineTranslation";
import { useT } from "@/i18n";
import { useOpenedOnce } from "@/hooks/useOpenedOnce";
import { ItemMetadataDialogLoader } from "@/components/admin/libraries/metadata/ItemMetadataDialogLoader";

const DownloadVersionPicker = lazy(() => import("@/components/DownloadVersionPicker"));
const SubtitleSearchDialog = lazy(() => import("./components/SubtitleSearchDialog"));

export default function EpisodeContent({
  item,
  libraryId,
  series,
  seasonId,
  row,
  onShowMediaInfo,
}: {
  series: ItemDetail;
  seasonId?: string;
  row?: EpisodeListItem;
  onShowMediaInfo?: (fileId: number | null) => void;
  item: ItemDetail;
  /**
   * The page's ?libraryId= scope. Series, season and episode links keep it;
   * Play does not, because playback always sees every version. The series
   * overview fallback resolves its language in it.
   */
  libraryId?: number;
}) {
  const t = useT();
  const navigate = useNavigate();
  const { user } = useAuth();
  const isAdmin = useIsActingAdmin();
  const { profile: currentProfile } = useCurrentProfile();
  // The resolution cap comes from the settings contract, where the quality
  // picker writes; the profile column it falls back to is only the pre-cutover
  // choice, since that picker no longer mirrors into it.
  const { preference: qualityPreference, settled: qualitySettled } = useQualityPreferenceState(
    currentProfile?.quality_preference,
  );
  const canCurateMetadata = canCurateMetadataForUser(user, currentProfile);
  const canEditMarkers = canEditMarkersForUser(user, currentProfile);
  const [editOpen, setEditOpen] = useState(false);
  const [downloadOpen, setDownloadOpen] = useState(false);
  const [subtitleSearchOpen, setSubtitleSearchOpen] = useState(false);
  // Lazy dialogs mount on first open and stay mounted (see useOpenedOnce).
  const downloadMounted = useOpenedOnce(downloadOpen);
  const subtitleSearchMounted = useOpenedOnce(subtitleSearchOpen);
  const refreshMetadataMutation = useRefreshItemMetadata();
  const redetectMarkersMutation = useRedetectItemMarkers({ introFallback: true });
  const redetectIntroMutation = useRedetectEpisodeIntro();
  // An API node without redetect-markers (rolling deploy, rollback) keeps the
  // older intro-only re-detection.
  const markerCapabilities = useAdminMarkerCapabilities(isAdmin);
  const capabilities = useLibraryCapabilities(isAdmin).data;
  const canManageTrickplay =
    capabilities?.trickplay === true && capabilities.trickplay_supported === true;
  const canRedetectMarkers = markerCapabilities.data?.redetect_markers === true;

  // Version selection state — drives the Play button and inline stream popovers.
  const userData = leafUserData(item.user_data);
  const { hideOverviews } = useEpisodeSpoilerPrefs();
  // Keyed by episode so a reveal survives an on-view translation of the same
  // episode but not navigation to the next one.
  const [revealedOverviewId, setRevealedOverviewId] = useState<string | null>(null);
  // An episode without a description shows its series' overview, in the
  // language the series page shows in this library, and on-view translation
  // follows it. It reveals nothing about the episode, so spoiler protection leaves it
  // visible.
  const hasOwnOverview = !!item.overview?.trim();
  const overviewSource = hasOwnOverview ? item : series;
  const { translating: overviewTranslating, onTranslate: onTranslateOverview } =
    useOnViewTranslation(overviewSource);
  // Episode tabs describe the episodes the video plays, so they follow the
  // spoiler setting even when this episode has no description of its own.
  const partsHidden =
    hideOverviews && isEpisodeUnwatched(item.user_data) && revealedOverviewId !== item.content_id;
  const overviewHidden = hasOwnOverview && partsHidden;
  const [selectedEditionKey, setSelectedEditionKey] = useState<string | undefined>(undefined);
  const defaultSelectedVersion = useMemo(
    () =>
      selectDefaultPlaybackVariantVersion(
        item.versions ?? [],
        item.playback_variants,
        userData,
        qualityPreference,
        selectedEditionKey,
      ),
    [qualityPreference, selectedEditionKey, item.playback_variants, item.versions, userData],
  );
  const [manualSelectedFileId, setManualSelectedFileId] = useState<number | null>(null);
  const pickedVersion = useMemo(
    () =>
      manualSelectedFileId != null
        ? (item.versions?.find((version) => version.file_id === manualSelectedFileId) ?? null)
        : null,
    [manualSelectedFileId, item.versions],
  );
  const selectedVersion = pickedVersion ?? defaultSelectedVersion;
  const selectedMediaSummary = useMemo(
    () => resolveSelectedMediaSummary(selectedVersion, item.playback_variants, item.runtime ?? 0),
    [item.playback_variants, item.runtime, selectedVersion],
  );
  const audioSelection = usePrePlayAudioSelection(item.content_id, item.series_id, selectedVersion);
  const clearAudioSelection = audioSelection.clear;
  const subtitleSelection = usePrePlaySubtitleSelection(
    item.content_id,
    item.series_id,
    selectedVersion?.file_id,
  );
  const clearSubtitleSelection = subtitleSelection.clear;

  // Reset selection when navigating to a different episode (adjust state during render).
  const [prevContentId, setPrevContentId] = useState(item.content_id);
  if (prevContentId !== item.content_id) {
    setPrevContentId(item.content_id);
    setManualSelectedFileId(null);
    setSelectedEditionKey(undefined);
  } else if (selectedEditionKey === undefined && qualitySettled && defaultSelectedVersion) {
    setSelectedEditionKey(defaultSelectedVersion.edition_key ?? "");
  }

  const handleSelectVersion = useCallback(
    (version: FileVersion | null) => {
      setManualSelectedFileId(version?.file_id ?? null);
      if (version) setSelectedEditionKey(version.edition_key ?? "");
      // Track indexes belong to a file, so another version starts from Auto.
      clearAudioSelection();
      clearSubtitleSelection();
    },
    [clearAudioSelection, clearSubtitleSelection],
  );

  const handleSelectEdition = useCallback(
    (key: string) => {
      setSelectedEditionKey(key);
      handleSelectVersion(null);
    },
    [handleSelectVersion],
  );
  const downloadVersions = useMemo(
    () => selectedDownloadVersions(selectedVersion, item.playback_variants, qualityPreference),
    [selectedVersion, item.playback_variants, qualityPreference],
  );
  const restartVersion = useMemo(
    () => selectedStartVersion(selectedVersion, item.playback_variants, qualityPreference),
    [selectedVersion, item.playback_variants, qualityPreference],
  );

  const preferredSubtitleTrackSignature: PlayerSubtitleTrackSignature | null =
    item.effective_subtitle_track_signature
      ? {
          source:
            item.effective_subtitle_track_signature.source === "downloaded"
              ? "downloaded"
              : item.effective_subtitle_track_signature.source === "external"
                ? "external"
                : item.effective_subtitle_track_signature.source === "embedded"
                  ? "embedded"
                  : undefined,
          language: item.effective_subtitle_track_signature.language,
          codec: item.effective_subtitle_track_signature.codec,
          label: item.effective_subtitle_track_signature.label,
          forced: item.effective_subtitle_track_signature.forced,
          hearing_impaired: item.effective_subtitle_track_signature.hearing_impaired,
        }
      : null;
  const primaryAction = resolveLeafPrimaryAction(item, t("web.detail.actions.playEpisode"));
  const restartHref =
    primaryAction.resuming && (item.versions?.length ?? 0) > 0
      ? `/watch/${item.content_id}?restart=1`
      : undefined;

  const ownTitle = episodeOwnTitle(item.episode_number, item.title);
  const title = episodeName(t, item.episode_number, item.title);
  const seriesTitle = series.title || item.series_title || t("web.detail.hero.typeSeries");
  const seasonNum = item.season_number;
  const episodeNum = item.episode_number;
  const rangeRow = row && episodeRangeCount(row) > 1 ? row : undefined;
  const containingRow = rangeRow?.content_id !== item.content_id ? rangeRow : undefined;
  const partTabsRow = rangeRow && episodePartsDiffer(rangeRow) ? rangeRow : undefined;
  const watchTogether = useDetailWatchTogether({
    item,
    target:
      item.versions && item.versions.length > 0
        ? {
            content_id: item.content_id,
            title: item.title,
            episode_number: item.episode_number,
            subtitle:
              item.season_number != null && item.episode_number != null
                ? episodeSubtitle(
                    item.episode_labels,
                    item.air_date,
                    item.season_number,
                    item.episode_number,
                    !containingRow && rangeRow ? episodeRangeEnd(rangeRow) : undefined,
                  )
                : (episodeAirDateLabel(item.episode_labels, item.air_date) ?? undefined),
            poster_url: item.poster_url,
            poster_thumbhash: item.poster_thumbhash,
          }
        : null,
    seriesId: item.series_id,
    initialSeasonNumber: item.season_number ?? undefined,
  });
  // Date-labeled episodes already show their air date with the runtime.
  const code =
    seasonNum == null ||
    episodeNum == null ||
    episodeAirDateLabel(item.episode_labels ?? series.episode_labels, item.air_date)
      ? undefined
      : rangeRow && !containingRow
        ? formatEpisodeRangeCode(seasonNum, rangeRow)
        : formatEpisodeCode(seasonNum, episodeNum);
  const heading =
    code && ownTitle ? `${code} ${t("web.detail.separator.dot")} ${ownTitle}` : code || title;

  return (
    <>
      <DetailHero
        variant="episode"
        title={heading}
        subtitle={
          containingRow && seasonNum != null ? (
            <ViewTransitionLink
              to={buildItemHref({ contentId: containingRow.content_id, libraryId })}
              state={{
                preserveScroll: true,
                episodeSeriesId: series.content_id,
                episodeSeasonNumber: seasonNum,
              }}
              viewTransition={false}
              replace
              itemType="episode"
              className="hover:text-foreground inline-flex items-center gap-2 underline-offset-4 hover:underline"
            >
              <EpisodeRangeBadge episode={containingRow} />
              {t("web.detail.episodes.partOf", {
                code: formatEpisodeRangeCode(seasonNum, containingRow),
                title: episodeName(t, containingRow.episode_number, containingRow.title),
              })}
            </ViewTransitionLink>
          ) : undefined
        }
        topNav={
          <ViewTransitionLink
            to={buildItemHref({ contentId: seasonId ?? series.content_id, libraryId })}
            itemType={seasonId ? "season" : "series"}
            replace
            state={seasonId ? { seasonSeriesId: series.content_id } : undefined}
            viewTransition={false}
            className="glass glass-hover text-foreground absolute start-4 top-4 z-20 max-w-[85%] truncate rounded-full px-4 py-2 text-sm font-semibold sm:top-6"
          >
            {t("web.detail.seasons.backToSeries", { title: seriesTitle })}
          </ViewTransitionLink>
        }
        hidePoster
        logoUrl={series.logo_url}
        metadata={
          <div className="flex flex-wrap items-center gap-2">
            {rangeRow && <EpisodeRangeBadge episode={rangeRow} className="py-0.5" />}
            <MetadataBadges
              duration={formatRuntimeMinutes(selectedMediaSummary.durationMinutes) || undefined}
            />
            {item.air_date && (
              <span className="metadata-badge">
                {formatDate(item.air_date, "medium") || item.air_date}
              </span>
            )}
            <QualityBadges summary={selectedMediaSummary} />
          </div>
        }
        scoreRow={<ScoreRow ratings={item.ratings} />}
        overview={partTabsRow ? undefined : overviewSource?.overview}
        parts={
          partTabsRow && (
            <EpisodeParts
              key={item.content_id}
              initialPartId={item.content_id}
              episode={partTabsRow}
              hideOverviews={partsHidden}
              detailHidden={overviewHidden}
              onRevealOverview={() => setRevealedOverviewId(item.content_id)}
              clamp
              detailOverview={overviewSource.overview}
              translating={overviewTranslating}
              onTranslate={onTranslateOverview}
              machineTranslated={hasMachineTranslation(overviewSource?.machine_translated_fields)}
            />
          )
        }
        overviewTranslating={overviewTranslating}
        onTranslateOverview={onTranslateOverview}
        overviewMachineTranslated={hasMachineTranslation(overviewSource?.machine_translated_fields)}
        overviewHidden={overviewHidden}
        onRevealOverview={() => setRevealedOverviewId(item.content_id)}
        crewLine={<HeroCrewLine crew={item.crew ?? []} />}
        actions={
          <WatchedActionBar
            compactMobile
            item={item}
            contentId={item.content_id}
            reportKind="episode"
            canAddToCollection={false}
            watchTogether={watchTogether.menu}
            playHref={
              item.versions && item.versions.length > 0 ? `/watch/${item.content_id}` : undefined
            }
            playLabel={primaryAction.label}
            playProgress={primaryAction.progress}
            restartHref={restartHref}
            resumePositionSeconds={
              item.user_data && "position_seconds" in item.user_data
                ? item.user_data.position_seconds
                : undefined
            }
            resumeDurationSeconds={
              item.user_data && "duration_seconds" in item.user_data
                ? item.user_data.duration_seconds
                : undefined
            }
            resumeResolution={
              item.user_data && "last_resolution" in item.user_data
                ? item.user_data.last_resolution
                : undefined
            }
            resumeHdr={
              item.user_data && "last_hdr" in item.user_data ? item.user_data.last_hdr : undefined
            }
            effectiveVersionResolution={item.effective_version_resolution}
            effectiveVersionHdr={item.effective_version_hdr}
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
            onRedetectMarkers={
              !isAdmin
                ? undefined
                : canRedetectMarkers
                  ? (kind) => redetectMarkersMutation.mutate({ itemId: item.content_id, kind })
                  : () => redetectIntroMutation.mutate(item.content_id)
            }
            redetectKind={canRedetectMarkers ? undefined : "intro"}
            isRedetectingMarkers={
              redetectMarkersMutation.isPending || redetectIntroMutation.isPending
            }
            isAdmin={isAdmin}
            canCurateMetadata={canCurateMetadata}
            canEditMarkers={canEditMarkers}
            canManageTrickplay={canManageTrickplay}
            onEditMetadata={canCurateMetadata ? () => setEditOpen(true) : undefined}
            onShowMediaInfo={
              (item.versions?.length ?? 0) > 0
                ? () => onShowMediaInfo?.(selectedVersion?.file_id ?? null)
                : undefined
            }
            versions={item.versions ?? []}
            playbackVariants={item.playback_variants}
            selectedVersion={selectedVersion}
            restartVersion={restartVersion}
            versionPicked={pickedVersion != null}
            onSelectVersion={handleSelectVersion}
            onSelectEdition={handleSelectEdition}
            onDownload={
              user?.download_allowed && (item.versions ?? []).length > 0
                ? () => setDownloadOpen(true)
                : undefined
            }
            onSearchSubtitles={
              (item.versions?.length ?? 0) > 0 ? () => setSubtitleSearchOpen(true) : undefined
            }
            qualityPreference={qualityPreference}
            audioSelectionMode={audioSelection.mode}
            explicitAudioTrackIndex={audioSelection.explicitIndex}
            onSelectAudioTrack={audioSelection.select}
            onResetAudioSelection={audioSelection.reset}
            prePlaySubtitleMode={subtitleSelection.mode}
            explicitSubtitleSelection={subtitleSelection.explicitSelection}
            onSelectSubtitle={subtitleSelection.select}
            onSelectSubtitleOff={subtitleSelection.selectOff}
            onResetSubtitleSelection={subtitleSelection.reset}
            preferredSubtitleLanguage={item.effective_subtitle_language}
            fallbackSubtitleLanguage={item.effective_subtitle_fallback_language}
            preferredSubtitleTrackSignature={preferredSubtitleTrackSignature}
            subtitleMode={item.effective_subtitle_mode as "off" | "auto" | "always" | undefined}
            showForcedSubtitles={item.effective_show_forced_subtitles}
          />
        }
      />

      {canCurateMetadata && editOpen && (
        <ItemMetadataDialogLoader
          libraryId={libraryId}
          item={item}
          onClose={() => setEditOpen(false)}
        />
      )}
      {downloadMounted && (
        <Suspense fallback={null}>
          <DownloadVersionPicker
            open={downloadOpen}
            onOpenChange={setDownloadOpen}
            versions={downloadVersions}
            partsInOrder
            title={title}
          />
        </Suspense>
      )}
      {subtitleSearchMounted && (
        <Suspense fallback={null}>
          <SubtitleSearchDialog
            open={subtitleSearchOpen}
            onOpenChange={setSubtitleSearchOpen}
            version={selectedVersion}
            title={title}
            preferredLanguage={item.effective_subtitle_language}
          />
        </Suspense>
      )}
      {watchTogether.sheet}
    </>
  );
}
