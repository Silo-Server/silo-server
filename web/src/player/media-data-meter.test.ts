import { describe, expect, it } from "vitest";
import {
  MediaDataMeter,
  MIN_HEADROOM_CLEAN_PLAYED_MS,
  MIN_HEADROOM_SEGMENT_BYTES,
  MIN_HEADROOM_SEGMENTS,
} from "./media-data-meter";

describe("MediaDataMeter headroom", () => {
  it("omits headroom until clean_played_ms reaches 2 minutes and 8 qualifying segments finish", () => {
    const meter = new MediaDataMeter(0);
    for (let i = 0; i < MIN_HEADROOM_SEGMENTS; i++) {
      const start = i * 200;
      meter.completedSegment(375_000, start, start + 30);
    }
    expect(meter.headroomKbps(2_000, MIN_HEADROOM_CLEAN_PLAYED_MS - 1)).toBeUndefined();
    // 8 x 375,000 bytes (low-rung 2s 1.5 Mbps HLS segments) in 240 ms union span =
    // 100,000 kbps raw -> 40,000 kbps at 0.4x conservative discount.
    expect(meter.headroomKbps(2_000, MIN_HEADROOM_CLEAN_PLAYED_MS)).toBe(40_000);
  });

  it("ignores segments smaller than 256 KiB and requires at least 8 qualifying segments", () => {
    const meter = new MediaDataMeter(0);
    for (let i = 0; i < 20; i++) {
      meter.completedSegment(MIN_HEADROOM_SEGMENT_BYTES - 1, i * 100, i * 100 + 20);
    }
    for (let i = 0; i < MIN_HEADROOM_SEGMENTS - 1; i++) {
      meter.completedSegment(MIN_HEADROOM_SEGMENT_BYTES, i * 100, i * 100 + 20);
    }
    expect(meter.headroomKbps(3_000, MIN_HEADROOM_CLEAN_PLAYED_MS)).toBeUndefined();
  });

  it("counts overlapping segment spans once and clamps denominator to 10 ms", () => {
    const meter = new MediaDataMeter(0);
    for (let i = 0; i < MIN_HEADROOM_SEGMENTS; i++) {
      // All 8 segments overlap inside [100, 104] (4 ms union, clamped to 10 ms).
      meter.completedSegment(262_144, 100, 104);
    }
    // 8 * 262,144 * 8 / 10 = 1,677,721 -> * 4 / 10 = 671,088 kbps.
    expect(meter.headroomKbps(200, MIN_HEADROOM_CLEAN_PLAYED_MS)).toBe(671_088);
  });

  it("uses post-stall sustained throughput when higher than the discounted segment floor", () => {
    const meter = new MediaDataMeter(0);
    // Sustained 2s transfer at 60,000 kbps (15,000,000 bytes / 2,000 ms).
    meter.received("long-req", 15_000_000, 0, 2_000);
    for (let i = 0; i < MIN_HEADROOM_SEGMENTS; i++) {
      const start = 3_000 + i * 200;
      meter.completedSegment(500_000, start, start + 50); // 80,000 raw -> 32,000 floor
    }
    expect(meter.headroomKbps(5_000, MIN_HEADROOM_CLEAN_PLAYED_MS)).toBe(60_000);
  });

  it("discards pre-stall segments and pre-stall bytes of ongoing striped requests on resetRecovery", () => {
    const meter = new MediaDataMeter(0);
    // Pre-stall fast striped request: 20 MB over [0, 2000] = 80,000 kbps.
    meter.received("striped", 20_000_000, 0, 2_000, [[0, 2_000]]);
    for (let i = 0; i < MIN_HEADROOM_SEGMENTS; i++) {
      meter.completedSegment(500_000, 2_500 + i * 100, 2_500 + i * 100 + 20);
    }
    // Stall ends at t = 5,000.
    meter.resetRecovery(5_000);
    // A segment that started before the stall cannot count as post-stall evidence.
    meter.completedSegment(500_000, 4_900, 5_100);
    expect(meter.headroomKbps(5_200, MIN_HEADROOM_CLEAN_PLAYED_MS)).toBeUndefined();

    // Same striped request resumes slowly post-stall: +2 MB over [6000, 8000] = 8,000 kbps.
    meter.received("striped", 22_000_000, 0, 8_000, [
      [0, 2_000],
      [6_000, 8_000],
    ]);
    // Full-plan sustained throughput still includes the entire plan: 22 MB / 4,000 ms = 44,000 kbps.
    expect(meter.throughputKbps(8_000)).toBe(44_000);
    // Post-stall headroom sees ONLY the post-stall +2 MB / 2,000 ms = 8,000 kbps.
    expect(meter.headroomKbps(8_000, MIN_HEADROOM_CLEAN_PLAYED_MS)).toBe(8_000);
  });

  it("re-anchors a crossing batched engine request to a post-reset checkpoint instead of inflating headroom", () => {
    const meter = new MediaDataMeter(0);
    // Last report before reset arrived at t = 4,800 with 10 MB.
    meter.received("engine-run", 10_000_000, 0, 4_800, [[0, 4_800]]);
    // Stall ends at t = 5,000; 2 MB arrived in [4,800, 4,990] inside the 250 ms batch window.
    meter.resetRecovery(5_000);
    // Crossing batched report arrives at t = 5,050 carrying those pre-reset bytes + 50 KB post-reset.
    meter.received("engine-run", 12_050_000, 0, 5_050, [[0, 5_050]]);
    expect(meter.headroomKbps(5_050, MIN_HEADROOM_CLEAN_PLAYED_MS)).toBeUndefined();

    // Subsequent post-reset progress: +2 MB over [5,050, 7,050] = 8,000 kbps (not inflated by the 2 MB pre-reset batch).
    meter.received("engine-run", 14_050_000, 0, 7_050, [[0, 7_050]]);
    expect(meter.headroomKbps(7_050, MIN_HEADROOM_CLEAN_PLAYED_MS)).toBe(8_000);
    // Full-plan throughput remains unchanged: 14,050,000 * 8 / 7,050 = 15,943 kbps.
    expect(meter.throughputKbps(7_050)).toBe(15_943);
  });
});
