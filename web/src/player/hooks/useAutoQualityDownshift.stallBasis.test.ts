import { act, renderHook } from "@testing-library/react";
import { afterEach, beforeEach, describe, expect, it, vi } from "vitest";

import type { BufferingPlan, BufferingSummary } from "../buffering-quality";
import { useAutoQualityDownshift } from "./useAutoQualityDownshift";

describe("useAutoQualityDownshift: the summary's stall basis", () => {
  const plan: BufferingPlan = {
    plan_id: "plan:direct",
    quality: "auto",
    delivered_kbps: 907,
    available_qualities: [{ label: "480p", bitrate_kbps: 907, preserves_source: true }],
  };

  let video: HTMLVideoElement;
  let state: { paused: boolean; readyState: number; currentTime: number; bufferedEnd: number };
  let summaries: BufferingSummary[];

  beforeEach(() => {
    vi.useFakeTimers({
      toFake: ["setTimeout", "clearTimeout", "setInterval", "clearInterval", "performance", "Date"],
    });
    summaries = [];
    state = { paused: true, readyState: 0, currentTime: 0, bufferedEnd: 0 };
    video = document.createElement("video");
    Object.defineProperties(video, {
      paused: { get: () => state.paused },
      readyState: { get: () => state.readyState },
      currentTime: { get: () => state.currentTime, set: (v: number) => (state.currentTime = v) },
      buffered: {
        get: () => ({
          length: state.bufferedEnd > 0 ? 1 : 0,
          start: () => 0,
          end: () => state.bufferedEnd,
        }),
      },
    });
  });

  afterEach(() => {
    vi.clearAllTimers();
    vi.useRealTimers();
  });

  const mount = () =>
    renderHook(() =>
      useAutoQualityDownshift({
        videoRef: { current: video },
        sessionId: "session",
        attemptId: "attempt",
        plan,
        planRevision: 1,
        mode: "always",
        obscured: false,
        playIntent: () => true,
        onReplan: vi.fn(),
        onNotice: vi.fn(),
        onSummary: (_plan, summary) => summaries.push(summary),
      }),
    );

  const fire = (...types: string[]) => {
    for (const type of types) video.dispatchEvent(new Event(type));
  };

  function sourceLoads() {
    state.readyState = HTMLMediaElement.HAVE_ENOUGH_DATA;
    state.bufferedEnd = 4; // under the 5 s that makes a wait the renderer's
    fire("loadedmetadata", "loadeddata", "canplay", "canplaythrough");
  }

  const advance = (ms: number) => act(() => vi.advanceTimersByTime(ms));

  // The one summary the unmounted hook reported.
  const onlySummary = (): BufferingSummary => {
    expect(summaries).toHaveLength(1);
    const [summary] = summaries;
    if (!summary) throw new Error("the hook reported no summary");
    return summary;
  };

  const stalls = (summary: BufferingSummary) => ({
    stall_count: summary.stall_count,
    stall_total_ms: summary.stall_total_ms,
  });

  it("counts a real stall while playing once and marks the summary", () => {
    const { unmount } = mount();
    advance(1_000);
    sourceLoads();
    state.paused = false;
    fire("play", "playing");
    advance(30_000);
    // The buffer runs dry while the element should be playing.
    state.readyState = HTMLMediaElement.HAVE_CURRENT_DATA;
    state.bufferedEnd = 0;
    fire("waiting");
    advance(3_000);
    state.readyState = HTMLMediaElement.HAVE_ENOUGH_DATA;
    state.bufferedEnd = 4;
    fire("playing");
    advance(10_000);
    unmount();
    const summary = onlySummary();
    expect(stalls(summary)).toEqual({ stall_count: 1, stall_total_ms: 3_000 });
    expect(summary.stall_basis).toBe("playing");
  });
});
