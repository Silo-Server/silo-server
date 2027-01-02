import {
  lazy,
  Suspense,
  useCallback,
  useEffect,
  useLayoutEffect,
  useMemo,
  useRef,
  useState,
  type ReactNode,
} from "react";
import { Navigate, useLocation, useNavigate, useParams, useSearchParams } from "react-router";
import { Maximize2, X } from "lucide-react";
import { toast } from "sonner";
import "@/styles/player-hud.css";
import "@/styles/live-tv.css";
import type { WatchDetail } from "@/api/types";
import { isNotFoundProblem, v2ErrorText } from "@/api/v2/request";
import type { TVChannel, TVOnNowItem } from "@/api/v2/tv";
import { ChannelBar } from "@/components/tv/ChannelBar";
import { ChannelHud, type ChannelHudNext } from "@/components/tv/ChannelHud";
import { PlayerProgramDetails } from "@/components/tv/PlayerProgramDetails";
import { LiveButton } from "@/components/tv/LiveButton";
import { ChannelOverlay } from "@/components/tv/ChannelOverlay";
import { ChannelTray } from "@/components/tv/ChannelTray";
import { channelName, watchHref } from "@/components/tv/channelName";
import { liveRefusalText } from "@/components/tv/liveRefusalText";
import { CaptionWishContext, useCaptionWish } from "@/components/tv/useLiveCaptions";
import { ChannelScreenLogo, type TuneShowing } from "@/components/tv/ChannelScreenLogo";
import { LiveTuneCover } from "@/components/tv/LiveTuneCover";
import { upcomingTime } from "@/components/tv/programText";
import { browseOf, type WatchEntryState } from "@/components/tv/watchEntry";
import { useQueryClient } from "@tanstack/react-query";
import { itemKeys } from "@/hooks/queries/keys";
import { fetchWatchDetail, useWatchDetail } from "@/hooks/queries/items";
import { usePlaybackNetworkTier } from "@/hooks/queries/qualityPreference";
import { useSeekPreferences } from "@/hooks/queries/seekPreferences";
import {
  settingsCapabilitiesSupportKey,
  useEffectiveSettings,
  useSetSettingValue,
  useSettingsCapabilities,
  useSettingValue,
} from "@/hooks/queries/settingValues";
import {
  useLiveTVAvailable,
  useSetTVFavorite,
  useTVChannel,
  useTVProfileId,
} from "@/hooks/queries/tv";
import { useChannelLineup, useFirstChannel } from "@/hooks/useChannelLineup";
import { useChannelTuner } from "@/hooks/useChannelTuner";
import { useLiveSession } from "@/hooks/useLiveSession";
import { useTVPlaying } from "@/hooks/useTVPlaying";
import { titleWithYear } from "@/lib/tv/onNow";
import { useOnScreenLogos } from "@/hooks/useOnScreenLogos";
import { useTVTimeZone } from "@/hooks/useTVTimeZone";
import { useOptionalAuth } from "@/hooks/useAuth";
import { LeavePartyDialog } from "@/pages/watchtogether/LeavePartyDialog";
import { activeRecentRoom } from "@/pages/watchtogether/hooks/useRecentRooms";
import { useCurrentProfile } from "@/hooks/useCurrentProfile";
import { useDocumentTitle } from "@/hooks/useDocumentTitle";
import { useServerNow } from "@/hooks/useServerNow";
import { useT } from "@/i18n";
import { SETTING_KEYS } from "@/lib/settingsContract";
import { livePositionSeconds, type OnAirTune } from "@/lib/tv/channelTuner";
import { useLastFrameScope } from "@/lib/tv/lastFrame";
import { isUnlisted } from "@/lib/tv/guide";
import { quietSpans } from "@/lib/tv/onScreenLogo";
import { LIVE_PATH } from "@/lib/tv/paths";
import { timeZoneAbbreviation } from "@/lib/tv/timeZone";
import { guideTargetParams, type GuideTarget } from "@/lib/tv/upcomingMatch";
import { ChannelMessage } from "@/pages/tv/ChannelMessage";
import { LiveChannel } from "@/pages/tv/LiveChannel";
import { useDockedGuideKeys } from "@/pages/tv/useDockedGuideKeys";
import {
  resolutionScore,
  selectChannelVersion,
} from "@/pages/ItemDetail/components/versionRankingUtils";
import { buildWatchPageProps, createWatchRouteRequest } from "@/pages/watchRouteHelpers";
import { playbackQualitySettings } from "@/playback/playbackQualitySettings";
import { PlaybackConfigProvider } from "@/playback/PlaybackConfigProvider";
import { useWatchPlaybackController } from "@/playback/watchPlaybackContext";
import { lastBufferingMode } from "@/player/buffering-mode-memory";
import { PlayerCaptionContext } from "@/player/context/PlayerCaptionContext";
import { usePlayerConfig } from "@/player/context/PlayerConfigContext";
import { resolveMarkerRegions } from "@/player/utils/watchPageMarkers";
import { playerV2Origin } from "@/player/player-v2";
import { PlayerFullscreenRootContext } from "@/player/context/PlayerFullscreenContext";
import type {
  PlayerLiveMode,
  PlayerPlaybackStateChange,
  PlayerPlaybackTransport,
  PlayerStartFailure,
} from "@/player/types";

const LiveTV = lazy(() => import("./LiveTV"));
const WatchPage = lazy(() =>
  import("@/player/components/WatchPage").then((module) => ({ default: module.WatchPage })),
);

/** One notice for a refused change: a second one takes its place. */
const SWITCH_REFUSED_TOAST = "tv-switch-refused";
// Further behind the channel than this reads as "paused or rewound", not as
// the second or two a stream needs to start.
const BEHIND_LIVE_SECONDS = 5;
// A play starts where the channel is when it is asked for, and shows its first
// picture a moment later. That delay is the start's, not the viewer's: up to
// this much of it still counts as live.
const START_ALLOWANCE_SECONDS = 15;
// Two reports of a playing picture are closer than this. A longer step is a
// seek, as to where a play starts, and says nothing of when the picture moved.
const PLAYED_STEP_SECONDS = 2;
// The channel is remembered once the viewer has stayed on it this long, so
// zapping through the lineup writes nothing.
const LAST_CHANNEL_DWELL_MS = 5_000;
// How long a play that did not start waits before the next try; each failure
// in a row waits longer.
const START_RETRY_MS = [5_000, 15_000, 30_000, 60_000];
// A play has to keep its picture this long before the failures before it stop
// counting, so one that breaks right after every start still backs off.
const START_SETTLED_MS = 30_000;
// After a refused change, channel up and down count from the channel that was
// refused for this long without a press.
const STEP_FROM_REFUSED_MS = 60_000;
// A stream that stops further than this from the end of its file did not
// reach it: the stream broke, the program is not over.
const EARLY_END_SECONDS = 10;

