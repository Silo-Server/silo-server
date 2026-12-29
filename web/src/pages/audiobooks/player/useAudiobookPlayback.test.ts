import { afterEach, beforeEach, describe, expect, it, vi } from "vitest";
import { act, fireEvent, render, renderHook } from "@testing-library/react";
import { createElement, useEffect, type MutableRefObject, type ReactNode } from "react";
import { PlayerConfigProvider, type PlayerConfig } from "@/player";
import { useAudiobookPlayback, type AudiobookPlayback } from "./useAudiobookPlayback";
import type { AudiobookFile } from "@/lib/audiobooks/types";
import { resetCodecDetectionForTests } from "@/player/hooks/useCodecDetection";
import { resetSessionMutations } from "@/player/session-mutations";

const reportBookProgress = vi.hoisted(() => vi.fn());
vi.mock("@/hooks/queries/progress", () => ({
  useReportMediaProgress: () => reportBookProgress,
}));
// The v2 start and replan helpers own capability discovery, installation
// binding and retry; those are covered by their own suites. Here they are
// reduced to the request the hook is expected to make, so the assertions stay
// about the audiobook timeline rather than the transport.
vi.mock("@/player/start-v2", () => ({
  startPlaybackV2: async (config: PlayerConfig, body: unknown) => {
    const { playerFetch } = await import("@/player/player-fetch");
    const decision = await playerFetch<{
      session_id?: string;
      playback_plan?: { session_id?: string };
    }>({ ...config, apiBaseUrl: "/api/v2" }, "/playback/start", {
      method: "POST",
      body: JSON.stringify(body),
    });
    const sessionId = decision?.playback_plan?.session_id ?? decision?.session_id;
    if (decision?.playback_plan && sessionId) {
      const { registerSessionMutations } = await import("@/player/session-mutations");
      registerSessionMutations(sessionId, "installation");
    }
    return decision;
  },
}));
vi.mock("@/player/lifecycle-v2", () => ({
  replanV2: async (config: PlayerConfig, sessionId: string, body: unknown) => {
    const { playerFetch } = await import("@/player/player-fetch");
    return playerFetch({ ...config, apiBaseUrl: "/api/v2" }, `/playback/${sessionId}/replan`, {
      method: "POST",
      body: JSON.stringify(body),
    });
  },
}));
vi.mock("@/player/hooks/usePlaybackRealtime", () => ({
  usePlaybackRealtime: () => ({ connectionState: "connected" }),
}));

const files: AudiobookFile[] = [
  {
    id: 1,
    path: "a.m4b",
    duration_seconds: 600,
    chapters: [
      { index: 0, title: "One", source: "embedded", start_seconds: 0, end_seconds: 300 },
      { index: 1, title: "Two", source: "embedded", start_seconds: 300, end_seconds: 600 },
    ],
  },
];

function makeAudio() {
  const audio = document.createElement("audio");
  Object.defineProperty(audio, "duration", { value: 600, writable: true });
  Object.defineProperty(audio, "paused", { value: true, writable: true });
  audio.play = vi.fn().mockResolvedValue(undefined);
  audio.pause = vi.fn();
  audio.load = vi.fn();
  return audio;
}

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

function renderAudiobookPlayback(
  options: Partial<Parameters<typeof useAudiobookPlayback>[0]> = {},
) {
  return renderHook(
    () =>
      useAudiobookPlayback({
        contentId: "c",
        files,
        initialPositionSeconds: 0,
        ...options,
      }),
    { wrapper },
  );
}

/**
 * A minimal audio-only v3 decision: the `original_http` route the planner takes
 * when the browser can already decode the source, whose player clock starts at
 * the requested position.
 */
function audioOnlyDecision(
  sessionId: string,
  startPosition: number,
  timeline: Partial<{
    stream_origin_seconds: number;
    timeline_offset_seconds: number;
    player_start_seconds: number;
    can_seek_anywhere: boolean;
  }> = {},
) {
  return {
    protocol_version: 3,
    server_features: ["playback_plan_v3"],
    outcome: "playable",
    session_id: sessionId,
    playback_plan: {
      protocol_version: 3,
      plan_id: `plan:${sessionId}`,
      plan_attempt_key: "v3:0000000000000001",
      session_id: sessionId,
      delivery: "original_http",
      stream: {
        url: `/stream/${sessionId}`,
        protocol: "http_progressive",
        headers: {},
        header_refresh: "session",
      },
      timeline: {
        source_start_seconds: startPosition,
        stream_origin_seconds: 0,
        player_start_seconds: startPosition,
        timeline_offset_seconds: 0,
        can_seek_anywhere: true,
        seek_restoration: "player_position",
        ...timeline,
      },
      selected_tracks: {},
      effective_recipe: {},
      claims: {},
      subtitle: { mode: "off", inventory: [] },
      transformations: [],
      applied_quirks: [],
      runtime_corrections: [],
      available_qualities: [{ label: "original", preserves_source: true }],
      degradation_warnings: [],
      decision_reason: "validated_original_playback",
      requested_media_file_id: 1,
      effective_media_file_id: 1,
      source: { media_file_id: 1, duration_seconds: 600 },
      subtitle_fidelity_policy: "preserve",
    },
  };
}

