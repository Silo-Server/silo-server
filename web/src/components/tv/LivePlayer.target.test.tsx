// @vitest-environment jsdom
import { cleanup, fireEvent, screen } from "@testing-library/react";
import { afterEach, beforeEach, describe, expect, it, vi } from "vitest";

import { FakeHls, hls, resetPlayerFakes, show, tick } from "./LivePlayer.test-support";

vi.mock("sonner", () => ({ toast: vi.fn() }));
vi.mock("hls.js", async () => ({ default: (await import("./LivePlayer.test-support")).FakeHls }));

beforeEach(resetPlayerFakes);
afterEach(() => {
  cleanup();
  vi.useRealTimers();
});

/** A playing stream whose segments are up to `target` seconds long. */
function stream(
  video: HTMLVideoElement,
  target: number,
  start: number,
  end: number,
  at?: number,
  holdBack = 0,
) {
  hls.instances.at(-1)!.emit("levelUpdated", {
    details: {
      fragments: [{ start }],
      edge: end,
      targetduration: target,
      // The channel was loaded before its source was known to send in bursts.
      holdBack: 6,
      startTimeOffset: holdBack ? -holdBack : null,
    },
  });
  Object.defineProperty(video, "readyState", { configurable: true, value: 4 });
  if (at !== undefined) video.currentTime = at;
}
const liveButton = () => screen.getByTestId("live-button");
const atLive = () => liveButton().getAttribute("aria-disabled") === "true";
async function playing() {
  vi.useFakeTimers();
  const view = show({ skipSeconds: { back: 10, forward: 30 } });
  await tick(10);
  return view;
}