/** A play that did not start, and when the channel may try again. */
interface StartFailure {
  /** The play that failed. */
  playKey: string;
  /** The same start may work in a moment; otherwise only the next program can. */
  transient: boolean;
  notBeforeMs: number;
  /** Why, for the viewer; only a refusal that stands says it. */
  message?: string;
}

const FOUR_K = resolutionScore("2160p");

const LIMIT_REACHED_TOAST = "tv-live-limit-reached";
// Longer than most: the viewer was watching, not waiting for a message.
const LIMIT_REACHED_TOAST_MS = 10_000;

const HALF_HOUR_MS = 30 * 60 * 1000;

/** Without an id in the address: opens the channel this device tuned last, else the first one listed. */
function slotNext(slot: TVOnNowItem["next"]): ChannelHudNext | null {
  return slot
    ? {
        program: slot.program,
        year: slot.summary?.year,
        startMs: Date.parse(slot.program.start_at),
      }
    : null;
}

export default function TVWatch() {
  const t = useT();
  const { channelId } = useParams<{ channelId: string }>();
  const capability = useLiveTVAvailable();

  if (capability.isPending) return <ChannelMessage busy title={t("web.tv.player.tuning")} />;
  if (!capability.available) return <Navigate to={LIVE_PATH} replace />;
  return channelId ? <ChannelEntry channelId={channelId} /> : <LastChannelRedirect />;
}

// Mounting ChannelPlayer stops library playback and tunes immediately. Decide
// once on entry so channel changes can keep the same live session.
function ChannelEntry({ channelId }: { channelId: string }) {
  const auth = useOptionalAuth();
  const userId = auth?.user?.id;
  const profileId = auth?.profile?.id;
  const navigate = useNavigate();
  const [room, setRoom] = useState(() =>
    userId != null && profileId ? activeRecentRoom(userId, profileId) : null,
  );
  if (!room) {
    return (
      <PlaybackConfigProvider>
        <ChannelPlayer channelId={channelId} />
      </PlaybackConfigProvider>
    );
  }
  if (room.user_id !== userId || room.profile_id !== profileId) {
    return <Navigate to={LIVE_PATH} replace />;
  }
  return (
    <LeavePartyDialog
      room={room}
      onCancel={() => navigate(LIVE_PATH, { replace: true })}
      onPlay={() => setRoom(null)}
    />
  );
}

function LastChannelRedirect() {
  const t = useT();
  const lastChannel = useSettingValue<string | null>(SETTING_KEYS.TV_LAST_CHANNEL);
  // With no channel remembered, the lineup's first: one channel is read, not the lineup.
  const first = useFirstChannel({ enabled: !lastChannel.isPending && !lastChannel.value });
  // The remembered channel may have left the lineup; tuning it decides, and
  // the player falls back to the first listed channel on "not found".
  if (lastChannel.isPending || (!lastChannel.value && first.isPending)) {
    return <ChannelMessage busy title={t("web.tv.player.tuning")} />;
  }
  const target = lastChannel.value || first.data?.id;
  if (!target) return <Navigate to={LIVE_PATH} replace />;
  return (
    <Navigate
      to={watchHref({ id: target })}
      replace
      state={{ restoredChannel: Boolean(lastChannel.value) }}
    />
  );
}

