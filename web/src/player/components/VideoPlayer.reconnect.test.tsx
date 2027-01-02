import { act, cleanup, fireEvent, render, waitFor } from "@testing-library/react";
import { createElement, useEffect, type ReactNode } from "react";
import { toast } from "sonner";
import { afterEach, beforeEach, describe, expect, it, vi } from "vitest";

import { PlayerConfigProvider, type PlayerConfig } from "../context/PlayerConfigContext";
import { fixturePlanV3 } from "../protocol-v3.fixtures";
import type { PlanV3 } from "../protocol-v3";
import type { SubtitleMode } from "../types";
import { resetCodecDetectionForTests } from "../hooks/useCodecDetection";
import { usePlaybackSession, type UsePlaybackSessionResult } from "../hooks/usePlaybackSession";
import { resetSessionMutations } from "../session-mutations";
import { VideoPlayer } from "./VideoPlayer";

// The player and the session hook together, wired the way WatchPage wires
// them, so the sequences reviewers reported run through both: transport
// events in the player, requests and recovery in the hook.

interface TestControls {
  activeSubtitleIndex: number | null;
  onQualitySelect: (id: string) => void;
  onSeek: (seconds: number) => void;
}

const controls = vi.hoisted(() => ({
  current: null as TestControls | null,
}));
const exits = vi.hoisted(() => ({ onExit: vi.fn() }));
const hlsJS = vi.hoisted(() => ({
  latest: null as null | { emit: (event: string, data: unknown) => void },
}));

