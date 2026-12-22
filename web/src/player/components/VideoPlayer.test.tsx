import { act, cleanup, fireEvent, render, waitFor } from "@testing-library/react";
import { createElement, type ReactNode } from "react";
import { afterEach, beforeEach, describe, expect, it, vi } from "vitest";

import { PlayerConfigProvider, type PlayerConfig } from "../context/PlayerConfigContext";
import type { WatchTogetherRoomConnectionResult } from "../hooks/useWatchTogetherRoomConnection";
import { fixturePlanV3, fixtureSubtitleInventoryItemV3 } from "../protocol-v3.fixtures";
import type {
  PlaybackRealtimeCommandEnvelope,
  PlaybackRealtimeEventEnvelope,
} from "../realtime-protocol";
import type { PlayerSubtitleInfo, VideoFitMode } from "../types";
import { VideoPlayer } from "./VideoPlayer";

const realtimeOptions = vi.hoisted(() => ({
  current: null as null | {
    onEvent?: (event: PlaybackRealtimeEventEnvelope) => void;
    onCommand: (command: PlaybackRealtimeCommandEnvelope) => Promise<void> | void;
  },
}));
const controls = vi.hoisted(() => ({
  current: null as null | {
    currentTime: number;
    playing: boolean;
    duration: number;
    onSeek: (seconds: number) => void;
    activeSubtitleIndex: number | null;
    activeDynamicRange: string;
    subtitleTracks: PlayerSubtitleInfo[];
    visible: boolean;
    onSkip?: { back: () => void; forward: () => void };
    skipSeconds?: { back: number; forward: number };
    onSurfaceTap?: (event: React.MouseEvent<HTMLElement>) => void;
    isFullscreen?: boolean;
    onFullscreenToggle?: () => void;
    videoFit?: VideoFitMode;
    onVideoFitToggle?: () => void;
    onSubtitleJobAccepted?: (jobId: string, resultSubtitleId?: string) => void;
    onMutedChange?: (muted: boolean) => void;
    onVolumeChange?: (volume: number) => void;
    playbackSpeed?: number;
    onPlaybackSpeedChange?: (rate: number) => void;
  },
}));
const playerV2Mock = vi.hoisted(() => vi.fn());
vi.mock("../player-v2", () => ({ playerV2: playerV2Mock }));
const playerSeek = vi.hoisted(() => vi.fn());
const subtitleTimeline = vi.hoisted(() => ({
  textOffsetSeconds: null as number | null,
  assOffsetSeconds: null as number | null,
  liveCues: [] as Array<{ text: string }>,
  liveKey: null as string | null,
  streamGeneration: 0,
  cueRevision: 0,
  assCueRevision: 0,
  assBrightness: 100,
  renderedCues: [] as string[],
  setLoadState: null as null | ((state: string) => void),
}));
const toastError = vi.hoisted(() => vi.fn());
const toastInfo = vi.hoisted(() => vi.fn());
const hlsJS = vi.hoisted(() => ({
  supported: false,
  constructed: vi.fn(),
  startLoad: vi.fn(),
  stopLoad: vi.fn(),
  loadSource: vi.fn(),
  latest: null as null | { emit: (event: string, data: unknown) => void },
  // Seconds buffered past the playhead, as hls.js measures them.
  forwardBufferSeconds: 0,
}));

vi.mock("sonner", () => ({
  toast: { error: toastError, info: toastInfo, success: vi.fn(), message: vi.fn() },
}));

vi.mock("../hooks/usePlaybackRealtime", () => ({
  usePlaybackRealtime: vi.fn((options) => {
    realtimeOptions.current = options;
    return { connectionState: "connected" };
  }),
}));
// One flush function for every render, as the hook's is.
const flushWatchProgress = vi.hoisted(() => vi.fn(async () => undefined));
const progressSession = vi.hoisted(() => vi.fn<(sessionId: string | null) => void>());
vi.mock("../hooks/useWatchProgress", () => ({
  useWatchProgress: (sessionId: string | null) => {
    progressSession(sessionId);
    return flushWatchProgress;
  },
}));
// Opted into per test: plans whose original the browser engine plays.
const engineRoute = vi.hoisted(() => ({ chosen: false, refused: false }));
vi.mock("../engine/routing", async (importOriginal) => {
  const actual = await importOriginal<typeof import("../engine/routing")>();
  return {
    ...actual,
    resolveOriginalPlaybackRoute: (
      ...args: Parameters<typeof actual.resolveOriginalPlaybackRoute>
    ) =>
      engineRoute.refused
        ? {
            kind: "unsupported",
            failure: { classification: actual.ENGINE_UNSUPPORTED_SOURCE, message: "refused" },
          }
        : engineRoute.chosen
          ? { kind: "engine", source: {} }
          : actual.resolveOriginalPlaybackRoute(...args),
  };
});
const attachBrowserEngine = vi.hoisted(() =>
  vi.fn((_options: Parameters<typeof import("../engine").attachBrowserEngine>[0]) => ({
    destroy: vi.fn(),
  })),
);
vi.mock("../engine", () => ({ attachBrowserEngine }));
const releasedMedia = vi.hoisted(() => vi.fn());
const sourceLoads = vi.hoisted(() => vi.fn());
vi.mock("../bandwidth-probe", async (importOriginal) => {
  const actual = await importOriginal<typeof import("../bandwidth-probe")>();
  return {
    ...actual,
    sourceLoadStarted: () => {
      sourceLoads();
      return actual.sourceLoadStarted();
    },
    mediaElementReleased: (element: HTMLMediaElement) => {
      releasedMedia(element, element.isConnected);
      actual.mediaElementReleased(element);
    },
  };
});
vi.mock("../hooks/useKeyboardShortcuts", () => ({ useKeyboardShortcuts: vi.fn() }));
vi.mock("../hooks/useRemuxSeeking", () => ({
  useRemuxSeeking: () => ({ handleSeek: playerSeek }),
}));
vi.mock("../hooks/useSubtitleTracks", () => ({
  useSubtitleTracks: (...args: unknown[]) => {
    subtitleTimeline.textOffsetSeconds = args[3] as number;
    subtitleTimeline.liveCues = args[7] as Array<{ text: string }>;
    subtitleTimeline.liveKey = args[8] as string | null;
    subtitleTimeline.streamGeneration = args[9] as number;
    subtitleTimeline.setLoadState = args[10] as (state: string) => void;
    subtitleTimeline.cueRevision = args[11] as number;
    return subtitleTimeline.renderedCues;
  },
}));
vi.mock("../hooks/useASSSubtitles", () => ({
  useASSSubtitles: (...args: unknown[]) => {
    subtitleTimeline.assOffsetSeconds = args[4] as number;
    subtitleTimeline.assCueRevision = args[9] as number;
    subtitleTimeline.assBrightness = args[11] as number;
    return { isActive: false };
  },
}));
// The delay is the profile's saved offset; plain state stands in for the query.
vi.mock("../hooks/useSubtitleDelay", async () => {
  const { useState } = await import("react");
  return { useSubtitleDelay: () => useState(0) };
});
const subtitleBrightness = vi.hoisted(() => ({
  value: { sdr: 100, hdr: 100, dolbyVision: 100 },
}));
vi.mock("@/hooks/queries/subtitleBrightness", () => ({
  useSubtitleBrightnessSetting: () => ({ brightness: subtitleBrightness.value }),
}));
vi.mock("../hooks/useSubtitleAppearance", () => ({
  useSubtitleAppearance: () => ({
    settings: { position: "bottom", fontSize: "large" },
    containerStyle: {},
    cueStyle: {},
  }),
}));
vi.mock("../hooks/useSubtitleLayout", () => ({
  useSubtitleLayout: () => ({ positionStyle: {}, fontScale: 1 }),
}));
vi.mock("hls.js", () => ({
  default: class MockHls {
    static Events = {
      ERROR: "error",
      MANIFEST_PARSED: "manifestParsed",
      MEDIA_ENDED: "mediaEnded",
      BUFFER_APPENDED: "bufferAppended",
      FRAG_LOADING: "fragLoading",
      FRAG_LOADED: "fragLoaded",
      FRAG_BUFFERED: "fragBuffered",
      BUFFER_EOS: "bufferEos",
    };
    static ErrorTypes = { NETWORK_ERROR: "networkError", MEDIA_ERROR: "mediaError" };
    static ErrorDetails = {
      MANIFEST_LOAD_ERROR: "manifestLoadError",
      MANIFEST_LOAD_TIMEOUT: "manifestLoadTimeOut",
      MANIFEST_PARSING_ERROR: "manifestParsingError",
      FRAG_LOAD_ERROR: "fragLoadError",
      BUFFER_SEEK_OVER_HOLE: "bufferSeekOverHole",
    };
    static isSupported = () => hlsJS.supported;

    handlers = new Map<string, (event: string, data: unknown) => void>();
    startLoad = hlsJS.startLoad;
    stopLoad = hlsJS.stopLoad;
    loadSource = hlsJS.loadSource;

    bufferedToEnd = false;
    maxBufferLength: number;

    constructor(config?: { maxBufferLength?: number }) {
      hlsJS.constructed(config);
      hlsJS.latest = this;
      this.maxBufferLength = config?.maxBufferLength ?? 30;
    }

    get mainForwardBufferInfo() {
      return { len: hlsJS.forwardBufferSeconds };
    }

    on(event: string, handler: (event: string, data: unknown) => void) {
      this.handlers.set(event, handler);
    }
    emit(event: string, data: unknown) {
      this.handlers.get(event)?.(event, data);
    }
    attachMedia() {}
    destroy() {}
  },
}));
vi.mock("./PlayerControls", () => ({
  SKIP_BACK_SECONDS: 10,
  SKIP_FORWARD_SECONDS: 30,
  PlayerControls: vi.fn(
    (props: {
      currentTime: number;
      playing: boolean;
      duration: number;
      onSeek: (seconds: number) => void;
      activeSubtitleIndex: number | null;
      activeDynamicRange: string;
      subtitleTracks: PlayerSubtitleInfo[];
      visible: boolean;
      onSurfaceTap?: (event: React.MouseEvent<HTMLElement>) => void;
      isFullscreen?: boolean;
      onFullscreenToggle?: () => void;
      videoFit?: VideoFitMode;
      onVideoFitToggle?: () => void;
    }) => {
      controls.current = props;
      return null;
    },
  ),
}));

const playerConfig: PlayerConfig = {
  apiBaseUrl: "/api/v1",
  getAccessToken: () => "token",
  getProfileId: () => "profile-1",
  getDeviceHeaders: () => ({ "X-Silo-Device-Id": "test-device" }),
  getProfileToken: () => null,
};

function wrapper({ children }: { children: ReactNode }) {
  return createElement(PlayerConfigProvider, { config: playerConfig, children });
}

const directPlan = fixturePlanV3({
  delivery: "original_http",
  stream: {
    url: "/stream/session-1",
    protocol: "http_progressive",
    headers: {},
    header_refresh: "none",
  },
});

function playerProps(overrides: Partial<Parameters<typeof VideoPlayer>[0]> = {}) {
  return {
    title: "Test movie",
    streamUrl: "/api/v1/stream/session-1?token=token",
    plan: directPlan,
    planRevision: 1,
    sessionId: "session-1",
    activeFileId: 7,
    subtitleUrls: [] as PlayerSubtitleInfo[],
    initialPosition: 0,
    intro: null,
    credits: null,
    qualityPreference: "original",
    onExit: vi.fn(),
    seekIntervals: { back: 10, forward: 30 },
    ...overrides,
  };
}

function renderPlayer(overrides: Partial<Parameters<typeof VideoPlayer>[0]> = {}) {
  const props = playerProps(overrides);
  const rendered = render(createElement(VideoPlayer, props), { wrapper });
  return {
    ...rendered,
    rerenderPlayer(next: Partial<Parameters<typeof VideoPlayer>[0]>) {
      rendered.rerender(createElement(VideoPlayer, { ...props, ...next }));
    },
  };
}

