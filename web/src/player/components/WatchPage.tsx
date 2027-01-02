import { CircleAlert } from "lucide-react";
import "@/styles/player-hud.css";
import { isSourceFallbackReason } from "@/api/v2/watchTogetherSourceFallback";
import { playbackCapabilitiesV2 } from "../start-v2";
import { playerV2Origin } from "../player-v2";
import { useCallback, useEffect, useMemo, useRef, useState } from "react";
import { useQueryClient } from "@tanstack/react-query";
import type { PlayerPlaybackStateChange, WatchPageProps } from "../types";
import type { PlaybackRealtimeEventEnvelope } from "../realtime-protocol";
import { usePlaybackSession } from "../hooks/usePlaybackSession";
import { useMarkerChangeGuard } from "../hooks/useMarkerChangeGuard";
import { usePlayerConfig } from "../context/PlayerConfigContext";
import { resumeVersionForPlan } from "../utils/mediaTimeline";
import { resolvePlayableSubtitles } from "../utils/playableSubtitles";
import {
  patchChapterThumbnail,
  patchVersionMarkers,
  resolveActiveVersionMarkers,
} from "../utils/watchPageMarkers";
import { VideoPlayer } from "./VideoPlayer";
import { PlayerLoadingCover } from "./PlayerLoadingCover";
import { WatchPartyPlaybackGate } from "./WatchPartyPlaybackGate";
import { usePartyUpgrades } from "@/components/watchtogether/usePartyUpgrades";
import { RoomPlayer, type BoundPageProps } from "./RoomPlayer";
import { fetchWatchDetail } from "@/hooks/queries/items";
import { useDeferredWatchTrickplay } from "../hooks/useDeferredTrickplayReady";
import { itemKeys } from "@/hooks/queries/keys";
import { useWatchTogetherRoomConnection } from "../hooks/useWatchTogetherRoomConnection";
import { useTrackChoicePersistence } from "../hooks/useTrackChoicePersistence";
import { toast } from "sonner";
import { useT } from "@/i18n";

/**
 * WatchPage is the top-level player component.
 * Starts a playback session, then renders the VideoPlayer once the stream is ready.
 */
export function WatchPage(props: WatchPageProps) {
  const config = usePlayerConfig();
  return props.watchTogetherRoomId ? (
    <WatchPartyPlaybackGate
      key={`${playerV2Origin(config)}:${props.watchTogetherRoomId}`}
      onExit={props.onExit}
      roomToken={props.watchTogetherRoomToken}
    >
      <ConnectedPlayer {...props} />
    </WatchPartyPlaybackGate>
  ) : (
    <ConnectedPlayer {...props} />
  );
}

function ConnectedPlayer(props: WatchPageProps) {
  const partyUpgrades = usePartyUpgrades(!!props.watchTogetherRoomId);
  const watchTogetherConnection = useWatchTogetherRoomConnection({
    roomId: props.watchTogetherRoomId,
    roomToken: props.watchTogetherRoomToken,
    partyUpgrades,
  });
  return props.watchTogetherRoomId ? (
    <RoomPlayer
      {...props}
      watchTogetherConnection={watchTogetherConnection}
      Player={WatchPagePlayer}
    />
  ) : (
    <WatchPagePlayer {...props} watchTogetherConnection={watchTogetherConnection} />
  );
}

