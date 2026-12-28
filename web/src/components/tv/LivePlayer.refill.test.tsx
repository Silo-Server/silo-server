// @vitest-environment jsdom
import { cleanup, fireEvent, screen } from "@testing-library/react";
import { afterEach, beforeEach, expect, it, vi } from "vitest";

import { loaded, resetPlayerFakes, show, stream, tick } from "./LivePlayer.test-support";

vi.mock("sonner", () => ({ toast: vi.fn() }));
vi.mock("@/hooks/queries/subtitleAppearance", () => ({
  useSubtitleAppearanceSetting: () => ({ appearance: undefined }),
}));
vi.mock("hls.js", async () => ({ default: (await import("./LivePlayer.test-support")).FakeHls }));

beforeEach(resetPlayerFakes);
afterEach(() => {
  cleanup();
  vi.useRealTimers();
});

/** What is loaded: from the start of the playlist to `until`. */
function buffered(video: HTMLVideoElement, until: number) {
  Object.defineProperty(video, "buffered", {
    configurable: true,
    value: { length: 1, start: () => 0, end: () => until },
  });
}

/** A viewer at live whose picture plays at 594, with two seconds loaded. */
async function playing(over: Parameters<typeof show>[0] = {}) {
  vi.useFakeTimers({ shouldAdvanceTime: true });
  const onStalled = vi.fn();
  const view = show({ onStalled, ...over });
  await loaded();
  Object.defineProperty(view.video, "paused", { configurable: true, value: false });
  stream(view.video, 560, 600, 594);
  buffered(view.video, 596);
  fireEvent.playing(view.video);
  return { ...view, onStalled };
}

/** The picture runs dry, and video comes again after 400 ms. */
async function hiccup(video: HTMLVideoElement) {
  const ready = (value: number) =>
    Object.defineProperty(video, "readyState", { configurable: true, value });
  buffered(video, 594);
  ready(2);
  fireEvent.waiting(video);
  const rate = video.playbackRate;
  await tick(400);
  buffered(video, 596);
  ready(4);
  fireEvent.playing(video);
  await tick(200);
  return rate;
}

/** The same viewer, whose picture stopped for a moment a little earlier. */
async function playingAgain(over: Parameters<typeof show>[0] = {}) {
  const view = await playing(over);
  await hiccup(view.video);
  view.onStalled.mockClear();
  return view;
}

it("lets the browser go on by itself the first time, and counts it", async () => {
  const { video, onStalled } = await playing();
  expect(await hiccup(video)).toBe(1);
  expect(onStalled).toHaveBeenCalledWith(expect.objectContaining({ isNew: true }));
  expect(video.playbackRate).toBe(1);
});

it("holds a picture that ran dry again until five seconds are loaded, without a pause", async () => {
  const { video, onStalled, onPausedChange } = await playingAgain();
  buffered(video, 594);
  fireEvent.waiting(video);
  expect(video.playbackRate).toBe(0);

  // The first segment comes. The browser would go on with it.
  stream(video, 562, 602, 594);
  buffered(video, 596);
  fireEvent.playing(video);
  await tick(1_000);
  expect(video.playbackRate).toBe(0);

  stream(video, 565, 605, 594);
  buffered(video, 599);
  await tick(1_000);
  expect(video.playbackRate).toBeGreaterThan(0);
  const told = onStalled.mock.calls.map(([stalled]) => stalled as { ms: number; isNew: boolean });
  expect(told.filter((stalled) => stalled.isNew)).toHaveLength(1);
  expect(told.reduce((sum, stalled) => sum + stalled.ms, 0)).toBeGreaterThanOrEqual(1_000);
  expect(onPausedChange).not.toHaveBeenCalled();
});