function ChannelPlayer({ channelId }: { channelId: string }) {
  const t = useT();
  const navigate = useNavigate();
  const location = useLocation();
  // Guide links tune a channel without the dock or its filter parameters.
  const [captionTarget, setCaptionTarget] = useState<HTMLDivElement | null>(null);
  // Captions stay as the viewer has them from channel to channel, until the page closes.
  const captionWish = useCaptionWish();
  const [dockToggleTarget, setDockToggleTarget] = useState<HTMLDivElement | null>(null);
  const [params, setParams] = useSearchParams();
  const docked = params.get("dock") === "1";
  const opener = useRef<HTMLElement | null>(null);
  const restoreButton = useRef<HTMLButtonElement>(null);
  const profile = useTVProfileId();
  // The page the viewer opened the channel from, kept across channel changes
  // and the guide beside the picture: Exit goes back to it.
  const entry = location.state as WatchEntryState | null;
  const browse = entry?.profile === undefined || entry.profile === profile ? entry?.browse : "";
  const by = entry?.by;
  const openGuide = useCallback(
    (target?: GuideTarget) => {
      opener.current =
        document.activeElement instanceof HTMLElement ? document.activeElement : null;
      // The guide opens menus in the document body, outside the player.
      if (document.fullscreenElement) void document.exitFullscreen().catch(() => {});
      const guide = new URLSearchParams({ dock: "1", view: "grid" });
      // The channel list searches every channel. An empty group is all of
      // them, where a plain address would bring back the filter last used.
      if (target) guide.set("group", "");
      setParams(target ? guideTargetParams(guide, target) : guide, {
        replace: true,
        state: { browse, profile },
      });
    },
    [browse, profile, setParams],
  );
  const restore = () => {
    setParams({}, { replace: true, state: { browse: browse ?? browseOf(params), profile } });
  };
  useLayoutEffect(() => {
    if (docked) restoreButton.current?.focus();
    else if (opener.current) {
      opener.current.focus({ preventScroll: true });
      opener.current = null;
    }
  }, [docked]);
  const restoredChannel =
    (location.state as { restoredChannel?: boolean } | null)?.restoredChannel === true;
  const { profile: currentProfile } = useCurrentProfile();
  // The last channel's picture, kept for the cover of the next, is this
  // profile's and this watching's only.
  useLastFrameScope(currentProfile?.id);
  const playerConfig = usePlayerConfig();
  const rootRef = useRef<HTMLDivElement>(null);

  // A title playing in the background bar would play under the channel.
  const libraryPlayback = useWatchPlaybackController();
  const stopLibraryPlayback = libraryPlayback.stopPlayback;
  const libraryPlaying = libraryPlayback.state.request != null;
  useEffect(() => {
    if (libraryPlaying) stopLibraryPlayback();
  }, [libraryPlaying, stopLibraryPlayback]);

  // -- Playback settings, as the library player reads them --
  const networkTier = usePlaybackNetworkTier();
  const settingsCapabilities = useSettingsCapabilities();
  const supportsCellularQuality = settingsCapabilitiesSupportKey(
    settingsCapabilities.data,
    SETTING_KEYS.PLAYBACK_CELLULAR_PREFERRED_QUALITY,
  );
  const { data: playbackSettings } = useEffectiveSettings({
    keys: [
      SETTING_KEYS.PLAYBACK_PREFERRED_QUALITY,
      SETTING_KEYS.PLAYBACK_MAX_BITRATE_KBPS,
      ...(supportsCellularQuality
        ? [
            SETTING_KEYS.PLAYBACK_CELLULAR_PREFERRED_QUALITY,
            SETTING_KEYS.PLAYBACK_CELLULAR_MAX_BITRATE_KBPS,
          ]
        : []),
    ],
  });
  const quality = playbackQualitySettings(playbackSettings, networkTier);
  // On a metered link the limit is another setting, which an older server lacks.
  const limitKnown =
    playbackSettings !== undefined &&
    (networkTier === "unmetered" || settingsCapabilities.data !== undefined);

  const { state, programEnded, recheck } = useChannelTuner(channelId);
  // A live channel plays through a session; a scheduled one ends it. While
  // the tuner has not said which this channel is, the session is left alone,
  // so going from one live channel to the next is a switch.
  // Time no guide listing covers has no program to name.
  const liveProgram =
    state?.status === "live" && !isUnlisted(state.program) ? state.program : undefined;
  const liveSession = useLiveSession(
    !state || state.status === "tuning" || state.status === "error"
      ? undefined
      : state.status === "live"
        ? state.channelId
        : null,
    playerConfig,
    channelId,
    limitKnown ? (quality.maxBitrateKbps ?? null) : undefined,
  );
  // The channels around this one, for channel up and down: a few, never the lineup.
  const lineup = useChannelLineup(channelId);
  // A step that was refused: back on the channel it was made from, the keys
  // count from the refused one, or dead channels would be the end of the lineup.
  const [refusedStep, setRefusedStep] = useState<{ from: string; to: string } | null>(null);
  const beside = useChannelLineup(refusedStep?.from === channelId ? refusedStep.to : channelId);
  // A channel the profile hid from its lists still opens and tunes by id. So
  // does any channel while the list itself cannot be read: the tune and the
  // play do not depend on it.
  const unlistedChannel = useTVChannel(
    lineup.listed === false || lineup.isError ? channelId : undefined,
  );
  // The player's own tune says what is playing. What follows comes from the
  // channel's own On Now read: one small request, also for a channel the
  // profile unlisted, with the programs after the one on air. It is walked
  // by the clock between reads, so it is right on a channel of short clips.
  // The channel switcher reads what every channel shows by itself, while it
  // is open (ChannelTray).
  const channelPlaying = useTVPlaying(channelId, { enabled: true });
  const knownChannel = lineup.channel ?? unlistedChannel.data ?? channelPlaying.channel;
  // A successful tune already identifies the file to play. Missing guide
  // metadata should only hide actions that require the channel record.
  const scheduled = state?.status === "on_air";
  const channel = useMemo<TVChannel | undefined>(
    () =>
      knownChannel ??
      (scheduled
        ? {
            id: channelId,
            name: t("web.tv.title"),
            mode: "scheduled",
            tags: [],
            favorite: false,
            listed: false,
          }
        : undefined),
    [channelId, knownChannel, scheduled, t],
  );
  useDocumentTitle(!docked && channel ? channelName(channel) : t("web.tv.title"));
  const setFavorite = useSetTVFavorite();
  const markFavorite = setFavorite.mutate;
  const isFavorite = knownChannel?.favorite;
  const toggleFavorite = useCallback(() => {
    if (isFavorite === undefined) return;
    markFavorite(
      { channelId, favorite: !isFavorite },
      // The star turns back by itself; the controls may be hidden by then.
      { onError: (error) => toast.error(v2ErrorText(error, t("web.tv.favorite.saveFailed"))) },
    );
  }, [channelId, isFavorite, markFavorite, t]);

  // Steps pressed before the page has drawn the channel of the one before, or
  // before it knows the channel beside this one, wait: none is lost, and each
  // goes on from the last.
  const steps = useRef<("up" | "down")[]>([]);
  // A step leads to a channel the page has not drawn yet.
  const stepping = useRef(false);
  const goToChannel = useCallback(
    (id: string, by?: WatchEntryState["by"]) => {
      stepping.current = by === "step";
      // The viewer's own pick is where they want to be.
      if (!by) steps.current = [];
      navigate(watchHref({ id }), {
        replace: true,
        state: { browse, by, profile } satisfies WatchEntryState,
      });
    },
    [browse, navigate, profile],
  );
  const exitToGuide = useCallback(() => {
    if (document.fullscreenElement) document.exitFullscreen().catch(() => {});
    navigate(
      { pathname: LIVE_PATH, search: docked ? browseOf(params) : browse },
      { replace: true, state: { profile } },
    );
  }, [browse, navigate, docked, params, profile]);

  // The channel that last had the picture, live or scheduled, unless it had
  // stopped by the time the viewer left it. With none, a scheduled one that is
  // still loading will do.
  const [pictureOn, setPictureOn] = useState<string>();
  const session = liveSession.state;
  // What a session says of a channel is past once the channel is a scheduled one.
  const current = !scheduled && session.status !== "idle" && session.channelId === channelId;
  const shown = current ? session : undefined;
  const refused = shown?.status === "refused" ? shown : undefined;
  if (shown?.status === "playing" && pictureOn !== channelId) setPictureOn(channelId);
  if (scheduled && pictureOn === undefined) setPictureOn(channelId);
  if ((refused || shown?.status === "ended") && pictureOn === channelId) setPictureOn(undefined);

  // A change that was refused goes back to that channel, and says there why
  // the one asked for did not start. With the server out of reach there is
  // nothing to go back to.
  const refusal = refused?.refusal;
  const backTo =
    refusal && refusal.kind !== "unreachable" ? (pictureOn ?? refused?.backTo) : undefined;
  const askedFor = knownChannel && channelName(knownChannel);
  useEffect(() => {
    if (!backTo || !refusal) return;
    const { title, detail } = liveRefusalText(refusal);
    const reason = t(detail ?? title);
    if (askedFor)
      toast.error(t("tv.live.switchFailed", { channel: askedFor }), {
        id: SWITCH_REFUSED_TOAST,
        description: reason,
      });
    else toast.error(reason, { id: SWITCH_REFUSED_TOAST });
    // One picked some other way leaves the keys where the picture is.
    setRefusedStep(by === "step" ? { from: backTo, to: channelId } : null);
    goToChannel(backTo, "return");
  }, [askedFor, backTo, by, channelId, goToChannel, refusal, t]);
  // A channel stopped by the stream limits has nothing to offer here: starting
  // it again would most likely be refused. The viewer goes back to the guide,
  // and is told there.
  const limitReached = shown?.status === "ended" && shown.reason === "outranked";
  useEffect(() => {
    if (!limitReached) return;
    toast.error(t("web.tv.live.ended.title"), {
      id: LIMIT_REACHED_TOAST,
      description: t("web.tv.live.ended.outranked"),
      duration: LIMIT_REACHED_TOAST_MS,
    });
    exitToGuide();
  }, [exitToGuide, limitReached, t]);
  // Until another channel has the picture or was picked some other way, or the
  // keys have rested a while. Not when the one gone back to does not start.
  const elsewhere = refusedStep !== null && channelId !== refusedStep.from;
  if (elsewhere && (by !== "step" || pictureOn === channelId)) setRefusedStep(null);
  useEffect(() => {
    if (!refusedStep) return;
    const timer = setTimeout(() => setRefusedStep(null), STEP_FROM_REFUSED_MS);
    return () => clearTimeout(timer);
  }, [refusedStep]);

  // The channel playing is passed over too: a key always goes somewhere else.
  const upId = beside.upId === channelId ? lineup.upId : beside.upId;
  const downId = beside.downId === channelId ? lineup.downId : beside.downId;
  const takeStep = () => {
    const way = steps.current[0];
    if (!way || stepping.current) return;
    const id = way === "up" ? upId : downId;
    if (id) {
      steps.current.shift();
      goToChannel(id, "step");
    } else if (!beside.reading && !lineup.reading) steps.current = [];
  };
  useEffect(() => {
    stepping.current = false;
    // Picked in the guide beside the picture, which goes there by itself.
    if (!by) steps.current = [];
  }, [by, location.key]);
  useEffect(takeStep);
  const step = (way: "up" | "down") => {
    steps.current.push(way);
    takeStep();
  };
  const stepRef = useRef(step);
  stepRef.current = step;
  const channelUp = upId ? () => step("up") : undefined;
  const channelDown = downId ? () => step("down") : undefined;

  // Channel keys: a remote's own, and Page Up / Page Down on a keyboard, which
  // are the guide's while it is docked. The arrow keys already mean volume and
  // skip in the player.
  const dockRef = useRef<HTMLDivElement>(null);
  useDockedGuideKeys(dockRef, docked);
  useEffect(() => {
    const onKeyDown = (event: KeyboardEvent) => {
      if (event.defaultPrevented || event.altKey || event.ctrlKey || event.metaKey) return;
      const target = event.target as HTMLElement | null;
      if (target?.closest?.('input, textarea, select, [contenteditable], dialog, [role="dialog"]'))
        return;
      const up = event.key === "ChannelUp" || (!docked && event.key === "PageUp");
      const down = event.key === "ChannelDown" || (!docked && event.key === "PageDown");
      if (!up && !down) return;
      event.preventDefault();
      // A held key goes as fast as the page can follow, and ends when it is let go.
      if (event.repeat && (stepping.current || steps.current.length > 0)) return;
      stepRef.current(up ? "up" : "down");
    };
    document.addEventListener("keydown", onKeyDown);
    return () => document.removeEventListener("keydown", onKeyDown);
  }, [docked]);

  // The remembered channel is gone from this profile's lineup: the first
  // listed channel takes its place.
  const fallbackId = lineup.firstId;
  const fallBack =
    state?.status === "not_found" && restoredChannel && fallbackId && fallbackId !== channelId;
  useEffect(() => {
    if (fallBack) goToChannel(fallbackId);
  }, [fallBack, fallbackId, goToChannel]);

  // Remember the channel for this device once the viewer has stayed on it.
  const setSetting = useSetSettingValue();
  const rememberChannel = setSetting.mutate;
  const lastChannel = useSettingValue<string | null>(SETTING_KEYS.TV_LAST_CHANNEL);
  const tunedChannelId =
    state?.status === "on_air" || state?.status === "live" ? state.channelId : null;
  // Once for each channel this tab is put on, and not again when the stored
  // one changes: another tab on another channel writes it too, and two that
  // each put their own back would take turns for as long as both are open.
  const lastChannelKnown = !lastChannel.isPending;
  const storedLastChannel = useRef(lastChannel.value);
  useEffect(() => {
    storedLastChannel.current = lastChannel.value;
  });
  useEffect(() => {
    if (!tunedChannelId || !lastChannelKnown) return;
    const timer = setTimeout(() => {
      if (storedLastChannel.current === tunedChannelId) return;
      rememberChannel({
        key: SETTING_KEYS.TV_LAST_CHANNEL,
        value: tunedChannelId,
        identity: { scope: "profile_device" },
      });
    }, LAST_CHANNEL_DWELL_MS);
    return () => clearTimeout(timer);
  }, [lastChannelKnown, rememberChannel, tunedChannelId]);

  const onAir = state?.status === "on_air" ? state : null;
  const mediaItemId = onAir?.tune.mediaItemId;
  const queryClient = useQueryClient();
  const end = onAir?.tune.slotEndAtMs;
  const offset = onAir?.tune.clockOffsetMs;
  const nextId = channelPlaying.listed.find(
    ({ program }) => program.channel_id === channelId && Date.parse(program.start_at) === end,
  )?.program.media_item_id;
  useEffect(() => {
    if (!nextId || nextId === mediaItemId || end === undefined || offset === undefined) return;
    const boundary = end - offset;
    const queryKey = [...itemKeys.watchDetail(nextId), "channel", channelId, boundary];
    const timer = setTimeout(
      async () => {
        if (document.hidden || Date.now() >= boundary) return;
        try {
          // On Now names the title, but only tune pins the file. With several
          // versions the chosen library, markers and edition can differ.
          const detail = await queryClient.fetchQuery({
            queryKey,
            queryFn: ({ signal }) => fetchWatchDetail(nextId, undefined, undefined, { signal }),
            retry: false,
            networkMode: "always",
          });
          const read = queryClient.getQueryState(queryKey);
          if (
            !read ||
            read.isInvalidated ||
            read.data !== detail ||
            detail.content_id !== nextId ||
            detail.versions.length !== 1
          )
            return;
          const fileId = detail.versions[0]!.file_id;
          const pinned = itemKeys.watchDetail(nextId, fileId);
          if (fileId > 0 && !queryClient.getQueryState(pinned)) {
            queryClient.setQueryData(pinned, detail);
          }
        } catch {
          // The ordinary lookup at the boundary handles errors and retries.
        }
      },
      Math.max(0, boundary - Date.now() - 8_000),
    );
    return () => {
      clearTimeout(timer);
      queryClient.removeQueries({ queryKey, exact: true });
    };
  }, [channelId, currentProfile?.id, end, mediaItemId, nextId, offset, queryClient]);

  const item = useWatchDetail(mediaItemId, onAir?.tune.fileId);
  // The play cannot be prepared: its catalog item did not load.
  const lookupError = mediaItemId !== undefined && item.isError ? item.error : null;
  // "Not found" is the server's answer: this profile cannot read what the
  // schedule names, and asking again changes nothing. Anything else may pass.
  const lookupRefused = lookupError !== null && isNotFoundProblem(lookupError);
  const lookupFailed = lookupError !== null && !lookupRefused;

  // What the player shows: the last play whose catalog item has loaded. A
  // re-tune that names the same program keeps it, so the stream plays on.
  const [playing, setPlaying] = useState<{
    channelId: string;
    playKey: string;
    /** The file the schedule names, which the item was read for. */
    scheduledFileId: number;
    /** The version asked for. The server may play another. */
    fileId: number;
    programTitle: string;
    item: WatchDetail;
  } | null>(null);
  const preferredQuality = quality.qualityPreference ?? currentProfile?.quality_preference;
  const readyItem = item.data && item.data.content_id === mediaItemId ? item.data : null;
  const playKey = onAir?.playKey;
  const onAirFileId = onAir?.tune.fileId;
  const onAirTitle = onAir?.tune.program.title;
  useEffect(() => {
    if (playKey === undefined || onAirFileId === undefined || onAirTitle === undefined) {
      setPlaying(null);
      return;
    }
    if (!readyItem) return;
    setPlaying((current) => {
      if (current?.playKey === playKey) {
        // A play keeps the version it started with.
        return current.item === readyItem ? current : { ...current, item: readyItem };
      }
      return {
        channelId,
        playKey,
        scheduledFileId: onAirFileId,
        fileId: selectChannelVersion(
          onAirFileId,
          readyItem.versions,
          readyItem.playback_variants,
          preferredQuality,
        ),
        programTitle: onAirTitle,
        item: readyItem,
      };
    });
  }, [channelId, onAirFileId, onAirTitle, playKey, preferredQuality, readyItem]);

  // -- A play that did not start --
  const tuneRef = useRef<OnAirTune | null>(null);
  tuneRef.current = onAir?.tune ?? null;
  const [startFailure, setStartFailure] = useState<StartFailure | null>(null);
  // Bumped for each new try of the same play, so the player starts over.
  const [startAttempt, setStartAttempt] = useState(0);
  const startFailuresRef = useRef(0);
  const playingRef = useRef(playing);
  playingRef.current = playing;
  useEffect(() => {
    startFailuresRef.current = 0;
    setStartFailure(null);
  }, [channelId]);
  /** The wait before the next try of anything that failed, longer each time in a row. */
  const nextRetryDelayMs = useCallback((retryAfterSeconds?: number) => {
    const delay = START_RETRY_MS[Math.min(startFailuresRef.current, START_RETRY_MS.length - 1)]!;
    startFailuresRef.current += 1;
    // The server's own wait (`Retry-After`) is honored when it is the longer one.
    return Math.max(delay, (retryAfterSeconds ?? 0) * 1000);
  }, []);
  const handleStartFailed = useCallback(
    (failure: PlayerStartFailure) => {
      const failed = playingRef.current;
      if (!failed) return;
      const failedKey = failed.playKey;
      // The server looks for another version only after it refuses a plan. A
      // chosen file that is gone gets no plan, and the scheduled one may be there.
      if (
        !failure.transient &&
        failure.reason === undefined &&
        failed.fileId !== failed.scheduledFileId
      ) {
        setPlaying({ ...failed, fileId: failed.scheduledFileId });
        setStartAttempt((attempt) => attempt + 1);
        return;
      }
      const only4K =
        failure.reason === "no_alternate_version" &&
        failed.item.versions.every((v) => resolutionScore(v.resolution) >= FOUR_K);
      setStartFailure({
        playKey: failedKey,
        transient: failure.transient,
        notBeforeMs: Date.now() + nextRetryDelayMs(failure.retryAfterSeconds),
        message: only4K ? t("web.tv.player.startFailed.only4K") : failure.message,
      });
      // A refusal can mean the schedule no longer holds this program (its file
      // is gone): the channel is asked again, and shows what it answers.
      if (!failure.transient) recheck();
    },
    [nextRetryDelayMs, recheck, t],
  );
  // A start the server refused fails the same way until the schedule moves
  // on, so it waits for the next program; one that failed in passing is tried
  // again after its delay. Neither tries sooner than the delay.
  const shownPlayKey = playing?.playKey;
  useEffect(() => {
    if (!startFailure) return;
    // The play the player would start, not the one the tuner has moved to:
    // until the next program's item has loaded, the failed one is still it.
    const programMoved = shownPlayKey !== undefined && shownPlayKey !== startFailure.playKey;
    if (!startFailure.transient && !programMoved) return;
    const timer = setTimeout(
      () => {
        setStartFailure(null);
        setStartAttempt((attempt) => attempt + 1);
      },
      Math.max(0, startFailure.notBeforeMs - Date.now()),
    );
    return () => clearTimeout(timer);
  }, [shownPlayKey, startFailure]);

  // A catalog read that failed in passing is read again on the same ladder, so
  // one timeout at a rollover does not blank the whole slot.
  const refetchItem = item.refetch;
  useEffect(() => {
    if (!lookupFailed) return;
    const timer = setTimeout(() => void refetchItem(), nextRetryDelayMs());
    return () => clearTimeout(timer);
    // `lookupError` changes with each failed read, which arms the next try.
  }, [lookupError, lookupFailed, nextRetryDelayMs, refetchItem]);

  // The version on screen, which can be another than the one asked for.
  const play = `${playing?.playKey}:${startAttempt}`;
  const [onScreen, setOnScreen] = useState<{ play: string; fileId: number }>();
  const versionOf = (fileId?: number) => playing?.item.versions?.find((v) => v.file_id === fileId);
  const playedVersion =
    (onScreen?.play === play ? versionOf(onScreen.fileId) : undefined) ??
    versionOf(playing?.fileId);
  // Every version ends with the slot, as the server starts them, so one of
  // another length than the scheduled file is at another position.
  const scheduledLength = versionOf(playing?.scheduledFileId)?.duration;
  const shift =
    playedVersion?.duration && scheduledLength ? playedVersion.duration - scheduledLength : 0;
  // A shorter version joined before its beginning is due starts at once, and
  // stays that far ahead (`lead`) for as long as it plays.
  const clockRef = useRef({ play, shift, lead: 0 });
  if (clockRef.current.play !== play) clockRef.current = { play, shift, lead: 0 };
  clockRef.current.shift = shift;

  // -- The channel's position, for the player's seek limit and "behind live" --
  const livePosition = useCallback(() => {
    if (!tuneRef.current) return 0;
    const clock = clockRef.current;
    const position = livePositionSeconds(tuneRef.current, Date.now()) + clock.shift;
    clock.lead = Math.max(clock.lead, -position);
    return position + clock.lead;
  }, []);
  const transportRef = useRef<PlayerPlaybackTransport | null>(null);
  // What the player last reported; null until this player reports.
  const playbackRef = useRef<{ position: number; duration: number; playing: boolean } | null>(null);
  const [behindLive, setBehindLive] = useState(false);
  // How far behind the channel the picture was when it started, or came back
  // to live; null until it has moved, when there is nothing to be behind with.
  // A picture still before `from` has not come to where it was sent.
  const joinedRef = useRef<{ from: number; behind: number | null }>({ from: 0, behind: null });
  const refreshBehindLive = useCallback(() => {
    const playback = playbackRef.current;
    const joined = joinedRef.current.behind;
    const behind =
      playback !== null &&
      joined !== null &&
      livePosition() - playback.position > joined + BEHIND_LIVE_SECONDS;
    setBehindLive((current) => (current === behind ? current : behind));
  }, [livePosition]);
  // When the player on screen first reported a moving picture.
  const playingSinceRef = useRef<number | null>(null);
  const handlePlaybackState = useCallback(
    (snapshot: PlayerPlaybackStateChange) => {
      const { fileId } = snapshot;
      if (fileId !== undefined)
        setOnScreen((current) =>
          current?.play === play && current.fileId === fileId ? current : { play, fileId },
        );
      const joined = joinedRef.current;
      const before = playbackRef.current;
      const step = snapshot.currentTime - (before?.position ?? Infinity);
      // Paused at its first picture, it has come to where it was sent as well.
      const moved = snapshot.playing ? step > 0 : before?.playing && step >= 0;
      if (
        joined.behind === null &&
        moved &&
        snapshot.currentTime >= joined.from &&
        step < PLAYED_STEP_SECONDS
      )
        joined.behind = Math.min(
          START_ALLOWANCE_SECONDS,
          Math.max(0, livePosition() - snapshot.currentTime),
        );
      playbackRef.current = {
        position: snapshot.currentTime,
        duration: snapshot.duration,
        playing: snapshot.playing,
      };
      if (snapshot.playing) {
        setPictureOn(channelId);
        playingSinceRef.current ??= Date.now();
        if (Date.now() - playingSinceRef.current >= START_SETTLED_MS) startFailuresRef.current = 0;
      }
      refreshBehindLive();
    },
    [channelId, livePosition, play, refreshBehindLive],
  );
  // The file's end reaches the tuner only when the stream got there. A stream
  // that stopped short is a play that failed: it starts again from where the
  // channel is, and the program is not treated as over. A file can also be
  // shorter than its stored duration, and then the server confirms the end.
  const handleEnded = useCallback(
    (endedKey: string, mediaEndConfirmed: boolean) => {
      const playback = playbackRef.current;
      const endedEarly =
        !mediaEndConfirmed &&
        playback !== null &&
        playback.duration > 0 &&
        playback.position < playback.duration - EARLY_END_SECONDS;
      if (endedEarly) handleStartFailed({ transient: true });
      else programEnded(endedKey);
    },
    [handleStartFailed, programEnded],
  );
  // The player reports only when its own position moves. While it is paused
  // the channel still moves on, so the clock keeps the comparison current.
  useEffect(() => {
    const timer = setInterval(refreshBehindLive, 1_000);
    return () => clearInterval(timer);
  }, [refreshBehindLive]);
  useEffect(() => {
    playbackRef.current = null;
    playingSinceRef.current = null;
    joinedRef.current = { from: 0, behind: null };
    setBehindLive(false);
  }, [playKey, startAttempt]);
  const goLive = useCallback(() => {
    const transport = transportRef.current;
    if (!transport) return;
    const live = livePosition();
    joinedRef.current = { from: live - 1, behind: null };
    transport.seekTo(live);
    if (playbackRef.current?.playing === false) void transport.playPause();
  }, [livePosition]);

  // -- What follows, and the channel list --
  const nowMs = useServerNow();
  const [listOpen, setListOpen] = useState(false);
  const channelOpener = useRef<HTMLElement | null>(null);
  // Digits typed while watching, when they opened the list: it opens on that number.
  const [typedNumber, setTypedNumber] = useState<string>();
  /** Opens or closes the channel list; only digits typed while watching open it on a number. */
  const showList = useCallback((open: boolean, number?: string) => {
    if (open)
      channelOpener.current =
        document.activeElement instanceof HTMLElement ? document.activeElement : null;
    setTypedNumber(open ? number : undefined);
    setListOpen(open);
  }, []);
  // The modal hides the rest of the HUD while browsing. Restore focus
  // after it becomes interactive again, including in fullscreen.
  useLayoutEffect(() => {
    if (!listOpen && channelOpener.current) {
      channelOpener.current.focus({ preventScroll: true });
      channelOpener.current = null;
    }
  }, [listOpen]);
  // The details of what is on, in the channel list's place beside the picture.
  const [detailsOpen, setDetailsOpen] = useState(false);
  const openDetails = useCallback(() => setDetailsOpen(true), []);
  const closeDetails = useCallback(() => setDetailsOpen(false), []);
  const detailsWereOpen = useRef(false);
  useLayoutEffect(() => {
    // The next program can bring a new player with a new button: the one there now takes focus.
    if (detailsWereOpen.current && !detailsOpen)
      rootRef.current
        ?.querySelector<HTMLElement>('[data-action="details"]')
        ?.focus({ preventScroll: true });
    detailsWereOpen.current = detailsOpen;
  }, [detailsOpen]);
  const { timeZone } = useTVTimeZone();
  // The zone in a few letters, as the guide's pill names it. It changes only
  // with the zone's own clock changes: the half hour is enough to follow them.
  const zoneLabel = timeZoneAbbreviation(timeZone, Math.floor(nowMs / HALF_HOUR_MS) * HALF_HOUR_MS);
  const playingEndAt = (onAir?.tune.program ?? liveProgram)?.end_at;
  const next = useMemo<ChannelHudNext | null>(() => {
    // What follows the program the header shows, which is the one the player
    // tuned: the first listed program that starts at or after its end. Not
    // what follows by the clock: the player stays on a clip until it has
    // tuned and loaded the next one, and longer when it is paused, and by
    // then the clock is on the clip after. When the list has run out before
    // the next read, nothing is shown rather than a title that is not next.
    if (!playingEndAt) return null;
    const endMs = Date.parse(playingEndAt);
    return slotNext(
      channelPlaying.listed.find((slot) => Date.parse(slot.program.start_at) >= endMs),
    );
  }, [channelPlaying.listed, playingEndAt]);
  // What a channel without a picture waits for: what follows the program that
  // can't play, or by the clock when none is on.
  const following: ChannelHudNext | null = onAir ? next : slotNext(channelPlaying.upcoming[0]);
  const upNext =
    following && !isUnlisted(following.program)
      ? {
          time: upcomingTime(t, following.startMs, nowMs, timeZone),
          title: titleWithYear(following.program.title, following.year),
        }
      : undefined;
  const { hasLineup } = lineup;

  useEffect(() => {
    setListOpen(false);
    setDetailsOpen(false);
  }, [channelId]);
  const closeChannels = useCallback(() => showList(false), [showList]);

  // A digit typed while watching opens the channel list on that number, as a
  // remote does. Not one typed in a field or a dialog, with a modifier, or
  // one a shortcut has already taken (this listens last, on the window). While
  // the guide is docked the list is not drawn, and digits are the guide's.
  useEffect(() => {
    if (listOpen || detailsOpen || docked || !hasLineup) return;
    const onKeyDown = (event: KeyboardEvent) => {
      if (event.defaultPrevented || event.altKey || event.ctrlKey || event.metaKey) return;
      if (!/^[0-9]$/.test(event.key)) return;
      const target = event.target as HTMLElement | null;
      if (target?.closest?.('input, textarea, select, [contenteditable], dialog, [role="dialog"]'))
        return;
      event.preventDefault();
      showList(true, event.key);
    };
    window.addEventListener("keydown", onKeyDown);
    return () => window.removeEventListener("keydown", onKeyDown);
  }, [detailsOpen, docked, hasLineup, listOpen, showList]);

  const seekPreferences = useSeekPreferences("video");

  const tunedProgram = onAir?.tune.program ?? liveProgram;
  // Nothing on that the guide names, or a channel whose own record is missing: no
  // details to show, now or later. Left open, they would hold the picture inert.
  if (detailsOpen && !(channel && tunedProgram)) setDetailsOpen(false);
  // The tune names the year of what it plays, so the title has it from the
  // first frame. With none there, the channel's own read may have it, in the
  // summary of the same program.
  const tunedYear =
    tunedProgram?.year ||
    channelPlaying.listed.find((slot) => slot.program.id === tunedProgram?.id)?.summary?.year;
  // -- The logo over the picture --
  const logosShown = useOnScreenLogos();
  // Every change of channel is a new tune, so one gone back to shows its logo again.
  const tuneShowing = useRef<TuneShowing>({ channelId, endsAtMs: null });
  // Before the effects of the logo, which begin the showing.
  useLayoutEffect(() => {
    tuneShowing.current = { channelId, endsAtMs: null };
  }, [channelId]);
  // The channel's own read is asked again all through a long visit, so its
  // signed address still works for the player of a later program.
  const logoChannel = channelPlaying.channel?.on_screen_logo_url ? channelPlaying.channel : channel;
  const screenLogo = logosShown ? logoChannel?.on_screen_logo : undefined;
  const screenLogoUrl = logoChannel?.on_screen_logo_url;
  const logoQuiet = useMemo(
    () =>
      screenLogo && playedVersion
        ? quietSpans(screenLogo, resolveMarkerRegions(playedVersion))
        : [],
    [screenLogo, playedVersion],
  );
  const live = useMemo<PlayerLiveMode | null>(
    () =>
      channel && tunedProgram
        ? {
            livePosition,
            browsing: docked || listOpen || detailsOpen,
            timeZone,
            timeZoneLabel: zoneLabel,
            onStartFailed: handleStartFailed,
            onPlaybackFailed: handleStartFailed,
            renderHeader: () => (
              <ChannelHud
                channel={channel}
                program={tunedProgram}
                year={tunedYear}
                next={next}
                timeZone={timeZone}
                zoneLabel={zoneLabel}
                onDetails={openDetails}
              />
            ),
            renderLiveAction: () => <LiveButton atLive={!behindLive} onGoLive={goLive} />,
            renderOverlay: ({
              controlsVisible,
              playing,
              playBlocked,
              onPlayPause,
              position,
              pictureAspect,
              videoFit,
            }) => (
              <>
                {screenLogo && screenLogoUrl ? (
                  <ChannelScreenLogo
                    logo={screenLogo}
                    url={screenLogoUrl}
                    position={position}
                    quiet={logoQuiet}
                    controlsVisible={controlsVisible}
                    playing={playing}
                    tuneShowing={tuneShowing}
                    channelId={channel.id}
                    pictureAspect={pictureAspect}
                    fills={videoFit === "cover"}
                  />
                ) : null}
                <ChannelOverlay
                  visible={controlsVisible}
                  playing={playing}
                  dockToggleTarget={dockToggleTarget}
                  playBlocked={playBlocked}
                  onPlayPause={onPlayPause}
                  channel={channel}
                  onToggleFavorite={isFavorite === undefined ? undefined : toggleFavorite}
                  onGuide={() => openGuide()}
                  onChannelUp={channelUp}
                  onChannelDown={channelDown}
                  listOpen={listOpen}
                  onListOpenChange={showList}
                />
              </>
            ),
          }
        : null,
    // eslint-disable-next-line react-hooks/exhaustive-deps -- channelUp and channelDown are rebuilt each render from upId and downId, which are listed
    [
      docked,
      dockToggleTarget,
      behindLive,
      detailsOpen,
      openDetails,
      openGuide,
      channel,
      upId,
      downId,
      goLive,
      handleStartFailed,
      listOpen,
      livePosition,
      next,
      timeZone,
      toggleFavorite,
      isFavorite,
      zoneLabel,
      tunedProgram,
      tunedYear,
      screenLogo,
      screenLogoUrl,
      logoQuiet,
    ],
  );

  let body: ReactNode;
  const waitingActions = {
    onUp: channelUp,
    onDown: channelDown,
    onGuide: () => {
      if (document.fullscreenElement) void document.exitFullscreen().catch(() => {});
      navigate(`${LIVE_PATH}?view=grid`, { replace: true });
    },
    onChannels: hasLineup ? () => showList(true) : undefined,
  };
  const barControls = <ChannelBar {...waitingActions} onExit={exitToGuide} />;
  // Not said gone while its place is still being found out: the first channel may yet take over.
  const findingFallback = restoredChannel && lineup.resolvingFirst;
  if (state?.status === "not_found" && !fallBack && !findingFallback) {
    body = (
      <ChannelMessage
        title={t("web.tv.player.channelGone.title")}
        detail={t("web.tv.player.channelGone.body")}
      >
        {barControls}
      </ChannelMessage>
    );
  } else if (state?.status === "live") {
    body = (
      <LiveChannel
        channelId={channelId}
        channel={channel}
        program={liveProgram}
        year={tunedYear}
        next={next}
        timeZone={timeZone}
        zoneLabel={zoneLabel}
        state={session}
        returning={backTo !== undefined || limitReached}
        controller={liveSession.controller}
        origin={playerV2Origin(playerConfig)}
        channelControls={barControls}
        dockToggleTarget={dockToggleTarget}
        onToggleFavorite={isFavorite === undefined ? undefined : toggleFavorite}
        onChannelUp={channelUp}
        onChannelDown={channelDown}
        listOpen={listOpen}
        onListOpenChange={showList}
        detailsOpen={detailsOpen}
        onDetails={channel ? openDetails : undefined}
        skipSeconds={{ back: seekPreferences.skipBack, forward: seekPreferences.skipForward }}
        onExit={exitToGuide}
        onGuide={() => openGuide()}
      />
    );
  } else if (state?.status === "unavailable") {
    body = (
      <ChannelMessage
        title={t("web.tv.player.nothingPlaying.title")}
        detail={
          state.reason !== "between"
            ? t("web.tv.player.nothingPlaying.body")
            : // The time says more than "soon".
              upNext
              ? undefined
              : t("web.tv.player.nothingPlaying.between")
        }
        upNext={upNext}
        channel={channel}
      >
        {barControls}
      </ChannelMessage>
    );
  } else if (state?.status === "error") {
    body = (
      <ChannelMessage
        busy
        title={t("web.tv.player.unreachable.title")}
        detail={t("web.tv.player.unreachable.body")}
        channel={channel}
      >
        {barControls}
      </ChannelMessage>
    );
  } else if (lookupFailed) {
    // The program's catalog item did not load. It is read again by itself.
    body = (
      <ChannelMessage
        busy
        title={t("web.tv.player.startFailed.title")}
        detail={t("web.tv.player.startFailed.retrying")}
        channel={channel}
      >
        {barControls}
      </ChannelMessage>
    );
  } else if (lookupRefused) {
    // The schedule names a program whose catalog item this profile cannot
    // read. The next tune, at the end of the slot, moves on.
    body = (
      <ChannelMessage
        title={t("web.tv.player.nothingPlaying.title")}
        detail={upNext ? undefined : t("web.tv.player.nothingPlaying.between")}
        upNext={upNext}
        channel={channel}
      >
        {barControls}
      </ChannelMessage>
    );
  } else if (onAir && startFailure) {
    // The play did not start. The channel stays usable, and tries again by
    // itself after a wait: the same program, or only the next one.
    body = (
      <ChannelMessage
        busy={startFailure.transient}
        title={t("web.tv.player.startFailed.title")}
        detail={
          startFailure.transient ? (
            t("web.tv.player.startFailed.retrying")
          ) : (
            <>
              {startFailure.message ? (
                <span className="mb-2 block">{startFailure.message}</span>
              ) : null}
              <span className="block">{t("web.tv.player.startFailed.nextProgram")}</span>
            </>
          )
        }
        upNext={startFailure.transient ? undefined : upNext}
        channel={channel}
      >
        {barControls}
      </ChannelMessage>
    );
  } else if (
    onAir &&
    playing &&
    playing.channelId === channelId &&
    // Only the play the tuner names now. While the next program's catalog
    // item loads, the one before is not kept on screen under the new
    // program's title and position.
    playing.playKey === onAir.playKey &&
    live &&
    channel
  ) {
    const playedKey = playing.playKey;
    const watchPageProps = buildWatchPageProps({
      request: createWatchRouteRequest({
        contentId: playing.item.content_id,
        fileId: playing.fileId,
        restart: true,
      }),
      item: playing.item,
      currentProfile,
      seriesEpisodes: [],
      qualityPreference: quality.qualityPreference,
    });
    body = (
      <Suspense fallback={<ChannelMessage busy title={t("web.tv.player.tuning")} />}>
        <WatchPage
          // One player per play. A new program gets a new player and a new
          // session, and the one before is unmounted and stopped: no event or
          // answer of the old play can reach the new one.
          {...watchPageProps}
          detailFileId={playing.scheduledFileId}
          key={play}
          title={t("web.tv.player.title", {
            channel: channelName(channel),
            program: playing.programTitle,
          })}
          year={undefined}
          reportKind={undefined}
          initialPosition={0}
          forceInitialPosition
          maxBitrateKbps={quality.maxBitrateKbps ?? null}
          networkTier={networkTier}
          bufferingMode={lastBufferingMode(currentProfile?.id ?? null) ?? "always"}
          playbackRequestKey={playedKey}
          seekIntervals={{ back: seekPreferences.skipBack, forward: seekPreferences.skipForward }}
          displayMode="foreground"
          // Channel mode: turns off everything that belongs to a library title.
          live={live}
          onEnded={(state) => handleEnded(playedKey, state?.mediaEndConfirmed === true)}
          onExit={exitToGuide}
          onPlaybackStateChange={handlePlaybackState}
          onPlaybackTransportReady={(transport) => {
            transportRef.current = transport;
          }}
        />
      </Suspense>
    );
  } else {
    // The tune is on its way: the channel, and what the guide says is on it, at once.
    body = (
      <LiveTuneCover
        channel={channel}
        program={isUnlisted(channelPlaying.now?.program) ? undefined : channelPlaying.now?.program}
        year={channelPlaying.now?.summary?.year}
        timeZone={timeZone}
        zoneLabel={zoneLabel}
        status={t("web.tv.player.tuning")}
        controls={barControls}
      />
    );
  }

  return (
    <div
      ref={rootRef}
      onKeyDown={(event) => {
        if (
          !docked ||
          event.key !== "Escape" ||
          event.defaultPrevented ||
          !event.currentTarget.contains(event.target as Node) ||
          (event.target as HTMLElement).closest("input, textarea, select, [role=menu]")
        )
          return;
        event.preventDefault();
        restore();
      }}
      className={docked ? "tv-browse bg-background text-foreground" : "bg-black"}
    >
      <PlayerFullscreenRootContext.Provider value={rootRef}>
        <p className="sr-only" role="status">
          {channel && tunedProgram
            ? t("web.tv.player.nowPlaying", {
                channel: channelName(channel),
                program: titleWithYear(tunedProgram.title, tunedYear),
              })
            : ""}
        </p>
        {/* Keep the same media element and playback session when the
              picture moves beside Channels or above the guide. */}
        <div
          className="tv-picture"
          data-view={docked ? "guide" : listOpen || detailsOpen ? "channels" : undefined}
          inert={docked || listOpen || detailsOpen}
        >
          <PlayerCaptionContext.Provider value={docked ? captionTarget : null}>
            <CaptionWishContext.Provider value={captionWish}>{body}</CaptionWishContext.Provider>
          </PlayerCaptionContext.Provider>
        </div>
        {docked ? (
          <div ref={dockRef} role="dialog" aria-label={t("web.tv.title")} className="contents">
            <div className="tv-dock-bar hud">
              <div className="min-w-0">
                <p dir="auto" className="truncate text-sm font-semibold">
                  {channel ? channelName(channel) : t("web.tv.title")}
                </p>
                {tunedProgram ? (
                  <p dir="auto" className="truncate text-sm text-[var(--hud-ash)]">
                    {tunedProgram.title}
                  </p>
                ) : null}
              </div>
              <div ref={setCaptionTarget} className="tv-dock-captions" />
              <div className="tv-dock-actions">
                <div className="contents" ref={setDockToggleTarget} />
                <button
                  ref={restoreButton}
                  type="button"
                  onClick={restore}
                  className="hud-icon-btn hud-channel-action"
                  title={t("web.player.bar.returnTitle")}
                >
                  <Maximize2 aria-hidden="true" />
                  <span className="max-md:sr-only">{t("web.player.bar.returnTitle")}</span>
                </button>
                <button
                  type="button"
                  onClick={exitToGuide}
                  className="hud-glass-btn"
                  aria-label={t("web.player.bar.stopTitle")}
                  title={t("web.player.bar.stopTitle")}
                >
                  <X aria-hidden="true" />
                </button>
              </div>
            </div>
            <div className="min-w-0 px-3 pt-3 pb-6 sm:px-6 [@media(max-height:500px)]:py-1.5">
              <Suspense fallback={<div role="status" className="hud-spinner mx-auto" />}>
                <LiveTV />
              </Suspense>
            </div>
          </div>
        ) : null}
        {detailsOpen && !docked && channel && tunedProgram ? (
          <PlayerProgramDetails
            channel={channel}
            program={tunedProgram}
            listed={channelPlaying.listed}
            timeZone={timeZone}
            onToggleFavorite={isFavorite === undefined ? undefined : toggleFavorite}
            onClose={closeDetails}
          />
        ) : null}
        {listOpen && !docked ? (
          <ChannelTray
            currentId={channelId}
            initialNumber={typedNumber}
            onClose={closeChannels}
            onPick={(id) => {
              closeChannels();
              steps.current = [];
              setRefusedStep(null);
              if (id !== channelId || stepping.current) goToChannel(id);
            }}
            onShowInGuide={(target) => {
              closeChannels();
              openGuide(target);
            }}
          />
        ) : null}
      </PlayerFullscreenRootContext.Provider>
    </div>
  );
}