function jsonResponse(body: unknown, init: ResponseInit = {}) {
  return new Response(JSON.stringify(body), {
    status: 200,
    headers: { "Content-Type": "application/json" },
    ...init,
  });
}

/**
 * The v2 stop receipt. The sequenced stop reads an outcome from the body, so a
 * bare 204 would look like a malformed reply rather than a retired session.
 */
function stopReceipt() {
  return jsonResponse({ outcome: "stopped" });
}

async function flushAsyncWork() {
  await act(async () => {
    await Promise.resolve();
    await Promise.resolve();
    await Promise.resolve();
  });
}

/**
 * Stubs the playback transport. `start` builds the decision for each start
 * (numbered from 1); `route` may answer any other request first, and the rest
 * fall through to the default route-event, progress and stop replies.
 */
function stubPlaybackFetch(
  start: (body: { start_position: number }, count: number) => unknown,
  route?: (url: string, init?: RequestInit) => Response | Promise<Response> | undefined,
) {
  let count = 0;
  vi.stubGlobal(
    "fetch",
    vi.fn(async (input: RequestInfo | URL, init?: RequestInit) => {
      const url = String(input);
      if (url.endsWith("/playback/start")) {
        count += 1;
        const body = JSON.parse(String(init?.body)) as { start_position: number };
        return jsonResponse(start(body, count), { status: 201 });
      }
      const routed = await route?.(url, init);
      if (routed) return routed;
      if (url.endsWith("/playback/route-events")) return new Response(null, { status: 202 });
      if (url.includes("/progress")) return new Response(null, { status: 204 });
      if (init?.method === "DELETE") return stopReceipt();
      return jsonResponse({});
    }),
  );
}

function startCalls() {
  return vi.mocked(fetch).mock.calls.filter(([url]) => String(url).endsWith("/playback/start"));
}

function attachAudio(
  result: { current: { audioRef: AudiobookPlayback["audioRef"] } },
  audio = makeAudio(),
) {
  act(() => {
    (result.current.audioRef as MutableRefObject<HTMLAudioElement | null>).current = audio;
  });
  return audio;
}

/** Mounts the hook against a real audio element and records each playback state. */
async function renderAudioHarness(initialPositionSeconds = 0) {
  const onPlayback = vi.fn<(playback: AudiobookPlayback) => void>();
  function Harness({ initialPositionSeconds }: { initialPositionSeconds: number }) {
    const playback = useAudiobookPlayback({ contentId: "c", files, initialPositionSeconds });
    useEffect(() => {
      onPlayback(playback);
    }, [playback]);
    return createElement("audio", {
      ref: playback.audioRef,
      src: playback.streamUrl || undefined,
    });
  }
  const { container, rerender } = render(createElement(Harness, { initialPositionSeconds }), {
    wrapper,
  });
  await flushAsyncWork();
  const audio = container.querySelector("audio");
  if (!audio) throw new Error("expected audio element");
  const startAt = (seconds: number) =>
    rerender(createElement(Harness, { initialPositionSeconds: seconds }));
  return { audio, onPlayback, startAt };
}