it("lets it go after five seconds with less, and leaves it where it is", async () => {
  const { video } = await playingAgain();
  buffered(video, 594);
  fireEvent.waiting(video);
  buffered(video, 597);
  await tick(4_000);
  expect(video.playbackRate).toBe(0);
  await tick(1_500);
  expect(video.playbackRate).toBeGreaterThan(0);

  // Eighteen seconds from the end: without its cushion it would be hurried.
  stream(video, 572, 612, 594);
  buffered(video, 606);
  await tick(600);
  expect([video.currentTime, video.playbackRate]).not.toEqual([606, 1]);
  expect(video.currentTime).toBe(594);
});

it("goes as close to live as ever when the viewer presses Live, though it follows live already", async () => {
  const { video } = await playingAgain();
  buffered(video, 594);
  fireEvent.waiting(video);
  await tick(3_000);
  stream(video, 570, 610, 594);
  buffered(video, 610);
  await tick(600);
  // It plays on where it stopped, sixteen seconds from the end.
  expect(video.currentTime).toBe(594);
  fireEvent.click(screen.getByTestId("live-button"));
  expect(video.currentTime).toBe(604);
  await tick(600);
  expect(screen.getByTestId("live-button")).toHaveAttribute("aria-disabled", "true");
});

it("lets go for the viewer who asks for live where there is nowhere to move to", async () => {
  const { video } = await playingAgain();
  // Closer to the end than live is.
  stream(video, 560, 600, 599);
  buffered(video, 599);
  fireEvent.waiting(video);
  expect(video.playbackRate).toBe(0);
  fireEvent.keyDown(document.body, { key: "l" });
  expect(video.playbackRate).toBe(1);
});

it("does not keep the browser from getting over a hole", async () => {
  const { video } = await playingAgain();
  Object.defineProperty(video, "buffered", {
    configurable: true,
    value: { length: 2, start: (i: number) => [0, 594.15][i], end: (i: number) => [594, 596][i] },
  });
  Object.defineProperty(video, "readyState", { configurable: true, value: 2 });
  fireEvent.waiting(video);
  await tick(200);
  expect(video.playbackRate).toBe(1);
});

it("goes to live afresh once the channel no longer holds the picture, also during a stall", async () => {
  const { video } = await playing({ windowSeconds: 0 });
  Object.defineProperty(video, "readyState", { configurable: true, value: 2 });
  buffered(video, 594);
  fireEvent.waiting(video);
  // Eighteen seconds later than before, with the last second the channel holds.
  stream(video, 594, 618, 594);
  buffered(video, 618);
  await tick(600);
  expect(video.currentTime).toBe(594);

  stream(video, 604, 628, 594);
  await tick(600);
  expect(video.currentTime).toBe(622);

  buffered(video, 622);
  fireEvent.waiting(video);
  stream(video, 640, 664, 622);
  Object.defineProperty(video, "readyState", { configurable: true, value: 1 });
  await tick(600);
  expect(video.currentTime).toBe(658);
});

it("ends the hold when the viewer goes somewhere else", async () => {
  const { video, onStalled } = await playingAgain();
  buffered(video, 594);
  fireEvent.waiting(video);
  expect(video.playbackRate).toBe(0);
  fireEvent.seeking(video);
  expect(video.playbackRate).toBe(1);
  onStalled.mockClear();
  await tick(6_000);
  expect(onStalled).not.toHaveBeenCalled();
});

it("does not take a decoder that is set up anew for a stall", async () => {
  const { video, onStalled } = await playing();
  Object.defineProperty(video, "error", { configurable: true, value: { code: 3 } });
  fireEvent.error(video);
  buffered(video, 594);
  fireEvent.waiting(video);
  expect(video.playbackRate).not.toBe(0);
  await tick(6_000);
  expect(onStalled).not.toHaveBeenCalled();
});

it("does not take the start of a channel for a stall", async () => {
  const onStalled = vi.fn();
  const { video } = show({ onStalled, cover: <p>cover</p> });
  await loaded();
  stream(video, 560, 600, 594);
  buffered(video, 594);
  fireEvent.waiting(video);
  expect(video.playbackRate).toBe(1);
});