vi.mock("sonner", () => ({
  toast: { error: vi.fn(), info: vi.fn(), success: vi.fn(), message: vi.fn() },
}));
vi.mock("../hooks/usePlaybackRealtime", () => ({
  usePlaybackRealtime: () => ({ connectionState: "connected" }),
}));
vi.mock("../hooks/useWatchProgress", () => ({
  useWatchProgress: () => ({
    flushProgress: vi.fn().mockResolvedValue(undefined),
    reportCurrentProgress: vi.fn(),
  }),
}));
vi.mock("../hooks/useKeyboardShortcuts", () => ({ useKeyboardShortcuts: vi.fn() }));
// No Watch Companion here: the server's capability is never asked for.
vi.mock("../companion/useWatchCompanion", () => ({
  useWatchCompanionCapability: () => ({ data: undefined }),
  useWatchCompanionRead: () => ({ data: undefined, refetch: () => {} }),
}));
vi.mock("../hooks/useSubtitleTracks", () => ({ useSubtitleTracks: () => [] }));
vi.mock("../hooks/useASSSubtitles", () => ({ useASSSubtitles: () => ({ isActive: false }) }));
// The delay is the profile's saved offset; plain state stands in for the query.
vi.mock("../hooks/useSubtitleDelay", async () => {
  const { useState } = await import("react");
  return { useSubtitleDelay: () => useState(0) };
});
vi.mock("@/hooks/queries/subtitleBrightness", () => ({
  useSubtitleBrightnessSetting: () => ({
    brightness: { sdr: 100, hdr: 100, dolbyVision: 100 },
  }),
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
vi.mock("./PlayerControls", () => ({
  SKIP_BACK_SECONDS: 10,
  SKIP_FORWARD_SECONDS: 30,
  PlayerControls: (props: TestControls) => {
    controls.current = props;
    return null;
  },
}));
vi.mock("hls.js", () => ({
  default: class MockHls {
    static Events = {
      ERROR: "error",
      MANIFEST_PARSED: "manifestParsed",
      BUFFER_APPENDED: "bufferAppended",
    };
    static ErrorTypes = { NETWORK_ERROR: "networkError", MEDIA_ERROR: "mediaError" };
    static ErrorDetails = {
      MANIFEST_LOAD_ERROR: "manifestLoadError",
      MANIFEST_LOAD_TIMEOUT: "manifestLoadTimeOut",
      MANIFEST_PARSING_ERROR: "manifestParsingError",
      FRAG_LOAD_ERROR: "fragLoadError",
    };
    static isSupported = () => true;

    handlers = new Map<string, (event: string, data: unknown) => void>();

    constructor() {
      hlsJS.latest = this;
    }

    on(event: string, handler: (event: string, data: unknown) => void) {
      this.handlers.set(event, handler);
    }
    emit(event: string, data: unknown) {
      this.handlers.get(event)?.(event, data);
    }
    startLoad() {}
    stopLoad() {}
    loadSource() {}
    attachMedia() {}
    destroy() {}
  },
}));
// Start and replan go to the fetch stub below, as in the session hook tests.
vi.mock("../start-v2", () => ({
  startPlaybackV2: async (config: PlayerConfig, body: unknown) => {
    const { playerFetch } = await import("../player-fetch");
    const { registerSessionMutations } = await import("../session-mutations");
    const decision = await playerFetch<import("../protocol-v3").DecisionResponseV3>(
      { ...config, apiBaseUrl: "/api/v2" },
      "/playback/start",
      { method: "POST", body: JSON.stringify(body) },
    );
    const sessionId = decision.playback_plan?.session_id ?? decision.session_id;
    if (decision.playback_plan && sessionId) registerSessionMutations(sessionId, "installation");
    return decision;
  },
}));
vi.mock("../lifecycle-v2", () => ({
  replanV2: async (config: PlayerConfig, sessionId: string, body: unknown) => {
    const { playerFetch } = await import("../player-fetch");
    return playerFetch({ ...config, apiBaseUrl: "/api/v2" }, `/playback/${sessionId}/replan`, {
      method: "POST",
      body: JSON.stringify(body),
    });
  },
}));

const playerConfig: PlayerConfig = {
  apiBaseUrl: "/api/v1",
  getAccessToken: () => "token",
  getProfileId: () => "profile-1",
  getDeviceHeaders: () => ({ "X-Silo-Device-Id": "test-device" }),
  getProfileToken: () => null,
};

type Body = Record<string, unknown>;

function jsonResponse(body: unknown, status = 200) {
  return new Response(JSON.stringify(body), {
    status,
    headers: { "Content-Type": "application/json" },
  });
}

function playable(sessionId: string, plan: PlanV3) {
  return {
    protocol_version: 3,
    server_features: ["playback_plan_v3"],
    outcome: "playable",
    session_id: sessionId,
    playback_plan: plan,
  };
}

function directPlan(overrides: Partial<PlanV3> = {}): PlanV3 {
  const sessionId = overrides.session_id ?? "session-1";
  return fixturePlanV3({
    delivery: "original_http",
    stream: {
      url: `/stream/${sessionId}`,
      protocol: "http_progressive",
      headers: {},
      header_refresh: "none",
    },
    ...overrides,
  });
}

interface Requests {
  starts: Body[];
  replans: Array<{ url: string; body: Body }>;
}

/**
 * Routes start and replan requests to the test. A handler that throws stands
 * in for an unreachable server.
 */
function stubServer(handlers: {
  start: (body: Body, count: number) => Response | Promise<Response>;
  replan: (url: string, body: Body, count: number) => Response | Promise<Response>;
}): Requests {
  const requests: Requests = { starts: [], replans: [] };
  vi.stubGlobal(
    "fetch",
    vi.fn(async (input: RequestInfo | URL, init?: RequestInit) => {
      const url = String(input);
      if (url.endsWith("/playback/start")) {
        const body = JSON.parse(String(init?.body)) as Body;
        requests.starts.push(body);
        return handlers.start(body, requests.starts.length);
      }
      if (url.endsWith("/replan")) {
        const body = JSON.parse(String(init?.body)) as Body;
        requests.replans.push({ url, body });
        return handlers.replan(url, body, requests.replans.length);
      }
      if (init?.method === "DELETE") return jsonResponse({ outcome: "stopped" });
      if (url.endsWith("/route-events")) return new Response(null, { status: 202 });
      return new Response(null, { status: 404 });
    }),
  );
  return requests;
}

const sessionRef: { current: UsePlaybackSessionResult | null } = { current: null };

function Harness({
  subtitleMode = "auto",
  preferredSubtitleLanguage = null,
  tier,
}: {
  subtitleMode?: SubtitleMode;
  preferredSubtitleLanguage?: string | null;
  tier?: "metered" | "low_data";
}) {
  const playback = usePlaybackSession(
    "request-1",
    [],
    [],
    7,
    0,
    false,
    "auto",
    tier === "low_data" ? 1_500 : tier ? 2_000 : undefined,
    undefined,
    undefined,
    undefined,
    undefined,
    true,
    "always",
    false,
    tier,
  );
  // Published after commit, so the test reads the session the player rendered.
  useEffect(() => {
    sessionRef.current = playback;
  });
  if (!playback.plan || !playback.streamUrl || !playback.sessionId) return null;
  return createElement(VideoPlayer, {
    title: "Test episode",
    streamUrl: playback.streamUrl,
    plan: playback.plan,
    planRevision: playback.planRevision,
    shouldAutoPlay: playback.shouldAutoPlay,
    replacing: playback.replacing,
    replanning: playback.replanning,
    replanError: playback.error,
    replanErrorTitle: playback.errorTitle,
    sessionId: playback.sessionId,
    activeFileId: playback.mediaFileId,
    subtitleUrls: playback.subtitleUrls,
    initialPosition: playback.initialPosition,
    qualityPreference: playback.qualityPreference,
    onQualitySelect: playback.changeQuality,
    onSubtitleTrackChange: playback.changeSubtitleTrack,
    onPlanFailure: playback.recoverFromFailure,
    onConnectionLost: playback.recoverConnection,
    onRetryConnection: playback.retryConnection,
    connectionStatus: playback.connectionStatus,
    connectionErrorTitle: playback.connectionErrorTitle,
    connectionError: playback.connectionError,
    connectionEndReason: playback.connectionEndReason,
    onReanchorSeek: playback.reanchorSeek,
    onSeek: playback.reportSeek,
    onPlaybackStateChange: (state) =>
      playback.updatePlaybackState(state.currentTime, state.playing),
    onFirstFrame: playback.reportFirstFrame,
    onFramePosition: playback.reportFramePosition,
    // As WatchPage: a subtitle the start had to drop turns subtitles off.
    subtitleMode: playback.initialSubtitleError ? "off" : subtitleMode,
    preferredSubtitleLanguage,
    intro: null,
    credits: null,
    onExit: exits.onExit,
    seekIntervals: { back: 10, forward: 30 },
  });
}

function renderHarness(props: Parameters<typeof Harness>[0] = {}) {
  return render(createElement(Harness, props), {
    wrapper: ({ children }: { children: ReactNode }) =>
      createElement(PlayerConfigProvider, { config: playerConfig, children }),
  });
}

/** The source has data for its current position. */
function showFrame(video: HTMLVideoElement, event: "timeUpdate" | "seeked" = "timeUpdate") {
  Object.defineProperty(video, "readyState", { configurable: true, value: 2 });
  fireEvent[event](video);
  Reflect.deleteProperty(video, "readyState");
}

/** The viewer is watching: the element plays and shows a frame. */
async function startWatching(): Promise<HTMLVideoElement> {
  let video: HTMLVideoElement | null = null;
  await waitFor(() => {
    video = document.querySelector("video");
    expect(video?.getAttribute("src")).toBeTruthy();
  });
  const element = video as unknown as HTMLVideoElement;
  Object.defineProperty(element, "paused", { configurable: true, value: false });
  fireEvent.play(element);
  showFrame(element);
  await waitFor(() => expect(sessionRef.current?.connectionStatus).toBe("connected"));
  return element;
}

beforeEach(() => {
  vi.mocked(toast.info).mockClear();
  exits.onExit.mockClear();
  sessionRef.current = null;
  controls.current = null;
  hlsJS.latest = null;
  vi.spyOn(HTMLMediaElement.prototype, "play").mockResolvedValue(undefined);
  vi.spyOn(HTMLMediaElement.prototype, "pause").mockImplementation(() => {});
  vi.spyOn(HTMLMediaElement.prototype, "load").mockImplementation(() => {});
});

afterEach(() => {
  cleanup();
  resetCodecDetectionForTests();
  resetSessionMutations();
  vi.restoreAllMocks();
  vi.unstubAllGlobals();
});

function stubDisplayChange() {
  let hdr = false;
  const listeners = new Set<() => void>();
  vi.stubGlobal("matchMedia", (media: string) => ({
    get matches() {
      return hdr && media.includes("dynamic-range");
    },
    addEventListener: (_: string, listener: () => void) => listeners.add(listener),
    removeEventListener: (_: string, listener: () => void) => listeners.delete(listener),
  }));
  return async () => {
    hdr = true;
    await act(async () => listeners.forEach((listener) => listener()));
  };
}

describe("seeking during a version switch or audio change", () => {
  function heldResponse() {
    let release!: (response: Response) => void;
    const promise = new Promise<Response>((resolve) => {
      release = resolve;
    });
    return { promise, release };
  }

  function remuxPlan() {
    const menu = [
      { label: "2160p-low", preserves_source: false, height: 2160, bitrate_kbps: 10_000 },
      { label: "1080p-medium", preserves_source: false, height: 1080, bitrate_kbps: 6_000 },
    ];
    return directPlan({
      delivery: "server_remux_progressive",
      available_qualities: menu,
      timeline: {
        ...directPlan().timeline,
        source_start_seconds: 50,
        stream_origin_seconds: 49.5,
        timeline_offset_seconds: 49.5,
        player_start_seconds: 0.5,
        can_seek_anywhere: false,
        seek_restoration: "source_position",
      },
    });
  }

  function showLocalProgress(video: HTMLVideoElement, target: number, position: number) {
    video.currentTime = target;
    showFrame(video, "seeked");
    showFrame(video);
    video.currentTime = position;
    showFrame(video);
  }

  async function beginAudioChange(initial: "direct" | "remux", outputChange = false) {
    const remux = remuxPlan();
    const original = directPlan({
      available_qualities: remux.available_qualities,
      timeline: { ...directPlan().timeline, source_start_seconds: 50, player_start_seconds: 50 },
    });
    const audio = heldResponse();
    const quality = heldResponse();
    const extra = heldResponse();
    const decision = playable("session-1", initial === "remux" ? remux : original);
    if (outputChange) decision.server_features.push("output_change_v1");
    const { replans } = stubServer({
      start: () => jsonResponse(decision),
      replan: (_, __, count) => {
        if (count === 1) return audio.promise;
        return count === 2 ? quality.promise : extra.promise;
      },
    });
    renderHarness({ tier: "metered" });
    const video = await startWatching();
    fireEvent.loadedMetadata(video);
    const start = initial === "remux" ? 50 : 54;
    video.currentTime = initial === "remux" ? 0.5 : start;
    showFrame(video);
    fireEvent.playing(video);
    act(() => sessionRef.current!.switchAudioTrack(1, start));
    await waitFor(() => expect(replans).toHaveLength(1));
    const choose = () => act(() => controls.current!.onQualitySelect("2160p-low"));
    const seekLocally = async () => {
      await act(async () => controls.current!.onSeek(30));
      showLocalProgress(video, 30, 36);
    };
    const playIntermediateRemux = async (target: number, frame: number) => {
      const intermediate = { ...remux, plan_id: "audio" };
      await act(async () => audio.release(jsonResponse(playable("session-1", intermediate))));
      await waitFor(() => expect(replans).toHaveLength(2));
      expect(replans[1]?.body).toMatchObject({
        operation: "quality_change",
        position_seconds: target,
      });
      fireEvent.loadedMetadata(video);
      video.currentTime = 0.5;
      showFrame(video);
      video.currentTime = frame - intermediate.timeline.timeline_offset_seconds;
      showFrame(video);
    };
    const acceptQuality = async (
      delivery: string,
      position: number,
      expected = position,
      response = quality,
    ) => {
      const plan = delivery === "remux" ? remux : original;
      const origin = delivery === "remux" ? position - 0.5 : 0;
      const timeline = {
        ...plan.timeline,
        source_start_seconds: position,
        player_start_seconds: position - origin,
        stream_origin_seconds: origin,
        timeline_offset_seconds: origin,
      };
      await act(async () =>
        response.release(
          jsonResponse(playable("session-1", { ...plan, plan_id: "new", timeline })),
        ),
      );
      await waitFor(() => expect(sessionRef.current?.plan?.plan_id).toBe("new"));
      if (delivery === "direct") {
        video.currentTime = 0;
        fireEvent.loadedMetadata(video);
      }
      expect(video.currentTime + timeline.timeline_offset_seconds).toBe(expected);
      expect(replans.map(({ body }) => body.operation)).toEqual(
        response === extra
          ? ["track_change", "quality_change", "quality_change"]
          : ["track_change", "quality_change"],
      );
    };
    return {
      video,
      audio,
      quality,
      extra,
      replans,
      choose,
      seekLocally,
      playIntermediateRemux,
      acceptQuality,
    };
  }

  it.each(
    ["direct", "remux"].flatMap((delivery) =>
      ["before seek", "after progress", "while paused", "before next frame"].map((pick) => ({
        delivery,
        pick,
      })),
    ),
  )(
    "starts the $delivery replacement at the queued position after an audio refusal (pick $pick)",
    async ({ delivery, pick }) => {
      const { video, audio, replans, choose, seekLocally, acceptQuality } =
        await beginAudioChange("direct");
      if (pick === "before seek") choose();
      await seekLocally();
      if (pick === "while paused") {
        Object.defineProperty(video, "paused", { configurable: true, value: true });
        fireEvent.pause(video);
      }
      if (pick !== "before seek") choose();
      if (pick === "before next frame") {
        video.currentTime = 37;
        showFrame(video);
      }

      await act(async () => audio.release(jsonResponse({}, 409)));
      await waitFor(() => expect(replans).toHaveLength(2));
      const position = pick === "before next frame" ? 37 : 36;
      expect(replans[1]?.body).toMatchObject({
        operation: "quality_change",
        position_seconds: position,
      });
      await acceptQuality(delivery, position);
    },
  );

  it.each([
    { via: "report", target: 30, frame: 54, retry: true, acceptRetry: true },
    { via: "report", target: 75, frame: 54, retry: true },
    { via: "report", target: 75, frame: 76, retry: false },
    { via: "report", target: 50, frame: 50, retry: false },
    { via: "server", target: 30, frame: 54, retry: true },
    { via: "server", target: 75, frame: 54, retry: true, acceptRetry: true },
    { via: "server", target: 75, frame: 76, retry: false },
    { via: "local", target: 30, frame: 54, retry: true },
    { via: "local", target: 75, frame: 54, retry: true },
    { via: "newer", target: 75, frame: 54, retry: true },
    { via: "retired", target: 75, frame: 54, retry: false },
  ])(
    "settles the seek folded into a queued output change %j",
    async ({ via, target, frame, retry, acceptRetry }) => {
      const moveDisplay = stubDisplayChange();
      const {
        audio,
        quality: output,
        extra,
        video,
        replans,
      } = await beginAudioChange(via === "server" ? "remux" : "direct", true);
      await moveDisplay();
      if (via === "server" || via === "local") {
        await act(async () => controls.current!.onSeek(target));
      } else {
        act(() => sessionRef.current!.reportSeek(target));
      }
      const intermediate = { ...remuxPlan(), plan_id: "audio" };
      await act(async () => audio.release(jsonResponse(playable("session-1", intermediate))));
      await waitFor(() => expect(replans).toHaveLength(2));
      expect(replans[1]?.body).toMatchObject({
        operation: "output_change",
        position_seconds: target,
        client_capabilities: { hdr: true },
      });
      fireEvent.loadedMetadata(video);
      video.currentTime = frame - intermediate.timeline.timeline_offset_seconds;
      showFrame(video);
      if (via === "newer") {
        act(() => {
          void controls.current!.onSeek(90);
        });
      }
      const retired = via === "retired";
      const failure = retired
        ? jsonResponse({
            protocol_version: 3,
            server_features: ["playback_plan_v3", "output_change_v1"],
            outcome: "terminal",
            terminal: { reason: "no_playable_route", message: "No route" },
          })
        : jsonResponse({}, 503);
      await act(async () => output.release(failure));
      if (retry) {
        await waitFor(() => expect(replans).toHaveLength(3));
        expect(replans[2]?.body).toMatchObject({
          operation: "seek_reanchor",
          position_seconds: via === "newer" ? 90 : target,
        });
        if (acceptRetry) {
          const timeline = {
            ...intermediate.timeline,
            source_start_seconds: target,
            timeline_offset_seconds: target - 0.5,
            stream_origin_seconds: target - 0.5,
          };
          const plan = { ...intermediate, timeline, plan_id: "seek" };
          await act(async () => extra.release(jsonResponse(playable("session-1", plan))));
          expect(sessionRef.current?.plan?.timeline.source_start_seconds).toBe(target);
        } else {
          await act(async () => extra.release(jsonResponse({}, 409)));
        }
      }
      await waitFor(() => expect(sessionRef.current?.replanning).toBe(false));
      expect(sessionRef.current?.sessionId).toBe(retired ? null : "session-1");
      expect(replans).toHaveLength(retry ? 3 : 2);
    },
  );

  const seekOrders = ["server", "local before pick", "local after pick"];

  async function seekDuringAudioChange(seek: string) {
    const change = await beginAudioChange(seek === "server" ? "remux" : "direct");
    if (seek !== "local before pick") change.choose();
    if (seek === "server") {
      act(() => {
        void controls.current!.onSeek(30);
      });
    } else {
      await change.seekLocally();
    }
    if (seek === "local before pick") change.choose();
    return { ...change, target: seek === "server" ? 30 : 36 };
  }

  it.each(
    ["direct", "remux"].flatMap((delivery) =>
      seekOrders.flatMap((seek) => [50.04, 52].map((frame) => ({ delivery, seek, frame }))),
    ),
  )(
    "keeps the $seek seek on $delivery when the intermediate remux reaches $frame",
    async ({ delivery, seek, frame }) => {
      const { target, playIntermediateRemux, acceptQuality } = await seekDuringAudioChange(seek);
      await playIntermediateRemux(target, frame);
      await acceptQuality(delivery, target);
    },
  );

  it.each(seekOrders.flatMap((seek) => [true, false].map((accepted) => ({ seek, accepted }))))(
    "keeps the $seek seek for a second pick on the intermediate remux (accepted $accepted)",
    async ({ seek, accepted }) => {
      const { target, playIntermediateRemux, quality, extra, replans, acceptQuality } =
        await seekDuringAudioChange(seek);
      await playIntermediateRemux(target, 52);
      act(() => controls.current!.onQualitySelect("1080p-medium"));
      const first = directPlan({
        plan_id: "first",
        timeline: {
          ...directPlan().timeline,
          source_start_seconds: target,
          player_start_seconds: target,
        },
      });
      const reply = accepted ? jsonResponse(playable("session-1", first)) : jsonResponse({}, 409);
      await act(async () => quality.release(reply));
      await waitFor(() => expect(replans).toHaveLength(3));
      expect(replans[2]?.body).toMatchObject({
        quality_preference: "1080p-medium",
        position_seconds: target,
      });
      await acceptQuality("direct", target, target, extra);
    },
  );

  it.each(seekOrders)(
    "follows intermediate direct play after a %s seek through the final quality change",
    async (seek) => {
      const { target, audio, video, replans, acceptQuality } = await seekDuringAudioChange(seek);
      const position = target === 30 ? 36 : 40;
      const intermediate = directPlan({
        plan_id: "audio",
        timeline: { ...directPlan().timeline, source_start_seconds: 50, player_start_seconds: 50 },
      });
      await act(async () => audio.release(jsonResponse(playable("session-1", intermediate))));
      await waitFor(() => expect(replans).toHaveLength(2));
      expect(replans[1]?.body.position_seconds).toBe(target);
      video.currentTime = 0;
      fireEvent.loadedMetadata(video);
      expect(video.currentTime).toBe(target);
      showLocalProgress(video, target, position);
      await acceptQuality("direct", target, position);
    },
  );

  it.each([
    { frame: 52, expected: 60 },
    { frame: 62, expected: 62 },
  ])(
    "resumes direct play at $expected after a forward seek and an intermediate remux frame at $frame",
    async ({ frame, expected }) => {
      const { choose, playIntermediateRemux, acceptQuality } = await beginAudioChange("remux");
      choose();
      act(() => {
        void controls.current!.onSeek(60);
      });
      await playIntermediateRemux(60, frame);
      await acceptQuality("direct", 60, expected);
    },
  );

  it.each([
    { local: false, frame: 54, target: 75, retry: true },
    { local: false, frame: 76, target: 75, retry: false },
    { local: true, frame: 54, target: 36, retry: true },
  ])(
    "settles a queued seek after audio succeeds and quality refuses %j",
    async ({ local, frame, target, retry }) => {
      const { choose, seekLocally, playIntermediateRemux, quality, extra, replans } =
        await beginAudioChange(local ? "direct" : "remux");
      choose();
      if (local) await seekLocally();
      else {
        act(() => {
          void controls.current!.onSeek(target);
        });
      }
      await playIntermediateRemux(target, frame);
      await act(async () => quality.release(jsonResponse({}, 409)));
      if (retry) {
        await waitFor(() => expect(replans).toHaveLength(3));
        expect(replans[2]?.body).toMatchObject({
          operation: "seek_reanchor",
          position_seconds: target,
        });
        await act(async () => extra.release(jsonResponse({}, 409)));
      }
      await waitFor(() => expect(sessionRef.current?.replanning).toBe(false));
      expect(replans).toHaveLength(retry ? 3 : 2);
    },
  );

  it.each([
    { quality: false, accepted: false },
    { quality: false, accepted: true },
    { quality: true, accepted: false },
    { quality: true, accepted: true },
  ])(
    "ignores the outgoing remux while a server seek waits (quality $quality, audio accepted $accepted)",
    async ({ quality, accepted }) => {
      const plan = remuxPlan();
      const reply = () => jsonResponse(playable("session-1", plan));
      const audio = heldResponse();
      const next = heldResponse();
      const { replans } = stubServer({
        start: reply,
        replan: (_, __, count) => (count === 1 ? audio.promise : next.promise),
      });
      renderHarness({ tier: "metered" });
      const video = await startWatching();
      fireEvent.loadedMetadata(video);
      video.currentTime = 0.5;
      showFrame(video);
      fireEvent.playing(video);
      act(() => sessionRef.current!.switchAudioTrack(1, 50));
      await waitFor(() => expect(replans).toHaveLength(1));
      if (quality) act(() => controls.current!.onQualitySelect("2160p-low"));
      act(() => {
        void controls.current!.onSeek(30);
      });
      video.currentTime = 2.5;
      showFrame(video);
      await act(async () => audio.release(accepted ? reply() : jsonResponse({}, 409)));
      await waitFor(() => expect(replans).toHaveLength(2));
      expect(replans[1]?.body).toMatchObject({
        operation: quality ? "quality_change" : "seek_reanchor",
        position_seconds: 30,
      });
      await act(async () => next.release(jsonResponse({}, 409)));
    },
  );

  async function beginSwitch({
    remux = false,
    holdAudio = true,
    changeTier = true,
    outgoingDirect = false,
    chooseLater = false,
  } = {}) {
    const stream = remuxPlan();
    const outgoing = outgoingDirect
      ? directPlan({ available_qualities: stream.available_qualities })
      : stream;
    const replacement = directPlan({
      session_id: "session-2",
      requested_media_file_id: 8,
      effective_media_file_id: 8,
      available_qualities: outgoing.available_qualities,
      delivery: remux ? stream.delivery : "original_http",
      timeline: remux
        ? stream.timeline
        : { ...directPlan().timeline, source_start_seconds: 50, player_start_seconds: 50 },
    });
    const reply = () => jsonResponse(playable("session-2", replacement));
    const start = heldResponse();
    const oldReplan = heldResponse();
    const pick = heldResponse();
    const track = heldResponse();
    const secondPick = heldResponse();
    let picks = 0;
    const reanchor = heldResponse();
    let reanchors = 0;
    const { starts, replans } = stubServer({
      start: (_, count) =>
        count === 1 ? jsonResponse(playable("session-1", outgoing)) : start.promise,
      replan: (url, body) => {
        if (url.endsWith("/session-1/replan")) return oldReplan.promise;
        if (body.operation === "seek_reanchor") {
          return ++reanchors === 1 ? reanchor.promise : jsonResponse({}, 409);
        }
        if (body.operation === "track_change") return track.promise;
        if (body.quality_preference === "auto") return reply();
        return ++picks === 1 ? pick.promise : secondPick.promise;
      },
    });
    const player = renderHarness({ tier: "metered" });
    const video = await startWatching();
    fireEvent.loadedMetadata(video);
    video.currentTime = outgoingDirect ? 50 : 0.5;
    showFrame(video);
    fireEvent.playing(video);
    if (holdAudio) {
      act(() => sessionRef.current!.switchAudioTrack(1, 40));
      await waitFor(() => expect(replans).toHaveLength(1));
    }
    act(() => sessionRef.current!.switchVersion(8, 50));
    await waitFor(() => expect(starts).toHaveLength(2));
    video.currentTime = outgoingDirect ? 51 : 1.5;
    showFrame(video);
    if (!chooseLater) act(() => controls.current!.onQualitySelect("2160p-low"));
    const requests = () => replans.filter(({ url }) => url.endsWith("/session-2/replan"));
    const adopt = async () => {
      if (holdAudio && changeTier) player.rerender(createElement(Harness, { tier: "low_data" }));
      await act(async () => start.release(reply()));
      await waitFor(() => expect(sessionRef.current?.mediaFileId).toBe(8));
      await waitFor(() => expect(video.src).toContain("/stream/session-2"));
    };
    const releaseOld = async ({ expectRequest = true } = {}) => {
      await act(async () => oldReplan.release(jsonResponse(playable("session-1", outgoing))));
      if (expectRequest) await waitFor(() => expect(requests().length).toBeGreaterThan(0));
      else await waitFor(() => expect(sessionRef.current?.replanning).toBe(false));
    };
    const advance = (position: number) => {
      video.currentTime = position - replacement.timeline.timeline_offset_seconds;
      showFrame(video);
    };
    const progress = (position = 54) => {
      video.currentTime = 0;
      fireEvent.loadedMetadata(video);
      advance(position);
      fireEvent.playing(video);
    };
    const remuxAt = (position: number) =>
      jsonResponse(
        playable("session-2", {
          ...replacement,
          plan_id: "seek",
          timeline: {
            ...replacement.timeline,
            source_start_seconds: position,
            timeline_offset_seconds: position - 0.5,
            stream_origin_seconds: position - 0.5,
          },
        }),
      );
    return {
      video,
      adopt,
      releaseOld,
      progress,
      advance,
      replans,
      requests,
      pick,
      track,
      secondPick,
      reply,
      replacement,
      reanchor,
      remuxAt,
    };
  }

  async function beginForwardSeek({ remux = false, pickTime = "before seek", holdAudio = false }) {
    const seekFirst = pickTime !== "before seek";
    const change = await beginSwitch({
      remux,
      holdAudio,
      changeTier: false,
      chooseLater: seekFirst,
    });
    if (seekFirst) {
      // The outgoing session's seek stays in flight until the new file starts.
      act(() => {
        void controls.current!.onSeek(75);
      });
      await waitFor(() =>
        expect(change.replans[0]?.body).toMatchObject({
          operation: "seek_reanchor",
          position_seconds: 75,
        }),
      );
      if (pickTime === "before adoption") act(() => controls.current!.onQualitySelect("2160p-low"));
    } else {
      await act(async () => controls.current!.onSeek(75));
    }
    await change.adopt();
    if (pickTime === "after adoption") act(() => controls.current!.onQualitySelect("2160p-low"));
    if (seekFirst) await change.releaseOld({ expectRequest: pickTime !== "after old reply" });
    if (pickTime === "after old reply") act(() => controls.current!.onQualitySelect("2160p-low"));
    return change;
  }

  it.each(
    [
      { holdAudio: true, pickTime: "before seek" },
      { holdAudio: false, pickTime: "before seek" },
      { holdAudio: false, pickTime: "before adoption" },
      { holdAudio: false, pickTime: "after adoption" },
      { holdAudio: false, pickTime: "after old reply" },
    ].flatMap((order) => [54, 74.9, 75, 76].map((frame) => ({ ...order, frame }))),
  )(
    "protects a forward version seek to 75 at frame $frame (old audio $holdAudio, pick $pickTime)",
    async ({ holdAudio, pickTime, frame }) => {
      const { releaseOld, progress, requests, pick, reanchor, remuxAt } = await beginForwardSeek({
        remux: true,
        pickTime,
        holdAudio,
      });
      progress(frame);
      if (holdAudio) await releaseOld();
      await waitFor(() => expect(requests()).toHaveLength(1));
      expect(requests()[0]?.body).toMatchObject({
        operation: "quality_change",
        position_seconds: holdAudio && frame > 75 ? frame : 75,
      });
      await act(async () => pick.release(jsonResponse({}, 409)));
      if (frame < 75) {
        await waitFor(() => expect(requests()).toHaveLength(2));
        expect(requests()[1]?.body).toMatchObject({
          operation: "seek_reanchor",
          position_seconds: 75,
        });
        await act(async () => reanchor.release(remuxAt(75)));
      }
      await waitFor(() => expect(sessionRef.current?.replanning).toBe(false));
      expect(requests()).toHaveLength(frame < 75 ? 2 : 1);
    },
  );

  it.each(
    ["before", "after"].flatMap((order) => [
      { order, first: false, second: false },
      { order, first: false, second: true },
      { order, first: true, second: false },
      { order, first: true, second: true },
    ]),
  )(
    "keeps the newest seek $order the second of two version picks (accepted $first, $second)",
    async ({ order, first, second }) => {
      const { adopt, requests, pick, secondPick, reanchor, remuxAt } = await beginSwitch({
        remux: true,
        holdAudio: false,
      });
      await act(async () => controls.current!.onSeek(75));
      await adopt();
      await waitFor(() => expect(requests()).toHaveLength(1));
      const seek = () =>
        act(() => {
          void controls.current!.onSeek(90);
        });
      if (order === "before") seek();
      act(() => controls.current!.onQualitySelect("1080p-medium"));
      if (order === "after") seek();
      await act(async () => pick.release(first ? remuxAt(75) : jsonResponse({}, 409)));
      await waitFor(() => expect(requests()).toHaveLength(2));
      expect(requests().map(({ body }) => body)).toMatchObject([
        { operation: "quality_change", quality_preference: "2160p-low", position_seconds: 75 },
        { operation: "quality_change", quality_preference: "1080p-medium", position_seconds: 90 },
      ]);
      await act(async () => secondPick.release(second ? remuxAt(90) : jsonResponse({}, 409)));
      if (!second) {
        await waitFor(() => expect(requests()).toHaveLength(3));
        expect(requests()[2]?.body).toMatchObject({
          operation: "seek_reanchor",
          position_seconds: 90,
        });
        await act(async () => reanchor.release(remuxAt(90)));
      }
      await waitFor(() => expect(sessionRef.current?.replanning).toBe(false));
      expect(sessionRef.current?.plan?.timeline.source_start_seconds).toBe(90);
      expect(requests()).toHaveLength(second ? 2 : 3);
    },
  );

  it.each([
    { before: 54, after: 57, pickTime: "before adoption" },
    { before: 36, after: null, pickTime: "before adoption", localSeek: 30 },
    { before: 54, after: 57, pickTime: "after adoption" },
    { before: 54, after: 57, pickTime: "after old reply" },
    { before: 76, after: 78, pickTime: "after adoption" },
    { before: 36, after: null, pickTime: "after adoption", localSeek: 30 },
    { before: 54, after: 57 },
    { before: 54, after: null },
    { before: null, after: 57 },
    { before: null, after: 50 },
    { before: 50, after: null },
    { before: 76, after: 78 },
  ])(
    "uses direct playback after a refused version pick %j",
    async ({ before, after, pickTime, localSeek }) => {
      const { video, progress, requests, pick, secondPick, replacement } = await beginForwardSeek({
        pickTime,
      });
      await waitFor(() => expect(requests()).toHaveLength(1));
      expect(requests()[0]?.body).toMatchObject({
        operation: "quality_change",
        quality_preference: "2160p-low",
        position_seconds: 75,
      });
      if (localSeek !== undefined && before !== null) {
        progress(54);
        await act(async () => controls.current!.onSeek(localSeek));
        showLocalProgress(video, localSeek, before);
      } else if (before !== null) progress(before);
      await act(async () => pick.release(jsonResponse({}, 409)));
      await waitFor(() => expect(sessionRef.current?.replanning).toBe(false));
      if (before === null && after !== null) progress(after);
      else if (after !== null) {
        video.currentTime = after;
        showFrame(video);
      }
      const position = video.currentTime;
      expect(position).toBe(after ?? before);
      act(() => controls.current!.onQualitySelect("1080p-medium"));
      await waitFor(() => expect(requests()).toHaveLength(2));
      expect(requests()[1]?.body).toMatchObject({
        operation: "quality_change",
        quality_preference: "1080p-medium",
        position_seconds: position,
      });
      const timeline = {
        ...replacement.timeline,
        source_start_seconds: position,
        player_start_seconds: position,
      };
      const plan = { ...replacement, plan_id: "next", timeline };
      await act(async () => secondPick.release(jsonResponse(playable("session-2", plan))));
      await waitFor(() => expect(sessionRef.current?.plan?.plan_id).toBe("next"));
      video.currentTime = 0;
      fireEvent.loadedMetadata(video);
      expect(video.currentTime).toBe(position);
      expect(requests()).toHaveLength(2);
    },
  );

  it.each([50, 75])(
    "settles a version seek after audio starts at %s and queued quality refuses",
    async (start) => {
      const { adopt, releaseOld, requests, track, pick, reanchor, remuxAt } = await beginSwitch({
        remux: true,
        holdAudio: false,
        chooseLater: true,
      });
      act(() => {
        void controls.current!.onSeek(75);
      });
      await adopt();
      await releaseOld({ expectRequest: false });
      act(() => sessionRef.current!.switchAudioTrack(1, 50));
      await waitFor(() => expect(requests()).toHaveLength(1));
      act(() => controls.current!.onQualitySelect("2160p-low"));
      await act(async () => track.release(remuxAt(start)));
      await waitFor(() => expect(requests()).toHaveLength(2));
      expect(requests().map(({ body }) => body)).toMatchObject([
        { operation: "track_change", position_seconds: 75 },
        { operation: "quality_change", position_seconds: 75 },
      ]);
      await act(async () => pick.release(jsonResponse({}, 409)));
      if (start < 75) {
        await waitFor(() => expect(requests()).toHaveLength(3));
        expect(requests()[2]?.body).toMatchObject({
          operation: "seek_reanchor",
          position_seconds: 75,
        });
        await act(async () => reanchor.release(remuxAt(75)));
      }
      await waitFor(() => expect(sessionRef.current?.replanning).toBe(false));
      expect(sessionRef.current?.plan?.timeline.source_start_seconds).toBe(75);
      expect(requests()).toHaveLength(start < 75 ? 3 : 2);
    },
  );

  it.each(["refused", "newer seek", "progress", "quality at target", "track accepted"])(
    "settles a version seek after quality and a queued track change (%s)",
    async (scenario) => {
      const { requests, pick, track, progress, reanchor, remuxAt } = await beginForwardSeek({
        remux: true,
      });
      await waitFor(() => expect(requests()).toHaveLength(1));
      act(() => sessionRef.current!.switchAudioTrack(1, 50));
      const target = scenario === "newer seek" ? 90 : 75;
      if (target === 90) {
        act(() => {
          void controls.current!.onSeek(target);
        });
      }
      const accepted = scenario === "quality at target";
      await act(async () => pick.release(accepted ? remuxAt(75) : jsonResponse({}, 409)));
      await waitFor(() => expect(requests()).toHaveLength(2));
      expect(requests().map(({ body }) => body)).toMatchObject([
        { operation: "quality_change", position_seconds: 75 },
        { operation: "track_change", position_seconds: target },
      ]);
      if (!accepted) progress(scenario === "progress" ? 76 : 54);
      await act(async () =>
        track.release(scenario === "track accepted" ? remuxAt(target) : jsonResponse({}, 409)),
      );
      const retry = scenario === "refused" || scenario === "newer seek";
      if (retry) {
        await waitFor(() => expect(requests()).toHaveLength(3));
        expect(requests()[2]?.body).toMatchObject({
          operation: "seek_reanchor",
          position_seconds: target,
        });
        await act(async () => reanchor.release(remuxAt(target)));
      }
      await waitFor(() => expect(sessionRef.current?.replanning).toBe(false));
      expect(requests()).toHaveLength(retry ? 3 : 2);
      if (retry || accepted || scenario === "track accepted") {
        expect(sessionRef.current?.plan?.timeline.source_start_seconds).toBe(target);
      }
    },
  );

  async function beginSeekRetry(position: number) {
    const change = await beginForwardSeek({ remux: true });
    await waitFor(() => expect(change.requests()).toHaveLength(1));
    change.progress(position);
    await act(async () => change.pick.release(jsonResponse({}, 409)));
    await waitFor(() => expect(change.requests()).toHaveLength(2));
    expect(change.requests()[1]?.body).toMatchObject({
      operation: "seek_reanchor",
      position_seconds: 75,
    });
    return change;
  }

  it.each(
    ["audio", "quality"].flatMap((kind) =>
      [true, false].flatMap((early) => [
        { kind, early, frame: 74.9, accepted: false },
        { kind, early, frame: 77, accepted: false },
        { kind, early, frame: 77, accepted: true },
      ]),
    ),
  )(
    "uses progress during a seek retry for queued $kind (frame $frame, queued first $early, accepted $accepted)",
    async ({ kind, frame, early, accepted }) => {
      const { video, requests, track, reanchor, remuxAt, secondPick, replacement } =
        await beginSeekRetry(74.5);
      const offset = replacement.timeline.timeline_offset_seconds;
      const queue = () =>
        act(() => {
          if (kind === "audio") sessionRef.current!.switchAudioTrack(1, video.currentTime + offset);
          else controls.current!.onQualitySelect("1080p-medium");
        });
      if (early) queue();
      video.currentTime = frame - offset;
      expect(video.paused).toBe(false);
      showFrame(video);
      if (!early) queue();
      await act(async () => reanchor.release(accepted ? remuxAt(75) : jsonResponse({}, 409)));
      await waitFor(() => expect(requests()).toHaveLength(3));
      const request = requests()[2]!.body;
      const change = kind === "audio" ? track : secondPick;
      await act(async () => change.release(remuxAt(Number(request.position_seconds))));
      await waitFor(() => expect(sessionRef.current?.replanning).toBe(false));
      const expected = Math.max(75, frame);
      expect(request).toMatchObject({
        operation: kind === "audio" ? "track_change" : "quality_change",
        position_seconds: expected,
      });
      expect(sessionRef.current?.plan?.timeline.source_start_seconds).toBe(expected);
      expect(requests()).toHaveLength(3);
    },
  );

  it.each([false, true])(
    "releases the target once the refused seek retry settles (queued audio %s)",
    async (queued) => {
      const { video, requests, track, reanchor, remuxAt, secondPick, replacement } =
        await beginSeekRetry(54);
      if (queued) act(() => sessionRef.current!.switchAudioTrack(1, 54));
      await act(async () => reanchor.release(jsonResponse({}, 409)));
      if (queued) {
        await waitFor(() => expect(requests()).toHaveLength(3));
        expect(requests()[2]?.body).toMatchObject({
          operation: "track_change",
          position_seconds: 75,
        });
        await act(async () => track.release(jsonResponse({}, 409)));
      }
      await waitFor(() => expect(sessionRef.current?.replanning).toBe(false));
      video.currentTime = 57 - replacement.timeline.timeline_offset_seconds;
      showFrame(video);
      act(() => controls.current!.onQualitySelect("1080p-medium"));
      await waitFor(() => expect(requests()).toHaveLength(queued ? 4 : 3));
      expect(requests().at(-1)?.body).toMatchObject({
        operation: "quality_change",
        position_seconds: 57,
      });
      await act(async () => secondPick.release(remuxAt(57)));
    },
  );

  it.each(["refused", "accepted", "newer seek"])(
    "retries each seek once when audio queues during the retry (%s)",
    async (scenario) => {
      const { requests, track, reanchor, remuxAt } = await beginSeekRetry(54);
      act(() => sessionRef.current!.switchAudioTrack(1, 54));
      const newer = scenario === "newer seek";
      if (newer) {
        act(() => {
          void controls.current!.onSeek(90);
        });
      }
      await act(async () =>
        reanchor.release(scenario === "accepted" ? remuxAt(75) : jsonResponse({}, 409)),
      );
      await waitFor(() => expect(requests()).toHaveLength(3));
      await act(async () => track.release(jsonResponse({}, 409)));
      await waitFor(() => expect(sessionRef.current?.replanning).toBe(false));
      expect(requests().map(({ body }) => [body.operation, body.position_seconds])).toEqual([
        ["quality_change", 75],
        ["seek_reanchor", 75],
        ["track_change", newer ? 90 : 75],
        ...(newer ? [["seek_reanchor", 90]] : []),
      ]);
    },
  );

  it.each([
    { kind: "audio", accepted: false },
    { kind: "subtitle", accepted: false },
    { kind: "subtitle", accepted: true },
    { kind: "audio", accepted: true },
  ])(
    "uses the direct clock after a refused pick and a queued $kind change (accepted $accepted)",
    async ({ kind, accepted }) => {
      const { video, requests, pick, track, progress, secondPick, reply, replacement } =
        await beginForwardSeek({});
      await waitFor(() => expect(requests()).toHaveLength(1));
      const revision = sessionRef.current!.planRevision;
      act(() => {
        if (kind === "subtitle") sessionRef.current!.changeSubtitleTrack(null, 50);
        else sessionRef.current!.switchAudioTrack(1, 50);
      });
      await act(async () => pick.release(jsonResponse({}, 409)));
      await waitFor(() => expect(requests()).toHaveLength(2));
      expect(requests()[1]?.body).toMatchObject({
        operation: "track_change",
        position_seconds: 75,
      });
      progress(54);
      const replaced = accepted && kind === "audio";
      const timeline = replaced
        ? { ...replacement.timeline, source_start_seconds: 75, player_start_seconds: 75 }
        : replacement.timeline;
      const plan = { ...replacement, plan_id: kind, timeline };
      await act(async () =>
        track.release(accepted ? jsonResponse(playable("session-2", plan)) : jsonResponse({}, 409)),
      );
      await waitFor(() => expect(sessionRef.current?.replanning).toBe(false));
      if (accepted) expect(sessionRef.current?.plan?.plan_id).toBe(kind);
      expect(sessionRef.current!.planRevision).toBe(replaced ? revision + 1 : revision);
      if (replaced) progress(75);
      video.currentTime = replaced ? 77 : 57;
      showFrame(video);
      act(() => controls.current!.onQualitySelect("1080p-medium"));
      await waitFor(() => expect(requests()).toHaveLength(3));
      expect(requests()[2]?.body).toMatchObject({
        operation: "quality_change",
        position_seconds: replaced ? 77 : 57,
      });
      await act(async () => secondPick.release(reply()));
    },
  );

  it.each(["conflict", "no plan", "newer seek", "retry refused", "old audio"])(
    "reanchors once on the new remux after a refused version pick (%s)",
    async (scenario) => {
      const afterSwitch = scenario === "old audio";
      const { adopt, requests, pick, reanchor, remuxAt, video, releaseOld, progress } =
        await beginSwitch({ remux: true, holdAudio: afterSwitch, changeTier: false });
      const seek = afterSwitch ? 30 : 75;
      if (!afterSwitch) await act(async () => controls.current!.onSeek(seek));
      await adopt();
      if (afterSwitch) {
        await act(async () => controls.current!.onSeek(seek));
        progress();
        await releaseOld();
      }
      await waitFor(() => expect(requests()).toHaveLength(1));
      expect(requests()[0]?.body).toMatchObject({
        operation: "quality_change",
        position_seconds: seek,
      });
      const target = scenario === "newer seek" ? 90 : seek;
      if (target === 90) {
        act(() => {
          void controls.current!.onSeek(target);
        });
      }
      const refusal =
        scenario === "no plan"
          ? jsonResponse({
              protocol_version: 3,
              server_features: ["playback_plan_v3"],
              outcome: "terminal",
              terminal: { reason: "no_playable_route", message: "No route" },
            })
          : jsonResponse({}, 409);
      await act(async () => pick.release(refusal));
      await waitFor(() => expect(requests()).toHaveLength(2));
      expect(requests()[1]?.body).toMatchObject({
        operation: "seek_reanchor",
        position_seconds: target,
      });
      const refused = scenario === "retry refused";
      await act(async () => reanchor.release(refused ? jsonResponse({}, 409) : remuxAt(target)));
      await waitFor(() => expect(sessionRef.current?.replanning).toBe(false));
      if (!refused) {
        expect(sessionRef.current?.plan?.plan_id).toBe("seek");
        expect(sessionRef.current?.plan?.timeline.source_start_seconds).toBe(target);
        expect(video.currentTime).toBe(0.5);
      }
      expect(requests()).toHaveLength(2);
    },
  );

  it.each([false, true])(
    "keeps a deferred backward seek when the replacement plays above it (retry refused %s)",
    async (refused) => {
      const { adopt, requests, pick, progress, reanchor, remuxAt } = await beginSwitch({
        remux: true,
        holdAudio: false,
      });
      await act(async () => controls.current!.onSeek(30));
      await adopt();
      await waitFor(() => expect(requests()).toHaveLength(1));
      progress(54);
      await act(async () => pick.release(jsonResponse({}, 409)));
      await waitFor(() => expect(requests()).toHaveLength(2));
      expect(requests().map(({ body }) => body)).toMatchObject([
        { operation: "quality_change", position_seconds: 30 },
        { operation: "seek_reanchor", position_seconds: 30 },
      ]);
      await act(async () => reanchor.release(refused ? jsonResponse({}, 409) : remuxAt(30)));
      await waitFor(() => expect(sessionRef.current?.replanning).toBe(false));
      expect(sessionRef.current?.plan?.timeline.source_start_seconds).toBe(refused ? 50 : 30);
      expect(requests()).toHaveLength(2);
    },
  );

  it.each(["at target", "progress", "new choice"])(
    "leaves a superseded version seek alone after a refused pick (%s)",
    async (scenario) => {
      const { adopt, requests, pick, progress } = await beginSwitch({
        remux: true,
        holdAudio: false,
      });
      const target = scenario === "at target" ? 50 : scenario === "progress" ? 52 : 30;
      await act(async () => controls.current!.onSeek(target));
      await adopt();
      await waitFor(() => expect(requests()).toHaveLength(1));
      if (scenario === "progress") progress();
      if (scenario === "new choice") act(() => controls.current!.onQualitySelect("auto"));
      await act(async () => pick.release(jsonResponse({}, 409)));
      await waitFor(() => expect(sessionRef.current?.replanning).toBe(false));
      expect(requests().map(({ body }) => body.operation)).toEqual(
        scenario === "new choice" ? ["quality_change", "quality_change"] : ["quality_change"],
      );
    },
  );

  const backward = { target: 30, confirmed: 36, frame: 54, retry: true };
  const directToRemux = [
    backward,
    { target: 75, confirmed: 81, frame: 77, retry: true },
    { target: 75, confirmed: 81, frame: 83, retry: false },
  ];
  it.each([
    ...["before seek", "after adoption", "after first frame"].flatMap((when) =>
      directToRemux.flatMap((playback) =>
        [true, false].map((holdAudio) => ({ ...playback, holdAudio, when })),
      ),
    ),
    ...[true, false].map((holdAudio) => ({
      target: 75,
      confirmed: 81,
      frame: 54,
      retry: true,
      holdAudio,
      when: "before seek",
    })),
    { ...backward, holdAudio: true, when: "after seek" },
  ])(
    "carries confirmed playback from direct to remux until reached %j",
    async ({ target, confirmed, frame, holdAudio, retry, when }) => {
      const { video, adopt, progress, advance, releaseOld, requests, pick, reanchor, remuxAt } =
        await beginSwitch({
          outgoingDirect: true,
          remux: true,
          holdAudio,
          changeTier: false,
          chooseLater: when !== "before seek",
        });
      await act(async () => controls.current!.onSeek(target));
      showLocalProgress(video, target, confirmed);
      if (when === "after seek") act(() => controls.current!.onQualitySelect("2160p-low"));
      await adopt();
      expect(sessionRef.current?.plan?.delivery).toBe("server_remux_progressive");
      if (when === "after first frame") progress(50.04);
      if (when === "after adoption" || when === "after first frame") {
        act(() => controls.current!.onQualitySelect("2160p-low"));
      }
      if (!holdAudio) await waitFor(() => expect(requests()).toHaveLength(1));
      if (when === "after first frame") advance(frame);
      else progress(frame);
      if (holdAudio) await releaseOld();
      expect(requests()[0]?.body).toMatchObject({
        operation: "quality_change",
        position_seconds: holdAudio && !retry ? frame : confirmed,
      });
      await act(async () => pick.release(jsonResponse({}, 409)));
      if (retry) {
        await waitFor(() => expect(requests()).toHaveLength(2));
        expect(requests()[1]?.body).toMatchObject({
          operation: "seek_reanchor",
          position_seconds: confirmed,
        });
        await act(async () => reanchor.release(remuxAt(confirmed)));
      }
      await waitFor(() => expect(sessionRef.current?.replanning).toBe(false));
      expect(requests()).toHaveLength(retry ? 2 : 1);
      if (retry) {
        expect(sessionRef.current?.plan?.timeline.source_start_seconds).toBe(confirmed);
        expect(video.currentTime).toBe(0.5);
      }
    },
  );

  it.each([
    { local: true, chooseLater: false, paused: false },
    { local: true, chooseLater: true, paused: false },
    { local: true, chooseLater: false, paused: true },
    { local: true, chooseLater: true, paused: true },
    { local: false, chooseLater: false, paused: false },
  ])(
    "uses the outgoing file's confirmed seek during version startup %j",
    async ({ local, chooseLater, paused }) => {
      const { video, adopt, requests, pick, replacement } = await beginSwitch({
        holdAudio: false,
        outgoingDirect: local,
        chooseLater,
      });
      await act(async () => controls.current!.onSeek(30));
      if (local) showLocalProgress(video, 30, 36);
      else {
        video.currentTime = 2.5;
        showFrame(video);
      }
      if (paused) {
        Object.defineProperty(video, "paused", { configurable: true, value: true });
        fireEvent.pause(video);
      }
      if (chooseLater) act(() => controls.current!.onQualitySelect("2160p-low"));
      await adopt();
      await waitFor(() => expect(requests()).toHaveLength(1));
      const position = local ? 36 : 30;
      expect(requests()[0]?.body).toMatchObject({
        quality_preference: "2160p-low",
        position_seconds: position,
      });
      const timeline = {
        ...replacement.timeline,
        source_start_seconds: position,
        player_start_seconds: position,
      };
      await act(async () =>
        pick.release(
          jsonResponse(playable("session-2", { ...replacement, plan_id: "new", timeline })),
        ),
      );
      await waitFor(() => expect(sessionRef.current?.plan?.plan_id).toBe("new"));
      video.currentTime = 0;
      fireEvent.loadedMetadata(video);
      expect(video.currentTime).toBe(position);
      expect(requests()).toHaveLength(1);
    },
  );

  it.each([
    { frame: "paused", choice: "unchanged" },
    { frame: "playing", choice: "unchanged" },
    { frame: "reset", choice: "unchanged" },
    { frame: "paused", choice: "auto" },
    { frame: "paused", choice: "1080p-medium" },
    { frame: "paused", choice: "decoder" },
    { frame: "paused", choice: "later Auto" },
    { frame: "playing", choice: "unchanged", offset: 0.000001 },
    { frame: "playing", choice: "unchanged", offset: 0.04 },
    { frame: "playing", choice: "unchanged", offset: 0.25 },
    { frame: "seeked", choice: "auto", offset: 0.04 },
    { frame: "seeked", choice: "1080p-medium", offset: 0.04 },
    { frame: "seeked", choice: "decoder", offset: 0.04 },
    { frame: "seeked", choice: "unchanged", offset: 4 },
  ])("keeps the seek across startup frame %j", async ({ frame, choice, offset = 0 }) => {
    const { video, adopt, releaseOld, requests, pick, reply } = await beginSwitch({
      remux: true,
    });
    await adopt();
    await act(async () => controls.current!.onSeek(30));
    if (choice === "auto" || choice === "1080p-medium") {
      act(() => controls.current!.onQualitySelect(choice));
    }
    if (frame === "paused") {
      Object.defineProperty(video, "paused", { configurable: true, value: true });
      fireEvent.pause(video);
    }
    video.currentTime = 0;
    fireEvent.timeUpdate(video);
    fireEvent.loadedMetadata(video);
    // The initial frame may be a little past the requested 50 seconds.
    video.currentTime = 0.5 + offset;
    if (frame === "reset") fireEvent.playing(video);
    else showFrame(video, frame === "seeked" ? "seeked" : "timeUpdate");
    if (choice === "later Auto") act(() => controls.current!.onQualitySelect("auto"));
    if (choice === "decoder") {
      Object.defineProperty(video, "error", {
        configurable: true,
        value: { code: 3, message: "decode failed" },
      });
      fireEvent.error(video);
    }
    await releaseOld();
    expect(requests()[0]?.body).toMatchObject({
      operation: choice === "decoder" ? "failure_recovery" : "quality_change",
      quality_preference:
        choice === "unchanged" ? "2160p-low" : choice === "1080p-medium" ? choice : "auto",
      position_seconds: 30,
    });
    await act(async () => pick.release(reply()));
  });

  it.each([
    { remux: true, landed: null },
    { remux: false, landed: null },
    { remux: false, landed: 30 },
    { remux: false, landed: 30.04 },
  ])(
    "follows playback while a pick waits (remux $remux, seek landed at $landed)",
    async ({ remux, landed }) => {
      const { video, adopt, releaseOld, progress, requests, pick, reply } = await beginSwitch({
        remux,
      });
      await adopt();
      progress();
      if (landed !== null) {
        await act(async () => controls.current!.onSeek(30));
        video.currentTime = landed;
        showFrame(video);
        video.currentTime = 36;
        showFrame(video);
      }
      await releaseOld();
      expect(requests()[0]?.body).toMatchObject({
        quality_preference: "2160p-low",
        position_seconds: landed === null ? 54 : 36,
      });
      await act(async () => pick.release(reply()));
    },
  );

  it.each([
    "second pick during start",
    "second pick while queued",
    "refusal before a frame",
    "refusal after progress",
  ])("keeps the latest seek across a %s", async (scenario) => {
    const duringStart = scenario === "second pick during start";
    const whileQueued = scenario === "second pick while queued";
    const { video, adopt, releaseOld, progress, requests, pick, reply } = await beginSwitch({
      holdAudio: !duringStart,
    });
    // Outside this remux: the old element keeps playing near 51 seconds.
    await act(async () => controls.current!.onSeek(30));
    if (duringStart) {
      video.currentTime = 2.5;
      showFrame(video);
      act(() => controls.current!.onQualitySelect("1080p-medium"));
    }
    await adopt();
    if (whileQueued) act(() => controls.current!.onQualitySelect("1080p-medium"));
    await releaseOld();
    expect(requests()).toHaveLength(1);
    expect(requests()[0]?.body).toMatchObject({
      quality_preference: duringStart || whileQueued ? "1080p-medium" : "2160p-low",
      position_seconds: 30,
    });
    if (duringStart) {
      await act(async () => pick.release(reply()));
      return;
    }
    const progressed = scenario === "refusal after progress";
    if (whileQueued) {
      // A load reset can publish the new plan's start before it has a frame.
      video.currentTime = 0;
      fireEvent.timeUpdate(video);
    }
    if (progressed) progress();
    await act(async () => pick.release(jsonResponse({ message: "conflict" }, 409)));
    await waitFor(() => expect(requests()).toHaveLength(2));
    expect(requests()[1]?.body).toMatchObject({
      quality_preference: "auto",
      bandwidth_cap_kbps: 1_500,
      position_seconds: progressed ? 54 : 30,
    });
  });

  it.each([
    { remux: false, progressed: false, target: 30, expected: 30 },
    { remux: true, progressed: false, target: 30, expected: 30 },
    { remux: true, progressed: true, target: 30, expected: 30 },
    { remux: true, progressed: true, target: 52, expected: 54 },
  ])(
    "recovers at the viewer's position (remux $remux, progressed $progressed, target $target)",
    async ({ remux, progressed, target, expected }) => {
      const { video, adopt, releaseOld, progress, requests } = await beginSwitch({ remux });
      await act(async () => controls.current!.onSeek(target));
      await adopt();
      if (progressed) progress();
      Object.defineProperty(video, "error", {
        configurable: true,
        value: { code: 3, message: "decode failed" },
      });
      fireEvent.error(video);
      await releaseOld();
      await waitFor(() => expect(requests()).toHaveLength(2));
      expect(requests()[0]?.body).toMatchObject({
        operation: "failure_recovery",
        quality_preference: "auto",
        bandwidth_cap_kbps: 1_500,
        position_seconds: expected,
      });
      expect(requests()[1]?.body).toMatchObject({
        operation: "quality_change",
        quality_preference: "auto",
        bandwidth_cap_kbps: 1_500,
        position_seconds: expected,
      });
    },
  );

  it.each([
    { choice: "after playback", quality: "1080p-medium" },
    { choice: "1080p-medium", quality: "1080p-medium" },
    { choice: "auto", quality: "auto" },
    { choice: "audio", quality: "auto" },
    { choice: "unchanged", quality: "2160p-low" },
    { choice: "first frame at 54", quality: "2160p-low" },
  ])(
    "uses the latest position for a seek on the replacement remux ($choice)",
    async ({ choice, quality }) => {
      const { video, adopt, releaseOld, progress, requests, pick, track, reply } =
        await beginSwitch({
          remux: true,
        });
      await adopt();
      if (choice === "after playback") progress();
      await act(async () => controls.current!.onSeek(30));
      if (choice === "after playback") {
        // This remux is still playing, but it cannot supply the requested 30s.
        video.currentTime = 5.5;
        showFrame(video);
      }
      if (choice === "audio") act(() => sessionRef.current!.switchAudioTrack(1, 50));
      else if (choice === "first frame at 54") progress();
      else if (choice !== "unchanged") act(() => controls.current!.onQualitySelect(quality));
      await releaseOld();
      expect(requests()[0]?.body).toMatchObject({
        operation: choice === "audio" ? "track_change" : "quality_change",
        quality_preference: quality,
        position_seconds: 30,
      });
      await act(async () => (choice === "audio" ? track : pick).release(reply()));
    },
  );
});

describe("VideoPlayer with the playback session: reconnect", () => {
  it("leaves a session an administrator ended when a resumed remux reopens", async () => {
    const remuxPlan = directPlan({
      delivery: "server_remux_progressive",
      timeline: { ...directPlan().timeline, can_seek_anywhere: false },
    });
    const requests = stubServer({
      start: () => jsonResponse(playable("session-1", remuxPlan), 201),
      replan: () =>
        jsonResponse(
          {
            type: "https://siloserver.org/docs/api/v2/problems/playback_session_ended",
            title: "Playback session ended",
            status: 410,
            detail: "An administrator ended this playback session",
          },
          410,
        ),
    });
    renderHarness();
    const video = await startWatching();
    const now = Date.now();
    fireEvent.pause(video);

    // The viewer comes back after ten minutes, so the player reopens the stream.
    vi.spyOn(Date, "now").mockReturnValue(now + 10 * 60_000);
    fireEvent.play(video);

    await waitFor(() => expect(sessionRef.current?.connectionStatus).toBe("ended"));
    expect(requests.replans.map((replan) => replan.body.operation)).toEqual(["seek_reanchor"]);
    expect(requests.starts).toHaveLength(1);
  });

  it("keeps playing after a reconnect that follows a failed HLS startup", async () => {
    // HLS goes through hls.js: the browser reports no native support.
    vi.spyOn(HTMLMediaElement.prototype, "canPlayType").mockReturnValue("");
    const hlsPlan = fixturePlanV3({
      plan_id: "plan:hls-quality",
      plan_attempt_key: "v3:hls-quality",
      stream: {
        url: "/playback/transcode/session-1/master.m3u8",
        protocol: "hls",
        headers: {},
        header_refresh: "none",
      },
    });
    let rejectRecovery: ((error: Error) => void) | undefined;
    const requests = stubServer({
      start: () => jsonResponse(playable("session-1", directPlan()), 201),
      replan: (_url, body) => {
        if (body.operation === "quality_change") {
          return jsonResponse(playable("session-1", hlsPlan));
        }
        if (body.operation === "failure_recovery") {
          // The server goes away while the recovery is in flight.
          return new Promise<Response>((_resolve, reject) => {
            rejectRecovery = reject;
          });
        }
        // The reconnect finds it back.
        return jsonResponse(playable("session-1", directPlan({ plan_id: "plan:reconnected" })));
      },
    });

    renderHarness();
    const video = await startWatching();

    // A playing direct stream switches to an HLS rung.
    act(() => sessionRef.current?.changeQuality("720p", 100));
    await waitFor(() => expect(hlsJS.latest).not.toBeNull());

    // The new transport never starts: hls.js gives up twice on the network,
    // and the startup guard reports the route as failed.
    const fatal = { fatal: true, type: "networkError", details: "manifestLoadError" };
    const now = vi.spyOn(Date, "now").mockReturnValue(10_000);
    act(() => hlsJS.latest?.emit("error", fatal));
    now.mockReturnValue(20_000);
    act(() => hlsJS.latest?.emit("error", fatal));
    now.mockRestore();
    await waitFor(() => expect(rejectRecovery).toBeDefined());

    // Tearing the failed transport down pauses the element. That pause is
    // reported, but it is not the viewer's.
    Object.defineProperty(video, "paused", { configurable: true, value: true });
    fireEvent.pause(video);
    await act(async () => Promise.resolve());

    await act(async () => {
      rejectRecovery?.(new TypeError("Failed to fetch"));
      await Promise.resolve();
    });
    await waitFor(() => expect(sessionRef.current?.connectionStatus).toBe("reconnecting"));

    await waitFor(() => expect(sessionRef.current?.plan?.plan_id).toBe("plan:reconnected"), {
      timeout: 4_000,
    });
    expect(sessionRef.current?.connectionStatus).toBe("connected");
    expect(sessionRef.current?.shouldAutoPlay).toBe(true);
    expect(requests.replans.map(({ body }) => body.operation)).toEqual([
      "quality_change",
      "failure_recovery",
      "track_change",
    ]);
  });
});

describe("VideoPlayer with the playback session: display changes", () => {
  it("leaves an SDR stream open when the window moves to an HDR display", async () => {
    const moveDisplay = stubDisplayChange();
    const base = directPlan();
    const plan = { ...base, source: { ...base.source, dynamic_range: "sdr" } };
    const reply = {
      ...playable("session-1", plan),
      server_features: ["playback_plan_v3", "output_change_v1"],
    };
    const requests = stubServer({
      start: () => jsonResponse(reply, 201),
      replan: () => jsonResponse(reply),
    });
    renderHarness();
    const video = await startWatching();
    const load = vi.mocked(HTMLMediaElement.prototype.load);
    load.mockClear();

    await moveDisplay();
    expect(video.getAttribute("src")).toBeTruthy();
    expect(load).not.toHaveBeenCalled();

    // The next request reports the new display, so the change did reach the session.
    act(() => sessionRef.current?.changeQuality("720p", 5));
    await waitFor(() => expect(requests.replans).toHaveLength(1));
    expect(requests.replans[0]?.body).toMatchObject({
      operation: "quality_change",
      client_capabilities: { hdr: true },
    });
  });
});
