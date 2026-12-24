import { act, renderHook } from "@testing-library/react";
import { afterEach, beforeEach, describe, expect, it, vi } from "vitest";

import type { PlayerConfig } from "../context/PlayerConfigContext";
import type { SubtitleSyncJob, SubtitleSyncState } from "../utils/subtitleSync";
import { SYNC_POLL_INTERVAL_MS, useSubtitleSync } from "./useSubtitleSync";

const v2 = vi.hoisted(() => vi.fn());
vi.mock("../player-v2", () => ({ playerV2: v2 }));

const config: PlayerConfig = {
  apiBaseUrl: "/api/v2",
  getAccessToken: () => "token",
  getProfileId: () => "profile-1",
  getDeviceHeaders: () => ({ "X-Silo-Device-Id": "device" }),
};

const KEY = "stored-7";
const SIDECAR = "external-" + "b".repeat(64);

function job(
  status: SubtitleSyncJob["status"],
  result?: SubtitleSyncJob["result"],
  extra?: Partial<SubtitleSyncJob>,
): SubtitleSyncJob {
  return {
    id: "50",
    status,
    trigger: "auto",
    confidence: null,
    created_at: "2026-01-02T03:04:05.000Z",
    finished_at: null,
    result,
    ...extra,
  };
}

function stored(overrides: Partial<SubtitleSyncState> = {}): SubtitleSyncState {
  return {
    key: KEY,
    media_file_id: "42",
    source: "downloaded",
    stored_subtitle_id: "7",
    language: "en",
    format: "srt",
    label: "Synthetic",
    timing: { offset_ms: 0, scale: 1 },
    ...overrides,
  };
}

type Routes = Record<string, (options: Record<string, unknown>) => unknown>;

function serve(routes: Routes) {
  v2.mockImplementation(async (_config: PlayerConfig, route: string, options) => {
    const handler = routes[route];
    if (!handler) throw new Error(`unexpected ${route}`);
    return handler(options as Record<string, unknown>);
  });
}

function calls(route: string) {
  return v2.mock.calls.filter(([, key]) => key === route);
}

const LIST = "GET /api/v2/subtitles/{media_file_id}/sync";
const STATUS = "GET /api/v2/subtitles/sync/status";
const READ = "GET /api/v2/subtitles/{media_file_id}/sync/{key}";
const TIMING = "PUT /api/v2/subtitles/{media_file_id}/sync/{key}/timing";

beforeEach(() => {
  vi.useFakeTimers();
  v2.mockReset();
});

afterEach(() => {
  vi.useRealTimers();
});

function renderSync(props: { mediaFileId?: number; onTimingChanged?: (key: string) => void } = {}) {
  return renderHook(
    ({ mediaFileId, onTimingChanged }) =>
      useSubtitleSync({
        playerConfig: config,
        mediaFileId,
        sessionId: "session-1",
        syncKeys: [KEY, SIDECAR],
        onTimingChanged,
      }),
    {
      initialProps: {
        mediaFileId: props.mediaFileId ?? 42,
        onTimingChanged: props.onTimingChanged,
      },
    },
  );
}

async function flush() {
  await act(async () => {
    await vi.advanceTimersByTimeAsync(0);
  });
}

async function tick(ms = SYNC_POLL_INTERVAL_MS) {
  await act(async () => {
    await vi.advanceTimersByTimeAsync(ms);
  });
}

