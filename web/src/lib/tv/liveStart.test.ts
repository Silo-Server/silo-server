import { afterEach, describe, expect, it, vi } from "vitest";

import { LiveParts, LiveStart, longestSegment } from "./liveStart";

describe("the first frame of a channel that is given in parts", () => {
  it("stands until two seconds are loaded, or half a second went by", () => {
    const loaded = new LiveStart();
    expect(loaded.holds(0, 0)).toBe(false);
    loaded.shown(1_000);
    expect(loaded.holds(1_100, 0.4)).toBe(true);
    expect(loaded.holds(1_200, 2)).toBe(false);

    const slow = new LiveStart();
    slow.shown(1_000);
    expect(slow.holds(1_499, 0.4)).toBe(true);
    expect(slow.holds(1_500, 0.4)).toBe(false);
  });

  it("is held once, and again when the channel is set up anew", () => {
    const start = new LiveStart();
    start.shown(1_000);
    expect(start.holds(1_600, 0.4)).toBe(false);
    start.shown(2_000);
    expect(start.holds(2_100, 0.1)).toBe(false);
    start.again();
    expect(start.holds(3_000, 0)).toBe(false);
    start.shown(3_100);
    expect(start.holds(3_200, 0.4)).toBe(true);
    expect(start.holds(3_600, 0.4)).toBe(false);
  });
});

describe("a server that is near enough for parts", () => {
  afterEach(() => {
    vi.unstubAllGlobals();
    vi.resetModules();
  });
  const answer = (ms: number) => ({
    name: "https://tv.example.test/api/v2/tv/channels",
    requestStart: 1_000,
    responseStart: 1_000 + ms,
    // One from the browser's cache.
    transferSize: ms === 0 ? 0 : 900,
  });
  /** The page's own file came quickly. What the server answers from now on is told to what it returns. */
  const answered = async (...waits: number[]) => {
    const pending: unknown[] = [
      { ...answer(4), name: "https://tv.example.test/assets/index.js" },
      ...waits.map(answer),
    ];
    vi.stubGlobal(
      "PerformanceObserver",
      class {
        observe() {}
        takeRecords() {
          return pending.splice(0);
        }
      },
    );
    vi.resetModules();
    const { isServerNear } = await import("./liveStart");
    return { isServerNear, answers: (ms: number) => pending.push(answer(ms)) };
  };

  it("answered one of the last requests quickly, whatever the page came from", async () => {
    expect((await answered(900, 40, 300)).isServerNear()).toBe(true);
    expect((await answered(900, 0, 210, 240)).isServerNear()).toBe(false);
  });

  it("is taken to be, before anything was asked of it", async () => {
    expect((await answered()).isServerNear()).toBe(true);
    expect((await answered(0)).isServerNear()).toBe(true);
  });

  it("goes by the newest answers, however long the page has been open", async () => {
    const { isServerNear, answers } = await answered(40);
    for (let i = 0; i < 300; i++) answers(240);
    expect(isServerNear()).toBe(false);
    answers(30);
    expect(isServerNear()).toBe(true);
  });
});

describe("the longest segment a player reckons with", () => {
  const piece = { duration: 0.25, relurl: "part_000001_00.ts" };
  const whole = (duration: number) => ({ duration, relurl: "seg_000002.ts" });

  it("is what a playlist of whole segments says", () => {
    expect(longestSegment({ targetduration: 4, fragments: [whole(3.2)] })).toBe(4);
    // One that is held names the most there could be too.
    const held = { targetduration: 6, canBlockReload: true };
    expect(longestSegment({ ...held, fragments: [whole(1), whole(2.96)] })).toBe(3);
  });

  it("is what a playlist with parts has, not the most it could have", () => {
    const list = { targetduration: 6, partTarget: 0.5 };
    expect(longestSegment({ ...list, fragments: [piece] })).toBe(2);
    expect(longestSegment({ ...list, fragments: [whole(2), whole(3.92), whole(2)] })).toBe(4);
    // One that begins with what was too short for a part is as whole as the rest.
    const led = { duration: 2.12, relurl: "part_000003.ts" };
    expect(longestSegment({ ...list, fragments: [whole(2), led, led, led] })).toBe(3);
    // Still written: the first, listed in pieces, and a later one.
    expect(longestSegment({ ...list, fragments: Array(17).fill(piece) })).toBe(5);
    expect(
      longestSegment({ ...list, fragments: [whole(2)], fragmentHint: { duration: 4.75 } }),
    ).toBe(5);
  });
});