function WatchPagePlayer({
  contentId,
  title,
  year,
  backdrop,
  playbackRequestKey,
  fileId,
  detailFileId,
  versionPicked = false,
  libraryId,
  versions,
  playbackVariants = [],
  subtitles,
  initialPosition,
  forceInitialPosition,
  lineSeconds,
  returnTarget,
  onDropReturnTarget,
  onStartPlayback,
  qualityPreference,
  maxBitrateKbps,
  networkTier,
  explicitAudioTrackIndex,
  initialSubtitleTrackIndexByFileId,
  initialBitmapSubtitleTrackIndexByFileId,
  preferredSubtitleLanguage,
  fallbackSubtitleLanguage,
  preferredSubtitleTrackSignature,
  subtitleMode,
  showForcedSubtitles,
  introSkipMode,
  showMarkerConfidence = false,
  showMarkerSource = false,
  bufferingMode = "always",
  autoSkipRecap,
  canEditMarkers,
  seriesContext,
  onNavigateEpisode,
  onEnded,
  onExit,
  onMinimize,
  resumeHints,
  displayMode,
  onPictureInPictureChange,
  autoEnterPictureInPicture,
  onPlaybackStateChange,
  onPlaybackTransportReady,
  seekIntervals,
  onReturnFromPostRoll,
  watchTogetherRoomId,
  watchTogetherRoomToken,
  watchDetailPending = false,
  live,
  watchTogetherConnection,
}: BoundPageProps) {
  const t = useT();
  const config = usePlayerConfig();
  const queryClient = useQueryClient();
  const chapterRefreshAttemptsRef = useRef<Set<number>>(new Set());
  const [playbackVersions, setPlaybackVersions] = useState(versions);
  const [realtimeConnectionState, setRealtimeConnectionState] = useState<
    "disconnected" | "connecting" | "connected"
  >("disconnected");
  const transitionId = watchTogetherConnection.room?.up_next?.transition_id;
  // The server may schedule Play while the start response is still in flight.
  // Remember the intent for this selection so a late mount still must activate.
  const [partyPrepared] = useState(!!transitionId);
  const preparation = useMemo(
    () =>
      watchTogetherRoomId && transitionId
        ? { room_id: watchTogetherRoomId, transition_id: transitionId }
        : undefined,
    [watchTogetherRoomId, transitionId],
  );

  useEffect(() => {
    setPlaybackVersions(versions);
  }, [versions]);

  const session = usePlaybackSession(
    playbackRequestKey ??
      JSON.stringify([contentId, fileId ?? null, initialPosition, forceInitialPosition]),
    playbackVersions,
    playbackVariants,
    fileId,
    initialPosition,
    forceInitialPosition,
    qualityPreference,
    maxBitrateKbps,
    live ? undefined : resumeHints,
    explicitAudioTrackIndex,
    initialSubtitleTrackIndexByFileId,
    initialBitmapSubtitleTrackIndexByFileId,
    !watchTogetherRoomId,
    bufferingMode,
    versionPicked,
    networkTier,
    live,
    preparation,
  );

  const fallbackHandledRef = useRef<string | null>(null);
  const [pendingFallbackKey, setPendingFallbackKey] = useState<string | null>(null);
  const fallbackRoom = watchTogetherConnection.room;
  const fallbackSource = watchTogetherConnection.fallbackSource;
  const fallbackReason = session.errorReason;
  const fallbackKey =
    watchTogetherRoomId &&
    watchTogetherRoomToken &&
    fallbackRoom &&
    fileId === fallbackRoom.selected_file_id &&
    isSourceFallbackReason(fallbackReason)
      ? `${watchTogetherRoomId}:${watchTogetherRoomToken}:${fallbackRoom.selection_revision}:${fileId}:${session.playbackAttemptId}:${fallbackReason}`
      : null;
  const fallingBack = fallbackKey !== null && pendingFallbackKey === fallbackKey;

  useEffect(() => {
    if (
      !fallbackKey ||
      fallbackHandledRef.current === fallbackKey ||
      !fallbackRoom ||
      !fileId ||
      !isSourceFallbackReason(fallbackReason) ||
      !fallbackRoom.members?.some((member) => member.is_self && member.connected) ||
      watchTogetherConnection.connectionState !== "connected"
    )
      return;
    fallbackHandledRef.current = fallbackKey;
    setPendingFallbackKey(fallbackKey);
    void playbackCapabilitiesV2(config)
      .then((capabilities) => {
        if (!capabilities.features.includes("watch_party_source_fallback_v1")) return null;
        return fallbackSource({
          selectionRevision: fallbackRoom.selection_revision,
          failedFileId: fileId,
          reason: fallbackReason,
        });
      })
      .catch(() => {
        // Keep the original playback refusal if there is no common fallback or
        // the request fails. A fresh playback attempt can try again.
      })
      .finally(() => {
        setPendingFallbackKey((current) => (current === fallbackKey ? null : current));
      });
  }, [
    config,
    fallbackKey,
    fallbackRoom,
    fallbackReason,
    fallbackSource,
    fileId,
    watchTogetherConnection.connectionState,
  ]);

  const initialSubtitleErrorKeyRef = useRef<string | null>(null);
  useEffect(() => {
    if (!session.initialSubtitleError || !session.playbackAttemptId) return;
    const key = `${session.playbackAttemptId}:${session.initialSubtitleError}`;
    if (initialSubtitleErrorKeyRef.current === key) return;
    initialSubtitleErrorKeyRef.current = key;
    toast.error(session.initialSubtitleErrorTitle ?? t("web.player.watch.subtitleTrackUnusable"), {
      description: session.initialSubtitleError,
    });
  }, [
    session.initialSubtitleError,
    session.initialSubtitleErrorTitle,
    session.playbackAttemptId,
    t,
  ]);

  const audioTracks = useMemo(
    () => playbackVersions.find((v) => v.file_id === session.mediaFileId)?.audio_tracks ?? [],
    [playbackVersions, session.mediaFileId],
  );
  const playableSubtitles = useMemo(
    () => resolvePlayableSubtitles(session.subtitleUrls, subtitles),
    [session.subtitleUrls, subtitles],
  );

  const handleSwitchVersion = useCallback(
    (newFileId: number, currentPosition: number, onAdopt?: (planRevision?: number) => void) => {
      session.switchVersion(newFileId, currentPosition, onAdopt);
    },
    [session],
  );

  const activePlaybackVersion = useMemo(
    () => playbackVersions.find((version) => version.file_id === session.mediaFileId),
    [playbackVersions, session.mediaFileId],
  );
  const resumeVersion = resumeVersionForPlan(
    playbackVersions,
    session.plan?.requested_media_file_id,
    activePlaybackVersion,
    session.versionPinned(),
  );
  const trickplayAvailable = activePlaybackVersion?.trickplay_available === true;
  const {
    query: trickplayQuery,
    trickplay,
    markReady: markTrickplayReady,
  } = useDeferredWatchTrickplay(
    contentId,
    session.mediaFileId ?? undefined,
    session.sessionId,
    trickplayAvailable,
  );
  const refetchTrickplay = trickplayQuery.refetch;
  const lastTrickplayRefresh = useRef<{ fileId: number | null; at: number } | null>(null);
  const trickplayRefreshTimer = useRef<ReturnType<typeof setTimeout> | null>(null);
  useEffect(() => {
    lastTrickplayRefresh.current = null;
    return () => {
      if (trickplayRefreshTimer.current !== null) clearTimeout(trickplayRefreshTimer.current);
      trickplayRefreshTimer.current = null;
    };
  }, [session.mediaFileId, trickplayAvailable]);
  useEffect(() => {
    // The query owns retry and polling delays after a manifest request fails.
    if (trickplayQuery.isError && trickplayRefreshTimer.current !== null) {
      clearTimeout(trickplayRefreshTimer.current);
      trickplayRefreshTimer.current = null;
    }
  }, [trickplayQuery.isError]);
  const handleTrickplayError = useCallback(() => {
    if (trickplayQuery.isError) return;
    const now = Date.now();
    const previous = lastTrickplayRefresh.current;
    const refresh = () => {
      trickplayRefreshTimer.current = null;
      lastTrickplayRefresh.current = { fileId: session.mediaFileId, at: Date.now() };
      void refetchTrickplay({ cancelRefetch: false });
    };
    if (previous?.fileId === session.mediaFileId && now - previous.at < 60_000) {
      if (trickplayRefreshTimer.current === null) {
        trickplayRefreshTimer.current = setTimeout(refresh, 60_000 - (now - previous.at));
      }
      return;
    }
    if (trickplayRefreshTimer.current !== null) clearTimeout(trickplayRefreshTimer.current);
    refresh();
  }, [refetchTrickplay, session.mediaFileId, trickplayQuery.isError]);

  const versionPinned = session.versionPinned;
  const handleEnded = useCallback(
    (mediaEndConfirmed: boolean) => {
      const version = resumeVersion ?? activePlaybackVersion;
      onEnded?.({
        positionSeconds: session.durationSeconds ?? 0,
        durationSeconds: session.durationSeconds ?? undefined,
        lastFileId: resumeVersion?.file_id ?? session.mediaFileId,
        lastResolution: version?.resolution,
        lastHDR: version?.hdr,
        lastCodecVideo: version?.codec_video,
        lastEditionKey: version?.edition_key,
        versionPinned: versionPinned(),
        mediaEndConfirmed,
      });
    },
    [
      activePlaybackVersion,
      onEnded,
      resumeVersion,
      session.durationSeconds,
      session.mediaFileId,
      versionPinned,
    ],
  );

  const { saveAudioChoice, saveSubtitleChoice } = useTrackChoicePersistence({
    seriesId: seriesContext?.seriesId ?? contentId,
    audioTracks,
    subtitleTracks: playableSubtitles,
    // Watching a channel changes nothing the library remembers about a title.
    enabled: !live,
  });
  // A viewer's audio pick from the player menu: switch now, save for the series.
  const handleSwitchAudio = useCallback(
    (index: number, currentPosition: number) => {
      session.switchAudioTrack(index, currentPosition);
      saveAudioChoice(index);
    },
    [saveAudioChoice, session],
  );

  const updatePlaybackState = session.updatePlaybackState;
  const handlePlaybackStateChange = useCallback(
    (state: PlayerPlaybackStateChange) => {
      if (state.playing) markTrickplayReady();
      updatePlaybackState(state.currentTime, state.playing);
      onPlaybackStateChange?.(state);
    },
    [markTrickplayReady, onPlaybackStateChange, updatePlaybackState],
  );

  useEffect(() => {
    chapterRefreshAttemptsRef.current.clear();
  }, [contentId, playbackRequestKey]);

  useEffect(() => {
    if (!session.sessionId || !session.mediaFileId || session.loading || session.replacing) {
      return;
    }

    const activeVersion = playbackVersions.find(
      (version) => version.file_id === session.mediaFileId,
    );
    // Only refetch when chapter data is absent (explicit [] means none exist).
    if (!activeVersion || activeVersion.chapters != null) {
      return;
    }

    if (chapterRefreshAttemptsRef.current.has(session.mediaFileId)) {
      return;
    }
    chapterRefreshAttemptsRef.current.add(session.mediaFileId);

    void queryClient
      .fetchQuery({
        queryKey: itemKeys.watchDetail(contentId, detailFileId, libraryId),
        queryFn: () => fetchWatchDetail(contentId, detailFileId, libraryId),
        staleTime: 0,
      })
      .catch(() => {
        // The result arrives through the versions prop. A failed read leaves
        // the chapters as they are. A read that a marker change restarted
        // rejects here only if this call joined it; its replacement still runs.
      });
  }, [
    contentId,
    detailFileId,
    libraryId,
    queryClient,
    session.loading,
    session.mediaFileId,
    session.replacing,
    session.sessionId,
    playbackVersions,
  ]);

  // Channel mode hands a failed start to its host, once per failure.
  const startFailed = !session.plan && !session.loading && !fallingBack && session.error !== null;
  const onStartFailed = live?.onStartFailed;
  const failureTransient = session.errorTransient === true;
  const failureRetryAfter = session.errorRetryAfterSeconds;
  const failureReason = session.errorReason ?? undefined;
  const failureMessage = session.error ?? undefined;
  useEffect(() => {
    if (!startFailed) return;
    onStartFailed?.({
      transient: failureTransient,
      reason: failureReason,
      message: failureMessage,
      ...(failureRetryAfter === undefined ? {} : { retryAfterSeconds: failureRetryAfter }),
    });
  }, [
    failureMessage,
    failureReason,
    failureRetryAfter,
    failureTransient,
    onStartFailed,
    startFailed,
  ]);

  const applyMarkerChange = useMarkerChangeGuard({
    contentId,
    fileId: detailFileId,
    libraryId,
    versions,
    setPlaybackVersions,
    connected: realtimeConnectionState === "connected",
    sessionId: session.sessionId,
    activeFileId: session.mediaFileId,
    busy: session.loading || session.replacing,
  });

  const handleRealtimeEvent = useCallback(
    (event: PlaybackRealtimeEventEnvelope) => {
      if (event.name === "marker_thumbnail_ready") {
        const image = event.payload;
        if (image.file_id !== session.mediaFileId || image.session_id !== session.sessionId) return;
        setPlaybackVersions((current) =>
          current.map((version) =>
            version.file_id !== image.file_id
              ? version
              : {
                  ...version,
                  marker_segments: version.marker_segments?.map((marker) =>
                    marker.kind === image.kind &&
                    marker.start_seconds === image.start_seconds &&
                    marker.end_seconds === image.end_seconds
                      ? {
                          ...marker,
                          thumbnail_url: image.thumbnail_url,
                          thumbnail_thumbhash: image.thumbnail_thumbhash,
                          thumbnail_capture_seconds: image.thumbnail_capture_seconds,
                        }
                      : marker,
                  ),
                },
          ),
        );
        return;
      }
      if (event.name === "chapter_thumbnail_ready") {
        const { file_id, chapter_index, thumbnail_url, thumbnail_thumbhash } = event.payload;
        if (file_id !== session.mediaFileId) {
          return;
        }

        setPlaybackVersions((current) =>
          patchChapterThumbnail(
            current,
            file_id,
            chapter_index,
            thumbnail_url,
            thumbnail_thumbhash,
          ),
        );
        return;
      }

      if (event.name !== "markers_updated") {
        return;
      }

      const {
        file_id,
        intro: nextIntro,
        credits: nextCredits,
        recap: nextRecap,
        preview: nextPreview,
        marker_segments: nextSegments,
      } = event.payload;
      if (file_id !== session.mediaFileId) {
        return;
      }

      applyMarkerChange((current) =>
        patchVersionMarkers(
          current,
          file_id,
          nextIntro,
          nextCredits,
          nextRecap,
          nextPreview,
          nextSegments,
        ),
      );
    },
    [applyMarkerChange, session.mediaFileId, session.sessionId],
  );

  // The plan is the player's contract: without one there is no transport, no
  // timeline and no track inventory to render against.
  if (!session.plan || !session.streamUrl || !session.sessionId) {
    if (session.loading || fallingBack) {
      return (
        <PlayerLoadingCover
          backdrop={backdrop}
          label={
            fallingBack
              ? t("web.player.watch.findingCompatibleVersion")
              : t("web.player.watch.loadingPlayer")
          }
          className="fixed inset-0 z-50"
        >
          {fallingBack ? (
            <span className="text-sm text-[var(--hud-ash)]">
              {t("web.player.watch.findingCompatibleVersion")}
            </span>
          ) : null}
        </PlayerLoadingCover>
      );
    }

    // The channel's page shows this failure in its own words.
    if (onStartFailed) {
      return (
        <PlayerLoadingCover
          backdrop={backdrop}
          label={t("web.player.watch.loadingPlayer")}
          className="fixed inset-0 z-50"
        />
      );
    }

    return (
      <div className="hud fixed inset-0 z-50 flex items-center justify-center bg-black bg-[radial-gradient(ellipse_at_center,rgb(255_255_255/0.06),transparent_60%)] px-6">
        <div
          role="alert"
          className="hud-card flex w-full max-w-lg flex-col items-center gap-6 px-10 py-10 text-center"
        >
          <span
            aria-hidden="true"
            className="flex size-14 items-center justify-center rounded-full bg-white/[0.08] text-[var(--hud-lamp)]"
          >
            <CircleAlert className="size-7" strokeWidth={1.75} />
          </span>
          <div className="space-y-2.5">
            <p className="text-xl font-semibold tracking-tight">
              {session.errorTitle ?? t("web.player.watch.playbackUnavailable")}
            </p>
            <p className="text-[0.9375rem] leading-relaxed text-[var(--hud-ash)]">
              {session.error ?? t("web.player.watch.startFailed")}
            </p>
          </div>
          <button
            onClick={() => {
              void onExit();
            }}
            type="button"
            className="hud-primary-btn min-h-12 px-7"
          >
            {t("player.goBack")}
          </button>
        </div>
      </div>
    );
  }

  // When playback started in parallel with watch/{id} without cached track
  // metadata, original_http audio-track default matching (MP4 or non-first
  // track) waits for the in-flight detail so native-vs-engine routing sees
  // the container's default audio flag.
  const waitingForOriginalAudioMetadata =
    watchDetailPending &&
    playbackVersions.length === 0 &&
    session.plan.delivery === "original_http" &&
    session.plan.selected_tracks.audio != null &&
    ((session.plan.source.container || session.plan.stream.container || "").toLowerCase() ===
      "mp4" ||
      (session.plan.selected_tracks.audio.index ?? 0) > 0);
  if (waitingForOriginalAudioMetadata) {
    return (
      <PlayerLoadingCover
        backdrop={backdrop}
        label={t("web.player.watch.loadingPlayer")}
        className="fixed inset-0 z-50"
      />
    );
  }

  // Find the duration of the selected file so the player knows the total
  // length even when the stream is chunked (no Content-Length header).
  const selectedDuration =
    session.durationSeconds ??
    playbackVersions.find((v) => v.file_id === session.mediaFileId)?.duration ??
    playbackVersions[0]?.duration;
  const selectedVersion =
    playbackVersions.find((v) => v.file_id === session.mediaFileId) ?? playbackVersions[0];
  const activeChapters =
    (playbackVersions.find((v) => v.file_id === session.mediaFileId) ?? selectedVersion)
      ?.chapters ?? [];
  // A channel plays what the schedule says from where the schedule is: none
  // of a library title's skippable parts, episode order or versions apply.
  const activeMarkers = live
    ? { intro: null, credits: null, recap: null, preview: null }
    : resolveActiveVersionMarkers(selectedVersion);

  return (
    <VideoPlayer
      title={title}
      year={year}
      backdrop={backdrop}
      streamUrl={session.streamUrl}
      plan={session.plan}
      planRevision={session.planRevision}
      browserEngine={session.browserEngine}
      nativeOriginalSupport={session.nativeOriginalSupport}
      shouldAutoPlay={session.shouldAutoPlay}
      replanning={session.replanning}
      replacing={session.replacing}
      replanError={fallingBack ? null : session.error}
      replanErrorTitle={session.errorTitle}
      replanErrorTransient={failureTransient}
      replanErrorReason={session.errorReason}
      sessionId={session.sessionId}
      selectedVersion={selectedVersion}
      resumeVersion={resumeVersion}
      versions={live && selectedVersion ? [selectedVersion] : playbackVersions}
      activeFileId={session.mediaFileId}
      chapters={activeChapters}
      trickplay={trickplay}
      trickplayUpdatedAt={trickplayQuery.dataUpdatedAt}
      onTrickplayError={handleTrickplayError}
      onSwitchVersion={watchTogetherRoomId || live ? undefined : handleSwitchVersion}
      subtitleUrls={playableSubtitles}
      initialPosition={session.initialPosition}
      onQualitySelect={session.changeQuality}
      onSubtitleTrackChange={session.changeSubtitleTrack}
      onPlanFailure={session.recoverFromFailure}
      onConnectionLost={session.recoverConnection}
      onRetryConnection={session.retryConnection}
      connectionStatus={session.connectionStatus}
      connectionErrorTitle={session.connectionErrorTitle}
      connectionEndReason={session.connectionEndReason}
      connectionError={session.connectionError}
      onPlanInvalidated={session.invalidatePlan}
      onReanchorSeek={session.reanchorSeek}
      onSeek={session.reportSeek}
      onApplySubtitleTrack={session.applySubtitleTrack}
      preferredSubtitleLanguage={preferredSubtitleLanguage}
      fallbackSubtitleLanguage={fallbackSubtitleLanguage}
      preferredSubtitleTrackSignature={preferredSubtitleTrackSignature}
      subtitleMode={session.initialSubtitleError ? "off" : subtitleMode}
      showForcedSubtitles={session.initialSubtitleError ? false : showForcedSubtitles}
      intro={activeMarkers.intro}
      introSkipMode={live ? "never" : introSkipMode}
      showMarkerConfidence={showMarkerConfidence}
      showMarkerSource={showMarkerSource}
      bufferingMode={bufferingMode}
      bandwidthCapKbps={maxBitrateKbps}
      networkTierRevision={session.networkTierRevision}
      bufferingTitleId={contentId}
      companionContentId={contentId}
      playbackAttemptId={session.playbackAttemptId}
      onKeptEstimate={session.setKeptEstimate}
      onBufferingSummary={(plan, summary, pageEnding) =>
        session.reportEvent("plan_summary", {
          adoptionId: plan.adoption_id,
          diagnostics: { ...summary },
          keepalive: pageEnding,
        })
      }
      planSummaryFlushRef={session.planSummaryFlushRef}
      credits={activeMarkers.credits}
      recap={activeMarkers.recap}
      autoSkipRecap={live ? false : autoSkipRecap}
      lineSeconds={lineSeconds}
      lineFileId={fileId}
      returnTarget={returnTarget}
      onDropReturnTarget={onDropReturnTarget}
      onStartPlayback={onStartPlayback}
      preview={activeMarkers.preview}
      markerSegments={live ? undefined : selectedVersion?.marker_segments}
      canEditMarkers={live ? false : canEditMarkers}
      onMarkersEdited={(editedFileId, markers) =>
        applyMarkerChange((current) =>
          patchVersionMarkers(
            current,
            editedFileId,
            markers.intro,
            markers.credits,
            markers.recap,
            markers.preview,
          ),
        )
      }
      duration={selectedDuration}
      // The session's preference, not the caller's: the server normalizes what
      // was requested and the menu has to light up whatever it settled on.
      qualityPreference={session.qualityPreference}
      seriesContext={live ? undefined : seriesContext}
      onNavigateEpisode={live ? undefined : onNavigateEpisode}
      displayMode={displayMode}
      onPictureInPictureChange={onPictureInPictureChange}
      autoEnterPictureInPicture={autoEnterPictureInPicture}
      onPlaybackStateChange={handlePlaybackStateChange}
      onPlaybackTransportReady={onPlaybackTransportReady}
      seekIntervals={seekIntervals}
      onFirstFrame={session.reportFirstFrame}
      onRealtimeEvent={handleRealtimeEvent}
      onRealtimeConnectionStateChange={setRealtimeConnectionState}
      onExit={onExit}
      onMinimize={watchTogetherRoomId || live ? undefined : onMinimize}
      onEnded={watchTogetherRoomId ? undefined : handleEnded}
      onRefreshSubtitles={session.refreshSubtitles}
      audioTracks={audioTracks}
      activeAudioIndex={session.audioTrackIndex}
      onAudioSelect={handleSwitchAudio}
      onSubtitleChanged={saveSubtitleChoice}
      onReturnFromPostRoll={onReturnFromPostRoll}
      partyPrepared={partyPrepared}
      watchTogetherRoomId={watchTogetherRoomId}
      watchTogetherConnection={watchTogetherConnection}
      live={live}
    />
  );
}