/**
 * Fires the `timeupdate` of a source that has data for its position. jsdom
 * keeps readyState at HAVE_NOTHING, where the player ignores the event as the
 * one a transport teardown queues.
 */
function fireFrameTimeUpdate(video: HTMLVideoElement) {
  const own = Object.getOwnPropertyDescriptor(video, "readyState");
  Object.defineProperty(video, "readyState", {
    configurable: true,
    value: Math.max(video.readyState, HTMLMediaElement.HAVE_CURRENT_DATA),
  });
  fireEvent.timeUpdate(video);
  if (own) Object.defineProperty(video, "readyState", own);
  else Reflect.deleteProperty(video, "readyState");
}

function setMediaError(video: HTMLVideoElement, message: string) {
  Object.defineProperty(video, "error", {
    configurable: true,
    value: { code: 3, message },
  });
}

function roomConnection(
  overrides: Partial<WatchTogetherRoomConnectionResult> = {},
): WatchTogetherRoomConnectionResult {
  return {
    connectionState: "connected",
    room: {
      room_id: "room-1",
      phase: "playing",
      playback_state: "playing",
      selection_mode: "host_pick",
      selection_revision: 1,
      code: "ABC123",
      guest_control_policy: "host_only",
      is_paused: false,
      anchor_position_seconds: 100,
      anchor_updated_at: new Date().toISOString(),
      generation: 1,
      member_count: 2,
      host_connected: true,
      self_role: "guest",
      self_can_control_transport: false,
      self_can_manage_room: false,
      self_ignore_wait: false,
      attached_session_id: "session-1",
    },
    suggestions: [],
    closedReason: null,
    replacementReason: null,
    rejoinRoom: vi.fn(),
    transportCommand: null,
    serverTimeOffsetMs: 0,
    sendRoomMessage: vi.fn(() => ({ ok: true })),
    updatePolicy: vi.fn(async () => null),
    selectItem: vi.fn(async () => null),
    fallbackSource: vi.fn(async () => null),
    closeRoom: vi.fn(async () => {}),
    createSuggestion: vi.fn(async () => {}),
    deleteSuggestion: vi.fn(async () => {}),
    vote: vi.fn(async () => {}),
    unvote: vi.fn(async () => {}),
    promoteSuggestion: vi.fn(async () => null),
    stageItem: vi.fn(async () => null),
    startPlayback: vi.fn(async () => null),
    stopPlayback: vi.fn(async () => null),
    updateSelectionMode: vi.fn(async () => null),
    setLobbyReady: vi.fn(() => ({ ok: true })),
    ...overrides,
  };
}

function roomPlayCommand(overrides: Record<string, unknown> = {}) {
  return {
    command_id: "room-command-1",
    session_id: "session-1",
    selection_revision: 1,
    action: "play" as const,
    position_seconds: 100,
    execute_at: new Date().toISOString(),
    issued_at: new Date().toISOString(),
    playback_state: "playing" as const,
    ...overrides,
  };
}

/**
 * Makes jsdom's paused element report data ahead of the playhead, as a player
 * whose media has loaded does. A room play waits for this before it starts.
 */
function markReady(video: HTMLVideoElement) {
  Object.defineProperty(video, "readyState", {
    configurable: true,
    value: HTMLMediaElement.HAVE_FUTURE_DATA,
  });
}

