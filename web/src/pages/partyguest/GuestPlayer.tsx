import { useEffect, useMemo, useRef, useState } from "react";
import { getDeviceHeaders } from "@/api/deviceIdentity";
import {
  GUEST_PLAYBACK_PATH,
  partyGuestError,
  type PartyGuestError,
  type PartyGuestTitle,
} from "@/api/v2/partyGuest";
import { useT } from "@/i18n";
import type { LocalSubtitleAppearance } from "@/player/components/SubtitleMenu";
import { PlayerLoadingCover } from "@/player/components/PlayerLoadingCover";
import { VideoPlayer } from "@/player/components/VideoPlayer";
import { PlayerConfigProvider, type PlayerConfig } from "@/player/context/PlayerConfigContext";
import { usePlaybackSession } from "@/player/hooks/usePlaybackSession";
import type { SeriesContext } from "@/player/types";
import type { GuestRoomConnection } from "./useGuestRoomConnection";

/** A guest's track picks, by language so the next title can follow them. */
export interface GuestTrackChoice {
  audioLanguage?: string;
  /** Null once the guest turned subtitles off; absent while they never chose. */
  subtitleLanguage?: string | null;
}

interface GuestPlayerProps {
  pass: string;
  title: PartyGuestTitle;
  connection: GuestRoomConnection;
  tracks: GuestTrackChoice;
  onTracksChange: (change: GuestTrackChoice) => void;
  subtitleAppearance: LocalSubtitleAppearance;
  /** Hears every player request the server refused. */
  onRefused: (error: PartyGuestError) => void;
  onRetry: () => void;
  /** Back to the lobby; the guest keeps their place. */
  onExit: () => void;
}

/** Plays the party's title for a guest, who follows the room and chooses only tracks. */
export function GuestPlayer(props: GuestPlayerProps) {
  const { pass, title, onRefused } = props;
  const revision = title.selection_revision;
  const onRefusedRef = useRef(onRefused);
  useEffect(() => {
    onRefusedRef.current = onRefused;
  }, [onRefused]);
  const config = useMemo<PlayerConfig>(
    () => ({
      apiBaseUrl: "/api/v2",
      playbackBasePath: GUEST_PLAYBACK_PATH,
      getAccessToken: () => pass,
      // Media URLs are signed for this guest; the pass must never be in one.
      getMediaToken: () => null,
      getProfileId: () => null,
      getDeviceHeaders,
      partyGuest: {
        getSelectionRevision: () => revision,
        onRefused: (response) => {
          void partyGuestError(response).then((error) => onRefusedRef.current(error));
        },
      },
    }),
    [pass, revision],
  );
  return (
    <PlayerConfigProvider config={config}>
      <GuestPlayback {...props} />
    </PlayerConfigProvider>
  );
}

const NO_VERSIONS: [] = [];
// Guests cannot seek; the player still asks for the intervals.
const SEEK_INTERVALS = { back: 10, forward: 30 };

