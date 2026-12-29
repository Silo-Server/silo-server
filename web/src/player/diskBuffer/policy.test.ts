import { describe, expect, it } from "vitest";
import { nextSegment, segmentsToEvict, type StoredSegment } from "./policy";

/** Ten-second segments of 10 bytes, named by their number. */
function segments(...numbers: number[]): Map<string, StoredSegment> {
  return new Map(
    numbers.map((n) => [String(n), { key: String(n), start: n * 10, end: n * 10 + 10, bytes: 10 }]),
  );
}

describe("disk buffer policy", () => {
  it("fills the first hole past the playhead", () => {
    const all = [...segments(0, 1, 2, 3, 4).values()];
    expect(nextSegment(all, segments(2, 4), 25, Infinity)?.key).toBe("3");
    expect(nextSegment(all, segments(2, 3), 25, 10)).toBeNull();
  });

  it("drops the oldest watched media but keeps its share", () => {
    // Playhead in 5; the limit of 80 keeps 20 bytes of the past.
    const stored = segments(0, 1, 2, 3, 4, 5, 6, 7);
    expect(segmentsToEvict(stored, 55, 80, 10, 80)).toEqual(["0"]);
    expect(segmentsToEvict(stored, 55, 80, 30, 80)).toEqual(["0", "1", "2"]);
    expect(segmentsToEvict(stored, 55, 80, 40, 80)).toBeNull();
  });

  it("gives up media farthest ahead for a hole nearer the playhead", () => {
    // After a seek back to the start, 1 is missing and 20-22 are stored.
    const stored = segments(0, 20, 21, 22);
    expect(segmentsToEvict(stored, 5, 10, 10, 40)).toEqual(["22"]);
    // Never the other way round: a far segment does not displace a nearer one.
    expect(segmentsToEvict(segments(0, 1, 2, 3), 5, 40, 10, 40)).toBeNull();
  });
});