describe("VideoPlayer room catch-up", () => {
  beforeEach(() => {
    vi.useFakeTimers();
    vi.setSystemTime(new Date("2026-09-01T12:00:00Z"));
    playerSeek.mockClear();
    vi.spyOn(HTMLMediaElement.prototype, "play").mockResolvedValue(undefined);
    vi.spyOn(HTMLMediaElement.prototype, "pause").mockImplementation(() => {});
    vi.spyOn(HTMLMediaElement.prototype, "load").mockImplementation(() => {});
  });

  afterEach(() => {
    cleanup();
    vi.restoreAllMocks();
    vi.useRealTimers();
  });

  function setup(localPosition: number, timelineOffset = 0, canSeekAnywhere = false) {
    const connection = roomConnection();
    const onReanchorSeek = vi.fn(() => true);
    const rendered = renderPlayer({
      plan: fixturePlanV3({
        ...directPlan,
        delivery: "server_remux_progressive",
        timeline: {
          ...directPlan.timeline,
          timeline_offset_seconds: timelineOffset,
          can_seek_anywhere: canSeekAnywhere,
        },
      }),
      shouldAutoPlay: false,
      watchTogetherRoomId: "room-1",
      watchTogetherConnection: connection,
      onReanchorSeek,
    });
    const video = rendered.container.querySelector("video")!;
    video.currentTime = localPosition - timelineOffset;
    fireFrameTimeUpdate(video);
    markReady(video);
    const command = roomPlayCommand();
    // A room correction to `position` that executes now.
    const correct = async (commandId: string, position = 100) => {
      rendered.rerenderPlayer({
        watchTogetherConnection: {
          ...connection,
          transportCommand: {
            ...command,
            command_id: commandId,
            position_seconds: position,
            execute_at: new Date().toISOString(),
          },
        },
      });
      await act(() => vi.advanceTimersByTimeAsync(0));
    };
    return { ...rendered, connection, video, command, onReanchorSeek, correct };
  }

  it("applies the explicit guest seek grant and revocation without moving locally", async () => {
    const { connection, video, rerenderPlayer } = setup(20);
    const guest = {
      ...connection.room!,
      self_can_control_transport: true,
      guest_control_policy: "guest_play_pause" as const,
    };
    const seek = (target: number, self_can_seek?: boolean) => {
      rerenderPlayer({
        watchTogetherConnection: { ...connection, room: { ...guest, self_can_seek } },
      });
      act(() => {
        controls.current!.onSeek(target);
      });
    };
    await act(async () => vi.advanceTimersByTimeAsync(0));
    seek(21);
    seek(22, true);
    seek(23, false);
    const requests = vi
      .mocked(connection.sendRoomMessage)
      .mock.calls.map(([m]) => m)
      .filter((m) => m.type === "transport_request");
    expect(requests.map((m) => m.position_seconds)).toEqual([22]);
    expect(video.currentTime).toBe(20);
  });

  it("keeps the room controls in sync when the initial play event was missed", async () => {
    const { video, correct } = setup(100);
    await correct("start");
    expect(controls.current?.playing).toBe(false);

    // The scheduled start took effect before the player observed a play event.
    Object.defineProperty(video, "paused", { configurable: true, value: false });
    fireEvent.playing(video);
    expect(controls.current?.playing).toBe(true);

    // A late pause event must not leave Play on screen while frames advance.
    fireEvent.pause(video);
    video.currentTime = 101;
    fireFrameTimeUpdate(video);
    expect(controls.current?.playing).toBe(true);

    // A new frame after a real paused seek must still offer Play.
    Object.defineProperty(video, "paused", { configurable: true, value: true });
    fireEvent.pause(video);
    video.currentTime = 120;
    fireEvent.seeked(video);
    fireFrameTimeUpdate(video);
    expect(controls.current?.playing).toBe(false);
  });

  async function setupPreparedPlayback(
    position = 0,
    overrides: Partial<Parameters<typeof VideoPlayer>[0]> = {},
  ) {
    progressSession.mockClear();
    const connection = roomConnection({
      transportCommand: roomPlayCommand({ position_seconds: position }),
    });
    const { container, rerenderPlayer } = renderPlayer({
      watchTogetherRoomId: "room-1",
      watchTogetherConnection: connection,
      partyPrepared: true,
      ...overrides,
    });
    const video = container.querySelector("video")!;
    markReady(video);
    fireFrameTimeUpdate(video);
    await act(async () => vi.advanceTimersByTimeAsync(20));
    const activations = () =>
      vi.mocked(connection.sendRoomMessage).mock.calls.filter(([m]) => m.type === "party_started");
    return { video, activations, connection, rerenderPlayer };
  }

  it("keeps a replacement session prepared until it advances, then lets later replacements report", async () => {
    const { video, activations, connection, rerenderPlayer } = await setupPreparedPlayback();
    const replace = async (revision: number) => {
      const sessionId = `session-${revision}`;
      rerenderPlayer({
        sessionId,
        planRevision: revision,
        streamUrl: `/stream/${sessionId}`,
        plan: fixturePlanV3({ ...directPlan, session_id: sessionId }),
        watchTogetherConnection: {
          ...connection,
          room: { ...connection.room!, attached_session_id: sessionId },
          transportCommand: roomPlayCommand({
            command_id: `play-${revision}`,
            session_id: sessionId,
            position_seconds: 0,
          }),
        },
      });
      await act(() => vi.advanceTimersByTimeAsync(20));
    };
    await replace(2);
    expect(progressSession).not.toHaveBeenCalledWith("session-2");
    expect(activations()).toHaveLength(0);
    Object.defineProperty(video, "paused", { configurable: true, value: false });
    fireEvent.playing(video);
    video.currentTime = 0.25;
    fireFrameTimeUpdate(video);
    expect(activations()).toEqual([[{ type: "party_started", session_id: "session-2" }]]);
    expect(progressSession).toHaveBeenLastCalledWith("session-2");

    await replace(3);
    expect(progressSession).toHaveBeenLastCalledWith("session-3");
    video.currentTime = 0.5;
    fireFrameTimeUpdate(video);
    expect(activations()).toHaveLength(1);
  });

  // Regression (#3663): a browser plays a progressive remux from its keyframe,
  // so a short skip whose keyframe was behind playback went back, and the
  // timeline froze on the target.
  it("skips a progressive remux forward to a keyframe past the target", async () => {
    const onReanchorSeek = vi.fn(async () => true);
    const plan = fixturePlanV3({
      ...directPlan,
      delivery: "server_remux_progressive",
      timeline: {
        ...directPlan.timeline,
        source_start_seconds: 1514,
        stream_origin_seconds: 1514,
        timeline_offset_seconds: 1514,
        player_start_seconds: 0,
        can_seek_anywhere: false,
      },
    });
    const { container, rerenderPlayer } = renderPlayer({
      plan,
      onReanchorSeek,
      seekIntervals: { back: 5, forward: 5 },
    });
    const video = container.querySelector("video")!;
    await act(async () => {});
    expect(video.src).not.toBe("");
    fireEvent.loadedMetadata(video);
    video.currentTime = 1;
    fireFrameTimeUpdate(video);

    act(() => void controls.current!.onSeek(1520));
    expect(onReanchorSeek).toHaveBeenLastCalledWith(1520, 1515);
    expect(controls.current!.currentTime).toBe(1520);

    // The server answers with the keyframe at 1524.
    video.currentTime = 0;
    rerenderPlayer({
      planRevision: 2,
      streamUrl: "/api/v1/stream/session-1?revision=2",
      onReanchorSeek,
      plan: fixturePlanV3({
        ...plan,
        timeline: {
          ...plan.timeline,
          source_start_seconds: 1524,
          stream_origin_seconds: 1524,
          timeline_offset_seconds: 1524,
        },
      }),
    });
    await act(async () => {});
    expect(controls.current!.currentTime).toBe(1524);
    fireEvent.loadedMetadata(video);
    video.currentTime = 2;
    fireFrameTimeUpdate(video);
    expect(controls.current!.currentTime).toBe(1526);
    expect(onReanchorSeek).toHaveBeenCalledOnce();

    // A seek back names no origin: the keyframe before the target is right.
    act(() => void controls.current!.onSeek(1500));
    expect(onReanchorSeek).toHaveBeenLastCalledWith(1500);
  });

  describe("forward skips on a progressive remux", () => {
    const remuxFrom = (start: number, origin = start) =>
      fixturePlanV3({
        ...directPlan,
        delivery: "server_remux_progressive",
        timeline: {
          ...directPlan.timeline,
          source_start_seconds: start,
          stream_origin_seconds: origin,
          timeline_offset_seconds: origin,
          player_start_seconds: start - origin,
          can_seek_anywhere: false,
        },
      });

    // The first skip's stream lands while the second skip's replan is still
    // in flight, which clears the pending seek before its answer arrives.
    it("takes the answer to a second skip that starts past its target", async () => {
      const onReanchorSeek = vi.fn(() => new Promise<boolean>(() => {}));
      const { container, rerenderPlayer } = renderPlayer({ plan: remuxFrom(100), onReanchorSeek });
      const video = container.querySelector("video")!;
      await act(async () => {});
      fireEvent.loadedMetadata(video);
      fireFrameTimeUpdate(video);

      act(() => void controls.current!.onSeek(105));
      rerenderPlayer({ plan: remuxFrom(100), onReanchorSeek, replanning: true });
      act(() => void controls.current!.onSeek(110));
      expect(onReanchorSeek.mock.calls).toEqual([
        [105, 100],
        [110, 100],
      ]);

      for (const [planRevision, replanning] of [
        [2, true],
        [3, false],
      ] as const) {
        rerenderPlayer({
          plan: remuxFrom(112.5),
          onReanchorSeek,
          replanning,
          planRevision,
          streamUrl: `/api/v1/stream/session-1?revision=${planRevision}`,
        });
        await act(async () => {});
      }
      expect(onReanchorSeek).toHaveBeenCalledTimes(2);
      expect(controls.current!.currentTime).toBe(112.5);
    });

    it("does not treat a skip back and then part of the way forward as a forward skip", async () => {
      const onReanchorSeek = vi.fn(() => new Promise<boolean>(() => {}));
      const { container, rerenderPlayer } = renderPlayer({ plan: remuxFrom(100), onReanchorSeek });
      const video = container.querySelector("video")!;
      await act(async () => {});
      fireEvent.loadedMetadata(video);
      video.currentTime = 30;
      fireFrameTimeUpdate(video);

      act(() => void controls.current!.onSeek(120));
      rerenderPlayer({ plan: remuxFrom(100), onReanchorSeek, replanning: true });
      act(() => void controls.current!.onSeek(125));
      expect(onReanchorSeek).toHaveBeenLastCalledWith(125);
    });

    it("reopens an idle stream where it is, not past it", async () => {
      vi.useFakeTimers({ toFake: ["Date"] });
      try {
        const onReanchorSeek = vi.fn(async () => true);
        const { container, rerenderPlayer } = renderPlayer({
          plan: remuxFrom(1514),
          onReanchorSeek,
        });
        const video = container.querySelector("video")!;
        await act(async () => {});
        fireEvent.loadedMetadata(video);
        video.currentTime = 1;
        fireFrameTimeUpdate(video);
        act(() => void controls.current!.onSeek(1520));
        expect(onReanchorSeek).toHaveBeenLastCalledWith(1520, 1515);

        rerenderPlayer({
          plan: remuxFrom(1520, 1514),
          onReanchorSeek,
          planRevision: 2,
          streamUrl: "/api/v1/stream/session-1?revision=2",
        });
        await act(async () => {});
        fireEvent.loadedMetadata(video);
        video.currentTime = 6;
        fireFrameTimeUpdate(video);
        fireEvent.pause(video);
        vi.setSystemTime(Date.now() + 61_000);
        fireEvent.play(video);
        await act(async () => {});
        expect(onReanchorSeek).toHaveBeenCalledTimes(2);
        expect(onReanchorSeek).toHaveBeenLastCalledWith(1520);
      } finally {
        vi.useRealTimers();
      }
    });
  });

  it("ignores the old stream while a late room start is reanchoring", async () => {
    let finishReanchor: (ok: boolean) => void = () => {};
    const onReanchorSeek = vi.fn(
      () =>
        new Promise<boolean>((resolve) => {
          finishReanchor = resolve;
        }),
    );
    const plan = fixturePlanV3({
      ...directPlan,
      delivery: "server_remux_progressive",
      timeline: { ...directPlan.timeline, can_seek_anywhere: false },
    });
    const { video, activations, rerenderPlayer } = await setupPreparedPlayback(6, {
      plan,
      onReanchorSeek,
    });
    expect(onReanchorSeek).toHaveBeenCalledExactlyOnceWith(6);
    Object.defineProperty(video, "paused", { configurable: true, value: false });
    fireEvent.playing(video);
    video.currentTime = 0.25;
    fireFrameTimeUpdate(video);
    expect(activations()).toHaveLength(0);

    // The outgoing clock can pass through the target's settle tolerance
    // while the server is still building the replacement.
    rerenderPlayer({ replanning: true });
    for (const seconds of [5.25, 5.5, 5.75]) {
      video.currentTime = seconds;
      fireFrameTimeUpdate(video);
    }
    expect(activations()).toHaveLength(0);
    expect(progressSession).not.toHaveBeenCalledWith("session-1");

    await act(async () => finishReanchor(true));
    video.currentTime = 0;
    rerenderPlayer({
      planRevision: 2,
      plan: fixturePlanV3({
        ...plan,
        timeline: { ...plan.timeline, timeline_offset_seconds: 6, player_start_seconds: 0 },
      }),
    });
    fireEvent.playing(video);
    fireFrameTimeUpdate(video);
    expect(activations()).toHaveLength(0);
    video.currentTime = 0.25;
    fireFrameTimeUpdate(video);
    expect(activations()).toEqual([[{ type: "party_started", session_id: "session-1" }]]);
    expect(progressSession).toHaveBeenLastCalledWith("session-1");
  });

  it("activates a preparation once, only on advancing playback after the room command", async () => {
    const { video, activations } = await setupPreparedPlayback();
    expect(activations()).toHaveLength(0);
    Object.defineProperty(video, "paused", { configurable: true, value: false });
    // A late join's seek emits timeupdate before the first playing event.
    fireEvent.seeking(video);
    video.currentTime = 2.85;
    fireFrameTimeUpdate(video);
    fireEvent.seeked(video);
    expect(activations()).toHaveLength(0);
    fireEvent.playing(video);
    video.currentTime = 3.1;
    fireFrameTimeUpdate(video);
    video.currentTime = 3.4;
    fireFrameTimeUpdate(video);
    expect(activations()).toEqual([[{ type: "party_started", session_id: "session-1" }]]);
  });

  it.each([false, true])(
    "confirms resumed playback after waiting without another playing event (seek: %s)",
    async (seek) => {
      const { video, activations } = await setupPreparedPlayback();
      Object.defineProperty(video, "paused", { configurable: true, value: false });
      fireEvent.playing(video);
      fireEvent.waiting(video);
      if (seek) {
        Object.defineProperty(video, "seeking", { configurable: true, value: true });
        fireEvent.seeking(video);
        video.currentTime = 4;
        fireFrameTimeUpdate(video);
        Object.defineProperty(video, "seeking", { configurable: true, value: false });
        fireEvent.seeked(video);
      }

      // Only a later, advancing sample proves the transport resumed.
      video.currentTime += 0.25;
      fireFrameTimeUpdate(video);
      fireFrameTimeUpdate(video);
      expect(activations()).toHaveLength(0);
      video.currentTime += 0.25;
      fireFrameTimeUpdate(video);
      video.currentTime += 0.25;
      fireFrameTimeUpdate(video);
      expect(activations()).toEqual([[{ type: "party_started", session_id: "session-1" }]]);
    },
  );

  it.each([0, 0.021333])(
    "waits for a contiguous buffer from the first media sample at %ss without treating countdown expiry as Play",
    async (sampleStart) => {
      const { connection, video, command, rerenderPlayer } = setup(0);
      Object.defineProperty(video, "buffered", {
        configurable: true,
        value: { length: 2, start: (i: number) => (i ? 10 : 0), end: (i: number) => (i ? 35 : 1) },
      });
      const room = {
        ...connection.room!,
        playback_state: "waiting" as const,
        is_paused: true,
        up_next: {
          transition_id: "next",
          starts_at: new Date(Date.now() + 10000).toISOString(),
          ready_count: 0,
          participant_count: 2,
        },
      };
      rerenderPlayer({
        watchTogetherConnection: {
          ...connection,
          room,
          transportCommand: {
            ...command,
            action: "pause",
            playback_state: "waiting",
            position_seconds: 0,
          },
        },
      });
      await act(async () => vi.advanceTimersByTimeAsync(1800));
      const ready = () =>
        vi
          .mocked(connection.sendRoomMessage)
          .mock.calls.some(([m]) => m.type === "ready" || m.is_ready === true);
      expect(ready()).toBe(false);
      Object.defineProperty(video, "buffered", {
        configurable: true,
        value: { length: 1, start: () => sampleStart, end: () => 4 },
      });
      await act(async () => vi.advanceTimersByTimeAsync(600));
      expect(ready()).toBe(true);
      await act(async () => vi.advanceTimersByTimeAsync(9000));
      expect(HTMLMediaElement.prototype.play).not.toHaveBeenCalled();
    },
  );

  it("starts a member whose media loads after the room's play from where the room is then", async () => {
    const { connection, video, command, rerenderPlayer } = setup(98.5, 80);
    const play = vi.mocked(HTMLMediaElement.prototype.play);
    // Still loading when the play runs: nothing to position or start yet.
    Object.defineProperty(video, "readyState", {
      configurable: true,
      value: HTMLMediaElement.HAVE_NOTHING,
    });
    rerenderPlayer({
      watchTogetherConnection: {
        ...connection,
        transportCommand: { ...command, execute_at: new Date(Date.now() - 1_000).toISOString() },
      },
    });
    await act(() => vi.advanceTimersByTimeAsync(0));
    expect(play).not.toHaveBeenCalled();
    expect(playerSeek).not.toHaveBeenCalled();

    // A clock update re-runs the room effect for the same command meanwhile;
    // it must neither run the play again nor lose it.
    rerenderPlayer({
      watchTogetherConnection: {
        ...connection,
        serverTimeOffsetMs: 0.5,
        transportCommand: { ...command, execute_at: new Date(Date.now() - 1_000).toISOString() },
      },
    });

    // The media arrives 2 s later. The room is at 103 by then, 4.5 s ahead.
    await act(() => vi.advanceTimersByTimeAsync(2_000));
    expect(play).not.toHaveBeenCalled();
    Object.defineProperty(video, "seekable", {
      configurable: true,
      value: { length: 1, start: () => 0, end: () => 30 },
    });
    markReady(video);
    await act(async () => fireEvent.canPlay(video));

    expect(playerSeek).toHaveBeenCalledOnce();
    expect(playerSeek.mock.calls[0]?.[0]).toBeCloseTo(23, 2);
    expect(play).toHaveBeenCalledOnce();
    expect(video.playbackRate).toBe(1);
  });

  it("rebuilds a member's stream that fails before playing at the room's position", async () => {
    const { connection, video, command, rerenderPlayer } = setup(0);
    const onPlanFailure = vi.fn();
    Object.defineProperty(video, "readyState", {
      configurable: true,
      value: HTMLMediaElement.HAVE_NOTHING,
    });
    rerenderPlayer({
      onPlanFailure,
      watchTogetherConnection: { ...connection, transportCommand: command },
    });
    await act(() => vi.advanceTimersByTimeAsync(3_000));
    setMediaError(video, "decode failed");
    fireEvent.error(video);

    expect(onPlanFailure).toHaveBeenCalledWith(
      expect.objectContaining({ classification: "decoder_error" }),
      103,
    );
  });

  it("sends no position reports while a room play waits for the member's media", async () => {
    const { connection, video, command, rerenderPlayer } = setup(100);
    const messages = vi.mocked(connection.sendRoomMessage);
    Object.defineProperty(video, "readyState", {
      configurable: true,
      value: HTMLMediaElement.HAVE_NOTHING,
    });
    rerenderPlayer({ watchTogetherConnection: { ...connection, transportCommand: command } });
    messages.mockClear();
    await act(() => vi.advanceTimersByTimeAsync(4_000));
    expect(messages).not.toHaveBeenCalledWith(expect.objectContaining({ type: "state_report" }));
  });
});

