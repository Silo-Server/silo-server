// @vitest-environment node

import { describe, expect, it } from "vitest";
import {
  addRoomClockSample,
  roomClockOffsetMs,
  roomClockSample,
  type RoomClockSample,
} from "./roomClock";

describe("roomClockSample", () => {
  it("excludes server processing time from the round trip", () => {
    // Server clock 1 s ahead, 40 ms each way, 20 ms spent on the server.
    expect(roomClockSample(0, 1_040, 1_060, 100)).toEqual({ rttMs: 80, offsetMs: 1_000 });
  });

  it("drops round trips that are negative or longer than five seconds", () => {
    expect(roomClockSample(1_000, 2_000, 2_500, 1_200)).toBeNull();
    expect(roomClockSample(1_000, 2_000, 2_003, 1_000)).toBeNull();
    expect(roomClockSample(0, 0, 0, 5_001)).toBeNull();
    expect(roomClockSample(0, 0, 0, 5_000)).toEqual({ rttMs: 5_000, offsetMs: -2_500 });
    expect(roomClockSample(Number.NaN, 0, 0, 10)).toBeNull();
  });
});

describe("roomClockOffsetMs", () => {
  const sample = (rttMs: number, offsetMs: number): RoomClockSample => ({ rttMs, offsetMs });

  it("uses the minimum-RTT sample, not the latest", () => {
    let samples: RoomClockSample[] = [];
    expect(roomClockOffsetMs(samples)).toBeNull();
    samples = addRoomClockSample(samples, sample(300, 900));
    samples = addRoomClockSample(samples, sample(40, 1_000));
    samples = addRoomClockSample(samples, sample(600, 1_250));
    expect(roomClockOffsetMs(samples)).toBe(1_000);
  });

  it("starts over when a sample shows the clock stepped", () => {
    let samples = addRoomClockSample([], sample(20, 1_000));
    samples = addRoomClockSample(samples, sample(300, 1_150));
    // Within both half round trips plus slack: the same clock.
    expect(roomClockOffsetMs(samples)).toBe(1_000);
    expect(samples).toHaveLength(2);
    // 40 ms round trips cannot both be right 200 ms apart: the clock moved,
    // and the slower new sample still wins over the stale fast one.
    samples = addRoomClockSample(samples, sample(40, 1_200));
    expect(samples).toEqual([sample(40, 1_200)]);
    expect(roomClockOffsetMs(samples)).toBe(1_200);
  });
});
