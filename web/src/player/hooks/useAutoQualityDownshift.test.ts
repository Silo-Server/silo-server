import { renderHook } from "@testing-library/react";
import { afterEach, beforeEach, expect, it, vi } from "vitest";
import type { BufferingPlan, BufferingSummary } from "../buffering-quality";
import { MediaDataMeter, MIN_HEADROOM_SEGMENTS } from "../media-data-meter";
import { MEDIA_ENDED_EVENT, useAutoQualityDownshift } from "./useAutoQualityDownshift";

const plan: BufferingPlan = {
  plan_id: "plan-1",
  delivered_kbps: 8_000,
  quality: "auto",
  available_qualities: [],
};

beforeEach(() => {
  vi.useFakeTimers({
    toFake: ["setTimeout", "clearTimeout", "setInterval", "clearInterval", "performance"],
  });
});
afterEach(() => {
  vi.useRealTimers();
});

/** A playing element, the meter VideoPlayer keeps for it, and the summaries it sends. */
function playClean() {
  const video = document.createElement("video");
  const state = { paused: false, ended: false };
  Object.defineProperty(video, "paused", { get: () => state.paused });
  Object.defineProperty(video, "ended", { get: () => state.ended });
  Object.defineProperty(video, "readyState", { value: HTMLMediaElement.HAVE_ENOUGH_DATA });
  const meter = new MediaDataMeter(performance.now());
  const summaries: BufferingSummary[] = [];
  const hook = renderHook(() =>
    useAutoQualityDownshift({
      videoRef: { current: video },
      sessionId: "title-1",
      plan,
      planRevision: 1,
      mode: "always",
      obscured: false,
      onReplan: () => {},
      onNotice: () => {},
      // VideoPlayer's wiring: the meter restarts with the clean window, and
      // the summary carries its headroom.
      onCleanWindowRestart: () => meter.resetRecovery(performance.now()),
      onSummary: (_plan, summary) => {
        const headroom = meter.headroomKbps(performance.now(), summary.clean_played_ms ?? 0);
        summaries.push(headroom === undefined ? summary : { ...summary, headroom_kbps: headroom });
      },
    }),
  );
  return { video, state, meter, summaries, hook };
}

async function playWithHeadroom({ meter }: { meter: MediaDataMeter }) {
  await vi.advanceTimersByTimeAsync(1_000);
  for (let i = 0; i < MIN_HEADROOM_SEGMENTS; i++) {
    const first = performance.now() + i * 100;
    meter.completedSegment(1_000_000, first, first + 50);
  }
  await vi.advanceTimersByTimeAsync(150_000);
}

// The end of the media is not a viewer's pause: the episode that finished
// cleanly is the one whose headroom lets the next start at full quality.
it("reports clean headroom for a plan whose media ended, after the element's own pause", async () => {
  const player = playClean();
  await playWithHeadroom(player);
  player.state.paused = true;
  player.state.ended = true;
  player.video.dispatchEvent(new Event("pause"));
  player.video.dispatchEvent(new Event("ended"));
  expect(player.summaries).toHaveLength(1);
  expect(player.summaries[0]!.clean_played_ms).toBeGreaterThanOrEqual(150_000);
  expect(player.summaries[0]!.headroom_kbps).toBeGreaterThan(0);
  player.hook.unmount();
});

it("reports clean headroom for a plan hls.js ended without the element ending", async () => {
  const player = playClean();
  await playWithHeadroom(player);
  player.video.dispatchEvent(new Event(MEDIA_ENDED_EVENT));
  expect(player.summaries).toHaveLength(1);
  expect(player.summaries[0]!.clean_played_ms).toBeGreaterThanOrEqual(150_000);
  expect(player.summaries[0]!.headroom_kbps).toBeGreaterThan(0);
  player.hook.unmount();
});

it("still starts the clean window over at a viewer's pause", async () => {
  const player = playClean();
  await playWithHeadroom(player);
  player.state.paused = true;
  player.video.dispatchEvent(new Event("pause"));
  player.hook.unmount();
  expect(player.summaries).toHaveLength(1);
  expect(player.summaries[0]!.clean_played_ms).toBe(0);
  expect(player.summaries[0]).not.toHaveProperty("headroom_kbps");
});