describe("VideoPlayer plan failure recovery", () => {
  beforeEach(() => {
    realtimeOptions.current = null;
    controls.current = null;
    subtitleTimeline.textOffsetSeconds = null;
    subtitleTimeline.assOffsetSeconds = null;
    hlsJS.supported = false;
    hlsJS.constructed.mockClear();
    toastError.mockClear();
    playerSeek.mockClear();
    vi.spyOn(HTMLMediaElement.prototype, "play").mockResolvedValue(undefined);
    vi.spyOn(HTMLMediaElement.prototype, "pause").mockImplementation(() => {});
    vi.spyOn(HTMLMediaElement.prototype, "load").mockImplementation(() => {});
  });

  afterEach(() => {
    cleanup();
    vi.restoreAllMocks();
  });

  // A subtitle change on the original file is answered with a plan that
  // streams what is already playing; the session hands it over under the same
  // revision and address. The new plan has its own attempt key, and the
  // element must keep its source rather than open the file again.
  it("keeps the media source for a new plan under the same revision", async () => {
    const load = vi.mocked(HTMLMediaElement.prototype.load);
    const { container, rerenderPlayer } = renderPlayer();
    const video = container.querySelector("video")!;
    await waitFor(() => expect(video.getAttribute("src")).toBeTruthy());
    const source = video.getAttribute("src");
    const loads = load.mock.calls.length;

    rerenderPlayer({
      plan: fixturePlanV3({
        ...directPlan,
        plan_id: "plan:subtitle",
        plan_attempt_key: "v3:subtitle",
        selected_tracks: {
          ...directPlan.selected_tracks,
          subtitle: { id: "file:7:subtitle:0", index: 0 },
        },
      }),
    });
    await act(async () => Promise.resolve());

    expect(load.mock.calls.length).toBe(loads);
    expect(video.getAttribute("src")).toBe(source);
  });

  it("does not send the previous file's duplicate subtitle index to a new session", () => {
    const onSubtitleTrackChange = vi.fn();
    const track = (index: number, language: string): PlayerSubtitleInfo => ({
      index,
      language,
      label: language,
      codec: "subrip",
      source: "embedded",
      url: `/stream/subtitles/${index}.vtt`,
    });
    const plan = (file: number, index: number) =>
      fixturePlanV3({
        ...directPlan,
        effective_media_file_id: file,
        plan_id: `plan:${file}`,
        selected_tracks: {
          ...directPlan.selected_tracks,
          subtitle: { id: `file:${file}:subtitle:${index}`, index },
        },
      });
    const { rerenderPlayer } = renderPlayer({
      plan: plan(7, 1),
      subtitleUrls: [track(0, "en"), track(1, "en")],
      subtitleMode: "always",
      preferredSubtitleTrackSignature: {
        source: "embedded",
        language: "en",
        label: "en",
        codec: "subrip",
      },
      onSubtitleTrackChange,
    });
    expect(controls.current?.activeSubtitleIndex).toBe(1);
    rerenderPlayer({
      sessionId: "session-2",
      activeFileId: 8,
      plan: plan(8, 0),
      planRevision: 2,
      subtitleUrls: [track(0, "en"), track(1, "fr")],
    });
    expect(controls.current?.activeSubtitleIndex).toBe(0);
    expect(onSubtitleTrackChange).not.toHaveBeenCalled();
  });

  // Deleting a stored subtitle moves the later ones down an ordinal. A pick
  // still waiting for its replan names the old ordinal, which the next plan
  // gives another track.
  it("moves a pending stored-subtitle pick to its ordinal in the next plan", async () => {
    const onSubtitleTrackChange = vi.fn();
    const stored = (index: number, id: number, language: string): PlayerSubtitleInfo => ({
      index,
      media_file_id: 7,
      track_id: `file:7:subtitle:${index}`,
      language,
      codec: "srt",
      label: language,
      source: "downloaded",
      stored_subtitle_id: id,
      sync_key: `stored-${id}`,
      url: `/stream/session-1/subtitles/${index}.vtt`,
    });
    const { rerenderPlayer } = renderPlayer({
      subtitleUrls: [stored(0, 71, "en"), stored(1, 72, "es")],
      onSubtitleTrackChange,
    });
    act(() =>
      (controls.current as unknown as { onSubtitleSelect: (i: number) => void }).onSubtitleSelect(
        1,
      ),
    );
    await waitFor(() =>
      expect(onSubtitleTrackChange).toHaveBeenCalledWith(1, expect.any(Number), 72),
    );
    const callsBefore = onSubtitleTrackChange.mock.calls.length;

    // English was deleted and French added before the pick's replan ran.
    rerenderPlayer({
      plan: fixturePlanV3({ ...directPlan, plan_id: "plan:after-delete" }),
      planRevision: 2,
      subtitleUrls: [stored(0, 72, "es"), stored(1, 73, "fr")],
    });

    await waitFor(() => expect(controls.current?.activeSubtitleIndex).toBe(0));
    await act(async () => Promise.resolve());
    const sentAfter = onSubtitleTrackChange.mock.calls
      .slice(callsBefore)
      .map(([index, , storedId]) => [index, storedId]);
    expect(sentAfter).toEqual([[0, 72]]);
  });

  // A finished translation is selected at the ordinal the server gave it,
  // while the track list may still show another stored subtitle there until
  // the refetch lands. The pick keeps the translation's identity.
  it("keeps a translation handed off at a server ordinal the track list still gives another track", async () => {
    const onSubtitleTrackChange = vi.fn();
    const stored = (index: number, id: number, language: string): PlayerSubtitleInfo => ({
      index,
      media_file_id: 7,
      track_id: `file:7:subtitle:${index}`,
      language,
      codec: "srt",
      label: language,
      source: "downloaded",
      stored_subtitle_id: id,
      sync_key: `stored-${id}`,
      url: `/stream/session-1/subtitles/${index}.vtt`,
    });
    const { rerenderPlayer } = renderPlayer({
      subtitleUrls: [stored(0, 71, "en"), stored(1, 72, "es")],
      onSubtitleTrackChange,
      onApplySubtitleTrack: vi.fn(),
    });
    const base = { session_id: "session-1", file_id: 7, job_id: 1, track_key: "ai-1" };
    act(() => {
      realtimeOptions.current?.onEvent?.({
        type: "event",
        session_id: "session-1",
        name: "subtitle_translation_started",
        payload: { ...base, language: "hr", total_cues: 2 },
      });
    });
    // English was deleted, so Spanish is at 0 on the server and the
    // translation (stored 73) takes 1.
    act(() => {
      realtimeOptions.current?.onEvent?.({
        type: "event",
        session_id: "session-1",
        name: "subtitle_translation_completed",
        payload: {
          ...base,
          subtitle_id: 73,
          language: "hr",
          track: fixtureSubtitleInventoryItemV3({
            combined_index: 1,
            source: "downloaded",
            language: "hr",
            stored_subtitle_id: 73,
          }),
        },
      });
    });
    await waitFor(() =>
      expect(onSubtitleTrackChange).toHaveBeenLastCalledWith(1, expect.any(Number), 73),
    );

    rerenderPlayer({
      plan: fixturePlanV3({ ...directPlan, plan_id: "plan:refetched" }),
      planRevision: 2,
      subtitleUrls: [stored(0, 72, "es"), stored(1, 73, "hr")],
    });
    await act(async () => Promise.resolve());
    expect(controls.current?.activeSubtitleIndex).toBe(1);
    expect(onSubtitleTrackChange).toHaveBeenLastCalledWith(1, expect.any(Number), 73);
  });
});

