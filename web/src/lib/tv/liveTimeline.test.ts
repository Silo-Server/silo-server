import { describe, expect, it } from "vitest";

import {
  LeftPlace,
  LiveEdge,
  liveFollow,
  livePosition,
  liveTimelineView,
  steadyBehind,
} from "./liveTimeline";

/** A channel that publishes a 2-second segment every 2 seconds, its playlist read `late` ms after each. */
function run(edge: LiveEdge, seconds: number, late: (round: number) => number) {
  const readings: { behind: number; raw: number }[] = [];
  let list = { start: 0, end: 100, segment: 2 };
  edge.note(list, late(0));
  for (let ms = 0; ms < seconds * 1000; ms += 250) {
    const round = Math.floor(ms / 2000);
    const published = 100 + round * 2;
    if (ms - round * 2000 >= late(round) && list.end !== published) {
      list = { start: 0, end: published, segment: 2 };
      edge.note(list, ms);
    }
    // A picture playing steadily 90 s behind the channel.
    const at = 4 + ms / 1000;
    const now = livePosition(list, edge.end(ms), at, 1800);
    readings.push({ behind: now.liveNow - at, raw: now.live - at });
  }
  return readings;
}
const spread = (values: number[]) => Math.max(...values) - Math.min(...values);

describe("the live edge between loads of the playlist", () => {
  it("runs on with the clock, so a steady picture is a steady distance behind live", () => {
    const readings = run(new LiveEdge(), 120, () => 100);
    // Measured against the playlist as last read, the distance saws by a segment.
    expect(spread(readings.map((r) => r.raw))).toBeGreaterThan(1.5);
    expect(spread(readings.map((r) => r.behind))).toBeLessThan(0.3);
  });

  it("stays steady when the playlist is read sooner or later after each segment", () => {
    const readings = run(new LiveEdge(), 120, (round) => 100 + ((round * 370) % 900));
    expect(spread(readings.slice(40).map((r) => r.behind))).toBeLessThan(1);
  });

  it("stays steady while the reads slide later and later after each segment, as a player's do", () => {
    // Each read 150 ms later than the one before, until it wraps: every recent read is late by much the same.
    const readings = run(new LiveEdge(), 240, (round) => (round * 150) % 1900);
    expect(spread(readings.slice(40).map((r) => r.behind))).toBeLessThan(0.5);
  });

  it("does not run on past two segments when the channel's source has stalled", () => {
    const edge = new LiveEdge();
    edge.note({ start: 0, end: 100, segment: 2 }, 0);
    expect(edge.end(1_000)).toBe(101);
    expect(edge.end(60_000)).toBe(104);
  });

  it("starts over with a stream set up anew", () => {
    const edge = new LiveEdge();
    edge.note({ start: 0, end: 600, segment: 2 }, 0);
    edge.note({ start: 0, end: 4, segment: 2 }, 10_000);
    expect(edge.end(10_500)).toBe(4.5);
    edge.reset();
    expect(edge.end(11_000)).toBeNull();
  });
});

it("gives the place a viewer had gone back to once, and for their channel only", () => {
  const left = new LeftPlace();
  left.note("ch-a", 30);
  expect(left.take("ch-b")).toBeNull();
  left.note("ch-a", 30);
  expect(left.take("ch-a")).toBeCloseTo(30, 0);
  expect(left.take("ch-a")).toBeNull();
});