describe("following live on a channel with long segments", () => {
  it("leaves a picture where the hold-back of a bursty source puts it, as the end moves by a burst", async () => {
    const { video } = await playing();
    Object.defineProperty(video, "buffered", {
      configurable: true,
      value: { length: 1, start: () => 0, end: () => video.currentTime + 5 },
    });
    // Ten seconds of 2-second segments arrive at once: joined at 16 s, the
    // picture is from 7 to 26 s from the end as last read.
    for (const behind of [16, 26, 7, 25]) {
      stream(video, 2, 300, 600, 600 - behind, 16);
      await tick();
      expect([behind, video.currentTime, video.playbackRate]).toEqual([behind, 600 - behind, 1]);
    }
    fireEvent.keyDown(document.body, { key: "ArrowLeft" });
    fireEvent.click(liveButton());
    expect(video.currentTime).toBe(584);
  });

  it("starts the picture at the start of a segment", async () => {
    await playing();
    expect(hls.instances.at(-1)!.config.startOnSegmentBoundary).toBe(true);
  });

  it("leaves the speed alone across the distances a 6-second playlist saws through, and nudges outside them", async () => {
    const { video } = await playing();
    // Between loads the picture is 12 to 18 s from the end as last read.
    for (const behind of [18, 16, 12.2, 20, 26]) {
      stream(video, 6, 300, 600, 600 - behind);
      await tick();
      expect([behind, video.playbackRate]).toEqual([behind, 1]);
    }
    stream(video, 6, 300, 600, 589);
    await tick();
    expect(video.playbackRate).toBeLessThan(1);
    stream(video, 6, 300, 600, 585);
    await tick();
    expect(video.playbackRate).toBeLessThan(1);
    stream(video, 6, 300, 600, 581);
    await tick();
    expect(video.playbackRate).toBe(1);
    stream(video, 6, 300, 600, 572);
    await tick();
    expect(video.playbackRate).toBeGreaterThan(1);
    stream(video, 6, 300, 600, 580);
    await tick();
    expect(video.playbackRate).toBeGreaterThan(1);
    stream(video, 6, 300, 600, 582);
    await tick();
    expect(video.playbackRate).toBe(1);
  });

  it("changes the speed once on the way in and once on the way out, as each segment moves the end", async () => {
    const { video } = await playing();
    let changes = 0;
    let last = video.playbackRate;
    const sample = async (end: number, at: number) => {
      stream(video, 6, 300, end, at);
      await tick();
      if (video.playbackRate !== last) changes += 1;
      last = video.playbackRate;
    };
    // Too close: the distance saws between 11 and 17 s, growing by 0.3 s a round at the slow rate.
    for (let round = 0; round < 15; round++) {
      const drift = Math.min(round * 0.3, 2.4);
      await sample(600 + round * 6, 589 + round * 6 - drift);
      await sample(606 + round * 6, 589 + round * 6 - drift);
    }
    expect(changes).toBe(2);
    expect(video.playbackRate).toBe(1);
    // Too far: it saws between 27.5 and 21.5 s, closing by 0.3 s a round at the fast rate.
    changes = 0;
    for (let round = 0; round < 15; round++) {
      const gain = Math.min(round * 0.3, 3.3);
      await sample(1200 + round * 6, 1172.5 + round * 6 + gain);
      await sample(1200 + round * 6, 1178.5 + round * 6 + gain);
    }
    expect(changes).toBe(2);
    expect(video.playbackRate).toBe(1);
  });

  it("does not slow a picture that is close to the end with enough loaded ahead of it", async () => {
    const { video } = await playing();
    const loaded = (seconds: number) =>
      Object.defineProperty(video, "buffered", {
        configurable: true,
        value: {
          length: 1,
          start: () => 0,
          end: () => video.currentTime + seconds,
        },
      });
    // A first viewer of a 2-second channel: 2 to 4 s from the end, all of it loaded.
    stream(video, 2, 0, 4, 1);
    loaded(3);
    await tick();
    expect(video.playbackRate).toBe(1);
    stream(video, 2, 0, 6, 3.5);
    loaded(2.5);
    await tick();
    expect(video.playbackRate).toBe(1);
    // The next segment is late in coming: little is left ahead.
    stream(video, 2, 0, 6, 4.8);
    loaded(1.2);
    await tick();
    expect(video.playbackRate).toBeLessThan(1);
    // Once slowed, it stays so until there is slack, however much is loaded meanwhile.
    stream(video, 2, 0, 8, 5);
    loaded(3);
    await tick();
    expect(video.playbackRate).toBeLessThan(1);
    stream(video, 2, 0, 12, 5.4);
    await tick();
    expect(video.playbackRate).toBe(1);
  });

  it("moves a follower to live only when far behind for the segment length, and to that length's live point", async () => {
    const { video } = await playing();
    stream(video, 6, 300, 600, 568);
    await tick();
    // 32 s from the end: far for 2-second segments, not for 6-second ones.
    expect(video.currentTime).toBe(568);
    stream(video, 6, 300, 600, 564);
    await tick();
    expect(video.currentTime).toBe(582);
  });

  it("goes to that length's live point on Go to live, and measures behind from it", async () => {
    const { video } = await playing();
    stream(video, 10, 300, 600, 570);
    await tick();
    for (let i = 0; i < 5; i++) fireEvent.keyDown(document.body, { key: "ArrowLeft" });
    expect(video.currentTime).toBe(520);
    // The live edge runs on with the clock between loads, by under a second here.
    expect(screen.getByRole("slider", { name: "Rewind" }).getAttribute("aria-valuetext")).toMatch(
      /^5[01] seconds behind live$/,
    );
    fireEvent.click(liveButton());
    expect(video.currentTime).toBe(570);
    expect(atLive()).toBe(true);
  });

  it("is at live after a pause that leaves the picture inside what a follower is left alone in", async () => {
    const { video } = await playing();
    stream(video, 10, 300, 600, 570);
    await tick();
    Object.defineProperty(video, "paused", { configurable: true, value: true });
    fireEvent.pause(video);
    await tick(10_000);
    stream(video, 10, 310, 610);
    Object.defineProperty(video, "paused", { configurable: true, value: false });
    fireEvent.play(video);
    // 10 s behind the live point of a 10-second playlist: a follower may sit there.
    expect(video.currentTime).toBe(570);
    expect(atLive()).toBe(true);
  });
});

it("follows live by the session's own start position where the browser plays the stream itself", async () => {
  const supported = vi.spyOn(FakeHls, "isSupported").mockReturnValue(false);
  const canPlay = vi.spyOn(HTMLMediaElement.prototype, "canPlayType").mockReturnValue("maybe");
  vi.useFakeTimers();
  const { video } = show({ liveOffsetSeconds: 60 });
  await tick(10);
  Object.defineProperty(video, "readyState", { configurable: true, value: 4 });
  Object.defineProperty(video, "seekable", {
    configurable: true,
    value: { length: 1, start: () => 0, end: () => 600 },
  });
  // About a minute from the end is where this stream is played: not lost, and not hurried.
  video.currentTime = 535;
  await tick(3_000);
  expect([video.currentTime, video.playbackRate]).toEqual([535, 1]);
  supported.mockRestore();
  canPlay.mockRestore();
});