describe("VideoPlayer source timeline", () => {
  beforeEach(() => {
    realtimeOptions.current = null;
    controls.current = null;
    subtitleTimeline.textOffsetSeconds = null;
    subtitleTimeline.assOffsetSeconds = null;
    hlsJS.supported = false;
    hlsJS.constructed.mockClear();
    vi.spyOn(HTMLMediaElement.prototype, "play").mockResolvedValue(undefined);
    vi.spyOn(HTMLMediaElement.prototype, "pause").mockImplementation(() => {});
    vi.spyOn(HTMLMediaElement.prototype, "load").mockImplementation(() => {});
    vi.spyOn(HTMLMediaElement.prototype, "canPlayType").mockImplementation((mime) =>
      mime === "application/vnd.apple.mpegurl" ? "probably" : "",
    );
  });

  afterEach(() => {
    cleanup();
    vi.unstubAllGlobals();
    vi.restoreAllMocks();
  });

  it("updates subtitle brightness when the display changes during playback", () => {
    const mediaChange = new EventTarget();
    let hdrOutput = true;
    vi.spyOn(navigator, "userAgent", "get").mockReturnValue("AppleWebKit/537.36 Chrome/142.0");
    vi.stubGlobal("matchMedia", (query: string) => ({
      get matches() {
        return query === "(dynamic-range: high)" && hdrOutput;
      },
      addEventListener: mediaChange.addEventListener.bind(mediaChange),
      removeEventListener: mediaChange.removeEventListener.bind(mediaChange),
    }));
    subtitleBrightness.value = { sdr: 100, hdr: 40, dolbyVision: 70 };
    subtitleTimeline.renderedCues = ["A subtitle cue"];
    const plan = {
      ...directPlan,
      claims: { ...directPlan.claims, video: { ...directPlan.claims.video, hdr10: true } },
    };

    try {
      const player = renderPlayer({ plan });
      const overlay = player.getByText("A subtitle cue").parentElement!;
      const pgs = player.container.querySelector<HTMLCanvasElement>("canvas[aria-hidden]")!;
      expect(overlay.style.filter).toBe("brightness(0.4)");
      expect(pgs.style.filter).toBe("brightness(0.4)");
      expect(pgs.style.display).toBe("none");
      expect(subtitleTimeline.assBrightness).toBe(40);
      expect(controls.current?.activeDynamicRange).toBe("hdr");

      hdrOutput = false;
      act(() => mediaChange.dispatchEvent(new Event("change")));

      expect(overlay.style.filter).toBe("");
      expect(pgs.style.filter).toBe("");
      expect(subtitleTimeline.assBrightness).toBe(100);
      expect(controls.current?.activeDynamicRange).toBe("sdr");
    } finally {
      subtitleBrightness.value = { sdr: 100, hdr: 100, dolbyVision: 100 };
      subtitleTimeline.renderedCues = [];
    }
  });

  describe("a seek made while a quality change is fetched", () => {
    // The plan starts the new stream where the quality change was asked for.
    const plan = fixturePlanV3({
      delivery: "server_transcode_hls",
      stream: {
        url: "/playback/transcode/session-1/master.m3u8",
        protocol: "hls",
        headers: {},
        header_refresh: "none",
      },
      timeline: {
        source_start_seconds: 120,
        player_start_seconds: 120,
        stream_origin_seconds: 0,
        timeline_offset_seconds: 0,
        can_seek_anywhere: true,
        seek_restoration: "player_position",
      },
    });

    // Plays the first transport, asks for a quality change, and seeks back
    // to 30 s while the replan is in flight. The old stream completes the seek.
    async function seekDuringReplan(overrides: Partial<Parameters<typeof VideoPlayer>[0]> = {}) {
      const rendered = renderPlayer({ plan, ...overrides });
      const video = rendered.container.querySelector("video")!;
      await waitFor(() =>
        expect(video.src !== "" || hlsJS.constructed.mock.calls.length > 0).toBe(true),
      );
      fireEvent.loadedMetadata(video);
      fireFrameTimeUpdate(video);
      fireEvent.playing(video);
      rendered.rerenderPlayer({ plan, replanning: true });
      act(() => {
        controls.current!.onSeek(30);
      });
      expect(video.currentTime).toBe(30);
      fireEvent.seeked(video);
      fireFrameTimeUpdate(video);
      return { ...rendered, video };
    }

    function newStream(rerenderPlayer: (next: Partial<Parameters<typeof VideoPlayer>[0]>) => void) {
      rerenderPlayer({
        plan,
        replanning: false,
        planRevision: 2,
        streamUrl: "/api/v1/stream/session-1?revision=2",
      });
    }

    it("starts the native HLS stream at the seek", async () => {
      const { video, rerenderPlayer } = await seekDuringReplan();

      newStream(rerenderPlayer);
      await waitFor(() => expect(video.src).toContain("revision=2"));
      fireEvent.loadedMetadata(video);

      expect(video.currentTime).toBe(30);
    });

    // An original file whose metadata has not loaded: the seek waits for the
    // metadata handler instead of reaching the element.
    const originalPlan = fixturePlanV3({
      delivery: "original_http",
      stream: {
        url: "/stream/session-1",
        protocol: "http_progressive",
        headers: {},
        header_refresh: "none",
      },
      timeline: { ...plan.timeline },
    });
    async function seekBeforeMetadata(overrides: Partial<Parameters<typeof VideoPlayer>[0]> = {}) {
      const rendered = renderPlayer({ plan: originalPlan, ...overrides });
      const video = rendered.container.querySelector("video")!;
      await waitFor(() => expect(video.src).toContain("/stream/session-1"));
      rendered.rerenderPlayer({ plan: originalPlan, replanning: true });
      act(() => {
        controls.current!.onSeek(30);
      });
      return rendered;
    }

    it.each([
      ["a playing stream", seekDuringReplan],
      ["an original file whose metadata has not loaded", seekBeforeMetadata],
    ])(
      "after a seek on %s, starts the new stream and a queued or later quality change at it",
      async (_, seek) => {
        hlsJS.supported = true;
        const onSeek = vi.fn();
        const onQualitySelect = vi.fn();
        const { rerenderPlayer } = await seek({ onSeek });
        // The session moves a change queued behind the replan to the seek.
        expect(onSeek).toHaveBeenCalledWith(30);
        hlsJS.constructed.mockClear();

        rerenderPlayer({
          plan,
          replanning: false,
          planRevision: 2,
          streamUrl: "/api/v1/stream/session-1?revision=2",
          onQualitySelect,
        });
        await waitFor(() => expect(hlsJS.constructed).toHaveBeenCalledOnce());
        expect(hlsJS.constructed).toHaveBeenCalledWith(
          expect.objectContaining({ startPosition: 30 }),
        );

        const selectQuality = (
          controls.current as unknown as { onQualitySelect: (id: string) => void }
        ).onQualitySelect;
        act(() => selectQuality("480p"));

        expect(onQualitySelect).toHaveBeenCalledWith("480p", 30, undefined, expect.any(Function));
      },
    );

    it("keeps a seek on an original that loads after a refused quality change", async () => {
      const { container, rerenderPlayer } = await seekBeforeMetadata();
      rerenderPlayer({ plan: originalPlan, replanning: false, replanError: "Replan refused." });
      const video = container.querySelector("video")!;

      fireEvent.loadedMetadata(video);

      expect(video.currentTime).toBe(30);
    });

    // A copy remux starts at the keyframe before where the change was asked for
    // and reaches nothing outside what it has produced.
    const remuxPlan = fixturePlanV3({
      ...plan,
      delivery: "server_remux_hls",
      timeline: {
        source_start_seconds: 120,
        player_start_seconds: 0.5,
        stream_origin_seconds: 119.5,
        timeline_offset_seconds: 119.5,
        can_seek_anywhere: false,
        seek_restoration: "source_position",
      },
    });
    const remuxStream = {
      plan: remuxPlan,
      planRevision: 2,
      streamUrl: "/api/v1/stream/session-1?revision=2",
    };

    it("asks for a stream at the seek when the new stream cannot seek there", async () => {
      const onReanchorSeek = vi.fn(() => true);
      const { rerenderPlayer } = await seekDuringReplan({ onReanchorSeek });

      rerenderPlayer({ ...remuxStream, replanning: false });

      await waitFor(() => expect(onReanchorSeek).toHaveBeenCalledWith(30));
    });

    it("asks for that stream once a change queued behind it settles without a stream", async () => {
      const onReanchorSeek = vi.fn(() => true);
      const { rerenderPlayer } = await seekDuringReplan({ onReanchorSeek });
      // The queued change is in flight when the remux lands, and is refused.
      rerenderPlayer({ ...remuxStream, replanning: true });
      await act(async () => Promise.resolve());
      expect(onReanchorSeek).not.toHaveBeenCalled();

      rerenderPlayer({ ...remuxStream, replanning: false, replanError: "Replan refused." });

      await waitFor(() => expect(onReanchorSeek).toHaveBeenCalledWith(30));
    });

    it("asks for that stream when the queued change is refused before the stream loads", async () => {
      const onReanchorSeek = vi.fn(() => true);
      const { video, rerenderPlayer } = await seekDuringReplan({ onReanchorSeek });
      // The remux's keyframe origin is the seek, and it starts 10 s later.
      const originStream = {
        ...remuxStream,
        plan: fixturePlanV3({
          ...remuxPlan,
          timeline: {
            ...remuxPlan.timeline,
            source_start_seconds: 40,
            player_start_seconds: 10,
            stream_origin_seconds: 30,
            timeline_offset_seconds: 30,
          },
        }),
      };
      rerenderPlayer({ ...originStream, replanning: true });
      await act(async () => Promise.resolve());
      // Not loaded yet: its clock reads the origin.
      video.currentTime = 0;

      rerenderPlayer({ ...originStream, replanning: false, replanError: "Replan refused." });

      await waitFor(() => expect(onReanchorSeek).toHaveBeenCalledWith(30));
    });

    it("waits for a version switch to settle before asking for that stream", async () => {
      const onReanchorSeek = vi.fn(() => true);
      const { rerenderPlayer } = await seekDuringReplan({ onReanchorSeek });
      rerenderPlayer({ ...remuxStream, replanning: true });
      await act(async () => Promise.resolve());

      rerenderPlayer({ ...remuxStream, replanning: false, replacing: true });
      await act(async () => Promise.resolve());
      expect(onReanchorSeek).not.toHaveBeenCalled();

      rerenderPlayer({ ...remuxStream, replanning: false, replacing: false });

      await waitFor(() => expect(onReanchorSeek).toHaveBeenCalledWith(30));
    });

    it("starts the browser decoder that takes over the original at the seek", async () => {
      engineRoute.chosen = true;
      attachBrowserEngine.mockClear();
      const browserEngine = {
        containers: ["mkv"],
        videoCodecs: ["h264"],
        hdrVideoCodecs: [],
        audioCodecs: ["aac"],
        hdr: false,
      };
      try {
        const { rerenderPlayer } = await seekDuringReplan({ browserEngine });
        rerenderPlayer({
          plan: originalPlan,
          replanning: false,
          planRevision: 2,
          streamUrl: "/api/v1/stream/session-1?revision=2",
        });

        await waitFor(() => expect(attachBrowserEngine).toHaveBeenCalledOnce());
        expect(attachBrowserEngine.mock.calls[0]![0].source.startSeconds).toBe(30);
      } finally {
        engineRoute.chosen = false;
      }
    });

    it("starts the stream at a later seek outside the window that a queued change took", async () => {
      hlsJS.supported = true;
      // The session folds the seek into the change queued behind the replan.
      const onReanchorSeek = vi.fn(() => false);
      const windowPlan = fixturePlanV3({
        ...plan,
        timeline: { ...plan.timeline, can_seek_anywhere: false },
      });
      const { container, rerenderPlayer } = renderPlayer({ plan: windowPlan, onReanchorSeek });
      const video = container.querySelector("video")!;
      await waitFor(() => expect(hlsJS.constructed).toHaveBeenCalled());
      Object.defineProperty(video, "seekable", {
        configurable: true,
        value: { length: 1, start: () => 100, end: () => 140 },
      });
      fireEvent.loadedMetadata(video);
      fireFrameTimeUpdate(video);
      fireEvent.playing(video);
      rerenderPlayer({ plan: windowPlan, replanning: true });

      act(() => {
        controls.current!.onSeek(130);
      });
      expect(video.currentTime).toBe(130);
      fireEvent.seeked(video);
      act(() => {
        controls.current!.onSeek(30);
      });
      expect(onReanchorSeek).toHaveBeenCalledWith(30);
      hlsJS.constructed.mockClear();

      newStream(rerenderPlayer);

      await waitFor(() => expect(hlsJS.constructed).toHaveBeenCalledOnce());
      expect(hlsJS.constructed).toHaveBeenCalledWith(
        expect.objectContaining({ startPosition: 30 }),
      );
    });

    it("starts the stream at the room's last seek while a newer request is still held", async () => {
      hlsJS.supported = true;
      const base = roomConnection();
      const connection = roomConnection({
        room: { ...base.room!, self_role: "host", self_can_manage_room: true },
      });
      const { container, rerenderPlayer } = renderPlayer({
        plan,
        watchTogetherRoomId: "room-1",
        watchTogetherConnection: connection,
      });
      const video = container.querySelector("video")!;
      await waitFor(() => expect(hlsJS.constructed).toHaveBeenCalled());
      fireEvent.loadedMetadata(video);
      fireFrameTimeUpdate(video);
      fireEvent.playing(video);
      rerenderPlayer({ plan, replanning: true });
      // The player compensates for time elapsed since the command. Freeze
      // that clock so scheduling delays cannot change the requested position.
      const command = roomPlayCommand({ action: "seek", position_seconds: 30 });
      vi.spyOn(Date, "now").mockReturnValue(Date.parse(command.execute_at));
      // The room runs a seek to 30 while the replan is in flight.
      rerenderPlayer({
        plan,
        replanning: true,
        watchTogetherConnection: {
          ...connection,
          transportCommand: command,
        },
      });
      await waitFor(() => expect(video.currentTime).toBeCloseTo(30, 1));
      fireEvent.seeked(video);
      // The host asks for 60, which the room has not run when the new stream
      // lands.
      act(() => {
        controls.current!.onSeek(60);
      });
      expect(connection.sendRoomMessage).toHaveBeenCalledWith(
        expect.objectContaining({
          type: "transport_request",
          action: "seek",
          position_seconds: 60,
        }),
      );
      hlsJS.constructed.mockClear();

      rerenderPlayer({
        plan,
        replanning: false,
        planRevision: 2,
        streamUrl: "/api/v1/stream/session-1?revision=2",
        watchTogetherConnection: {
          ...connection,
          transportCommand: command,
        },
      });

      await waitFor(() => expect(hlsJS.constructed).toHaveBeenCalledOnce());
      expect(hlsJS.constructed.mock.calls[0]![0].startPosition).toBeCloseTo(30, 1);
    });

    it("forgets the seek when the replan settles without a new stream", async () => {
      hlsJS.supported = true;
      const { rerenderPlayer } = await seekDuringReplan();
      rerenderPlayer({ plan, replanning: false, replanError: "Replan refused." });
      hlsJS.constructed.mockClear();

      // A later quality change starts where it was asked for.
      rerenderPlayer({ plan, replanning: true });
      newStream(rerenderPlayer);

      await waitFor(() => expect(hlsJS.constructed).toHaveBeenCalledOnce());
      expect(hlsJS.constructed).toHaveBeenCalledWith(
        expect.objectContaining({ startPosition: 120 }),
      );
    });
  });
});

