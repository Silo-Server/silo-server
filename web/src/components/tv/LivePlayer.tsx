import {
  useContext,
  useEffect,
  useLayoutEffect,
  useRef,
  useState,
  type PointerEvent,
  type ReactNode,
} from "react";
import { X } from "lucide-react";
import type HlsType from "hls.js";
import { flushSync } from "react-dom";
import { toast } from "sonner";
import "@/styles/player-hud.css";
import type { TVChannel } from "@/api/v2/tv";
import { useT } from "@/i18n";
import { useOnline } from "@/hooks/useOnline";
import { focusIsByKeyboard } from "@/lib/keyboardFocus";
import { seekDefault } from "@/lib/seekIntervals";
import {
  LiveEdge,
  MIN_WINDOW_SECONDS,
  SNAP_TO_LIVE_SECONDS,
  followOf,
  isLost,
  liveFollow,
  livePosition,
  liveTimelineView,
  sameLiveView,
  steadyBehind,
  type LeftPlace,
  type LivePlaylist,
  type LivePosition,
} from "@/lib/tv/liveTimeline";
import { LiveParts, LiveStart, longestSegment } from "@/lib/tv/liveStart";
import { LiveRefill, type Stalled } from "@/lib/tv/liveRefill";
import { SETTLED_MS, START_GIVE_UP_MS } from "@/lib/tv/liveSessionRules";
import { markPlayable } from "@/lib/tv/unplayable";
import { keepLastFrame } from "@/lib/tv/lastFrame";
import { cn } from "@/lib/utils";
import { ChannelOverlay } from "./ChannelOverlay";
import { type Failed, decoderRecovery } from "./decoderRecovery";
import {
  BACK_BUFFER_SECONDS,
  GONE,
  asksAgain,
  backBufferSeconds,
  countPartsOf,
  goByParts,
  liveHlsConfig,
  loadHls,
  saysSessionOver,
} from "./liveHls";
import { LiveCaptions } from "./LiveCaptions";
import { LiveControls } from "./LiveControls";
import type { LivePlayerMedia } from "./LivePlaybackInfo";
import { loadedFrom } from "./loadedAhead";
import { pictureWatch } from "./pictureWatch";
import { useLiveCaptions } from "./useLiveCaptions";
import { useLiveVolume } from "./useLiveVolume";
import {
  isPlayerFullscreen,
  toggleFullscreen as togglePlayerFullscreen,
} from "@/player/utils/fullscreen";
import { PlayerFullscreenRootContext } from "@/player/context/PlayerFullscreenContext";
import { useCoarsePointer } from "@/player/hooks/useCoarsePointer";
import { useSurfaceTap } from "@/player/hooks/useSurfaceTap";

// As the library player hides its controls.
const CONTROLS_HIDE_MS = 3_000;
/** Where the up and down arrows already have work: the channel list, a slider, a menu. */
const ARROW_OWNERS = '[role="listbox"], [role="option"], [role="menu"], [role="slider"]';
// A stall shorter than this shows no spinner: it would only flash.
const SPINNER_DELAY_MS = 300;
/** A stall this long is said in words: the picture has stopped, not stuttered. */
const STALL_SAID_MS = 3_000;
const SAMPLE_MS = 500;
const REFILL_CHECK_MS = 100;
/** The picture is copied for the next channel's cover every this many samples: once a second. */
const FRAME_COPY_TICKS = 2;
/** A clock that only runs forward: the device's own can be set while a channel plays. */
const clock = () => performance.now();
/** `MediaError.MEDIA_ERR_DECODE`: the stream was fine to play, and then could not be decoded. */
const DECODE_ERROR = 3;
const DEFAULT_SKIP = {
  back: seekDefault("video", "back"),
  forward: seekDefault("video", "forward"),
};

/** The master playlist is loaded again in place this often, and then the session is asked. */
const RELOADS_IN_SPAN = 3;
const RELOAD_SPAN_MS = 60_000;
// A viewer following live is nudged back into a band: slowed a little when
// too close to the playlist's end, sped up a little when far from it, and
// moved to live when further still (a rewind kept by no window would fall
// off the playlist soon after). The distance from the end saws by a segment
// as each new one arrives, so each nudge starts at one mark and stops at
// another, further apart than that: the speed changes once on the way in
// and once on the way out. The marks follow the playlist's segment length
// (`liveFollow`).
const NUDGE = 0.05;

/**
 * The picture of a live channel: one stream in one quality, played with
 * hls.js (or the browser's own HLS where there is no MediaSource), with the
 * few controls a live stream has. There is no quality or audio picker, no
 * speed and no download: a session has one of each.
 *
 * Seeking stays inside the playlist and the session's rewind window, and
 * never passes the live point. A viewer is "at live" while they follow it:
 * the timeline's thumb is then at its end and stays there, whatever the
 * few seconds the picture trails by. Pausing, going back or dragging leaves
 * live; the Live button, a move that reaches the live point, or resuming
 * within a few seconds of it, returns to it. With no window there is nothing
 * to rewind to: a pause resumes at live. A pause longer than the window
 * resumes at the earliest second the channel still has, and says so, as does
 * a picture played behind live until the channel no longer holds it.
 *
 * The address carries the session's grant. It is given to the player and to
 * nothing else: not to a log or an error message, and not to an attribute
 * where hls.js plays it. Where the browser plays the stream itself (no
 * MediaSource), the address has to be the element's `src`: there is no other
 * way to hand it over.
 *
 * The controls hide while the picture plays but stay in the tab order: focus
 * brings them back.
 */