describe("what the live timeline shows", () => {
  const list = { start: 100, end: 600, segment: 2 };

  it("pins a viewer who follows live to the end, wherever in its few seconds the picture is", () => {
    for (const at of [588, 592, 594, 597.5]) {
      const view = liveTimelineView(livePosition(list, 601.3, at, 300), true, 300);
      expect(view).toMatchObject({ atLive: true, behind: 0, canForward: false, canBack: true });
    }
  });

  it("shows a viewer who is behind where they are in the window, which is the whole bar", () => {
    const view = liveTimelineView(livePosition(list, 600, 502, 300), false, 300);
    expect(view).toMatchObject({ atLive: false, behind: 92, span: 294, available: 294 });
    expect(view.canBack && view.canForward).toBe(true);
  });

  it("keeps the bar the size of the window while the playlist is still filling", () => {
    const young = { start: 0, end: 40, segment: 2 };
    const view = liveTimelineView(livePosition(young, 40, 20, 1800), false, 1800);
    expect(view).toMatchObject({ span: 1794, available: 32, behind: 14 });
  });

  it("has nothing to go back to at the window's start, and nothing to drag with a short window", () => {
    expect(liveTimelineView(livePosition(list, 600, 300, 300), false, 300).canBack).toBe(false);
    const short = liveTimelineView(livePosition(list, 600, 594, 24), true, 24);
    expect(short).toMatchObject({ seekable: false, canBack: false, canForward: false });
    expect(liveTimelineView(null, true, 0)).toMatchObject({ atLive: true, seekable: false });
  });

  it("holds the distance shown while the picture plays, and lets it grow while paused", () => {
    expect(steadyBehind(92, 92.8, true)).toBe(92);
    expect(steadyBehind(92, 91.4, true)).toBe(92);
    expect(steadyBehind(92, 95, true)).toBe(95);
    expect(steadyBehind(92, 92.5, false)).toBe(92.5);
    expect(steadyBehind(null, 12, true)).toBe(12);
  });
});

describe("how a viewer is kept at live, by segment length", () => {
  it("is what the player always did for 2-second segments", () => {
    expect(liveFollow(2)).toEqual({
      delay: 6,
      slowBelow: 3.5,
      slowUntil: 6.5,
      slowFloor: 1.5,
      fastAbove: 12,
      fastUntil: 8.5,
      lost: 20,
      tolerance: 6,
      tooFar: 10,
    });
    expect(liveFollow(0)).toEqual(liveFollow(2));
    expect(liveFollow(Number.NaN)).toEqual(liveFollow(2));
  });

  it("joins three target durations from the end, and gives each nudge more room than the playlist's steps", () => {
    for (const t of [3, 4, 6, 8, 10, 30]) {
      const band = liveFollow(t);
      expect(band.delay).toBe(3 * t);
      // Between loads a follower is from `delay - t` to `delay` from the end as last read.
      expect(band.delay - t).toBeGreaterThan(band.slowBelow);
      expect(band.fastAbove).toBeGreaterThan(band.delay + t);
      // The distance saws by a segment: a nudge that ends less than that
      // from where it began would end, and begin again, with every segment.
      expect(band.slowUntil - band.slowBelow).toBeGreaterThan(t);
      expect(band.fastAbove - band.fastUntil).toBeGreaterThan(t);
      // A speed-up ends before the live point, a slow-down before the speed-up's mark.
      expect(band.fastUntil).toBeGreaterThan(band.delay);
      expect(band.slowUntil).toBeLessThan(band.fastAbove);
      expect(band.lost).toBeGreaterThan(band.fastAbove);
      expect(band.tolerance).toBe(band.fastAbove - band.delay);
    }
    expect(liveFollow(4)).toMatchObject({
      delay: 12,
      slowBelow: 7.5,
      slowUntil: 12.5,
      fastAbove: 18,
      fastUntil: 12.5,
      lost: 24,
    });
    expect(liveFollow(6)).toMatchObject({
      delay: 18,
      slowBelow: 11.5,
      slowUntil: 18.5,
      fastAbove: 26,
      fastUntil: 18.5,
      lost: 34,
    });
    expect(liveFollow(10)).toMatchObject({
      delay: 30,
      slowBelow: 19.5,
      slowUntil: 30.5,
      fastAbove: 42,
      fastUntil: 30.5,
      lost: 54,
    });
  });

  it("does not take an absurd segment length at its word", () => {
    expect(liveFollow(3600)).toEqual(liveFollow(60));
  });

  it("puts the live point of a playlist where its segment length says", () => {
    const now = livePosition({ start: 300, end: 600, segment: 6 }, 603, 560, 1800);
    expect(now).toMatchObject({ live: 582, liveNow: 585, delay: 18 });
    expect(liveTimelineView(now, false, 1800)).toMatchObject({ behind: 25, span: 1782 });
  });
});