describe("VideoPlayer translation handoff", () => {
  beforeEach(() => {
    toastError.mockClear();
    playerV2Mock.mockReset().mockResolvedValue({ job: { status: "running" } });
    realtimeOptions.current = null;
    controls.current = null;
    vi.spyOn(HTMLMediaElement.prototype, "play").mockResolvedValue(undefined);
    vi.spyOn(HTMLMediaElement.prototype, "pause").mockImplementation(() => {});
    vi.spyOn(HTMLMediaElement.prototype, "load").mockImplementation(() => {});
  });

  afterEach(() => {
    cleanup();
    vi.restoreAllMocks();
  });

  it("reports a queued cancellation once even when the event precedes acceptance", async () => {
    const message = "Subtitle processing was canceled.";
    const event: PlaybackRealtimeEventEnvelope = {
      type: "event",
      session_id: "session-1",
      name: "subtitle_translation_failed",
      payload: { session_id: "session-1", file_id: 7, job_id: 13, track_key: "ai-13", message },
    };
    playerV2Mock.mockResolvedValue({
      job: { id: "13", status: "cancelled", error_message: message },
    });
    renderPlayer();

    act(() => realtimeOptions.current?.onEvent?.(event));
    expect(toastError).not.toHaveBeenCalled();
    await act(async () => {
      controls.current?.onSubtitleJobAccepted?.("13");
    });
    expect(toastError).toHaveBeenCalledWith(expect.any(String), { description: message });
    act(() => realtimeOptions.current?.onEvent?.(event));
    expect(toastError).toHaveBeenCalledOnce();
  });

  it("restores only the matching live track when a status read finds cancellation", async () => {
    renderPlayer({
      subtitleMode: "always",
      preferredSubtitleLanguage: "en",
      subtitleUrls: [
        {
          index: 0,
          language: "en",
          label: "English",
          source: "embedded",
          codec: "srt",
          url: "/en.vtt",
        },
      ],
    });
    expect(controls.current?.activeSubtitleIndex).toBe(0);
    act(() => {
      realtimeOptions.current?.onEvent?.({
        type: "event",
        session_id: "session-1",
        name: "subtitle_translation_started",
        payload: {
          session_id: "session-1",
          file_id: 7,
          job_id: 13,
          track_key: "ai-13",
          language: "fr",
          total_cues: 2,
        },
      });
    });
    const acceptCancelled = async (id: string) => {
      playerV2Mock.mockResolvedValueOnce({ job: { id, status: "cancelled" } });
      await act(async () => {
        controls.current?.onSubtitleJobAccepted?.(id);
      });
    };

    await acceptCancelled("12");
    expect(subtitleTimeline.liveKey).toBe("ai-13");
    await acceptCancelled("13");
    expect(subtitleTimeline.liveKey).toBeNull();
    expect(controls.current?.activeSubtitleIndex).toBe(0);
  });

  it("drops a reused track still waiting for the inventory when a newer job is accepted", async () => {
    const onRefreshSubtitles = vi.fn();
    playerV2Mock.mockResolvedValue({ job: { status: "running" } });
    const { rerenderPlayer } = renderPlayer({ subtitleUrls: [], onRefreshSubtitles });

    await act(async () => {
      controls.current?.onSubtitleJobAccepted?.("13", "44");
    });
    await waitFor(() => expect(onRefreshSubtitles).toHaveBeenCalledOnce());
    await act(async () => {
      controls.current?.onSubtitleJobAccepted?.("14");
    });

    rerenderPlayer({
      onRefreshSubtitles,
      subtitleUrls: [
        {
          index: 4,
          language: "es",
          label: "English → Spanish (AI)",
          source: "downloaded",
          codec: "srt",
          sync_key: "stored-44",
          url: "/es.vtt",
        },
      ],
    });
    await act(async () => {});
    expect(controls.current?.activeSubtitleIndex).not.toBe(4);
  });

  it("keeps a reused track when an earlier live translation finishes later", async () => {
    const german: PlayerSubtitleInfo = {
      index: 2,
      language: "de",
      label: "English → German (AI)",
      source: "downloaded",
      codec: "srt",
      sync_key: "stored-31",
      url: "/de.vtt",
    };
    const onRefreshSubtitles = vi.fn();
    renderPlayer({ subtitleUrls: [german], onRefreshSubtitles });
    const base = { session_id: "session-1", file_id: 7, job_id: 1, track_key: "ai-1" };
    act(() => {
      realtimeOptions.current?.onEvent?.({
        type: "event",
        session_id: "session-1",
        name: "subtitle_translation_started",
        payload: { ...base, language: "hr", total_cues: 2 },
      });
    });

    await act(async () => {
      controls.current?.onSubtitleJobAccepted?.("12", "31");
    });
    await waitFor(() => expect(controls.current?.activeSubtitleIndex).toBe(2));
    expect(subtitleTimeline.liveKey).toBeNull();

    act(() => {
      realtimeOptions.current?.onEvent?.({
        type: "event",
        session_id: "session-1",
        name: "subtitle_translation_completed",
        payload: { ...base, subtitle_id: 44, language: "hr" },
      });
    });
    expect(controls.current?.activeSubtitleIndex).toBe(2);
    expect(onRefreshSubtitles).not.toHaveBeenCalled();
  });

  // On the original file the refresh of the subtitle list is answered with the
  // stream already playing, which keeps the plan revision; the handoff still
  // has to pick the translated track once the list is there.
  it("selects the translated track when the refresh is answered under the same revision", async () => {
    const english: PlayerSubtitleInfo = {
      index: 0,
      language: "en",
      label: "English",
      source: "downloaded",
      codec: "srt",
      sync_key: "stored-30",
      url: "/en.vtt",
    };
    const croatian: PlayerSubtitleInfo = {
      index: 1,
      language: "hr",
      label: "English → Croatian (AI)",
      source: "downloaded",
      codec: "srt",
      sync_key: "stored-44",
      url: "/hr.vtt",
    };
    const onRefreshSubtitles = vi.fn();
    const { rerenderPlayer } = renderPlayer({ subtitleUrls: [english], onRefreshSubtitles });
    const base = { session_id: "session-1", file_id: 7, job_id: 1, track_key: "ai-1" };
    act(() => {
      realtimeOptions.current?.onEvent?.({
        type: "event",
        session_id: "session-1",
        name: "subtitle_translation_started",
        payload: { ...base, language: "hr", total_cues: 2 },
      });
    });
    act(() => {
      realtimeOptions.current?.onEvent?.({
        type: "event",
        session_id: "session-1",
        name: "subtitle_translation_completed",
        payload: { ...base, subtitle_id: 44, language: "hr" },
      });
    });
    expect(onRefreshSubtitles).toHaveBeenCalledOnce();

    rerenderPlayer({ subtitleUrls: [english], onRefreshSubtitles, replanning: true });
    await act(async () => {});
    expect(controls.current?.activeSubtitleIndex).not.toBe(1);

    rerenderPlayer({
      plan: fixturePlanV3({ ...directPlan, plan_id: "plan:refreshed" }),
      subtitleUrls: [english, croatian],
      onRefreshSubtitles,
      replanning: false,
    });
    await waitFor(() => expect(controls.current?.activeSubtitleIndex).toBe(1));
  });
});

