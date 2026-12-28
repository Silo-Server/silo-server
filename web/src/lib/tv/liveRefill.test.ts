import { describe, expect, it } from "vitest";

import { LiveRefill } from "./liveRefill";

const WINDOW = 300;

/** A picture that stopped for a second at 0 and went on. */
function stoppedBefore() {
  const refill = new LiveRefill();
  refill.stopped(0, WINDOW, 6);
  refill.stalled(1_000);
  refill.ended();
  return refill;
}

describe("a live picture that ran out of video", () => {
  it("goes on at once the first time, and is held when it stops again within five minutes", () => {
    const refill = stoppedBefore();
    refill.stopped(300_000, WINDOW, 6);
    expect(refill.holds(300_100, 0)).toBe(true);
    refill.stalled(301_000);
    refill.ended();
    refill.stopped(600_001, WINDOW, 6);
    expect(refill.holds(600_100, 0)).toBe(false);

    const fresh = new LiveRefill();
    fresh.stopped(1_000, WINDOW, 6);
    expect(fresh.holds(1_100, 0)).toBe(false);
    expect(fresh.stalled(2_000)).toEqual({ ms: 1_000, isNew: true });
  });

  it("does not take a stop too short to see for the first one", () => {
    const refill = new LiveRefill();
    refill.stopped(0, WINDOW, 6);
    refill.stalled(200);
    refill.ended();
    refill.stopped(10_000, WINDOW, 6);
    expect(refill.holds(10_100, 0)).toBe(false);
  });

  it("stands still until five seconds are loaded, and is not held again for the same stall", () => {
    const refill = stoppedBefore();
    refill.stopped(11_000, WINDOW, 6);
    expect(refill.holds(11_100, 0)).toBe(true);
    expect(refill.holds(12_000, 4.9)).toBe(true);
    expect(refill.holds(12_500, 5)).toBe(false);
    expect(refill.holds(12_600, 0.5)).toBe(false);
  });

  it("is let go after five seconds whatever has come, each time", () => {
    const refill = stoppedBefore();
    for (const at of [20_000, 40_000, 60_000]) {
      refill.stopped(at, WINDOW, 6);
      expect(refill.holds(at + 4_999, 4)).toBe(true);
      expect(refill.holds(at + 5_000, 0)).toBe(false);
      refill.ended();
    }
  });

  it("is let go at once in front of a hole, which a picture at speed 0 never gets over", () => {
    const refill = stoppedBefore();
    refill.stopped(10_000, WINDOW, 6);
    expect(refill.holds(10_100, 0, true)).toBe(false);
  });

  it("is not held where a hold would drop it out of a channel without rewind", () => {
    const refill = stoppedBefore();
    refill.stopped(10_000, 0, 14);
    expect(refill.holds(10_100, 1)).toBe(true);
    refill.ended();
    refill.stopped(20_000, 0, 14.5);
    expect(refill.holds(20_100, 1)).toBe(false);
    // It is a stall all the same.
    expect(refill.stalled(20_900)).toEqual({ ms: 900, isNew: true });
  });

  it("is counted while it lasts, once, and not when it is too short to see", () => {
    const refill = new LiveRefill();
    refill.stopped(1_000, WINDOW, 6);
    expect(refill.stalled(1_249)).toBeNull();
    expect(refill.stalled(2_000)).toEqual({ ms: 1_000, isNew: true });
    expect(refill.stalled(5_000)).toEqual({ ms: 3_000, isNew: false });
    refill.ended();
    expect(refill.stalled(9_000)).toBeNull();
    refill.stopped(20_000, WINDOW, 6);
    expect(refill.stalled(20_300)).toEqual({ ms: 300, isNew: true });
  });
});