function GuestPlayback({
  title,
  connection,
  tracks,
  onTracksChange,
  subtitleAppearance,
  onRetry,
  onExit,
}: GuestPlayerProps) {
  const t = useT();
  const audioTracks = useMemo(
    () =>
      (title.audio_tracks ?? []).map((track) => ({
        title: track.label,
        language: track.language,
        codec: track.codec,
        channels: track.channels,
        default: track.default,
      })),
    [title.audio_tracks],
  );
  // The pick made for an earlier title; one made while this title plays goes
  // through the running session.
  const [startTracks] = useState(tracks);
  const startAudioIndex = startTracks.audioLanguage
    ? audioTracks.findIndex((track) => track.language === startTracks.audioLanguage)
    : -1;
  const session = usePlaybackSession(
    `party-guest:${title.selection_revision}`,
    NO_VERSIONS,
    undefined,
    undefined,
    0,
    false,
    "auto",
    null,
    undefined,
    startAudioIndex >= 0 ? startAudioIndex : null,
    undefined,
    undefined,
    false,
  );
  const backdrop = { url: title.backdrop_url, thumbhash: title.backdrop_thumbhash };
  const seriesContext = useMemo<SeriesContext | undefined>(
    () =>
      title.type === "episode"
        ? {
            seriesId: "",
            seriesTitle: title.series_title,
            currentSeason: title.season_number ?? 0,
            currentEpisode: title.episode_number ?? 0,
            episodes: [],
          }
        : undefined,
    [title],
  );

  if (!session.plan || !session.streamUrl || !session.sessionId) {
    if (session.loading) {
      return (
        <PlayerLoadingCover
          backdrop={backdrop}
          label={t("web.partyGuest.player.starting")}
          className="fixed inset-0 z-50"
        />
      );
    }
    const atHostLimit =
      session.errorReason === "stream_limit_reached" ||
      session.errorReason === "transcode_limit_reached";
    return (
      <div className="hud fixed inset-0 z-50 flex items-center justify-center bg-black px-6">
        <div
          role="alert"
          className="hud-card flex w-full max-w-lg flex-col items-center gap-6 px-6 py-10 text-center sm:px-10"
        >
          <p className="text-xl font-semibold tracking-tight wrap-anywhere" dir="auto">
            {atHostLimit
              ? t("web.partyGuest.player.hostLimit", {
                  host: connection.guestRoom?.host_name ?? "",
                })
              : session.errorReason
                ? t("web.partyGuest.player.unplayable")
                : t("web.player.watch.playbackUnavailable")}
          </p>
          {!atHostLimit && session.error ? (
            <p className="text-[0.9375rem] leading-relaxed text-[var(--hud-ash)]">
              {session.error}
            </p>
          ) : null}
          <div className="flex flex-wrap justify-center gap-3">
            <button type="button" className="hud-primary-btn" onClick={onRetry}>
              {t("web.partyGuest.player.retry")}
            </button>
            <button type="button" className="hud-secondary-btn" onClick={onExit}>
              {t("player.goBack")}
            </button>
          </div>
        </div>
      </div>
    );
  }

  return (
    <VideoPlayer
      title={title.title}
      year={title.year}
      seriesContext={seriesContext}
      backdrop={backdrop}
      streamUrl={session.streamUrl}
      plan={session.plan}
      planRevision={session.planRevision}
      browserEngine={session.browserEngine}
      nativeOriginalSupport={session.nativeOriginalSupport}
      shouldAutoPlay={session.shouldAutoPlay}
      replanning={session.replanning}
      replacing={session.replacing}
      replanError={session.error}
      replanErrorTitle={session.errorTitle}
      sessionId={session.sessionId}
      activeFileId={session.mediaFileId}
      subtitleUrls={session.subtitleUrls}
      initialPosition={session.initialPosition}
      onSubtitleTrackChange={session.changeSubtitleTrack}
      onPlanFailure={session.recoverFromFailure}
      onConnectionLost={session.recoverConnection}
      onRetryConnection={session.retryConnection}
      connectionStatus={session.connectionStatus}
      connectionErrorTitle={session.connectionErrorTitle}
      connectionError={session.connectionError}
      connectionEndReason={session.connectionEndReason}
      onPlanInvalidated={session.invalidatePlan}
      onReanchorSeek={session.reanchorSeek}
      preferredSubtitleLanguage={startTracks.subtitleLanguage}
      subtitleMode={startTracks.subtitleLanguage ? "always" : "off"}
      showForcedSubtitles
      intro={null}
      credits={null}
      canEditMarkers={false}
      playbackAttemptId={session.playbackAttemptId}
      onKeptEstimate={session.setKeptEstimate}
      planSummaryFlushRef={session.planSummaryFlushRef}
      duration={session.durationSeconds ?? title.duration_seconds}
      qualityPreference={session.qualityPreference}
      seekIntervals={SEEK_INTERVALS}
      onPlaybackStateChange={({ currentTime, playing }) =>
        session.updatePlaybackState(currentTime, playing)
      }
      onFirstFrame={session.reportFirstFrame}
      onExit={onExit}
      audioTracks={audioTracks}
      activeAudioIndex={session.audioTrackIndex}
      onAudioSelect={(index, position) => {
        onTracksChange({ audioLanguage: audioTracks[index]?.language });
        session.switchAudioTrack(index, position);
      }}
      onSubtitleChanged={(index) =>
        onTracksChange({
          subtitleLanguage:
            index === null
              ? null
              : session.subtitleUrls.find((track) => track.index === index)?.language,
        })
      }
      localSubtitleAppearance={subtitleAppearance}
      watchTogetherRoomId={connection.guestRoom?.room_id}
      watchTogetherConnection={connection}
    />
  );
}
