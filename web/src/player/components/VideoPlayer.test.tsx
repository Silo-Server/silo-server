import { act, cleanup, fireEvent, render, screen, waitFor } from "@testing-library/react";
import { createElement, type ReactNode } from "react";
import { afterEach, beforeEach, describe, expect, it, onTestFinished, vi } from "vitest";

import { PlayerConfigProvider, type PlayerConfig } from "../context/PlayerConfigContext";
import { useKeyboardShortcuts } from "../hooks/useKeyboardShortcuts";
import type { AcceptedProgressReport } from "../hooks/useWatchProgress";
import type { WatchTogetherRoomConnectionResult } from "../hooks/useWatchTogetherRoomConnection";
import { fixturePlanV3 } from "../protocol-v3.fixtures";
import type {
  PlaybackRealtimeCommandEnvelope,
  PlaybackRealtimeEventEnvelope,
} from "../realtime-protocol";
import type {
  PlayerLiveOverlayState,
  PlayerPlaybackTransport,
  PlayerSubtitleInfo,
  VideoFitMode,
} from "../types";
import { ChannelBar } from "@/components/tv/ChannelBar";
import { DiskBuffer } from "../diskBuffer";
import { DISK_BUFFER_CHOICES, setDiskBufferLimitBytes } from "../diskBuffer/settings";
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
    onTogglePiP?: () => void;
    liveEdge?: number;
    versionLocked?: boolean;
    onSwitchVersion?: (fileId: number) => void;
    playerConfig?: unknown;
    subtitleSync?: unknown;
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
const reportNow = vi.hoisted(() => vi.fn<() => Promise<AcceptedProgressReport>>());
// The callback the player hands the hook, which the hook calls when the server accepts a report.
const reportAccepted = vi.hoisted(() => ({
  current: undefined as undefined | ((report: AcceptedProgressReport) => void),
}));
// The callback the hook calls with a pause's number when the video pauses.
const pauseBegan = vi.hoisted(() => ({
  current: undefined as undefined | ((pauseId: number) => void),
}));
vi.mock("../hooks/useWatchProgress", () => ({
  useWatchProgress: (
    sessionId: string | null,
    _video: unknown,
    _streamOrigin: unknown,
    _onSessionEnded: unknown,
    _onSessionLost: unknown,
    onReportAccepted?: (report: AcceptedProgressReport) => void,
    onPauseBegan?: (pauseId: number) => void,
  ) => {
    progressSession(sessionId);
    reportAccepted.current = onReportAccepted;
    pauseBegan.current = onPauseBegan;
    return { flushProgress: flushWatchProgress, reportCurrentProgress: reportNow };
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
// The server's Watch Companion capability, set by the test that wants the panel.
const companionCapability = vi.hoisted(() => ({
  current: undefined as
    | undefined
    | { state: string; allowed: boolean; recaps?: boolean; ask?: boolean },
}));
// The answer to a question, for the test that asks one. Every other request goes out as it would.
const askReply = vi.hoisted(() => ({ current: undefined as unknown }));
vi.mock("@/api/v2/request", async (importOriginal) => {
  const actual = await importOriginal<typeof import("@/api/v2/request")>();
  const send = actual.v2 as (operation: string, args: unknown) => Promise<unknown>;
  return {
    ...actual,
    v2: (operation: string, args: unknown) =>
      operation === "POST /api/v2/watch/{id}/companion/ask"
        ? Promise.resolve(askReply.current)
        : send(operation, args),
  };
});
// Where the recaps stand, and the requests the player sends for them.
const companionRecaps = vi.hoisted(() => ({
  read: undefined as unknown,
  request: vi.fn<(request: { kind: string }) => Promise<unknown>>(),
  refetch: vi.fn(),
}));
vi.mock("../companion/useWatchCompanion", async (importOriginal) => ({
  ...(await importOriginal<typeof import("../companion/useWatchCompanion")>()),
  useWatchCompanionCapability: () => ({ data: companionCapability.current }),
  // A read that has finished on this visit: recaps wait for one (see useCompanion).
  useWatchCompanionRead: () => ({
    data: companionRecaps.read,
    refetch: companionRecaps.refetch,
    isFetchedAfterMount: true,
    isError: false,
  }),
  useJustSaid: () => ({ data: undefined }),
  requestRecap: companionRecaps.request,
}));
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
    static DefaultConfig = { streamController: class {} };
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
      companionButton?: React.ReactNode;
    }) => {
      controls.current = props;
      // The Watch Companion button is the only part of the bar a test here presses.
      return props.companionButton ?? null;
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

  // Nothing measures a file the element loads itself, so its stall has to name
  // the link or a slow one is never learned.
  it("names the link when an original file the element loads keeps buffering", async () => {
    const onQualitySelect = vi.fn();
    const plan = fixturePlanV3({
      ...directPlan,
      source: { ...directPlan.source, bitrate_kbps: 10_000 },
      effective_recipe: { ...directPlan.effective_recipe, bitrate_kbps: 10_000 },
      available_qualities: [{ label: "720p", bitrate_kbps: 4_000, preserves_source: false }],
    });
    const { container } = renderPlayer({ plan, qualityPreference: "auto", onQualitySelect });
    const video = container.querySelector("video")!;
    await waitFor(() => expect(video.getAttribute("src")).toBeTruthy());
    Object.defineProperty(video, "paused", { configurable: true, value: false });
    const clock = vi.spyOn(performance, "now");
    const start = performance.now();
    clock.mockReturnValue(start);
    fireEvent.playing(video);
    clock.mockReturnValue(start + 20_000);
    fireEvent.waiting(video);
    clock.mockReturnValue(start + 27_000);
    fireEvent.playing(video);

    expect(onQualitySelect).toHaveBeenCalledWith(
      "auto",
      expect.any(Number),
      expect.objectContaining({ bandwidth_estimate_source: "observed_rebuffer" }),
      expect.any(Function),
    );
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

    it("plays the planned track of an original when the browser picks another", async () => {
      // WebKit lists an MP4's tracks late, with the one in the user's language on.
      const tracks = Object.assign(new EventTarget(), {
        length: 0,
        0: { enabled: false },
        1: { enabled: true },
      });
      Object.defineProperty(HTMLMediaElement.prototype, "audioTracks", {
        configurable: true,
        value: tracks,
      });
      onTestFinished(() => {
        Reflect.deleteProperty(HTMLMediaElement.prototype, "audioTracks");
      });
      const selected = { audio: { id: "file:1:audio:0", index: 0 } };
      const { container } = renderPlayer({ plan: { ...originalPlan, selected_tracks: selected } });
      const video = container.querySelector("video")!;
      await waitFor(() => expect(video.src).toContain("/stream/session-1"));

      tracks.length = 2;
      tracks.dispatchEvent(new Event("addtrack"));

      expect([tracks[0].enabled, tracks[1].enabled]).toEqual([true, false]);

      // A choice in the browser's own controls during playback stands.
      fireEvent.playing(video);
      Object.assign(tracks, { 0: { enabled: false }, 1: { enabled: true } });
      tracks.dispatchEvent(new Event("change"));
      expect([tracks[0].enabled, tracks[1].enabled]).toEqual([false, true]);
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

  it("plays a seek target on disk after hls.js gave up, without a reconnect", async () => {
    vi.stubGlobal("indexedDB", { databases: vi.fn(async () => []) });
    setDiskBufferLimitBytes(DISK_BUFFER_CHOICES[1]);
    vi.spyOn(console, "warn").mockImplementation(() => {});
    vi.spyOn(DiskBuffer.prototype, "holds").mockImplementation((position) => position === 1_200);
    try {
      const onConnectionLost = vi.fn();
      const { video } = await drainingHlsStream({ onConnectionLost });
      hlsJS.startLoad.mockClear();

      act(() => controls.current?.onSeek(1_200));
      expect(video.currentTime).toBe(1_200);
      expect(hlsJS.startLoad).toHaveBeenCalledExactlyOnceWith(1_200, true);
      expect(onConnectionLost).not.toHaveBeenCalled();
    } finally {
      setDiskBufferLimitBytes(0);
      vi.unstubAllGlobals();
    }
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
});

describe("VideoPlayer recap auto-skip", () => {
  const recap = { start: 100, end: 160 };
  // The player reports each seek it takes to its host through onSeek.
  const onSeek = vi.fn();

  beforeEach(() => {
    onSeek.mockClear();
    controls.current = null;
    hlsJS.supported = false;
    vi.spyOn(HTMLMediaElement.prototype, "play").mockResolvedValue(undefined);
    vi.spyOn(HTMLMediaElement.prototype, "pause").mockImplementation(() => {});
    vi.spyOn(HTMLMediaElement.prototype, "load").mockImplementation(() => {});
  });

  afterEach(() => {
    cleanup();
    vi.unstubAllGlobals();
    vi.restoreAllMocks();
  });

  // Plays a file with auto-skip recap on until its first frame, then moves the
  // playhead to `at` and reports it, as playback does. A seek the player makes
  // is reported to `onSeek`.
  async function playTo(at: number, overrides: Partial<Parameters<typeof VideoPlayer>[0]> = {}) {
    const rendered = renderPlayer({ recap, autoSkipRecap: true, onSeek, ...overrides });
    const video = rendered.container.querySelector("video")!;
    await waitFor(() => expect(video.src).not.toBe(""));
    fireEvent.loadedMetadata(video);
    fireFrameTimeUpdate(video);
    fireEvent.playing(video);
    onSeek.mockClear();
    video.currentTime = at;
    fireFrameTimeUpdate(video);
    return video;
  }

  it("skips a recap that playback runs into", async () => {
    await playTo(101);

    expect(onSeek).toHaveBeenCalledExactlyOnceWith(recap.end);
  });

  it("does not skip the recap a jumped-to line is in, though the jump starts before it", async () => {
    // The jump starts two seconds before the line, as Play does, and the line
    // is in the recap: playback runs into the recap and stays in it.
    const video = await playTo(98, { initialPosition: 98, lineSeconds: 100.5, lineFileId: 7 });
    video.currentTime = 101;
    fireFrameTimeUpdate(video);

    expect(onSeek).not.toHaveBeenCalled();
    expect(await screen.findByRole("button", { name: "Skip Recap" })).toBeTruthy();
  });

  // The automatic skip does not try again, so the pill is the way past.
  it("offers Skip Recap when the automatic skip was refused", async () => {
    const onReanchorSeek = vi.fn(() => false);
    await playTo(101, {
      plan: fixturePlanV3({
        ...directPlan,
        delivery: "server_remux_progressive",
        timeline: { ...directPlan.timeline, can_seek_anywhere: false },
      }),
      onReanchorSeek,
    });

    expect(onReanchorSeek).toHaveBeenCalledExactlyOnceWith(recap.end);
    expect(await screen.findByRole("button", { name: "Skip Recap" })).toBeTruthy();
  });

  it("skips the recap of another version than the one the jumped-to line is in", async () => {
    await playTo(101, { lineSeconds: 100.5, lineFileId: 1, activeFileId: 2 });

    expect(onSeek).toHaveBeenCalledExactlyOnceWith(recap.end);
  });

  it("still skips a recap that the jumped-to line is not in", async () => {
    await playTo(101, { initialPosition: 20, lineSeconds: 22, lineFileId: 7 });

    expect(onSeek).toHaveBeenCalledExactlyOnceWith(recap.end);
  });
});

describe("VideoPlayer skip pills", () => {
  const PROMPT_MS = 10_000;
  const onSeek = vi.fn();

  beforeEach(() => {
    vi.useFakeTimers();
    onSeek.mockClear();
    hlsJS.supported = false;
    vi.spyOn(HTMLMediaElement.prototype, "play").mockResolvedValue(undefined);
    vi.spyOn(HTMLMediaElement.prototype, "pause").mockImplementation(() => {});
    vi.spyOn(HTMLMediaElement.prototype, "load").mockImplementation(() => {});
  });

  afterEach(() => {
    cleanup();
    vi.useRealTimers();
    vi.restoreAllMocks();
  });

  async function play(overrides: Partial<Parameters<typeof VideoPlayer>[0]>) {
    const { container } = renderPlayer({ onSeek, ...overrides });
    const video = container.querySelector("video")!;
    Object.defineProperty(video, "paused", { configurable: true, value: false });
    const advance = (ms: number) => act(() => vi.advanceTimersByTimeAsync(ms));
    const at = (seconds: number) => {
      video.currentTime = seconds;
      fireFrameTimeUpdate(video);
    };
    await advance(0);
    fireEvent.loadedMetadata(video);
    fireFrameTimeUpdate(video);
    fireEvent.playing(video);
    onSeek.mockClear();
    return { advance, at, pill: (name: string) => screen.queryByRole("button", { name }) };
  }

  it("gives Space and Escape to the credits pill only while its timer runs", async () => {
    const credits = { start: 20, end: 50 };
    const { advance, at, pill } = await play({ credits });
    const press = (key: string) => fireEvent.keyDown(document.body, { key });

    at(21);
    await advance(PROMPT_MS);
    press(" ");
    expect(onSeek).not.toHaveBeenCalled();

    at(5);
    at(21);
    press(" ");
    expect(onSeek).toHaveBeenCalledExactlyOnceWith(credits.end);
    expect(pill("Skip Credits")).toBeNull();
  });

  it("leaves focus on another control when the range ends", async () => {
    const { at } = await play({ credits: { start: 20, end: 50 } });
    at(21);
    const elsewhere = document.body.appendChild(document.createElement("button"));
    fireEvent.keyDown(document.body, { key: "Tab" });
    elsewhere.focus();

    at(50);
    expect(document.activeElement).toBe(elsewhere);
    elsewhere.remove();
  });

  it("gives a recap that starts under the intro pill its full time afterwards", async () => {
    const { advance, at, pill } = await play({
      intro: { start: 10, end: 60 },
      recap: { start: 12, end: 40 },
    });
    at(11);
    at(13);
    expect(pill("Skip Intro")).not.toBeNull();
    expect(pill("Skip Recap")).toBeNull();

    await advance(PROMPT_MS);
    expect(pill("Skip Intro")).toBeNull();
    await advance(PROMPT_MS - 1);
    expect(pill("Skip Recap")).not.toBeNull();
    await advance(1);
    expect(pill("Skip Recap")).toBeNull();
  });
});

describe("VideoPlayer intro auto-skip", () => {
  const intro = { start: 100, end: 160 };
  // The player reports each seek it takes to its host through onSeek.
  const onSeek = vi.fn();

  beforeEach(() => {
    onSeek.mockClear();
    controls.current = null;
    hlsJS.supported = false;
    vi.spyOn(HTMLMediaElement.prototype, "play").mockResolvedValue(undefined);
    vi.spyOn(HTMLMediaElement.prototype, "pause").mockImplementation(() => {});
    vi.spyOn(HTMLMediaElement.prototype, "load").mockImplementation(() => {});
  });

  afterEach(() => {
    cleanup();
    vi.unstubAllGlobals();
    vi.restoreAllMocks();
  });

  // Plays a file whose profile skips intros on its own until the first frame,
  // then moves the playhead to `at` and reports it, as playback does.
  async function playTo(at: number, overrides: Partial<Parameters<typeof VideoPlayer>[0]> = {}) {
    const rendered = renderPlayer({ intro, introSkipMode: "always", onSeek, ...overrides });
    const video = rendered.container.querySelector("video")!;
    await waitFor(() => expect(video.src).not.toBe(""));
    fireEvent.loadedMetadata(video);
    fireFrameTimeUpdate(video);
    fireEvent.playing(video);
    onSeek.mockClear();
    video.currentTime = at;
    fireFrameTimeUpdate(video);
  }

  it("skips an intro that playback runs into", async () => {
    await playTo(101);

    expect(onSeek).toHaveBeenCalledExactlyOnceWith(intro.end);
  });

  it("does not skip the intro a jumped-to line is in", async () => {
    await playTo(101, { lineSeconds: 100.5, lineFileId: 7 });

    expect(onSeek).not.toHaveBeenCalled();
  });
});

describe("VideoPlayer Watch Companion", () => {
  beforeEach(() => {
    vi.useFakeTimers();
    vi.setSystemTime(new Date("2026-09-01T12:00:00Z"));
    controls.current = null;
    companionCapability.current = { state: "available", allowed: true };
    vi.spyOn(HTMLMediaElement.prototype, "play").mockResolvedValue(undefined);
    vi.spyOn(HTMLMediaElement.prototype, "pause").mockImplementation(() => {});
    vi.spyOn(HTMLMediaElement.prototype, "load").mockImplementation(() => {});
  });

  afterEach(() => {
    cleanup();
    companionCapability.current = undefined;
    vi.restoreAllMocks();
    vi.useRealTimers();
  });

  // The player keeps its controls up while a menu is open, and a menu is any
  // role="menu" inside it. The panel stays in the player while closed, so a
  // closed panel that read as a menu would pin the controls over the picture.
  it("hides the controls after three seconds of play with the panel mounted and closed", async () => {
    const { container } = renderPlayer({ companionContentId: "movie:1" });
    const video = container.querySelector("video")!;
    Object.defineProperty(video, "paused", { configurable: true, value: false });
    fireEvent.play(video);
    await act(() => vi.advanceTimersByTimeAsync(0));
    expect(container.querySelector("#watch-companion-panel")).not.toBeNull();
    expect(controls.current?.visible).toBe(true);

    await act(() => vi.advanceTimersByTimeAsync(3_000));

    expect(controls.current?.visible).toBe(false);
  });

  // A remote's Back, Escape among them, closes the open panel and goes no further: the player's
  // own Back, which leaves, answers the next press. The shortcut hook here is the real one. The
  // press comes from a control outside the panel: jsdom does not redraw between two listeners of
  // one press as a browser does, so a press from inside the panel would show nothing here. The
  // control bar is mocked, so a button added to the player stands for one of its controls.
  it.each(["Escape", "Backspace", "GoBack"])(
    "closes the open panel on %s and leaves the player only on the next press",
    async (key) => {
      const actual = await vi.importActual<typeof import("../hooks/useKeyboardShortcuts")>(
        "../hooks/useKeyboardShortcuts",
      );
      vi.mocked(useKeyboardShortcuts).mockImplementation(actual.useKeyboardShortcuts);
      onTestFinished(() => void vi.mocked(useKeyboardShortcuts).mockReset());
      const onExit = vi.fn();
      const { container } = renderPlayer({ companionContentId: "movie:1", onExit });
      await act(() => vi.advanceTimersByTimeAsync(0));
      const button = screen.getByRole("button", { name: "Open Watch Companion" });
      const control = document.createElement("button");
      container.querySelector(".player-container")!.append(control);
      fireEvent.click(button);
      expect(screen.queryByRole("dialog"), "the panel once opened").not.toBeNull();
      control.focus();
      vi.mocked(HTMLMediaElement.prototype.pause).mockClear();

      fireEvent.keyDown(control, { key });
      await act(() => vi.advanceTimersByTimeAsync(2_000));

      expect(onExit, `${key} with the panel open leaves the player`).not.toHaveBeenCalled();
      expect(screen.queryByRole("dialog"), `the panel after ${key}`).toBeNull();
      expect(HTMLMediaElement.prototype.pause, `pauses on ${key}`).not.toHaveBeenCalled();
      expect(document.activeElement, `focus after ${key}`).toBe(button);

      fireEvent.keyDown(button, { key });
      await act(() => vi.advanceTimersByTimeAsync(2_000));

      expect(onExit, `the next ${key}, with the panel closed`).toHaveBeenCalledOnce();
    },
  );

  // The Watch Party card sits where the panel's title and close button are, and its
  // height depends on who is in the room: while the panel is open the card stands aside.
  it("hides the Watch Party card while the panel is open", async () => {
    const { container } = renderPlayer({
      companionContentId: "movie:1",
      watchTogetherRoomId: "room-1",
      watchTogetherConnection: roomConnection(),
    });
    const video = container.querySelector("video")!;
    Object.defineProperty(video, "paused", { configurable: true, value: false });
    fireEvent.play(video);
    await act(() => vi.advanceTimersByTimeAsync(0));
    const card = screen.getByText("Watch Party").closest("[aria-hidden]")!;
    expect(controls.current?.visible, "the controls before the panel opens").toBe(true);
    expect(card.getAttribute("aria-hidden"), "the card before the panel opens").toBe("false");

    // The button is already drawn; a findBy query polls on the faked clock and would hang.
    fireEvent.click(screen.getByRole("button", { name: "Open Watch Companion" }));

    expect(card.getAttribute("aria-hidden"), "the card while the panel is open").toBe("true");
  });

  // The way back holds the file and the moment the question was asked at.
  it("goes back to the file and moment the question was asked at", () => {
    const onStartPlayback = vi.fn();
    renderPlayer({
      returnTarget: {
        contentId: "episode:s02e06",
        fileId: 48213,
        seconds: 1213,
        season: 2,
        episode: 6,
      },
      onStartPlayback,
    });

    fireEvent.click(screen.getByRole("button", { name: "Back to S2 · E6 · 20:13" }));

    expect(onStartPlayback.mock.calls, "the start the Back chip asks for").toEqual([
      [
        {
          contentId: "episode:s02e06",
          fileId: 48213,
          versionPicked: true,
          startSeconds: 1213,
          lineSeconds: 1213,
        },
      ],
    ]);
  });

  // Ask's Replay starts two seconds before its line, at 0:19. A recap that ends before the line is
  // still skipped, which is nobody's seek, and an intro that holds the line is left to play. An
  // intro that starts after the line is skipped as playback reaches it.
  it.each([
    {
      marker: "recap",
      overrides: { recap: { start: 0, end: 20 }, autoSkipRecap: true },
      playsOn: [],
      seeks: [19, 20],
    },
    {
      marker: "intro",
      overrides: { intro: { start: 15, end: 25 }, introSkipMode: "always" as const },
      playsOn: [],
      seeks: [19],
    },
    {
      marker: "intro after the line",
      overrides: { intro: { start: 23, end: 28 }, introSkipMode: "always" as const },
      playsOn: [19, 20, 21, 22, 23],
      seeks: [19, 28],
    },
  ])("keeps Ask's answer when its Replay runs into the $marker", async (row) => {
    const { marker, overrides, playsOn, seeks } = row;
    companionCapability.current = { state: "available", allowed: true, ask: true };
    companionRecaps.read = {
      previously: { state: "empty", reason: "nothing_earlier" },
      last_season: { state: "empty", reason: "not_a_premiere" },
      chip_hidden: true,
      earlier_available: false,
    };
    reportNow.mockResolvedValue({
      sessionId: "session-1",
      position: 30.4,
      isPaused: false,
      pauseId: 0,
    });
    askReply.current = {
      state: "ready",
      answer: "Oren lied to protect Sana [1].",
      coverage: { episodes_read: 1, episodes_total: 1, partial: false, playing_subtitles: "ready" },
      sources: [
        {
          n: 1,
          file_id: "7",
          content_id: "episode:1",
          season: 1,
          episode: 2,
          start_seconds: 21,
          text: "Say it was me.",
        },
      ],
    };
    playerSeek.mockClear();
    const { container } = renderPlayer({
      companionContentId: "episode:1",
      playbackAttemptId: "attempt-1",
      initialPosition: 30,
      ...overrides,
    });
    const video = container.querySelector("video")!;
    await act(() => vi.advanceTimersByTimeAsync(0));
    fireEvent.loadedMetadata(video);
    video.currentTime = 30;
    fireFrameTimeUpdate(video);
    fireEvent.playing(video);
    fireEvent.click(screen.getByRole("button", { name: "Open Watch Companion" }));
    fireEvent.click(screen.getByRole("tab", { name: "Ask" }));
    fireEvent.change(screen.getByRole("textbox", { name: "Ask about what happened" }), {
      target: { value: "Why did Oren lie?" },
    });
    fireEvent.click(screen.getByRole("button", { name: "Send question" }));
    await act(() => vi.advanceTimersByTimeAsync(0));
    playerSeek.mockClear();

    fireEvent.click(screen.getByRole("button", { name: "Replay from 0:19: “Say it was me.”" }));
    await act(() => vi.advanceTimersByTimeAsync(0));
    for (const seconds of playsOn) {
      video.currentTime = seconds;
      fireFrameTimeUpdate(video);
    }

    expect(
      playerSeek.mock.calls.map(([seconds]) => seconds),
      `the seeks of a Replay into the ${marker}`,
    ).toEqual(seeks);
    expect(
      screen.queryByText(/Oren lied to protect Sana/),
      `the answer after a Replay into the ${marker}`,
    ).not.toBeNull();
    companionRecaps.read = undefined;
  });

  describe("start of play", () => {
    const notStarted = {
      previously: { state: "not_started" },
      last_season: { state: "empty", reason: "not_a_premiere" },
      chip_hidden: false,
      earlier_available: false,
    };

    beforeEach(() => {
      companionCapability.current = { state: "available", allowed: true, recaps: true };
      companionRecaps.read = notStarted;
      companionRecaps.request.mockReset().mockResolvedValue({ state: "preparing" });
      companionRecaps.refetch.mockReset();
      reportAccepted.current = undefined;
    });

    afterEach(() => {
      companionRecaps.read = undefined;
    });

    function previouslyRequests() {
      return companionRecaps.request.mock.calls.filter(
        ([request]) => request.kind === "previously",
      );
    }

    function acceptReportOfPlay() {
      act(() => {
        reportAccepted.current?.({
          sessionId: "session-1",
          position: 12,
          isPaused: false,
          pauseId: 0,
        });
      });
    }

    it("sends no request until the server accepts a report of play, then sends one", async () => {
      renderPlayer({ companionContentId: "episode:1", playbackAttemptId: "attempt-1" });
      await act(() => vi.advanceTimersByTimeAsync(0));

      expect(reportAccepted.current, "the player hands the report hook its callback").toBeTypeOf(
        "function",
      );
      expect(previouslyRequests(), "before the server accepted a report of play").toHaveLength(0);

      acceptReportOfPlay();
      await act(() => vi.advanceTimersByTimeAsync(0));

      expect(previouslyRequests(), "after the server accepted a report of play").toEqual([
        [
          expect.objectContaining({
            contentId: "episode:1",
            fileId: 7,
            attemptId: "attempt-1",
            kind: "previously",
          }),
        ],
      ]);
    });

    it("sends no second request after a seek, a re-render or another accepted report", async () => {
      const { container, rerenderPlayer } = renderPlayer({
        companionContentId: "episode:1",
        playbackAttemptId: "attempt-1",
      });
      acceptReportOfPlay();
      await act(() => vi.advanceTimersByTimeAsync(0));
      expect(previouslyRequests(), "after the first accepted report").toHaveLength(1);

      const video = container.querySelector("video")!;
      video.currentTime = 600;
      fireEvent.seeked(video);
      rerenderPlayer({});
      acceptReportOfPlay();
      companionRecaps.read = { ...notStarted };
      rerenderPlayer({});
      await act(() => vi.advanceTimersByTimeAsync(0));

      expect(previouslyRequests(), "after a seek, a re-render and a second report").toHaveLength(1);
    });

    // A skip pill is what the viewer is asked about at that moment: the chip waits.
    it("hides the start chip while a skip pill shows", async () => {
      companionRecaps.read = {
        ...notStarted,
        previously: {
          state: "ready",
          bullets: [
            { text: "Mara found the letter.", episode: { id: "episode:0", season: 1, number: 2 } },
          ],
        },
      };
      const { container } = renderPlayer({
        companionContentId: "episode:1",
        playbackAttemptId: "attempt-1",
        recap: { start: 100, end: 160 },
        autoSkipRecap: false,
      });
      const video = container.querySelector("video")!;
      await act(() => vi.advanceTimersByTimeAsync(0));
      fireEvent.loadedMetadata(video);
      fireFrameTimeUpdate(video);
      fireEvent.playing(video);
      acceptReportOfPlay();
      expect(
        screen.queryByRole("button", { name: /recap\.$/ }),
        "the chip before a skip pill",
      ).not.toBeNull();

      video.currentTime = 110;
      fireFrameTimeUpdate(video);

      expect(
        screen.queryByRole("button", { name: /recap\.$/ }),
        "the chip while a skip pill shows",
      ).toBeNull();
    });
  });

  describe("pause", () => {
    const readForPause = {
      previously: { state: "empty", reason: "nothing_earlier" },
      last_season: { state: "empty", reason: "not_a_premiere" },
      so_far: { state: "not_started" },
      chip_hidden: true,
      earlier_available: false,
    };

    beforeEach(() => {
      companionCapability.current = { state: "available", allowed: true, recaps: true };
      companionRecaps.read = readForPause;
      companionRecaps.request.mockReset().mockResolvedValue({ state: "preparing" });
      companionRecaps.refetch.mockReset();
      reportAccepted.current = undefined;
    });

    afterEach(() => {
      companionRecaps.read = undefined;
    });

    function soFarRequests() {
      return companionRecaps.request.mock.calls.filter(([request]) => request.kind === "so_far");
    }

    function setPaused(video: HTMLVideoElement, paused: boolean) {
      Object.defineProperty(video, "paused", { configurable: true, value: paused });
      if (paused) fireEvent.pause(video);
      else fireEvent.play(video);
    }

    it("sends no request for So far until the server accepts the report of the pause, then sends one", async () => {
      const { container } = renderPlayer({
        companionContentId: "episode:1",
        playbackAttemptId: "attempt-1",
      });
      const video = container.querySelector("video")!;
      await act(() => vi.advanceTimersByTimeAsync(0));
      act(() => {
        reportAccepted.current?.({
          sessionId: "session-1",
          position: 1210,
          isPaused: false,
          pauseId: 0,
        });
      });
      setPaused(video, false);
      setPaused(video, true);
      // The hook numbers the pause as the video pauses, before it sends the pause's report.
      act(() => {
        pauseBegan.current?.(1);
      });

      await act(() => vi.advanceTimersByTimeAsync(2_000));

      expect(soFarRequests(), "requests before the pause report was accepted").toHaveLength(0);

      act(() => {
        reportAccepted.current?.({
          sessionId: "session-1",
          position: 1213,
          isPaused: true,
          pauseId: 1,
        });
      });
      await act(() => vi.advanceTimersByTimeAsync(0));

      expect(soFarRequests(), "the request after the pause report was accepted").toEqual([
        [
          expect.objectContaining({
            contentId: "episode:1",
            fileId: 7,
            attemptId: "attempt-1",
            kind: "so_far",
            atSeconds: 1213,
          }),
        ],
      ]);
    });

    it("sends no request for So far when the episode ends on the Next Up screen", async () => {
      const { container, rerenderPlayer } = renderPlayer({
        companionContentId: "episode:1",
        playbackAttemptId: "attempt-1",
      });
      const video = container.querySelector("video")!;
      await act(() => vi.advanceTimersByTimeAsync(0));
      setPaused(video, false);
      rerenderPlayer({ displayMode: "postroll" });
      // At the end a browser pauses the video, then fires `ended`.
      Object.defineProperty(video, "ended", { configurable: true, value: true });
      setPaused(video, true);
      act(() => pauseBegan.current?.(1));
      fireEvent.ended(video);
      act(() =>
        reportAccepted.current?.({
          sessionId: "session-1",
          position: 1298,
          isPaused: true,
          pauseId: 1,
        }),
      );

      await act(() => vi.advanceTimersByTimeAsync(2_000));

      expect(soFarRequests()).toEqual([]);
    });
  });
});

describe("VideoPlayer on a tuned channel", () => {
  // The channel is ten minutes into a one-hour file.
  const LIVE = 600;
  const plan = fixturePlanV3({
    delivery: "server_transcode_hls",
    stream: {
      url: "/playback/transcode/session-1/master.m3u8",
      protocol: "hls",
      headers: {},
      header_refresh: "none",
    },
    timeline: {
      source_start_seconds: 0,
      player_start_seconds: 0,
      stream_origin_seconds: 0,
      timeline_offset_seconds: 0,
      can_seek_anywhere: true,
      seek_restoration: "player_position",
    },
  });
  const mediaKeys = new Map<string, () => void>();

  beforeEach(() => {
    realtimeOptions.current = null;
    controls.current = null;
    hlsJS.supported = false;
    mediaKeys.clear();
    vi.spyOn(HTMLMediaElement.prototype, "play").mockResolvedValue(undefined);
    vi.spyOn(HTMLMediaElement.prototype, "pause").mockImplementation(() => {});
    vi.spyOn(HTMLMediaElement.prototype, "load").mockImplementation(() => {});
    vi.spyOn(HTMLMediaElement.prototype, "canPlayType").mockImplementation((mime) =>
      mime === "application/vnd.apple.mpegurl" ? "probably" : "",
    );
    vi.stubGlobal("navigator", {
      ...navigator,
      mediaSession: {
        setActionHandler: (action: string, handler: (() => void) | null) => {
          if (handler) mediaKeys.set(action, handler);
          else mediaKeys.delete(action);
        },
      },
    });
  });

  afterEach(() => {
    cleanup();
    vi.unstubAllGlobals();
    vi.restoreAllMocks();
  });

  /** A playing channel, and each way a seek can be asked for. */
  async function playingChannel(overrides: Partial<Parameters<typeof VideoPlayer>[0]> = {}) {
    let transport: PlayerPlaybackTransport | null = null;
    const rendered = renderPlayer({
      plan,
      duration: 3600,
      live: { livePosition: () => LIVE },
      onPlaybackTransportReady: (next) => {
        transport = next;
      },
      ...overrides,
    });
    const video = rendered.container.querySelector("video")!;
    await waitFor(() => expect(video.src).not.toBe(""));
    fireEvent.loadedMetadata(video);
    fireFrameTimeUpdate(video);
    fireEvent.playing(video);
    /** Puts the viewer at `seconds`, as a finished seek leaves them. */
    const settleAt = (seconds: number) => {
      act(() => controls.current!.onSeek(seconds));
      fireEvent.seeked(video);
      fireFrameTimeUpdate(video);
    };
    return { ...rendered, video, settleAt, transport: () => transport! };
  }

  const remoteSeek = (position: number) =>
    act(async () => {
      await realtimeOptions.current!.onCommand({
        type: "command",
        command_id: "remote-seek",
        session_id: "session-1",
        name: "seek",
        payload: { position },
      });
    });

  it("stops the scrub bar and a chapter jump at the channel's position", async () => {
    const { video } = await playingChannel();

    // Both reach the player through the controls' seek.
    act(() => controls.current!.onSeek(900));

    expect(video.currentTime).toBe(LIVE);
  });

  it("stops a skip forward at the channel's position, from the controls, the keyboard and the media keys", async () => {
    const { video, settleAt } = await playingChannel();
    const keyboard = vi.mocked(useKeyboardShortcuts).mock.lastCall![3];

    for (const skipForward of [
      () => controls.current!.onSkip!.forward(),
      () => keyboard.forward(),
      () => mediaKeys.get("seekforward")!(),
    ]) {
      // Ten seconds behind the channel; a skip is thirty.
      settleAt(LIVE - 10);
      expect(video.currentTime).toBe(LIVE - 10);
      act(skipForward);
      expect(video.currentTime).toBe(LIVE);
    }
  });

  it("stops a seek the host page asks for at the channel's position", async () => {
    const { video, settleAt, transport } = await playingChannel();

    act(() => transport().seekTo(2000));
    expect(video.currentTime).toBe(LIVE);

    settleAt(LIVE - 10);
    act(() => transport().seekBy(500));
    expect(video.currentTime).toBe(LIVE);
  });

  it("stops a remote session's seek command at the channel's position", async () => {
    const { video } = await playingChannel();

    await remoteSeek(1800);

    expect(video.currentTime).toBe(LIVE);
  });

  it("lets every one of them rewind", async () => {
    const { video, transport } = await playingChannel();
    const keyboard = vi.mocked(useKeyboardShortcuts).mock.lastCall![3];

    act(() => controls.current!.onSeek(400));
    expect(video.currentTime).toBe(400);
    fireEvent.seeked(video);
    fireFrameTimeUpdate(video);
    act(() => keyboard.back());
    expect(video.currentTime).toBe(390);
    act(() => transport().seekTo(200));
    expect(video.currentTime).toBe(200);
    await remoteSeek(120);
    expect(video.currentTime).toBe(120);
  });

  it("does not limit a library title's seeks", async () => {
    const { video } = await playingChannel({ live: undefined });

    await remoteSeek(1800);
    expect(video.currentTime).toBe(1800);
    act(() => controls.current!.onSeek(900));
    expect(video.currentTime).toBe(900);
  });

  it("offers no way to add, generate or re-time a subtitle of the library file", async () => {
    await playingChannel();
    // The subtitle menu offers those only with these two.
    expect(controls.current!.playerConfig).toBeUndefined();
    expect(controls.current!.subtitleSync).toBeUndefined();

    cleanup();
    await playingChannel({ live: undefined });
    expect(controls.current!.playerConfig).toBeDefined();
    expect(controls.current!.subtitleSync).toBeDefined();
  });

  it("hands a lost connection to the channel instead of offering to go back", async () => {
    const onPlaybackFailed = vi.fn();
    const { rerenderPlayer, queryByRole } = await playingChannel({
      live: { livePosition: () => LIVE, onPlaybackFailed },
    });

    rerenderPlayer({
      plan,
      duration: 3600,
      live: { livePosition: () => LIVE, onPlaybackFailed },
      connectionStatus: "lost",
    });

    await waitFor(() =>
      expect(onPlaybackFailed).toHaveBeenCalledExactlyOnceWith({ transient: true }),
    );
    expect(queryByRole("button", { name: "Go Back" })).toBeNull();
    expect(queryByRole("button", { name: "Try Again" })).toBeNull();
  });

  it("hands a refused replan to the channel with the server's word on trying again", async () => {
    const onPlaybackFailed = vi.fn();
    const onPlanFailure = vi.fn();
    const live = { livePosition: () => LIVE, onPlaybackFailed };
    const { video, queryByText, rerenderPlayer } = await playingChannel({ live, onPlanFailure });

    // The stream breaks, and the plan that would replace it is refused: the
    // library player would show the refusal with "Go Back".
    setMediaError(video, "decode failed");
    fireEvent.error(video);
    expect(onPlanFailure).toHaveBeenCalled();
    rerenderPlayer({
      plan,
      duration: 3600,
      live,
      onPlanFailure,
      replanError: "The library's storage is not reachable.",
      replanErrorTransient: true,
      replanErrorReason: "source_unavailable",
    });

    await waitFor(() =>
      expect(onPlaybackFailed).toHaveBeenCalledExactlyOnceWith({
        transient: true,
        reason: "source_unavailable",
        message: "The library's storage is not reachable.",
      }),
    );
    expect(queryByText("The library's storage is not reachable.")).toBeNull();
  });

  it("tells the channel when the browser will not start the picture without a press", async () => {
    vi.mocked(HTMLMediaElement.prototype.play).mockRejectedValue(
      new DOMException("play() failed because the user didn't interact", "NotAllowedError"),
    );
    const renderOverlay = vi.fn((_state: PlayerLiveOverlayState) => null);
    const rendered = renderPlayer({
      plan,
      duration: 3600,
      live: { livePosition: () => LIVE, renderOverlay },
    });
    const video = rendered.container.querySelector("video")!;
    await waitFor(() => expect(video.src).not.toBe(""));
    Object.defineProperty(video, "readyState", {
      configurable: true,
      value: HTMLMediaElement.HAVE_ENOUGH_DATA,
    });
    fireEvent.loadedMetadata(video);
    fireEvent.canPlay(video);

    // The player gives the start a few tries before it settles paused.
    await waitFor(
      () => expect(renderOverlay.mock.lastCall?.[0]).toMatchObject({ playBlocked: true }),
      { timeout: 4000 },
    );

    // The viewer's press starts it, and the prompt goes.
    fireEvent.playing(video);
    await waitFor(() =>
      expect(renderOverlay.mock.lastCall?.[0]).toMatchObject({ playBlocked: false }),
    );
  });

  it("hides its controls after a click in the last channel's bar and a key to change channel", async () => {
    const bar = { onUp: () => {}, onExit: () => {} };
    const last = render(createElement(ChannelBar, bar));
    const next = last.getByRole("button", { name: "Next channel" });
    fireEvent.pointerDown(next);
    act(() => next.focus());
    // From here on the browser shows the clicked button's focus ring.
    fireEvent.keyDown(next, { key: "PageUp" });
    last.unmount();

    vi.useFakeTimers({ shouldAdvanceTime: true });
    const { video } = await playingChannel({
      live: { livePosition: () => LIVE, renderOverlay: () => createElement(ChannelBar, bar) },
    });
    Object.defineProperty(video, "paused", { configurable: true, value: false });
    fireEvent.play(video);
    await act(() => vi.advanceTimersByTimeAsync(3_500));
    expect(controls.current!.visible).toBe(false);
    vi.useRealTimers();
  });

  it("marks the channel's position on the seek bar and offers nothing a channel lacks", async () => {
    const onMinimize = vi.fn();
    const { getByRole, queryByRole } = await playingChannel({
      onMinimize,
      onSwitchVersion: vi.fn(),
    });

    expect(controls.current!.liveEdge).toBe(LIVE);
    // A channel owns its source file without putting the viewer in a party.
    expect(controls.current!.versionLocked).toBe(false);
    expect(controls.current!.onSwitchVersion).toBeUndefined();
    expect(controls.current!.onPlaybackSpeedChange).toBeUndefined();
    expect(controls.current!.onTogglePiP).toBeUndefined();
    // Minimize would leave the channel and stop it; only Exit is offered.
    expect(queryByRole("button", { name: "Minimize player" })).toBeNull();
    expect(getByRole("button", { name: "Exit" })).toBeInTheDocument();
  });
});

describe("VideoPlayer direct-play resume and origin preconnect", () => {
  beforeEach(() => {
    realtimeOptions.current = null;
    controls.current = null;
    hlsJS.supported = false;
    vi.spyOn(HTMLMediaElement.prototype, "play").mockResolvedValue(undefined);
    vi.spyOn(HTMLMediaElement.prototype, "pause").mockImplementation(() => {});
    vi.spyOn(HTMLMediaElement.prototype, "load").mockImplementation(() => {});
  });

  afterEach(() => {
    cleanup();
    for (const link of document.head.querySelectorAll('link[rel="preconnect"]')) {
      link.remove();
    }
    vi.restoreAllMocks();
  });

  function originalPlan(timelineOverrides: Partial<ReturnType<typeof fixturePlanV3>["timeline"]>) {
    return fixturePlanV3({
      delivery: "original_http",
      stream: {
        url: "/stream/session-direct",
        protocol: "http_progressive",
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
        ...timelineOverrides,
      },
    });
  }

  it("uses #t=<target> for 0-origin direct-play resume and avoids a second seek at loadedmetadata", async () => {
    const plan = originalPlan({ stream_origin_seconds: 0, player_start_seconds: 120 });
    const rendered = renderPlayer({
      plan,
      streamUrl: "/api/v2/stream/session-direct?token=abc",
      initialPosition: 120,
    });
    const video = rendered.container.querySelector("video")!;
    await waitFor(() =>
      expect(video.src).toContain("/api/v2/stream/session-direct?token=abc#t=120"),
    );

    // Simulate a browser that honoured #t=120 on a 0-origin file.
    let currentTimeValue = 120;
    const currentTimeSet = vi.fn((next: number) => {
      currentTimeValue = next;
    });
    Object.defineProperty(video, "currentTime", {
      configurable: true,
      get: () => currentTimeValue,
      set: currentTimeSet,
    });
    Object.defineProperty(video, "seekable", {
      configurable: true,
      value: { length: 1, start: () => 0, end: () => 3600 },
    });

    fireEvent.loadedMetadata(video);
    expect(currentTimeSet).not.toHaveBeenCalled();
  });

  it("applies non-zero container origin from seekable.start(0) when #t= is used", async () => {
    const plan = originalPlan({ stream_origin_seconds: 0, player_start_seconds: 120 });
    const rendered = renderPlayer({
      plan,
      streamUrl: "/api/v2/stream/session-direct?token=abc",
      initialPosition: 120,
    });
    const video = rendered.container.querySelector("video")!;
    await waitFor(() => expect(video.src).toContain("#t=120"));

    // A container whose timestamps start at 10 s reports seekable.start(0) = 10.
    let currentTimeValue = 120;
    const currentTimeSet = vi.fn((next: number) => {
      currentTimeValue = next;
    });
    Object.defineProperty(video, "currentTime", {
      configurable: true,
      get: () => currentTimeValue,
      set: currentTimeSet,
    });
    Object.defineProperty(video, "seekable", {
      configurable: true,
      value: { length: 1, start: () => 10, end: () => 3610 },
    });

    fireEvent.loadedMetadata(video);
    expect(currentTimeSet).toHaveBeenCalledWith(130);
  });

  it("omits #t= and preserves video.currentTime origin measurement for non-zero stream_origin_seconds", async () => {
    const plan = originalPlan({
      stream_origin_seconds: 10,
      timeline_offset_seconds: 10,
      player_start_seconds: 110,
    });
    const rendered = renderPlayer({
      plan,
      streamUrl: "/api/v2/stream/session-direct?token=abc",
      initialPosition: 110,
    });
    const video = rendered.container.querySelector("video")!;
    await waitFor(() => expect(video.src).toContain("/api/v2/stream/session-direct?token=abc"));
    expect(video.src).not.toContain("#t=");

    let currentTimeValue = 5;
    const currentTimeSet = vi.fn((next: number) => {
      currentTimeValue = next;
    });
    Object.defineProperty(video, "currentTime", {
      configurable: true,
      get: () => currentTimeValue,
      set: currentTimeSet,
    });

    fireEvent.loadedMetadata(video);
    // Container origin 5 folded into planOffset 10 -> timelineOffset 5 -> target 115.
    expect(currentTimeSet).toHaveBeenCalledWith(115);
  });

  it("preconnects distinct stream and parallel_range_url origins without duplicating tags", async () => {
    const plan = fixturePlanV3({
      delivery: "original_http",
      stream: {
        url: "https://proxy-video.example.test/stream/1",
        parallel_range_url: "https://media-origin.example.test/stream/1",
        protocol: "http_progressive",
        headers: {},
        header_refresh: "none",
      },
    });
    renderPlayer({
      plan,
      streamUrl: "https://proxy-video.example.test/stream/1",
    });

    await waitFor(() => {
      const origins = Array.from(
        document.head.querySelectorAll<HTMLLinkElement>('link[rel="preconnect"]'),
      ).map((link) => new URL(link.href).origin);
      expect(origins).toEqual([
        "https://proxy-video.example.test",
        "https://media-origin.example.test",
      ]);
    });
  });
});