describe("VideoPlayer lost connection", () => {
  beforeEach(() => {
    realtimeOptions.current = null;
    controls.current = null;
    hlsJS.supported = false;
    hlsJS.constructed.mockClear();
    hlsJS.startLoad.mockClear();
    hlsJS.stopLoad.mockClear();
    hlsJS.loadSource.mockClear();
    hlsJS.latest = null;
    vi.spyOn(HTMLMediaElement.prototype, "play").mockResolvedValue(undefined);
    vi.spyOn(HTMLMediaElement.prototype, "pause").mockImplementation(() => {});
    vi.spyOn(HTMLMediaElement.prototype, "load").mockImplementation(() => {});
  });

  afterEach(() => {
    cleanup();
    vi.useRealTimers();
    vi.unstubAllGlobals();
    vi.restoreAllMocks();
  });

  function setNetworkError(video: HTMLVideoElement) {
    Object.defineProperty(video, "error", {
      configurable: true,
      value: { code: 2, message: "PIPELINE_ERROR_NETWORK" },
    });
  }

  it("hands a network error on a transport settled paused on its first frame to the reconnect", () => {
    const onConnectionLost = vi.fn();
    const onPlanFailure = vi.fn();
    const { container } = renderPlayer({ onConnectionLost, onPlanFailure, shouldAutoPlay: false });
    const video = container.querySelector("video");
    if (!video) throw new Error("expected video element");
    markReady(video);
    fireEvent.canPlay(video);

    // Chromium refetches the paused progressive stream and the server refuses
    // the range: the route works, so the stream reopens, still paused.
    setNetworkError(video);
    fireEvent.error(video);

    expect(onConnectionLost).toHaveBeenCalledExactlyOnceWith(expect.any(Number), false);
    expect(onPlanFailure).not.toHaveBeenCalled();
  });

  it("follows playback when hls.js skips a gap at the requested seek", async () => {
    hlsJS.supported = true;
    vi.spyOn(HTMLMediaElement.prototype, "canPlayType").mockReturnValue("");
    const plan = fixturePlanV3({
      timeline: { ...fixturePlanV3().timeline, timeline_offset_seconds: 100 },
    });
    const { container } = renderPlayer({ plan });
    await waitFor(() => expect(hlsJS.latest).not.toBeNull());
    const video = container.querySelector("video")!;
    markReady(video);
    const skipHole = (start: number, end: number, len: number, nextStart: number) => {
      video.currentTime = nextStart + 0.1;
      hlsJS.latest!.emit("error", {
        type: "mediaError",
        details: "bufferSeekOverHole",
        fatal: false,
        bufferInfo: { start, end, len, nextStart },
      });
      fireEvent.seeked(video);
    };

    act(() => controls.current!.onSeek(112));
    act(() => skipHole(4, 4, 0, 6));
    expect(controls.current!.currentTime).toBe(112);

    act(() => skipHole(12, 12, 0, 14));
    expect(controls.current!.currentTime).toBeCloseTo(114.1);

    // The next seek lands just inside a buffered range. The gap skip
    // and seeked event can both arrive before the next render.
    act(() => {
      controls.current!.onSeek(112.18);
      skipHole(0, 12.2, 0.02, 14);
    });
    video.currentTime = 20;
    fireFrameTimeUpdate(video);
    expect(controls.current!.currentTime).toBe(120);
    act(() => controls.current!.onSkip!.back());
    expect(video.currentTime).toBe(10);
  });

  it("loads the manifest again after a fatal manifest error, then reports the route failed", async () => {
    hlsJS.supported = true;
    vi.spyOn(HTMLMediaElement.prototype, "canPlayType").mockReturnValue("");
    const onPlanFailure = vi.fn();
    const url = "/playback/transcode/session-1/master.m3u8";
    const plan = fixturePlanV3({
      stream: { url, protocol: "hls", headers: {}, header_refresh: "none" },
    });
    renderPlayer({ plan, onPlanFailure });
    await waitFor(() => expect(hlsJS.latest).not.toBeNull());
    expect(hlsJS.loadSource).toHaveBeenCalledOnce();

    // hls.js does not request a failed manifest again on startLoad(), so the
    // recovery has to load the source again for the second failure to come.
    const fatalManifestError = { fatal: true, type: "networkError", details: "manifestLoadError" };
    vi.spyOn(Date, "now").mockReturnValue(10_000);
    act(() => hlsJS.latest?.emit("error", fatalManifestError));
    expect(hlsJS.loadSource).toHaveBeenCalledTimes(2);
    expect(hlsJS.loadSource.mock.calls[1]).toEqual(hlsJS.loadSource.mock.calls[0]);
    expect(hlsJS.startLoad).not.toHaveBeenCalled();
    expect(onPlanFailure).not.toHaveBeenCalled();

    vi.spyOn(Date, "now").mockReturnValue(20_000);
    act(() => hlsJS.latest?.emit("error", fatalManifestError));
    expect(onPlanFailure).toHaveBeenCalledOnce();
    expect(onPlanFailure.mock.calls[0]?.[0]).toMatchObject({ classification: "startup_timeout" });
  });

  it("reports the route failed when the reloaded manifest fails within the recovery cooldown", async () => {
    hlsJS.supported = true;
    vi.spyOn(HTMLMediaElement.prototype, "canPlayType").mockReturnValue("");
    const onPlanFailure = vi.fn();
    const url = "/playback/transcode/session-1/master.m3u8";
    const plan = fixturePlanV3({
      stream: { url, protocol: "hls", headers: {}, header_refresh: "none" },
    });
    renderPlayer({ plan, onPlanFailure });
    await waitFor(() => expect(hlsJS.latest).not.toBeNull());

    const fatalManifestError = {
      fatal: true,
      type: "networkError",
      details: "manifestParsingError",
    };
    vi.spyOn(Date, "now").mockReturnValue(10_000);
    act(() => hlsJS.latest?.emit("error", fatalManifestError));
    expect(hlsJS.loadSource).toHaveBeenCalledTimes(2);

    vi.spyOn(Date, "now").mockReturnValue(10_500);
    act(() => hlsJS.latest?.emit("error", fatalManifestError));
    expect(hlsJS.loadSource).toHaveBeenCalledTimes(2);
    expect(onPlanFailure).toHaveBeenCalledOnce();
    expect(onPlanFailure.mock.calls[0]?.[0]).toMatchObject({ classification: "startup_timeout" });
  });
  /** The element's playhead, readiness, and one buffered range from 0. */
  function setElementBuffer(
    video: HTMLVideoElement,
    {
      currentTime,
      bufferedEnd,
      readyState,
    }: { currentTime: number; bufferedEnd: number; readyState: number },
  ) {
    Object.defineProperty(video, "currentTime", {
      configurable: true,
      writable: true,
      value: currentTime,
    });
    Object.defineProperty(video, "readyState", { configurable: true, value: readyState });
    Object.defineProperty(video, "buffered", {
      configurable: true,
      value: { length: 1, start: () => 0, end: () => bufferedEnd } as unknown as TimeRanges,
    });
  }

  /** An HLS stream that played and then lost the server with a minute buffered. */
  async function drainingHlsStream(
    props: Partial<Parameters<typeof VideoPlayer>[0]>,
    canSeekAnywhere = true,
    readyStateAtError: number = HTMLMediaElement.HAVE_ENOUGH_DATA,
  ) {
    hlsJS.supported = true;
    vi.spyOn(HTMLMediaElement.prototype, "canPlayType").mockReturnValue("");
    const plan = fixturePlanV3({
      stream: {
        url: "/playback/transcode/session-1/master.m3u8",
        protocol: "hls",
        headers: {},
        header_refresh: "none",
      },
      timeline: { ...fixturePlanV3().timeline, can_seek_anywhere: canSeekAnywhere },
    });
    const { container, rerenderPlayer } = renderPlayer({ plan, ...props });
    const video = container.querySelector("video");
    if (!video) throw new Error("expected video element");
    await waitFor(() => expect(hlsJS.latest).not.toBeNull());
    fireFrameTimeUpdate(video);
    Object.defineProperty(video, "paused", { configurable: true, value: false });
    fireEvent.play(video);

    setElementBuffer(video, { currentTime: 10, bufferedEnd: 70, readyState: readyStateAtError });
    act(() =>
      hlsJS.latest?.emit("error", { fatal: true, type: "networkError", details: "fragLoadError" }),
    );
    return { video, rerenderPlayer };
  }

  it("plays out what hls.js buffered before handing the loss to the reconnect", async () => {
    const onConnectionLost = vi.fn();
    const { video } = await drainingHlsStream({ onConnectionLost });
    vi.useFakeTimers({ toFake: ["setTimeout", "clearTimeout"] });
    expect(onConnectionLost).not.toHaveBeenCalled();

    // A stall with media still ahead, such as a seek inside the buffer, that
    // plays on again.
    setElementBuffer(video, {
      currentTime: 40,
      bufferedEnd: 70,
      readyState: HTMLMediaElement.HAVE_METADATA,
    });
    fireEvent.waiting(video);
    await act(async () => {
      await vi.advanceTimersByTimeAsync(1_000);
    });
    setElementBuffer(video, {
      currentTime: 41,
      bufferedEnd: 70,
      readyState: HTMLMediaElement.HAVE_ENOUGH_DATA,
    });
    await act(async () => {
      await vi.advanceTimersByTimeAsync(2_000);
    });
    expect(onConnectionLost).not.toHaveBeenCalled();

    // The buffer runs out.
    setElementBuffer(video, {
      currentTime: 70,
      bufferedEnd: 70,
      readyState: HTMLMediaElement.HAVE_CURRENT_DATA,
    });
    fireEvent.waiting(video);
    await act(async () => {
      await vi.advanceTimersByTimeAsync(2_000);
    });
    expect(onConnectionLost).toHaveBeenCalledExactlyOnceWith(70, true);
  });

  it("reconnects a draining HLS stream whose playhead stays stuck with media ahead", async () => {
    const onConnectionLost = vi.fn();
    const { video } = await drainingHlsStream({ onConnectionLost });
    vi.useFakeTimers({ toFake: ["setTimeout", "clearTimeout"] });

    setElementBuffer(video, {
      currentTime: 40,
      bufferedEnd: 70,
      readyState: HTMLMediaElement.HAVE_METADATA,
    });
    fireEvent.waiting(video);
    await act(async () => {
      await vi.advanceTimersByTimeAsync(1_000);
    });
    expect(onConnectionLost).not.toHaveBeenCalled();
    await act(async () => {
      await vi.advanceTimersByTimeAsync(1_000);
    });

    expect(onConnectionLost).toHaveBeenCalledExactlyOnceWith(40, true);
  });

  it("leaves a draining HLS stream alone while the viewer pauses", async () => {
    const onConnectionLost = vi.fn();
    const { video } = await drainingHlsStream({ onConnectionLost });
    vi.useFakeTimers({ toFake: ["setTimeout", "clearTimeout"] });

    setElementBuffer(video, {
      currentTime: 40,
      bufferedEnd: 70,
      readyState: HTMLMediaElement.HAVE_METADATA,
    });
    fireEvent.waiting(video);
    Object.defineProperty(video, "paused", { configurable: true, value: true });
    fireEvent.pause(video);
    await act(async () => {
      await vi.advanceTimersByTimeAsync(3_000);
    });

    expect(onConnectionLost).not.toHaveBeenCalled();
  });

  it("reconnects at an unbuffered seek target inside the window of a draining HLS stream", async () => {
    const onConnectionLost = vi.fn();
    const onReanchorSeek = vi.fn();
    const onSeek = vi.fn();
    const { video } = await drainingHlsStream({ onConnectionLost, onReanchorSeek, onSeek });
    Object.defineProperty(video, "paused", { configurable: true, value: true });
    fireEvent.pause(video);
    expect(onConnectionLost).not.toHaveBeenCalled();

    act(() => controls.current?.onSeek(1_200));

    expect(onReanchorSeek).not.toHaveBeenCalled();
    // A change queued behind the replan in flight resumes at the target too.
    expect(onSeek).toHaveBeenCalledExactlyOnceWith(1_200);
    expect(onConnectionLost).toHaveBeenCalledExactlyOnceWith(1_200, false);
  });

  it.each([
    { reanchored: false, reconnectsAt: [1_200, true] },
    { reanchored: true, reconnectsAt: null },
  ])(
    "reanchors a draining HLS stream's seek outside the window first (reanchored: $reanchored)",
    async ({ reanchored, reconnectsAt }) => {
      const onConnectionLost = vi.fn();
      const onReanchorSeek = vi.fn(() => Promise.resolve(reanchored));
      await drainingHlsStream({ onConnectionLost, onReanchorSeek }, false);

      await act(async () => {
        await controls.current?.onSeek(1_200);
      });

      expect(onReanchorSeek).toHaveBeenCalledExactlyOnceWith(1_200);
      if (reconnectsAt) expect(onConnectionLost).toHaveBeenCalledExactlyOnceWith(...reconnectsAt);
      else expect(onConnectionLost).not.toHaveBeenCalled();
    },
  );

  it("keeps the end suspended when a refused seek falls back to reconnect", async () => {
    const onConnectionLost = vi.fn();
    const onEnded = vi.fn();
    const { video } = await drainingHlsStream(
      { onConnectionLost, onEnded, onReanchorSeek: async () => false },
      false,
    );
    setElementBuffer(video, {
      currentTime: 3600,
      bufferedEnd: 3600,
      readyState: HTMLMediaElement.HAVE_CURRENT_DATA,
    });
    fireEvent.ended(video);
    await act(async () => {
      await controls.current?.onSeek(1_200);
    });
    expect(onConnectionLost).toHaveBeenCalledExactlyOnceWith(1_200, true);
    expect(onEnded).toHaveBeenCalledOnce();
  });

  it("keeps a seek back into the buffer when a draining stream's earlier reanchor fails", async () => {
    const onConnectionLost = vi.fn();
    let settleReanchor: (ok: boolean) => void = () => {};
    const onReanchorSeek = vi.fn(
      () =>
        new Promise<boolean>((resolve) => {
          settleReanchor = resolve;
        }),
    );
    const { video } = await drainingHlsStream({ onConnectionLost, onReanchorSeek }, false);
    Object.defineProperty(video, "seekable", {
      configurable: true,
      value: { length: 1, start: () => 0, end: () => 70 } as unknown as TimeRanges,
    });

    let outsideSeek: unknown;
    act(() => {
      outsideSeek = controls.current?.onSeek(1_200);
    });
    // The viewer seeks back into what is buffered before the reanchor fails.
    act(() => controls.current?.onSeek(30));
    await act(async () => {
      settleReanchor(false);
      await outsideSeek;
    });

    expect(onReanchorSeek).toHaveBeenCalledExactlyOnceWith(1_200);
    expect(onConnectionLost).not.toHaveBeenCalled();
    expect(video.currentTime).toBe(30);
  });

  it("skips from a draining stream's reconnect target after its reanchor fails", async () => {
    const onConnectionLost = vi.fn();
    const ready = vi.fn();
    const onReanchorSeek = vi.fn((_seconds: number) => Promise.resolve(false));
    const { rerenderPlayer } = await drainingHlsStream(
      { onConnectionLost, onReanchorSeek, onPlaybackTransportReady: ready },
      false,
    );

    await act(async () => {
      await controls.current?.onSeek(1_200);
    });
    expect(onConnectionLost).toHaveBeenCalledExactlyOnceWith(1_200, true);
    // The session reports the failed reanchor as the reconnect starts.
    rerenderPlayer({ replanError: "Update failed.", connectionStatus: "reconnecting" });
    const transport = ready.mock.lastCall![0];
    act(() => transport.skipForward());

    expect(onReanchorSeek).toHaveBeenLastCalledWith(1_230);
  });

  it("hands a fatal hls.js network error on a stream that settled paused to the reconnect", async () => {
    hlsJS.supported = true;
    vi.spyOn(HTMLMediaElement.prototype, "canPlayType").mockReturnValue("");
    const onConnectionLost = vi.fn();
    const onPlanFailure = vi.fn();
    const plan = fixturePlanV3({
      stream: {
        url: "/playback/transcode/session-1/master.m3u8",
        protocol: "hls",
        headers: {},
        header_refresh: "none",
      },
    });
    const { container } = renderPlayer({
      plan,
      shouldAutoPlay: false,
      onConnectionLost,
      onPlanFailure,
    });
    const video = container.querySelector("video");
    if (!video) throw new Error("expected video element");
    await waitFor(() => expect(hlsJS.latest).not.toBeNull());

    // With autoplay off, the first frame settles paused and never plays.
    setElementBuffer(video, {
      currentTime: 10,
      bufferedEnd: 10,
      readyState: HTMLMediaElement.HAVE_ENOUGH_DATA,
    });
    fireEvent.canPlay(video);
    act(() =>
      hlsJS.latest?.emit("error", { fatal: true, type: "networkError", details: "levelLoadError" }),
    );

    expect(onConnectionLost).toHaveBeenCalledExactlyOnceWith(10, false);
    expect(hlsJS.startLoad).not.toHaveBeenCalled();
    expect(onPlanFailure).not.toHaveBeenCalled();
  });

  it("checks a draining HLS stream that was already stalled when hls.js gave up", async () => {
    const onConnectionLost = vi.fn();
    await drainingHlsStream({ onConnectionLost }, true, HTMLMediaElement.HAVE_METADATA);
    expect(onConnectionLost).not.toHaveBeenCalled();

    // Two checks a second apart find the playhead where it was.
    await waitFor(() => expect(onConnectionLost).toHaveBeenCalledExactlyOnceWith(10, true), {
      timeout: 4_000,
    });
  });

  it("reconnects a Watch Together seek a draining HLS stream cannot reach as paused", async () => {
    const onConnectionLost = vi.fn();
    const connection = roomConnection();
    const { rerenderPlayer } = await drainingHlsStream({
      onConnectionLost,
      watchTogetherRoomId: "room-1",
      watchTogetherConnection: connection,
    });
    expect(onConnectionLost).not.toHaveBeenCalled();

    rerenderPlayer({
      watchTogetherConnection: {
        ...connection,
        transportCommand: {
          command_id: "room-seek-1",
          session_id: "session-1",
          selection_revision: 1,
          action: "seek",
          position_seconds: 1_200,
          execute_at: new Date().toISOString(),
          issued_at: new Date().toISOString(),
          playback_state: "paused",
        },
      },
    });

    await waitFor(() => expect(onConnectionLost).toHaveBeenCalledExactlyOnceWith(1_200, false));
  });

  it("reconnects when hls.js fails again while the stream drains", async () => {
    const onConnectionLost = vi.fn();
    await drainingHlsStream({ onConnectionLost });
    expect(onConnectionLost).not.toHaveBeenCalled();

    // hls.js gives up on a playhead that stopped moving with media buffered.
    act(() =>
      hlsJS.latest?.emit("error", {
        fatal: true,
        type: "mediaError",
        details: "bufferStalledError",
      }),
    );

    expect(onConnectionLost).toHaveBeenCalledExactlyOnceWith(10, true);
  });
});