export function LivePlayer({
  src,
  windowSeconds,
  liveOffsetSeconds,
  skipSeconds = DEFAULT_SKIP,
  captions,
  hevc = false,
  quick: beginsQuick = false,
  left,
  reconnecting,
  header,
  channel,
  dockToggleTarget,
  onToggleFavorite,
  onChannelUp,
  onChannelDown,
  listOpen,
  onListOpenChange,
  detailsOpen = false,
  onFailed,
  onResume,
  onSettled,
  onStalled,
  onRunning,
  onPausedChange,
  onExit,
  onGuide,
  overlay,
  cover,
}: {
  /**
   * The session's master address, absolute. The player loads it once: to load
   * it again, the caller mounts a new player (a new `key`).
   */
  src: string;
  /** How far behind live the session may play; 0 for the live edge only. */
  windowSeconds: number;
  /**
   * How far behind live the session starts, on a source that sends unevenly.
   * hls.js reads it from the playlist; it is for a browser that plays the
   * stream itself and shows no one the playlist.
   */
  liveOffsetSeconds?: number;
  /** The profile's skip steps, as the library player has them. */
  skipSeconds?: { back: number; forward: number };
  /** Whether the stream carries captions. */
  captions: boolean;
  /** The stream is the source's own HEVC, which this browser may turn out not to play. */
  hevc?: boolean;
  /** The channel begins in parts, with next to nothing in hand. Its playlists say how it goes on. */
  quick?: boolean;
  /** Where the viewer has gone back to: told by a player of HEVC, for the one that takes over from it. */
  left?: LeftPlace;
  /** The server is redialing the channel's source. */
  reconnecting: boolean;
  header: ReactNode;
  /** The channel, for the bar that says "Live" and leads to other channels. */
  channel: Pick<TVChannel, "id" | "name" | "number" | "favorite">;
  dockToggleTarget?: HTMLElement | null;
  onToggleFavorite?: () => void;
  onChannelUp?: () => void;
  onChannelDown?: () => void;
  listOpen: boolean;
  onListOpenChange: (open: boolean) => void;
  /** The program's details are open beside the picture, where the channel list opens. */
  detailsOpen?: boolean;
  /**
   * The player cannot go on: the session is to be read before anything is
   * loaded again. `"picture"` when the browser could not show what it got.
   */
  onFailed: (why?: "picture") => void;
  /**
   * Given while there is nothing left to play on from under a paused picture:
   * Play asks for the channel anew, and until then the picture stays put.
   */
  onResume?: () => void;
  onSettled?: () => void;
  /** The picture stood still this much longer, waiting for more video; told while it does. */
  onStalled?: (stalled: Stalled) => void;
  /** Sound or picture is running, now or again. */
  onRunning?: () => void;
  onPausedChange: (paused: boolean) => void;
  onExit: () => void;
  onGuide?: () => void;
  /** Drawn over the picture with the player's media: the playback information. */
  overlay?: (media: LivePlayerMedia) => ReactNode;
  /** Shown until the first frame, in place of the bottom controls. */
  cover?: ReactNode;
}) {
  const t = useT();
  const videoRef = useRef<HTMLVideoElement>(null);
  const hlsRef = useRef<HlsType | null>(null);
  const fullscreenRoot = useContext(PlayerFullscreenRootContext);
  const [paused, setPaused] = useState(false);
  const [playBlocked, setPlayBlocked] = useState(false);
  const [waiting, setWaiting] = useState(true);
  // The first frame has played; the cover goes, the controls come.
  const [started, setStarted] = useState(false);
  const [stalled, setStalled] = useState<"no" | "briefly" | "long">("no");
  const online = useOnline();
  // The cover is up, waiting for the first frame (and not for a press to start it).
  const awaitingPictureNow = Boolean(cover) && !started && !playBlocked;
  const awaitingPicture = useRef(awaitingPictureNow);
  awaitingPicture.current = awaitingPictureNow;
  const panelOpen = listOpen || detailsOpen;
  const browsing = panelOpen || Boolean(dockToggleTarget);
  const browsingRef = useRef(browsing);
  browsingRef.current = browsing;
  const [fullscreen, setFullscreen] = useState(() => isPlayerFullscreen(null));
  const [controlsVisible, setControlsVisible] = useState(true);
  const [view, setView] = useState(() => liveTimelineView(null, true, windowSeconds));
  // The playlist as hls.js last read it: its first second, its end, a segment's length.
  const playlist = useRef<LivePlaylist | null>(null);
  // What the last reading of the position went by: the playlist, or the
  // browser's own range where it plays the stream itself.
  const readList = useRef<LivePlaylist | null>(null);
  // The playlist's end between one load and the next, and the distance behind live last shown.
  const [edge] = useState(() => new LiveEdge());
  const shownBehind = useRef<number | null>(null);
  // The browser plays the stream itself (no MediaSource): its seekable range is the playlist.
  const nativeHls = useRef(false);
  // The stream was set up anew under a paused viewer: what they paused on is gone.
  const restartedPaused = useRef(false);
  // The bar is held by a pointer; the controls are on screen.
  const dragging = useRef(false);
  const visible = useRef(true);
  // The viewer is following live, not paused or rewound: only then is the picture nudged.
  const followLive = useRef(true);
  // The browser refused to start the picture; the viewer's press starts it at live.
  const blocked = useRef(false);
  const pausedRef = useRef(false);
  // The decoder was set up anew, which leaves the video element paused until it plays again.
  const pausedByReset = useRef(false);
  // Which way a viewer following live is being nudged at the moment.
  const nudge = useRef<"none" | "slow" | "fast">("none");
  // The picture ran out of video, and is held until a few seconds are loaded.
  const [refill] = useState(() => new LiveRefill());
  // What it begins as: a stream set up anew under it is loaded in the same player.
  const [quick] = useState(beginsQuick);
  // Whether the stream is given in parts, as its playlist has it. One set up anew can differ.
  const inParts = useRef(quick);
  // The first frame stands until a little is loaded, of a channel that is given in
  // parts, or as HEVC in segments that are short at first.
  const [opening] = useState(() => new LiveStart());
  const [parts] = useState(() => new LiveParts());
  // How much behind the picture is kept once it goes by whole segments.
  const keptBehind = useRef(BACK_BUFFER_SECONDS);
  // How much further from the playlist's end than it asks for the picture
  // plays since: what "at live" is for a viewer whose channel stalled, until
  // they go to live themselves.
  const cushion = useRef(0);
  const [cushioned, setCushioned] = useState(false);
  const isHeld = () => {
    const video = videoRef.current;
    if (!video) return false;
    const { ahead, isPastHole } = loadedFrom(video);
    return refill.holds(clock(), ahead, isPastHole) || opening.holds(clock(), ahead);
  };
  /** Counts what the picture has stood still, and lets go of it. */
  const endStall = () => {
    const stalled = refill.stalled(clock());
    if (stalled) onStalledRef.current?.(stalled);
    refill.ended();
    const video = videoRef.current;
    if (video?.playbackRate === 0) video.playbackRate = 1;
  };
  const rootRef = useRef<HTMLDivElement>(null);
  const captionTrack = useLiveCaptions(videoRef, nativeHls, captions);
  const sound = useLiveVolume(videoRef);
  const actions = useRef({
    readPosition: (): LivePosition | null => null,
    refresh: (_moved?: boolean): LivePosition | null => null,
    returnToPlace: (): number | null => null,
    togglePlay: () => {},
    toggleMute: () => {},
    toggleCaptions: () => {},
    nudgeVolume: (_: 1 | -1) => {},
    toggleFullscreen: () => {},
    skip: (_direction: "back" | "forward") => {},
    goLive: () => {},
    showControls: () => {},
    isHeld: (): boolean => false,
    endStall: () => {},
  });
  const failedRef = useRef(false);
  const hevcRef = useRef(hevc);
  // Sets the decoder up anew, or gives up once that was tried too often. Set where the stream is loaded.
  const pictureFailed = useRef((_failed?: Failed) => {});
  // Whether the picture waits for the segment after a damaged one. That is no stall of the channel's.
  const isMending = useRef((): boolean => false);
  const onFailedRef = useRef(onFailed);
  const onResumeRef = useRef(onResume);
  const onSettledRef = useRef(onSettled);
  const onRunningRef = useRef(onRunning);
  const onStalledRef = useRef(onStalled);
  const onPausedChangeRef = useRef(onPausedChange);
  const tRef = useRef(t);
  useEffect(() => {
    onFailedRef.current = onFailed;
    onResumeRef.current = onResume;
    onSettledRef.current = onSettled;
    onRunningRef.current = onRunning;
    onStalledRef.current = onStalled;
    onPausedChangeRef.current = onPausedChange;
    tRef.current = t;
    hevcRef.current = hevc;
  });

  const readPosition = (): LivePosition | null => {
    const video = videoRef.current;
    if (!video) return null;
    let list = playlist.current;
    readList.current = list;
    if (!list) {
      // Only where the browser plays the stream itself is its seekable range
      // the playlist. Under hls.js it starts at 0 whatever the playlist
      // holds, and between a stream set up anew and its first playlist it is
      // still the old stream's.
      if (!nativeHls.current || video.seekable.length === 0) return null;
      list = {
        start: video.seekable.start(0),
        end: video.seekable.end(video.seekable.length - 1),
        segment: 2,
        holdBack: liveOffsetSeconds,
      };
      readList.current = list;
      edge.note(list, clock());
    }
    if (cushion.current > 0) {
      list = { ...list, holdBack: liveFollow(list.segment, list.holdBack).delay + cushion.current };
      readList.current = list;
    }
    return livePosition(list, edge.end(clock()), video.currentTime, windowSeconds);
  };
  /**
   * Reads the position and shows it. After a move of the viewer's own, the
   * distance behind live is taken as read; otherwise it is held steady while
   * the picture plays.
   */
  const refresh = (moved = false): LivePosition | null => {
    const now = readPosition();
    // A paused picture is not at live, wherever it stands: live moves on without it.
    const following = followLive.current && !pausedRef.current;
    const next = liveTimelineView(now, following, windowSeconds);
    if (moved) shownBehind.current = null;
    shownBehind.current = next.atLive
      ? null
      : steadyBehind(shownBehind.current, next.behind, !pausedRef.current);
    if (now && hevc) left?.note(channel.id, following ? null : now.liveNow - now.at);
    const shownNext = { ...next, behind: Math.round(shownBehind.current ?? 0) };
    // Nothing is drawn again for a reading that shows the same; and how much
    // the channel holds is not followed while the controls are hidden.
    setView((last) => (sameLiveView(last, shownNext, visible.current) ? last : shownNext));
    return now;
  };

  /**
   * Goes on from where the viewer had gone back to in the HEVC this stream
   * takes over from, or says that it is live again. Returns the place.
   */
  const returnToPlace = (): number | null => {
    const video = videoRef.current;
    const now = readPosition();
    if (!video || !now || hevc) return null;
    const behind = left?.take(channel.id) ?? null;
    if (behind === null) return null;
    const place = now.liveNow - behind;
    if (place < now.earliest) {
      toast(t("web.tv.live.restarted"));
      return null;
    }
    video.currentTime = place;
    followLive.current = false;
    return place;
  };

  // The reader of this render, for an effect that must see this render's window.
  const readPositionRef = useRef(readPosition);
  readPositionRef.current = readPosition;

  // --- loading the stream ---
  useEffect(() => {
    const video = videoRef.current;
    if (!video) return;
    let cancelled = false;
    let hls: HlsType | null = null;
    let recoveredAt = 0;
    // When the master playlist was loaded again for a stream that had gone.
    let reloads: number[] = [];
    failedRef.current = false;
    const startedAt = performance.now();
    const fail = (why?: "picture") => {
      if (cancelled || failedRef.current) return;
      failedRef.current = true;
      onFailedRef.current(why);
    };
    const play = () =>
      video.play().catch((error: unknown) => {
        // The browser wants a press first, as for any address opened directly.
        if ((error as { name?: string } | null)?.name === "NotAllowedError") {
          blocked.current = true;
          setPlayBlocked(true);
        }
      });
    /** The first frame is there, with too little behind it to play on. */
    const onFirstFrame = () => {
      if (cancelled || failedRef.current || pausedRef.current || blocked.current) return;
      if (!inParts.current && !hevcRef.current) return;
      opening.shown(clock());
      if (!actions.current.isHeld()) return;
      video.playbackRate = 0;
      showsPicture();
    };
    const onPlaying = () => {
      if (cancelled || failedRef.current) return;
      blocked.current = false;
      showsPicture();
    };
    const showsPicture = () => {
      markPlayable(channel.id);
      onRunningRef.current?.();
      // Some of what it waits for came, and the picture is held for the rest.
      if (!refill.active) setWaiting(false);
      setStarted(true);
      keepLastFrame(video);
      setPlayBlocked(false);
      if (!video.dataset.firstFrameMs)
        video.dataset.firstFrameMs = String(Math.round(performance.now() - startedAt));
    };
    // Set once it is known who plays the stream.
    let recovery: ReturnType<typeof decoderRecovery> | undefined;
    isMending.current = () => recovery?.waits() ?? false;
    // Sound that fails says nothing of whether the browser can show the picture.
    const giveUp = (failed: Failed) => fail(failed === "picture" ? failed : undefined);
    pictureFailed.current = (failed = "picture") => {
      if (!recovery || cancelled || failedRef.current) return;
      if (!recovery.recover(failed)) return giveUp(failed);
      // Up to a segment's length, when that is still to come. The browser says nothing of this wait.
      setWaiting(true);
    };
    // The buffer that last refused what it was given. hls.js or the video element then says what came of it.
    let refusedBy: string | undefined;
    const whatStopped = (): Failed => {
      // Chrome names the decoder that stopped. That counts for more than a buffer.
      const named = /\b(video|audio)\b/i.exec(video.error?.message ?? "")?.[1] ?? refusedBy;
      refusedBy = undefined;
      return named?.toLowerCase() === "audio" ? "sound" : "picture";
    };
    const onError = () => {
      const undecodable = video.error?.code === DECODE_ERROR;
      // hls.js says nothing when the browser's decoder stops, and reports the rest itself.
      if (!nativeHls.current) {
        if (undecodable) pictureFailed.current(whatStopped());
        return;
      }
      // A browser that plays the stream itself may refuse HEVC before it has a picture.
      const refused = undecodable || !video.dataset.firstFrameMs;
      if (hevcRef.current && refused) pictureFailed.current();
      else fail();
    };
    const goOn = () => {
      pausedByReset.current = true;
      if (!pausedRef.current) void play();
    };
    video.addEventListener("error", onError);
    video.addEventListener("playing", onPlaying);
    video.addEventListener("loadeddata", onFirstFrame);
    delete video.dataset.firstFrameMs;

    const notLoaded = () => fail();
    void loadHls().then((Hls) => {
      if (cancelled) return;
      if (!Hls.isSupported()) {
        // No MediaSource (an iPhone): the browser plays the stream itself.
        nativeHls.current = true;
        let again = false;
        recovery = {
          recover: () => {
            if (again) return false;
            again = true;
            video.src = src;
            goOn();
            return true;
          },
          reloaded: () => {},
          waits: () => false,
          listed: () => {},
        };
        video.src = src;
        void play();
        return;
      }
      hls = new Hls(liveHlsConfig(quick));
      hlsRef.current = hls;
      recovery = decoderRecovery(video, hls, goOn, () => hevcRef.current);
      hls.on(Hls.Events.MANIFEST_PARSED, (_event, data) => {
        keptBehind.current = backBufferSeconds(data.levels?.[0]?.bitrate);
        if (hls && !inParts.current) hls.config.backBufferLength = keptBehind.current;
        // A viewer who paused before the stream was set up anew stays paused.
        if (!(reloads.length > 0 && pausedRef.current)) void play();
      });
      /** Has hls.js take the stream in parts, or in whole segments. */
      const take = (parted: boolean) => {
        inParts.current = parted;
        if (!hls) return;
        hls.lowLatencyMode = parted;
        hls.config.backBufferLength = parted ? Infinity : keptBehind.current;
      };
      hls.on(Hls.Events.FRAG_PARSED, (_event, data) => hls && countPartsOf(hls, data));
      hls.on(Hls.Events.LEVEL_UPDATED, asksAgain(hls));
      hls.on(Hls.Events.LEVEL_UPDATED, (_event, data) => {
        const { fragments, startTimeOffset } = data.details;
        const parted = Boolean(data.details.partTarget);
        if (parted !== inParts.current) take(parted);
        const longest = longestSegment(data.details);
        playlist.current = {
          start: fragments[0]?.start ?? 0,
          end: data.details.edge,
          segment: longest > 0 ? longest : 2,
          // Its own HOLD-BACK stays what it was when the channel was loaded; this one moves.
          holdBack: startTimeOffset ? -startTimeOffset : undefined,
        };
        edge.note(playlist.current, clock());
        recovery?.listed();
        const place = actions.current.returnToPlace();
        if (place !== null) hls?.startLoad(place);
      });
      hls.on(Hls.Events.ERROR, (_event, data) => {
        if (data.response?.code === GONE && data.details !== Hls.ErrorDetails.MANIFEST_LOAD_ERROR) {
          // A media playlist or a segment that is gone: the stream was set up
          // anew and the master playlist names where it is now. It is loaded
          // again at once, in this player and for the same session, and the
          // picture goes on from live. A master playlist that keeps naming
          // what is gone is the session's to look into, as any failure is.
          if (cancelled || failedRef.current) return;
          // Loading again would take a paused picture away for nothing.
          if (saysSessionOver(data.networkDetails)) return fail();
          const now = Date.now();
          reloads = reloads.filter((at) => now - at < RELOAD_SPAN_MS);
          if (reloads.length >= RELOADS_IN_SPAN) return fail();
          reloads.push(now);
          playlist.current = null;
          edge.reset();
          if (pausedRef.current) restartedPaused.current = true;
          else {
            // What a viewer who had gone back was watching went with the old stream.
            if (!followLive.current && !blocked.current)
              toast(tRef.current("web.tv.live.restarted"));
            followLive.current = true;
          }
          recovery?.reloaded();
          opening.again();
          parts.again();
          // Until its playlist says otherwise: hls.js asks for the next one by then.
          take(true);
          hls?.loadSource(src);
          return;
        }
        if (cancelled || failedRef.current) return;
        if (!data.fatal) {
          if (data.details === Hls.ErrorDetails.BUFFER_APPENDING_ERROR)
            refusedBy = data.sourceBufferName;
          if (data.details !== Hls.ErrorDetails.MEDIA_SOURCE_REQUIRES_RESET) return;
          // hls.js has just set the decoder up anew by itself.
          const failed = whatStopped();
          if (!recovery?.recover(failed, true)) giveUp(failed);
          return;
        }
        // The browser does not take the codec after all: nothing to try again in place.
        if (data.details === Hls.ErrorDetails.MANIFEST_INCOMPATIBLE_CODECS_ERROR)
          return fail("picture");
        // A media error of hls.js's own is tried once in place; anything
        // else, and a second one soon after, goes to the session, which may
        // have ended or been set up anew.
        if (data.type !== Hls.ErrorTypes.MEDIA_ERROR) return fail();
        const ofSound = [data.sourceBufferName, data.parent, data.frag?.type].includes("audio");
        const failed = ofSound ? "sound" : "picture";
        const isNew = Date.now() - recoveredAt > 10_000;
        const recovered = isNew && recovery?.recover(failed);
        // After a fatal error hls.js does not read the playlist on either, so
        // there is no waiting for its next segment: a new player reads it.
        if (recovery?.waits()) return fail();
        if (!recovered) return giveUp(failed);
        recoveredAt = Date.now();
      });
      hls.loadSource(src);
      hls.attachMedia(video);
    }, notLoaded);

    return () => {
      cancelled = true;
      video.removeEventListener("playing", onPlaying);
      video.removeEventListener("loadeddata", onFirstFrame);
      video.removeEventListener("error", onError);
      hlsRef.current = null;
      playlist.current = null;
      nativeHls.current = false;
      restartedPaused.current = false;
      edge.reset();
      if (hls) hls.destroy();
      else {
        video.removeAttribute("src");
        video.load();
      }
    };
  }, [src, edge, channel.id, refill, quick, opening, parts]);

  // What the channel shows stays behind the next one while it loads: copied
  // while it plays, so a cover drawn as the player goes has it at once, and
  // once more as the player goes, before that cover's backdrop is drawn.
  useLayoutEffect(() => {
    const video = videoRef.current;
    return () => keepLastFrame(video);
  }, []);

  // --- following the picture ---
  useEffect(() => {
    const video = videoRef.current;
    if (!video) return;
    let ticks = 0;
    let lastAdvance = clock();
    let lastSample = lastAdvance;
    let lastPosition = video.currentTime;
    let playedMs = 0;
    const isMissing = pictureWatch(video);
    const resetPosition = () => {
      lastPosition = video.currentTime;
      lastSample = clock();
    };
    video.addEventListener("seeked", resetPosition);
    /** Lets a held picture go once enough is loaded. Returns whether it is still held. */
    const goOnWhenFilled = (): boolean => {
      if (!refill.active) {
        // The first frame stood long enough.
        if (video.playbackRate !== 0) return false;
        const isHeld = actions.current.isHeld();
        if (!isHeld) video.playbackRate = 1;
        return isHeld;
      }
      if (isMending.current()) {
        actions.current.endStall();
        return false;
      }
      const stalled = refill.stalled(clock());
      if (stalled) onStalledRef.current?.(stalled);
      if (actions.current.isHeld()) return true;
      // Not held, and nothing to play: the player is free to mend a hole.
      if (video.playbackRate === 0) video.playbackRate = 1;
      if (video.readyState < 3) return false;
      actions.current.endStall();
      setWaiting(false);
      const at = actions.current.readPosition();
      // From here on "live" is where the picture is now, not where it was.
      const further = at ? at.end - at.at - at.delay : 0;
      if (followLive.current && further > 0) {
        cushion.current += further;
        setCushioned(true);
      }
      return false;
    };
    // Looked at more often than the rest: each moment here is one more of a picture that stands still.
    const refillTimer = setInterval(goOnWhenFilled, REFILL_CHECK_MS);
    const timer = setInterval(() => {
      if (failedRef.current) return;
      // Timer callbacks can be throttled in a background tab. Compare the
      // media clock with elapsed time so seeks never stand in for playback.
      const sampled = clock();
      const elapsed = sampled - lastSample;
      const advanced = (video.currentTime - lastPosition) * 1_000;
      lastPosition = video.currentTime;
      lastSample = sampled;
      // The sound runs, or some of the stream is loaded and nothing was ever shown.
      const runs = advanced > 0 || (!video.dataset.firstFrameMs && video.buffered.length > 0);
      const rests = pausedRef.current || blocked.current || document.visibilityState === "hidden";
      // Nor is a picture missing that waits for more video.
      const shows = runs && !rests && !refill.active;
      if (isMissing(sampled, hevcRef.current && shows)) return pictureFailed.current();
      if (pausedRef.current || blocked.current) {
        lastAdvance = sampled;
      } else if (
        !video.paused &&
        !video.seeking &&
        video.readyState >= 2 &&
        advanced > 0 &&
        advanced <= elapsed * 1.25 + 250
      ) {
        lastAdvance = sampled;
        if (playedMs < SETTLED_MS) {
          playedMs += advanced;
          if (playedMs >= SETTLED_MS) onSettledRef.current?.();
        }
      } else if (sampled - lastAdvance >= START_GIVE_UP_MS) {
        failedRef.current = true;
        onFailedRef.current();
        return;
      }
      const player = hlsRef.current;
      if (inParts.current && player && playlist.current) {
        const wasByParts = player.lowLatencyMode;
        const { end, segment } = playlist.current;
        const { ahead } = loadedFrom(video);
        const byParts = parts.needed(wasByParts, sampled, {
          at: video.currentTime,
          ahead,
          end,
          segment,
        });
        // The last part it asked for may still be on its way: what is behind is dropped from the next look on.
        player.config.backBufferLength = wasByParts || byParts ? Infinity : keptBehind.current;
        if (wasByParts !== byParts) goByParts(player, byParts);
      }
      if (++ticks % FRAME_COPY_TICKS === 0 && !video.paused) keepLastFrame(video);
      const held = goOnWhenFilled();
      if (nativeHls.current && video.readyState > 0) actions.current.returnToPlace();
      const now = actions.current.refresh();
      if (!now) return;
      // A picture that plays behind live and has come up to it (the channel's
      // source stood still for a while) is at live again.
      if (!followLive.current && !pausedRef.current && now.liveNow - now.at < 1) {
        followLive.current = true;
        actions.current.refresh(true);
      }
      // A picture played behind live that the channel no longer holds (the
      // window moved past it while it stood waiting) goes on from the
      // earliest second there is. One that plays along the window's start
      // dips under it by a segment between loads, and is left alone.
      if (
        !followLive.current &&
        !pausedRef.current &&
        !blocked.current &&
        video.readyState > 0 &&
        now.at < now.earliest - 2 * (playlist.current?.segment ?? 2)
      ) {
        video.currentTime = now.earliest;
        resetPosition();
        toast(tRef.current("web.tv.live.leftWindow"));
        actions.current.refresh();
      }
      // A viewer following live whose picture the channel no longer holds,
      // after stalls that added up or one that went on, starts at live afresh.
      const isFollowing = followLive.current && !pausedRef.current && !blocked.current;
      const list = readList.current;
      if (isFollowing && list && now.at < list.start - 2 * list.segment) {
        if (video.readyState > 0) actions.current.goLive();
        return;
      }
      // One following live is kept a few seconds from the playlist's
      // end: enough to play through a late segment, never drifting far.
      if (isFollowing && !refill.active) {
        const behindEnd = now.end - now.at;
        const band = followOf(readList.current);
        const { ahead } = loadedFrom(video);
        if (isLost(band, behindEnd, ahead)) {
          // Only a picture that has something loaded is moved.
          if (video.readyState > 0) {
            video.currentTime = now.live;
            resetPosition();
          }
          nudge.current = "none";
        } else if (nudge.current === "slow") {
          if (behindEnd >= band.slowUntil) nudge.current = "none";
        } else if (nudge.current === "fast") {
          if (behindEnd <= band.fastUntil) nudge.current = "none";
        } else if (behindEnd < band.slowBelow && ahead < band.slowFloor) nudge.current = "slow";
        // Nor does it stay on parts, close to the end as it may be: they take many
        // requests, and nothing that was played is dropped meanwhile.
        else if (behindEnd < band.fastUntil && player?.lowLatencyMode) nudge.current = "slow";
        else if (behindEnd > band.fastAbove) nudge.current = "fast";
      } else nudge.current = "none";
      const rate = held
        ? 0
        : nudge.current === "slow"
          ? 1 - NUDGE
          : nudge.current === "fast"
            ? 1 + NUDGE
            : 1;
      if (video.playbackRate !== rate) video.playbackRate = rate;
    }, SAMPLE_MS);
    return () => {
      clearInterval(timer);
      clearInterval(refillTimer);
      video.removeEventListener("seeked", resetPosition);
    };
  }, [refill, parts]);

  // The server can shrink the window under a running session (a rating
  // limit set meanwhile). A picture further behind than it now allows is not
  // left there to run out: it goes to live.
  const lastWindow = useRef(windowSeconds);
  useEffect(() => {
    const shrunk = windowSeconds < lastWindow.current;
    lastWindow.current = windowSeconds;
    const video = videoRef.current;
    // Read with the window of this render: the earliest second it allows.
    const now = readPositionRef.current();
    if (!shrunk || !video || !now) return;
    // Outside the window now, or behind live with a window too short to show where.
    const behind = !followLive.current && windowSeconds < MIN_WINDOW_SECONDS;
    if (now.at < now.earliest || (behind && now.at < now.live)) {
      video.currentTime = now.live;
      // A paused picture stays paused, and so is not following live.
      if (!pausedRef.current) followLive.current = true;
    }
    actions.current.refresh(true);
  }, [windowSeconds]);

  useEffect(() => {
    const video = videoRef.current;
    if (!video) return;
    const onPause = () => {
      // The browser pauses a picture it cannot decode, and one whose decoder
      // is set up anew. Neither is the viewer's pause.
      if (video.error || pausedByReset.current) return;
      // Before the first frame there is no Resume control. Keep waiting
      // for a frame or let the startup deadline recover the session.
      if (awaitingPicture.current) return;
      actions.current.endStall();
      pausedRef.current = true;
      followLive.current = false;
      setPaused(true);
      onPausedChangeRef.current(true);
      // A paused picture has its controls up: how much the channel holds is read now.
      visible.current = true;
      actions.current.refresh(true);
    };
    const onPlay = () => {
      pausedByReset.current = false;
      if (onResumeRef.current) return onResumeRef.current();
      // Not from a pause: the picture starts, or goes on after its decoder was set up anew.
      if (!pausedRef.current) return;
      pausedRef.current = false;
      setPaused(false);
      onPausedChangeRef.current(false);
      const now = actions.current.readPosition();
      const restarted = restartedPaused.current;
      restartedPaused.current = false;
      if (restarted) {
        // What was paused on went with the old stream: the new one is joined at live.
        if (now && video.readyState > 0) video.currentTime = now.live;
        followLive.current = true;
        toast(t("web.tv.live.restarted"));
        actions.current.refresh(true);
        return;
      }
      if (!now) return;
      if (windowSeconds < MIN_WINDOW_SECONDS) {
        // Nothing is kept to resume from, or too little to show where the
        // picture would be: the channel picks up at live.
        if (now.live - now.at > followOf(readList.current).tooFar) {
          video.currentTime = now.live;
          toast(t("web.tv.live.pausedNoWindow"));
        } else if (now.at < now.live && windowSeconds > 0) video.currentTime = now.live;
        followLive.current = true;
      } else if (now.at < now.earliest) {
        // Paused for longer than the channel keeps: the earliest second it still has.
        video.currentTime = now.earliest;
        toast(t("web.tv.live.pausedPastWindow"));
      } else if (now.liveNow - now.at <= followOf(readList.current).tolerance) {
        // A pause of a few seconds: still within what "live" trails by.
        followLive.current = true;
      }
      actions.current.refresh(true);
    };
    const onWaiting = () => {
      setWaiting(true);
      // Not at the start, nor where the viewer's own move has nothing loaded,
      // nor while the decoder is set up anew.
      if (awaitingPicture.current || pausedByReset.current || isMending.current()) return;
      if (pausedRef.current || blocked.current || video.seeking) return;
      const now = actions.current.readPosition();
      if (!now) return;
      refill.stopped(clock(), windowSeconds, now.end - now.at);
      if (actions.current.isHeld()) video.playbackRate = 0;
    };
    // The viewer went somewhere else, or paused: whatever was held is not any more.
    const onSeeking = () => actions.current.endStall();
    video.addEventListener("seeking", onSeeking);
    video.addEventListener("pause", onPause);
    video.addEventListener("play", onPlay);
    video.addEventListener("waiting", onWaiting);
    return () => {
      video.removeEventListener("pause", onPause);
      video.removeEventListener("play", onPlay);
      video.removeEventListener("waiting", onWaiting);
      video.removeEventListener("seeking", onSeeking);
    };
  }, [t, windowSeconds, refill]);

  useEffect(() => {
    const video = videoRef.current;
    const onChange = () => setFullscreen(isPlayerFullscreen(video));
    document.addEventListener("fullscreenchange", onChange);
    video?.addEventListener("webkitbeginfullscreen", onChange);
    video?.addEventListener("webkitendfullscreen", onChange);
    return () => {
      document.removeEventListener("fullscreenchange", onChange);
      video?.removeEventListener("webkitbeginfullscreen", onChange);
      video?.removeEventListener("webkitendfullscreen", onChange);
    };
  }, []);

  // The controls are counted from the first frame, not from the press.
  useEffect(() => {
    if (started) actions.current.showControls();
  }, [started, browsing]);

  // A stall after the first frame shows the spinner only once it has lasted,
  // and says what is happening once it is no passing one.
  useEffect(() => {
    if (!waiting) {
      setStalled("no");
      return;
    }
    const timers = [
      setTimeout(() => setStalled("briefly"), SPINNER_DELAY_MS),
      setTimeout(() => setStalled("long"), STALL_SAID_MS),
    ];
    return () => timers.forEach(clearTimeout);
  }, [waiting]);

  // The height of the bottom controls, so panels above them stop short of them.
  const bottomRef = useRef<HTMLDivElement>(null);
  useEffect(() => {
    const bottom = bottomRef.current;
    const root = rootRef.current;
    if (!bottom || !root || typeof ResizeObserver === "undefined") return;
    const observer = new ResizeObserver(() =>
      root.style.setProperty("--live-hud-height", `${bottom.offsetHeight}px`),
    );
    observer.observe(bottom);
    return () => observer.disconnect();
  }, []);

  // --- what the viewer does ---
  const togglePlay = () => {
    const video = videoRef.current;
    if (!video) return;
    if (blocked.current) {
      // The picture never started, and the player kept loading meanwhile:
      // the press starts it at live, not at where loading began.
      blocked.current = false;
      const now = readPosition();
      if (now && now.at < now.live) video.currentTime = now.live;
      followLive.current = true;
      void video.play().catch(() => {});
      return;
    }
    // Before the first frame there is nothing to pause: a press would stop the
    // load and leave the cover up for good.
    if (awaitingPicture.current) return;
    if (onResume) return onResume();
    if (video.error) {
      // Its decoder is down until there is something to set it up with, and
      // plays or pauses nothing. The wish stands for when it is up again.
      const now = readPosition();
      const pause = !pausedRef.current;
      pausedRef.current = pause;
      followLive.current =
        !pause && now !== null && now.liveNow - now.at <= followOf(readList.current).tolerance;
      setPaused(pause);
      onPausedChange(pause);
      refresh(true);
      return;
    }
    if (video.paused) void video.play().catch(() => {});
    else video.pause();
  };
  const goLive = () => {
    const video = videoRef.current;
    if (!video) return;
    if (onResume) return onResume();
    // As close to live as the channel is played from the start, and at once,
    // also where that needs no move.
    endStall();
    cushion.current = 0;
    setCushioned(false);
    const now = readPosition();
    // Never back: a first viewer already plays closer to the end than "live".
    // Unless the picture's time is past the end altogether, as an old time
    // is after a stream set up anew. With no playlist in yet (a stream just
    // set up anew), the wish stands: the picture follows live from the
    // moment there is one.
    if (now && (now.at < now.live || now.at > now.end)) video.currentTime = now.live;
    followLive.current = true;
    restartedPaused.current = false;
    if (video.paused) void video.play().catch(() => {});
    refresh(true);
  };
  /**
   * Moves to `behind` seconds before live: never before the earliest second
   * the viewer may see, and to live itself when that is where it ends.
   */
  const seekBehind = (behind: number) => {
    const video = videoRef.current;
    const now = readPosition();
    if (!video || !now || !view.seekable || onResume) return;
    if (behind <= SNAP_TO_LIVE_SECONDS) return goLive();
    // As far back as the bar goes is the earliest second there is, to the second.
    const farthest = behind >= now.liveNow - now.earliest - 1;
    const target = farthest ? now.earliest : now.liveNow - behind;
    if (target >= now.live) return goLive();
    video.currentTime = target;
    followLive.current = false;
    // A second chosen on a stream set up anew is kept when the picture starts.
    restartedPaused.current = false;
    refresh(true);
  };
  /**
   * The profile's skip, back or forward. Back stops at the earliest second
   * the viewer may see. Forward does nothing at live, and a skip that would
   * pass live lands on it.
   */
  const skip = (direction: "back" | "forward") => {
    const video = videoRef.current;
    const now = readPosition();
    if (!video || !now || !view.seekable || onResume) return;
    if (direction === "forward") {
      if (followLive.current) return;
      // From the earliest second there is, for a picture paused until the channel left it behind.
      const target = Math.max(now.earliest, now.at) + skipSeconds.forward;
      if (target >= now.live - SNAP_TO_LIVE_SECONDS) return goLive();
      video.currentTime = target;
    } else {
      // From the live point for a viewer ahead of it, and never forward for
      // one who trails it. A time past the stream's end (an old one, after a
      // stream set up anew) counts as the live point too.
      const ahead = followLive.current || now.at > now.end;
      const from = ahead ? Math.min(now.live, now.at) : now.at;
      if (from - now.earliest < 1) return;
      video.currentTime = Math.max(now.earliest, from - skipSeconds.back);
      followLive.current = false;
    }
    // A second chosen on a stream set up anew is kept when the picture starts.
    restartedPaused.current = false;
    refresh(true);
  };
  // As the library player does it: the page's fullscreen, or the video's own
  // where the page cannot (an iPhone).
  const toggleFullscreen = () =>
    togglePlayerFullscreen(fullscreenRoot?.current ?? rootRef.current, videoRef.current);

  // --- controls that hide while the picture plays ---
  const hideTimer = useRef<ReturnType<typeof setTimeout> | null>(null);
  /** Whether the controls must stay where they are, whatever the clock or the pointer do. */
  const holdControls = () => {
    // Not from under the keyboard: while focus is on a control, they stay.
    // Only focus that came by keyboard: a click with the mouse leaves its
    // button focused too, and must not keep the bars up for good.
    const focused = document.activeElement;
    const onControl =
      focusIsByKeyboard() &&
      focused &&
      focused !== document.body &&
      rootRef.current?.contains(focused);
    return Boolean(
      onControl ||
      // Nor from under a pointer that holds the timeline,
      dragging.current ||
      // nor while there is no picture yet: they are the only way out of the cover,
      awaitingPicture.current ||
      // nor while the channel list or a panel over the picture is open.
      browsingRef.current ||
      rootRef.current?.querySelector("[data-holds-controls]"),
    );
  };
  const hideLater = () => {
    if (hideTimer.current) clearTimeout(hideTimer.current);
    hideTimer.current = setTimeout(() => {
      if (holdControls()) hideLater();
      else setControlsVisible(false);
    }, CONTROLS_HIDE_MS);
  };
  const showControls = () => {
    setControlsVisible(true);
    hideLater();
    // What the channel holds was not followed while they were hidden.
    if (!visible.current) {
      visible.current = true;
      refresh();
    }
  };
  const hideControls = () => {
    if (hideTimer.current) clearTimeout(hideTimer.current);
    setControlsVisible(false);
  };
  // A tap on the picture shows or hides the controls when it is known to be a
  // single one. Until then the press leaves them as they are.
  const coarsePointer = useCoarsePointer();
  // Whether they were shown at the press: a tap can take focus from a button
  // before its click, which shows them by itself.
  const shownAtPress = useRef<boolean | null>(null);
  const tapsPicture = (event: PointerEvent) =>
    coarsePointer && event.pointerType !== "mouse" && event.target === videoRef.current;
  const tapPicture = useSurfaceTap({
    isPaused: () => pausedRef.current,
    setPlayback: (action) => {
      if (action === "toggle" || (action === "play") === pausedRef.current) togglePlay();
    },
    toggleFullscreen,
    toggleControls: () => {
      const shown = shownAtPress.current ?? visible.current;
      shownAtPress.current = null;
      if (shown && !holdControls()) hideControls();
      else showControls();
    },
    skip: (direction) => {
      skip(direction);
      showControls();
    },
  });
  useEffect(() => {
    // The controls start shown, and go after a moment like any other time.
    hideLater();
    return () => {
      if (hideTimer.current) clearTimeout(hideTimer.current);
    };
    // eslint-disable-next-line react-hooks/exhaustive-deps -- armed once at mount; hideLater only reads refs
  }, []);

  useEffect(() => {
    const onKeyDown = (event: KeyboardEvent) => {
      const now = actions.current;
      // A key pressed on a control of the player brings the controls back,
      // so nothing is worked while it cannot be seen.
      const within = rootRef.current?.contains(event.target as Node | null) ?? false;
      if (within && event.target !== document.body) now.showControls();
      if (event.defaultPrevented || event.altKey || event.ctrlKey || event.metaKey) return;
      if (event.key === "Tab") {
        // The controls come back before focus moves, so it has somewhere to go.
        flushSync(() => now.showControls());
        return;
      }
      const target = event.target as HTMLElement | null;
      if (target?.closest?.('input, textarea, select, [contenteditable], dialog, [role="dialog"]'))
        return;
      // Space chooses in a menu, and is a control's own when the viewer got
      // to it by keyboard. A click leaves its button focused too: Space
      // plays and pauses then, as it does in the library player.
      const ownsSpace =
        target?.closest?.('[role="menu"]') ||
        (target?.closest?.("button, a") && (focusIsByKeyboard() || !within));
      const key = event.key.length === 1 ? event.key.toLowerCase() : event.key;
      if (key === "k" || (key === " " && !ownsSpace)) now.togglePlay();
      else if (key === "m") now.toggleMute();
      else if (key === "c") now.toggleCaptions();
      // Up and down are the volume; channels change on Page Up and Down.
      else if ((key === "ArrowUp" || key === "ArrowDown") && !target?.closest?.(ARROW_OWNERS))
        now.nudgeVolume(key === "ArrowUp" ? 1 : -1);
      else if (key === "f") now.toggleFullscreen();
      else if (key === "ArrowLeft") now.skip("back");
      else if (key === "ArrowRight") now.skip("forward");
      // L for live; End too, as on a timeline.
      else if (key === "l" || key === "End") now.goLive();
      else return;
      event.preventDefault();
      now.showControls();
    };
    document.addEventListener("keydown", onKeyDown);
    return () => document.removeEventListener("keydown", onKeyDown);
  }, []);

  // The handlers as of this render, for the listeners that are set up once.
  useEffect(() => {
    actions.current = {
      readPosition,
      refresh,
      returnToPlace,
      togglePlay,
      toggleMute: sound.toggleMute,
      toggleCaptions: captionTrack.toggle,
      nudgeVolume: sound.nudge,
      toggleFullscreen,
      skip,
      goLive,
      isHeld,
      endStall,
      showControls,
    };
  });

  const shown = controlsVisible || paused || playBlocked || awaitingPictureNow || panelOpen;
  // Before the first frame the cover says what is on; the controls wait for a picture.
  const bottomShown = shown && (started || !cover);
  // Before the first frame the cover says what is happening.
  const inView = started || !cover;
  // A paused picture stands still by itself: whether the stream is there shows on Play.
  const stopped = stalled !== "no" && !paused && !playBlocked && inView;
  // The picture plays on from what is loaded; the words come first, the dark
  // panel once it has stopped. The viewer's own connection is named as such.
  const trouble = !inView
    ? null
    : !online
      ? t("web.tv.live.offline")
      : reconnecting || (stopped && stalled === "long")
        ? t("web.tv.live.reconnecting")
        : null;
  useEffect(() => {
    visible.current = shown;
  }, [shown]);

  return (
    <div
      className={cn(
        "hud tv-live-player relative h-dvh w-full overflow-hidden bg-black",
        !shown && "cursor-none",
      )}
      onPointerMove={(event) => {
        if (!tapsPicture(event)) showControls();
      }}
      onPointerDown={(event) => {
        shownAtPress.current = visible.current;
        if (!tapsPicture(event)) showControls();
      }}
      onFocusCapture={showControls}
      onBlurCapture={showControls}
      // As the library player does: a pointer that leaves the player takes the controls with it.
      onPointerLeave={(event) => {
        if (event.pointerType !== "mouse" || pausedRef.current || holdControls()) return;
        hideControls();
      }}
      ref={rootRef}
    >
      <video
        ref={videoRef}
        data-testid="live-video"
        className="absolute inset-0 size-full bg-black object-contain"
        playsInline
        // A picture the browser would not start waits for a press, whatever kind it is.
        onClick={(event) => (blocked.current ? togglePlay() : tapPicture(event))}
      />
      <LiveCaptions
        screen={captionTrack.screen}
        containerRef={rootRef}
        videoRef={videoRef}
        lifted={bottomShown && !panelOpen}
      />
      {stopped ? (
        <div
          className={cn(
            "pointer-events-none absolute inset-0 flex items-center justify-center transition-colors duration-300 motion-reduce:transition-none",
            trouble && "bg-black/70",
          )}
        >
          <span
            aria-hidden="true"
            data-testid="live-stall"
            className="hud-spinner hud-spinner--float size-10 border-2"
          />
        </div>
      ) : null}
      {cover ? (
        // A browser that will not start the picture without a press gets the
        // Play prompt on the picture, not under a cover that would load forever.
        <LiveCoverFade gone={started || playBlocked}>{cover}</LiveCoverFade>
      ) : null}
      {/* Scrims darken only where the controls sit, as on the library player. */}
      <div
        aria-hidden="true"
        className={cn(
          "hud-scrim-top pointer-events-none absolute inset-x-0 top-0 z-10 transition-opacity duration-300 motion-reduce:transition-none",
          shown && started ? "opacity-100" : "opacity-0",
        )}
      />
      <div
        aria-hidden="true"
        className={cn(
          "hud-scrim-bottom pointer-events-none absolute inset-x-0 bottom-0 z-10 transition-opacity duration-300 motion-reduce:transition-none",
          bottomShown ? "opacity-100" : "opacity-0",
        )}
      />
      {/* Before a picture the cover says it. The region is there from the
          start, so what comes into it is read out. */}
      <div
        role="status"
        className={cn(
          "pointer-events-none absolute inset-x-4 z-30 flex justify-center",
          stopped && trouble
            ? "top-[calc(50%+2.5rem)]"
            : "top-[max(4.5rem,env(safe-area-inset-top))]",
        )}
      >
        {trouble ? (
          <p className="hud-card max-w-md px-3 py-1.5 text-center text-xs font-semibold text-[var(--hud-paper)]">
            {trouble}
          </p>
        ) : null}
      </div>

      <div
        className={cn(
          "hud-top-chrome absolute start-[max(1rem,env(safe-area-inset-left))] top-[max(1rem,env(safe-area-inset-top))] z-50 transition-opacity duration-300 motion-reduce:transition-none sm:start-[max(2rem,env(safe-area-inset-left))] sm:top-[max(1.5rem,env(safe-area-inset-top))]",
          shown ? "opacity-100" : "pointer-events-none opacity-0",
        )}
      >
        <button
          type="button"
          className="hud-glass-btn hud-channel-exit"
          title={t("web.player.exit")}
          onClick={onExit}
        >
          <X aria-hidden="true" />
          <span className="max-md:sr-only">{t("web.player.exit")}</span>
        </button>
      </div>

      <ChannelOverlay
        visible={shown}
        dockToggleTarget={awaitingPictureNow ? null : dockToggleTarget}
        playing={!paused && !playBlocked}
        playBlocked={playBlocked}
        onPlayPause={togglePlay}
        channel={channel}
        onToggleFavorite={onToggleFavorite}
        onGuide={onGuide}
        onChannelUp={onChannelUp}
        onChannelDown={onChannelDown}
        listOpen={listOpen}
        onListOpenChange={onListOpenChange}
      />
      {/* After the channel bar, so the tab order follows the screen top down. */}
      {overlay?.({ videoRef, hlsRef, shown })}

      <div
        ref={bottomRef}
        data-testid="live-bottom"
        // Hidden controls stay in the tab order (focus brings them back), but
        // there is nothing to work before there is a picture.
        inert={cover && !started ? true : undefined}
        className={cn(
          // The library player's padding (PlayerControls), so the two read alike.
          "hud-live-bottom absolute inset-x-0 bottom-0 z-40 pt-4 pr-[max(1rem,env(safe-area-inset-right))] pb-[max(0.75rem,env(safe-area-inset-bottom))] pl-[max(1rem,env(safe-area-inset-left))] transition-opacity duration-300 motion-reduce:transition-none sm:pr-[max(2rem,env(safe-area-inset-right))] sm:pb-[max(2rem,env(safe-area-inset-bottom))] sm:pl-[max(2rem,env(safe-area-inset-left))]",
          bottomShown ? "opacity-100" : "pointer-events-none opacity-0",
        )}
      >
        <div className="tv-live-header mb-2 min-w-0 px-1">{header}</div>
        <LiveControls
          view={view}
          paused={paused}
          onTogglePlay={togglePlay}
          skipSeconds={skipSeconds}
          onSkipBack={() => skip("back")}
          onSkipForward={() => skip("forward")}
          onSeekBehind={seekBehind}
          onGoLive={goLive}
          isBehindCushion={cushioned}
          onDraggingChange={(held) => {
            dragging.current = held;
            showControls();
          }}
          sound={sound}
          captions={captionTrack.available ? captionTrack : null}
          fullscreen={fullscreen}
          onToggleFullscreen={toggleFullscreen}
        />
      </div>
    </div>
  );
}

/**
 * Keeps the cover over the picture until its first frame, then fades it out
 * (at once under reduced motion) and takes it away.
 */
function LiveCoverFade({ gone, children }: { gone: boolean; children: ReactNode }) {
  const [removed, setRemoved] = useState(false);
  useEffect(() => {
    if (!gone) return;
    const timer = setTimeout(() => setRemoved(true), 400);
    return () => clearTimeout(timer);
  }, [gone]);
  if (removed) return null;
  return (
    <div
      aria-hidden={gone || undefined}
      className={cn(
        // While it is up it takes the presses meant for the picture underneath.
        "absolute inset-0 z-10 transition-opacity duration-300 motion-reduce:transition-none",
        gone ? "pointer-events-none opacity-0" : "opacity-100",
      )}
    >
      {children}
    </div>
  );
}