describe("loading a channel by its parts", () => {
  /** A picture at 100 with `ahead` seconds loaded, a third of a second from the end of the channel. */
  const near = (ahead: number, segment = 2) => ({ at: 100, ahead, end: 100.3 + ahead, segment });

  it("ends once a whole segment can be waited for, however long those are", () => {
    for (const [segment, enough] of [
      [2, 5],
      [6, 8],
    ] as const) {
      const parts = new LiveParts();
      expect(parts.needed(true, 0, near(enough - 0.1, segment))).toBe(true);
      expect(parts.needed(true, 500, near(enough, segment))).toBe(false);
      // Until the next one is there, nothing is added to what is loaded.
      expect(parts.needed(false, 1_000, near(2, segment))).toBe(false);
      expect(parts.needed(false, 1_500, near(1.4, segment))).toBe(true);
    }
  });

  it("goes on while it catches up with what a channel sent at once", () => {
    const parts = new LiveParts();
    // Nine seconds at first, and each second half a second less.
    for (let ms = 0; ms < 17_000; ms += 500) {
      const ahead = Math.min(0.4 + ms / 5_000, 4);
      const loaded = { at: 100, ahead, end: 100 + ahead + 9 - ms / 2_000, segment: 2 };
      expect(parts.needed(true, 60_000 + ms, loaded)).toBe(true);
    }
  });

  it("goes on while the channel still sends at once what it has, faster than it is loaded", () => {
    const parts = new LiveParts();
    // Two seconds at first, and eight more within three. Twice as fast as it plays is fast enough.
    for (let ms = 0; ms <= 4_000; ms += 500) {
      const at = Math.max(0, ms - 500) / 1_000;
      const end = 2 + ms / 1_000 + Math.min(8, ms / 375);
      const loaded = Math.min(end, 0.5 + ms / 500);
      expect(parts.needed(true, ms, { at, ahead: loaded - at, end, segment: 6 })).toBe(true);
    }
  });

  it("is given up when it doesn't catch up, or nothing is loaded at all", () => {
    for (const perSecond of [0, 0.9]) {
      const parts = new LiveParts();
      // The page's clock has run for a while, and a running channel has more than is loaded at first.
      const loaded = (ms: number) => ({
        at: 0,
        ahead: (perSecond * ms) / 1_000,
        end: 1.2 + ms / 1_000,
        segment: 2,
      });
      expect(parts.needed(true, 60_000, loaded(0))).toBe(true);
      expect(parts.needed(true, 62_500, loaded(2_500))).toBe(true);
      expect(parts.needed(true, 63_000, loaded(3_000))).toBe(false);
      expect(parts.needed(false, 65_000, near(0.1))).toBe(false);
      // Until the channel is set up anew: what the player had is gone, and it starts afresh.
      parts.again();
      expect(parts.needed(false, 70_000, near(0.1))).toBe(true);
      expect(parts.needed(true, 70_500, loaded(0))).toBe(true);
      expect(parts.needed(true, 73_000, loaded(2_500))).toBe(true);
    }
  });

  it("does not last for ever where little gets ahead", () => {
    const parts = new LiveParts();
    for (let ms = 0; ms < 300_000; ms += 500) expect(parts.needed(true, ms, near(1))).toBe(true);
    expect(parts.needed(true, 300_000, near(1))).toBe(false);
    expect(parts.needed(false, 300_500, near(0.4))).toBe(false);
  });

  it("waits for a channel that stands still itself", () => {
    const parts = new LiveParts();
    for (let ms = 0; ms < 20_000; ms += 500) expect(parts.needed(true, ms, near(0.4))).toBe(true);
  });
});