describe("VideoPlayer session end", () => {
  beforeEach(() => {
    realtimeOptions.current = null;
    controls.current = null;
    vi.spyOn(HTMLMediaElement.prototype, "play").mockResolvedValue(undefined);
    vi.spyOn(HTMLMediaElement.prototype, "pause").mockImplementation(() => {});
    vi.spyOn(HTMLMediaElement.prototype, "load").mockImplementation(() => {});
  });

  afterEach(() => {
    cleanup();
    hlsJS.supported = false;
    hlsJS.latest = null;
    vi.restoreAllMocks();
  });

  it.each(["accepted", "refused", "queued"])(
    "suspends episode end during a seek (%s)",
    async (outcome) => {
      hlsJS.supported = true;
      vi.spyOn(HTMLMediaElement.prototype, "canPlayType").mockReturnValue("");
      const onEnded = vi.fn();
      const onPlaybackStateChange = vi.fn();
      let finishSeek!: (ok: boolean) => void;
      const onReanchorSeek = vi.fn(
        () =>
          new Promise<boolean>((resolve) => {
            finishSeek = resolve;
          }),
      );
      const { container, rerenderPlayer } = renderPlayer({
        plan: fixturePlanV3({
          stream: { ...directPlan.stream, protocol: "hls", url: "/stream/master.m3u8" },
          timeline: { ...directPlan.timeline, can_seek_anywhere: false },
        }),
        replanning: outcome === "queued",
        onReanchorSeek,
        onPlaybackStateChange,
        onEnded,
      });
      const video = container.querySelector("video")!;
      await waitFor(() => expect(hlsJS.latest).not.toBeNull());
      const original = hlsJS.latest!;
      act(() => original.emit("mediaEnded", { stalled: true }));
      expect(onPlaybackStateChange).toHaveBeenLastCalledWith(
        expect.objectContaining({ ended: true }),
      );

      act(() => {
        controls.current?.onSeek(30);
      });
      expect(onReanchorSeek).toHaveBeenCalledWith(30);
      expect(onPlaybackStateChange).toHaveBeenLastCalledWith(
        expect.objectContaining({ ended: false }),
      );
      fireEvent.ended(video);
      expect(onEnded).toHaveBeenCalledOnce();
      await act(async () => finishSeek(outcome === "accepted"));
      if (outcome !== "refused") {
        // Acceptance can precede the transport switch. The old stream can
        // still report its end through HLS or the element in that gap.
        fireEvent.ended(video);
        expect(onEnded).toHaveBeenCalledOnce();
        rerenderPlayer({ replanning: false, planRevision: 2 });
        await waitFor(() => expect(hlsJS.latest).not.toBe(original));
        expect(onEnded).toHaveBeenCalledOnce();
        fireEvent.ended(video);
        expect(onEnded).toHaveBeenCalledTimes(2);
        act(() => hlsJS.latest?.emit("mediaEnded", { stalled: true }));
      }
      expect(onEnded).toHaveBeenCalledTimes(2);
      expect(onPlaybackStateChange).toHaveBeenLastCalledWith(
        expect.objectContaining({ ended: true }),
      );
    },
  );

  // The server ends the session while a minimize is still finishing: the
  // minimized player must still leave once the minimize is done.
  it("leaves when the session ends while the player is minimizing", async () => {
    let finishMinimize: () => void = () => {};
    const onMinimize = vi.fn(
      () =>
        new Promise<void>((resolve) => {
          finishMinimize = resolve;
        }),
    );
    const onExit = vi.fn();
    const { getByRole, rerenderPlayer } = renderPlayer({ onMinimize, onExit });

    fireEvent.click(getByRole("button", { name: "Minimize player" }));
    await waitFor(() => expect(onMinimize).toHaveBeenCalledOnce());

    rerenderPlayer({ onMinimize, onExit, connectionStatus: "ended" });
    await act(async () => {
      finishMinimize();
    });

    await waitFor(() => expect(onExit).toHaveBeenCalledOnce());
  });

  // Three other leaves can arrive while a minimize holds the leave guard. Each
  // must still leave the minimized player once the minimize is done (#5253).
  async function minimizing(overrides: Partial<Parameters<typeof VideoPlayer>[0]> = {}) {
    let finishMinimize: () => void = () => {};
    const onMinimize = vi.fn(
      () =>
        new Promise<void>((resolve) => {
          finishMinimize = resolve;
        }),
    );
    const onExit = vi.fn();
    const rendered = renderPlayer({ onMinimize, onExit, ...overrides });
    fireEvent.click(rendered.getByRole("button", { name: "Minimize player" }));
    await waitFor(() => expect(onMinimize).toHaveBeenCalledOnce());
    return {
      ...rendered,
      onMinimize,
      onExit,
      finish: () =>
        act(async () => {
          finishMinimize();
        }),
    };
  }

  it("leaves when a realtime stop arrives while the player is minimizing", async () => {
    const { onExit, finish } = await minimizing();

    await act(async () => {
      await realtimeOptions.current?.onCommand({
        type: "command",
        command_id: "stop-1",
        session_id: "session-1",
        name: "stop",
      });
    });
    expect(onExit).not.toHaveBeenCalled();

    await finish();
    await waitFor(() => expect(onExit).toHaveBeenCalledOnce());
  });

  it("leaves for the rooms hub when the room closes while the player is minimizing", async () => {
    const connection = roomConnection();
    const { onMinimize, onExit, finish, rerenderPlayer } = await minimizing({
      watchTogetherRoomId: "room-1",
      watchTogetherConnection: connection,
    });

    rerenderPlayer({
      onMinimize,
      onExit,
      watchTogetherRoomId: "room-1",
      watchTogetherConnection: { ...connection, closedReason: "closed" },
    });
    expect(onExit).not.toHaveBeenCalled();

    await finish();
    await waitFor(() =>
      expect(onExit).toHaveBeenCalledExactlyOnceWith(
        expect.objectContaining({ destinationHref: "/rooms" }),
      ),
    );
  });

  it("leaves when the host stops room playback while the player is minimizing", async () => {
    const connection = roomConnection();
    const { onMinimize, onExit, finish, rerenderPlayer } = await minimizing({
      watchTogetherRoomId: "room-1",
      watchTogetherConnection: connection,
    });

    rerenderPlayer({
      onMinimize,
      onExit,
      watchTogetherRoomId: "room-1",
      watchTogetherConnection: { ...connection, room: { ...connection.room!, phase: "lobby" } },
    });
    expect(onExit).not.toHaveBeenCalled();

    await finish();
    await waitFor(() => expect(onExit).toHaveBeenCalledOnce());
  });
});

describe("VideoPlayer buffering summary", () => {
  beforeEach(() => {
    realtimeOptions.current = null;
    controls.current = null;
    vi.useFakeTimers({
      toFake: ["setTimeout", "clearTimeout", "setInterval", "clearInterval", "performance", "Date"],
    });
    // The browser refuses an audible start in a page the viewer has not used.
    vi.spyOn(HTMLMediaElement.prototype, "play").mockRejectedValue(
      new DOMException("play() is not allowed", "NotAllowedError"),
    );
    vi.spyOn(HTMLMediaElement.prototype, "pause").mockImplementation(() => {});
    vi.spyOn(HTMLMediaElement.prototype, "load").mockImplementation(() => {});
    vi.spyOn(console, "warn").mockImplementation(() => {});
  });

  afterEach(() => {
    cleanup();
    vi.restoreAllMocks();
    vi.useRealTimers();
  });

  const advance = (ms: number) => act(() => vi.advanceTimersByTimeAsync(ms));

  /** A direct play whose source loads and whose every autoplay is refused. */
  async function refusedStart() {
    const onBufferingSummary = vi.fn();
    const rendered = renderPlayer({ onBufferingSummary });
    const video = rendered.container.querySelector("video")!;
    await advance(1_000);
    Object.defineProperty(video, "readyState", {
      configurable: true,
      value: HTMLMediaElement.HAVE_ENOUGH_DATA,
    });
    fireEvent.loadedMetadata(video);
    fireEvent.canPlay(video);
    // Every retry is refused, and the player settles paused on the first frame.
    await advance(5_000);
    expect(HTMLMediaElement.prototype.play).toHaveBeenCalled();
    expect(video.paused).toBe(true);
    return { ...rendered, video, onBufferingSummary };
  }

  function summary(onBufferingSummary: ReturnType<typeof vi.fn>) {
    const [, last] = onBufferingSummary.mock.lastCall!;
    return {
      played_ms: last.played_ms,
      stall_count: last.stall_count,
      stall_total_ms: last.stall_total_ms,
    };
  }

  it("does not report a refused autoplay left paused as a stall (#5930)", async () => {
    const { unmount, onBufferingSummary } = await refusedStart();
    await advance(600_000);
    unmount();

    expect(summary(onBufferingSummary)).toEqual({
      played_ms: 0,
      stall_count: 0,
      stall_total_ms: 0,
    });
  });

  it("does not count the paused wait when the viewer presses play later (#5930)", async () => {
    const { unmount, video, onBufferingSummary } = await refusedStart();
    await advance(600_000);
    Object.defineProperty(video, "paused", { configurable: true, value: false });
    fireEvent.play(video);
    fireEvent.playing(video);
    await advance(60_000);
    unmount();

    const { played_ms, ...stalls } = summary(onBufferingSummary);
    expect(played_ms).toBeGreaterThanOrEqual(59_000);
    expect(stalls).toEqual({ stall_count: 0, stall_total_ms: 0 });
  });
});
