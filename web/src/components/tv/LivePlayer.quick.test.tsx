// @vitest-environment jsdom
import { cleanup, fireEvent } from "@testing-library/react";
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

/** What is loaded: from the start of the playlist to `until`, and from past a hole there to `last`. */
function buffered(video: HTMLVideoElement, until: number, last?: number) {
  const ranges = [[0, until], ...(last ? [[until + 0.12, last]] : [])];
  Object.defineProperty(video, "buffered", {
    configurable: true,
    value: {
      length: ranges.length,
      start: (i: number) => ranges[i]![0],
      end: (i: number) => ranges[i]![1],
    },
  });
}

/** A viewer whose picture is at 599, with half a second loaded and the channel at 600. */
async function playing(quick: boolean) {
  vi.useFakeTimers({ shouldAdvanceTime: true });
  const { video } = show({ quick });
  const player = await loaded();
  player.partTarget = quick ? 0.5 : 0;
  const atFirst = { ...player.config };
  Object.defineProperty(video, "paused", { configurable: true, value: false });
  player.emit("manifestParsed", { levels: [{ bitrate: 4_000_000 }] });
  stream(video, 560, 600, 599);
  buffered(video, 599.5);
  fireEvent.playing(video);
  await tick(600);
  return { video, player, atFirst };
}

it("goes by parts until it has enough for whole segments, and drops nothing of what it played before that", async () => {
  const { video, player, atFirst } = await playing(true);
  // hls.js loses its place among the parts when it drops something meanwhile.
  expect(atFirst).toMatchObject({ lowLatencyMode: true, backBufferLength: Infinity });
  expect(player.config).toMatchObject({ lowLatencyMode: true, backBufferLength: Infinity });

  stream(video, 565, 605);
  buffered(video, 604.2);
  await tick(500);
  // A part may still be on its way.
  expect(player.config).toMatchObject({ lowLatencyMode: false, backBufferLength: Infinity });
  await tick(500);
  expect(player.config).toMatchObject({ lowLatencyMode: false, backBufferLength: 30 });

  buffered(video, 600);
  await tick(500);
  expect(player.config).toMatchObject({ lowLatencyMode: true, backBufferLength: Infinity });
});

it("does not take a hole in what is loaded for a connection that falls behind", async () => {
  const { video, player } = await playing(true);
  // The packager's next run begins a few pictures after the last one of the run before.
  stream(video, 560, 603, 599);
  buffered(video, 599.5, 602.8);
  await tick(4_500);
  expect(player.config.lowLatencyMode).toBe(true);

  stream(video, 565, 605);
  buffered(video, 599.5, 604.8);
  await tick(500);
  expect(player.config.lowLatencyMode).toBe(false);
  buffered(video, 599.5, 600);
  await tick(500);
  expect(player.config.lowLatencyMode).toBe(true);
});

it("plays a little slower until it can leave the parts, however much it began with", async () => {
  const { video, player } = await playing(true);
  stream(video, 560, 603, 599);
  buffered(video, 602.8);
  await tick(1_000);
  expect(player.config.lowLatencyMode).toBe(true);
  expect(video.playbackRate).toBe(0.95);

  stream(video, 563, 606, 600.5);
  buffered(video, 605.8);
  await tick(1_000);
  expect(player.config.lowLatencyMode).toBe(false);
});

it("lets the first frame stand for a moment, and again when the channel is set up anew", async () => {
  const { video, player } = await playing(true);
  expect(video.playbackRate).not.toBe(0);
  player.emit("error", { fatal: true, response: { code: 410 }, details: "levelLoadError" });
  expect(player.loads).toBe(2);
  buffered(video, 599.4);
  fireEvent.loadedData(video);
  expect(video.playbackRate).toBe(0);
  await tick(600);
  expect(video.playbackRate).toBeGreaterThan(0);
});

it("goes by whole segments when nothing comes of the parts, and leaves the picture where it is", async () => {
  const { video, player } = await playing(true);
  stream(video, 565, 605);
  await tick(4_500);
  expect(player.config.lowLatencyMode).toBe(false);
  expect(video.currentTime).toBe(599);

  // Nothing of the channel is in hand once it was set up anew: it begins on parts again.
  player.emit("error", { fatal: true, response: { code: 410 }, details: "levelLoadError" });
  expect(player.config.lowLatencyMode).toBe(true);
  stream(video, 560, 600, 594);
  buffered(video, 599.5);
  await tick(500);
  expect(player.config.lowLatencyMode).toBe(false);
  buffered(video, 595);
  await tick(500);
  expect(player.config.lowLatencyMode).toBe(true);
});

it("leaves a channel that is not given in parts as it was", async () => {
  const { player, atFirst } = await playing(false);
  expect(atFirst).toMatchObject({ lowLatencyMode: false, backBufferLength: 30 });
  expect(player.config).toMatchObject({ lowLatencyMode: false, backBufferLength: 30 });
});

it("goes by whole segments once the channel was set up anew without parts", async () => {
  const { video, player } = await playing(true);
  player.emit("error", { fatal: true, response: { code: 410 }, details: "levelLoadError" });
  player.partTarget = 0;
  player.emit("manifestParsed", { levels: [{ bitrate: 25_000_000 }] });
  stream(video, 560, 600, 594);
  // At once: parts, and all that was played kept, are nothing to hold on to now.
  expect(player.config).toMatchObject({ lowLatencyMode: false, backBufferLength: 10 });
  buffered(video, 595);
  fireEvent.loadedData(video);
  expect(video.playbackRate).not.toBe(0);
  await tick(1_000);
  expect(player.config).toMatchObject({ lowLatencyMode: false, backBufferLength: 10 });
});

it("goes by parts once the channel was set up anew with them", async () => {
  const { video, player } = await playing(false);
  player.emit("error", { fatal: true, response: { code: 410 }, details: "levelLoadError" });
  // Before its playlist is read, or the next one would only come when it is due.
  expect(player.config).toMatchObject({ lowLatencyMode: true, backBufferLength: Infinity });
  player.partTarget = 0.5;
  player.emit("manifestParsed", { levels: [{ bitrate: 4_000_000 }] });
  stream(video, 560, 600, 594);
  buffered(video, 594.4);
  fireEvent.loadedData(video);
  expect(video.playbackRate).toBe(0);
  await tick(1_000);
  expect(player.config).toMatchObject({ lowLatencyMode: true, backBufferLength: Infinity });
  expect(video.playbackRate).toBeGreaterThan(0);
});

it("counts the parts of a segment that was loaded whole, and of no other", async () => {
  const { player } = await playing(true);
  const parts = [12, 13].map((sn) => ({ fragment: { sn }, elementaryStreams: {} }));
  Object.assign(player.latestLevelDetails!, { partList: parts });
  const elementaryStreams = { video: { startPTS: 1, endPTS: 2 } };
  player.emit("fragParsed", { frag: { sn: 13, elementaryStreams: {} }, part: {} });
  player.emit("fragParsed", { frag: { sn: 12, elementaryStreams }, part: null });
  expect(parts.map((part) => part.elementaryStreams)).toEqual([elementaryStreams, {}]);
});