describe("useSubtitleSync", () => {
  it("polls a running sync until it ends and reloads cues for the new timing once", async () => {
    const reads = [
      stored({ sync: job("running") }),
      stored({
        timing: { offset_ms: 2300, scale: 1 },
        sync: job("synced", { offset_ms: 2300, scale: 1 }),
      }),
    ];
    serve({
      [STATUS]: () => ({ state: "available", auto_sync: true, allowed: true, revision: "1" }),
      [LIST]: () => ({ subtitles: [stored({ sync: job("pending") })] }),
      [READ]: () => ({ subtitle: reads.shift() ?? reads[0] }),
    });
    const onTimingChanged = vi.fn();
    const { result } = renderSync({ onTimingChanged });
    await flush();
    expect(result.current.syncAvailable).toBe(true);
    expect(result.current.entries[KEY]?.state.sync?.status).toBe("pending");

    await tick();
    expect(calls(READ)).toHaveLength(1);
    expect(result.current.entries[KEY]?.state.sync?.status).toBe("running");
    expect(onTimingChanged).not.toHaveBeenCalled();

    await tick();
    expect(result.current.entries[KEY]?.state.sync?.status).toBe("synced");
    expect(onTimingChanged).toHaveBeenCalledExactlyOnceWith(KEY);

    await tick(SYNC_POLL_INTERVAL_MS * 5);
    expect(calls(READ)).toHaveLength(2);
  });

  it("stops polling and drops late results when the file changes", async () => {
    let finish!: (value: unknown) => void;
    serve({
      [STATUS]: () => ({ state: "available" }),
      [LIST]: (options) =>
        (options.path as { media_file_id: string }).media_file_id === "42"
          ? { subtitles: [stored({ sync: job("running") })] }
          : { subtitles: [] },
      [READ]: () => new Promise((resolve) => (finish = resolve)),
    });
    const onTimingChanged = vi.fn();
    const { result, rerender } = renderSync({ onTimingChanged });
    await flush();
    await tick();
    expect(calls(READ)).toHaveLength(1);

    rerender({ mediaFileId: 43, onTimingChanged });
    await act(async () => {
      finish({ subtitle: stored({ timing: { offset_ms: 900, scale: 1 }, sync: job("synced") }) });
    });
    await tick(SYNC_POLL_INTERVAL_MS * 3);
    expect(result.current.entries).toEqual({});
    expect(onTimingChanged).not.toHaveBeenCalled();
    expect(calls(READ)).toHaveLength(1);
  });

  it("resets timing with the sync read's ETag as If-Match", async () => {
    serve({
      [STATUS]: () => ({ state: "available" }),
      [LIST]: () => ({ subtitles: [stored({ timing: { offset_ms: 2300, scale: 1 } })] }),
      [READ]: (options) => {
        (options.onResponse as (r: Response) => void)(
          new Response(null, { headers: { ETag: '"rev-3"' } }),
        );
        return { subtitle: stored({ timing: { offset_ms: 2300, scale: 1 } }) };
      },
      [TIMING]: () => ({ subtitle: stored() }),
    });
    const onTimingChanged = vi.fn();
    const { result } = renderSync({ onTimingChanged });
    await flush();

    await act(async () => {
      await result.current.resetTiming(KEY);
    });

    expect(calls(TIMING)[0]?.[2]).toEqual({
      path: { media_file_id: "42", key: KEY },
      headers: { "If-Match": '"rev-3"' },
      body: { offset_ms: 0, scale: 1 },
    });
    expect(result.current.entries[KEY]?.state.timing).toEqual({ offset_ms: 0, scale: 1 });
    expect(result.current.entries[KEY]?.busy).toBe(false);
    expect(onTimingChanged).toHaveBeenCalledExactlyOnceWith(KEY);
  });

  it("keeps a pushed result over the answer to a read sent before it", async () => {
    let answer: (value: unknown) => void = () => {};
    serve({
      [STATUS]: () => ({ state: "available" }),
      [LIST]: () => ({
        subtitles: [stored({ key: SIDECAR, source: "external", sync: job("running") })],
      }),
      [READ]: () =>
        new Promise((resolve) => {
          answer = resolve;
        }),
    });
    const onTimingChanged = vi.fn();
    const { result } = renderSync({ onTimingChanged });
    await flush();
    await tick();
    expect(calls(READ)).toHaveLength(1);

    const timing = { offset_ms: 900, scale: 1 };
    act(() =>
      result.current.syncUpdated({
        session_id: "session-1",
        file_id: 42,
        sync_key: SIDECAR,
        timing,
        job: job("synced", timing),
      }),
    );
    await act(async () => {
      answer({ subtitle: stored({ key: SIDECAR, source: "external", sync: job("running") }) });
      await vi.advanceTimersByTimeAsync(0);
    });

    expect(result.current.entries[SIDECAR]?.state.sync?.status).toBe("synced");
    expect(result.current.entries[SIDECAR]?.state.timing).toEqual(timing);
    // The result reloaded the cues once; the stale answer's old timing did
    // not read as a second change.
    expect(onTimingChanged).toHaveBeenCalledExactlyOnceWith(SIDECAR);
  });

  it("ignores a late realtime update about an older job", async () => {
    serve({
      [STATUS]: () => ({ state: "available" }),
      [LIST]: () => ({
        subtitles: [stored({ key: SIDECAR, source: "external", sync: job("synced") })],
      }),
      [READ]: () => ({
        subtitle: stored({ key: SIDECAR, source: "external", sync: job("running") }),
      }),
    });
    const onTimingChanged = vi.fn();
    const { result } = renderSync({ onTimingChanged });
    await flush();
    const push = (job: SubtitleSyncJob, timing = { offset_ms: 0, scale: 1 }) =>
      act(() =>
        result.current.syncUpdated({
          session_id: "session-1",
          file_id: 42,
          sync_key: SIDECAR,
          timing,
          job,
        }),
      );
    const newer = job("running", undefined, {
      id: "51",
      created_at: "2026-01-02T03:05:00.000Z",
      phase: "analyzing",
      progress: 0.4,
    });
    push(newer);
    push(job("synced", { offset_ms: 700, scale: 1 }), { offset_ms: 700, scale: 1 });
    // The finished job cannot start running again either.
    push(job("running", undefined, { id: "51", created_at: newer.created_at }));
    push({ ...newer, status: "synced", progress: undefined });
    push({ ...newer, status: "running", progress: 0.5 });

    expect(result.current.entries[SIDECAR]?.state.sync).toMatchObject({
      id: "51",
      status: "synced",
    });
    expect(result.current.entries[SIDECAR]?.state.timing).toEqual({ offset_ms: 0, scale: 1 });
    expect(onTimingChanged).not.toHaveBeenCalled();
  });
});