describe("useAudiobookPlayback", () => {
  beforeEach(() => {
    reportBookProgress.mockClear();
    vi.useFakeTimers();
    vi.spyOn(HTMLMediaElement.prototype, "canPlayType").mockImplementation((mime) =>
      ["audio/mp4", "audio/mpeg", "audio/flac", "audio/ogg"].some((supported) =>
        mime.startsWith(supported),
      )
        ? "probably"
        : "",
    );
    stubPlaybackFetch((body, count) =>
      audioOnlyDecision(`session-${count}`, body.start_position ?? 0),
    );
  });

  afterEach(() => {
    resetCodecDetectionForTests();
    resetSessionMutations();
    vi.useRealTimers();
    vi.restoreAllMocks();
    vi.unstubAllGlobals();
  });

  it.each(["missing", "terminal"])(
    "closes a %s start without writing watch progress",
    async (mode) => {
      const onStopRequested = vi.fn();
      vi.stubGlobal(
        "fetch",
        vi.fn(async () =>
          mode === "missing"
            ? jsonResponse({ detail: "Source media file is missing." }, { status: 404 })
            : jsonResponse({ outcome: "terminal", terminal: { reason: "no_playable_route" } }),
        ),
      );
      const { result, unmount } = renderAudiobookPlayback({ onStopRequested });
      const audio = attachAudio(result);
      await flushAsyncWork();
      expect(onStopRequested).toHaveBeenCalledOnce();
      expect(result.current.streamUrl).toBe("");
      expect(result.current.playing).toBe(false);
      act(() => {
        result.current.seekTo(20);
        fireEvent.pause(audio);
        vi.advanceTimersByTime(20_000);
      });
      unmount();
      expect(reportBookProgress).not.toHaveBeenCalled();
      expect(vi.mocked(fetch).mock.calls.every(([url]) => !String(url).includes("/progress"))).toBe(
        true,
      );
    },
  );

  it("persists the final book position once before stopping a started session", async () => {
    const { result, unmount } = renderAudiobookPlayback();
    attachAudio(result);
    await flushAsyncWork();
    act(() => result.current.seekTo(42));
    await flushAsyncWork();
    reportBookProgress.mockClear();
    vi.mocked(fetch).mockClear();
    unmount();
    await flushAsyncWork();
    // No session is signed in here, so the report carries none.
    expect(reportBookProgress).toHaveBeenCalledExactlyOnceWith(
      { contentId: "c", positionSeconds: 42, durationSeconds: 600 },
      null,
    );
    const progressCalls = vi
      .mocked(fetch)
      .mock.calls.filter(([url]) => String(url).includes("/progress"));
    expect(progressCalls).toHaveLength(1);
    expect(progressCalls[0]?.[1]?.keepalive).toBe(true);
    expect(JSON.parse(String(progressCalls[0]?.[1]?.body))).toMatchObject({
      position: 42,
      is_paused: true,
    });
  });

  it("starts from the part containing the initial absolute position", async () => {
    const part = (id: number): AudiobookFile => ({
      id,
      path: `${id}.mp3`,
      duration_seconds: 300,
      chapters: [],
    });
    const { result } = renderAudiobookPlayback({
      files: [part(1), part(2)],
      initialPositionSeconds: 450,
    });
    await flushAsyncWork();
    expect(result.current.currentTime).toBe(450);
    expect(JSON.parse(String(startCalls()[0]?.[1]?.body))).toMatchObject({
      file_id: 2,
      start_position: 150,
    });
  });

  it.each([
    [
      "no route is left",
      () =>
        jsonResponse({
          outcome: "terminal",
          terminal: { reason: "audio_conversion_unsupported", message: "", retryable: false },
        }),
    ],
    ["the recovery request fails", () => jsonResponse({ detail: "Unavailable" }, { status: 503 })],
  ])("stops showing a book as playing when %s after a decoder error", async (_, replan) => {
    // No pause event, as from an element that a new source already reset.
    const pause = vi.spyOn(HTMLMediaElement.prototype, "pause").mockImplementation(() => {});
    stubPlaybackFetch(
      (body, count) => audioOnlyDecision(`session-${count}`, body.start_position),
      (url) => (url.endsWith("/replan") ? replan() : undefined),
    );
    const { audio, onPlayback } = await renderAudioHarness();
    act(() => {
      fireEvent.play(audio);
    });
    expect(onPlayback.mock.lastCall?.[0].playing).toBe(true);
    act(() => {
      fireEvent.error(audio);
    });
    await flushAsyncWork();
    expect(onPlayback.mock.lastCall?.[0].playing).toBe(false);
    expect(pause).toHaveBeenCalled();
  });

  it("maps anchored player time and restarts a non-global seek at its file-local target", async () => {
    stubPlaybackFetch((body, count) =>
      audioOnlyDecision(`anchored-${count}`, body.start_position, {
        stream_origin_seconds: body.start_position,
        timeline_offset_seconds: body.start_position,
        player_start_seconds: 0,
        can_seek_anywhere: false,
      }),
    );

    const { audio, onPlayback, startAt } = await renderAudioHarness(300);
    act(() => {
      audio.currentTime = 5;
      fireEvent.timeUpdate(audio);
    });
    expect(onPlayback.mock.lastCall?.[0].currentTime).toBe(305);

    act(() => onPlayback.mock.lastCall?.[0].seekTo(360));
    await flushAsyncWork();
    const starts = startCalls();
    expect(starts).toHaveLength(2);
    expect(JSON.parse(String(starts[1]?.[1]?.body))).toMatchObject({
      start_position: 360,
      progress_persistence: "client",
    });

    const lastStart = () => JSON.parse(String(startCalls().at(-1)?.[1]?.body)).start_position;

    const play = vi.spyOn(audio, "play").mockResolvedValue(undefined);

    // A chapter picked on the book page after a pause plays from its start.
    fireEvent.pause(audio);
    vi.advanceTimersByTime(60_000);
    startAt(500);
    await flushAsyncWork();
    act(() => onPlayback.mock.lastCall?.[0].togglePlay());
    await flushAsyncWork();
    expect(lastStart()).toBe(500);

    // A seek before a picked chapter's stream loads wins.
    startAt(100);
    act(() => onPlayback.mock.lastCall?.[0].seekTo(200));
    await flushAsyncWork();
    expect(lastStart()).toBe(200);
    fireEvent.loadedMetadata(audio);

    // Smart rewind on resume: the stream it starts must play.
    fireEvent.pause(audio);
    vi.advanceTimersByTime(60_000);
    act(() => onPlayback.mock.lastCall?.[0].togglePlay());
    await flushAsyncWork();
    expect(lastStart()).toBeLessThan(200);
    play.mockClear();
    fireEvent.loadedMetadata(audio);
    expect(play).toHaveBeenCalledOnce();
  });
});
