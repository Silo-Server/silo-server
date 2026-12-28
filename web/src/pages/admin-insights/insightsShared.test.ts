import { describe, expect, it } from "vitest";
import { buildProblemTimeline } from "./problemTimeline";
import {
  buildActivityBucketGrid,
  formatShortTimestamp,
  formatShortTimestampInTz,
} from "./insightsHelpers";

describe("buildActivityBucketGrid & formatActivityBucketLabel", () => {
  it("zero-fills daily buckets in a non-UTC timezone across DST without skipping or duplicating days", () => {
    // 2026-11-01 00:00 EDT (04:00Z) through 2026-11-04 00:00 EST (05:00Z) spans the Nov 1 DST fallback.
    expect(
      buildActivityBucketGrid(
        "2026-11-01T04:00:00Z",
        "2026-11-04T05:00:00Z",
        "America/New_York",
        "day",
      ),
    ).toEqual(["2026-11-01", "2026-11-02", "2026-11-03"]);
  });
});

it("keeps quiet local days across DST and counts attempts separately from sessions", () => {
  const { buckets } = buildProblemTimeline(
    {
      from: "2026-03-28T23:00:00Z",
      to: "2026-03-31T22:00:00Z",
      tz: "Europe/Copenhagen",
      timeline: [
        {
          date: "2026-03-31",
          failed_starts: 3,
          heavy_buffering: 0,
          ended_before_picture: 1,
          fault: 0,
          not_supported: 1,
          policy: 8,
        },
      ],
    },
    ["fault", "not_supported", "policy"],
  );
  expect(buckets.map((b) => b.segments)).toEqual([
    [0, 0, 0],
    [0, 0, 0],
    [0, 1, 8],
  ]);
});

it("shows a time on the clock of the chosen time zone, whatever the browser's is", () => {
  const instant = "2026-12-25T01:00:00Z";
  const clock = (day: number, hour: number) =>
    formatShortTimestamp(new Date(2026, 11, day, hour).toISOString());
  expect(formatShortTimestampInTz(instant, "America/Los_Angeles")).toBe(clock(24, 17));
  expect(formatShortTimestampInTz(instant, "Asia/Tokyo")).toBe(clock(25, 10));
  // 02:30 does not exist that day where the browser's clock skips it.
  expect(formatShortTimestampInTz("2026-03-08T02:30:00Z", "UTC")).toMatch(/2:30/);
});
