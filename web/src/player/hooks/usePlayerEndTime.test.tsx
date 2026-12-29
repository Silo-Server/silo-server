import { renderHook } from "@testing-library/react";
import { afterEach, beforeEach, describe, expect, it, vi } from "vitest";
import { usePlayerEndTime } from "./usePlayerEndTime";

describe("usePlayerEndTime", () => {
  beforeEach(() => {
    vi.useFakeTimers();
    vi.setSystemTime(Date.parse("2026-01-02T18:30:00.000Z"));
  });
  afterEach(() => {
    vi.useRealTimers();
  });

  it("says when playback finishes, in the zone it is given", () => {
    // Forty-six minutes are left of an hour.
    const inTokyo = renderHook(() => usePlayerEndTime(840, 3600, 1, true, "Asia/Tokyo"));
    expect(inTokyo.result.current).toBe("Ends 4:16 AM");

    const inUtc = renderHook(() => usePlayerEndTime(840, 3600, 1, true, "UTC"));
    expect(inUtc.result.current).toBe("Ends 7:16 PM");
  });

  it("writes the zone's short name after the time when it is given one", () => {
    const labelled = renderHook(() => usePlayerEndTime(840, 3600, 1, true, "Asia/Tokyo", "JST"));
    expect(labelled.result.current).toBe("Ends 4:16 AM JST");
  });

  it("says nothing while the length is unknown or nothing is left", () => {
    expect(renderHook(() => usePlayerEndTime(10, 0, 1, true, "UTC")).result.current).toBeNull();
    expect(renderHook(() => usePlayerEndTime(60, 60, 1, true, "UTC")).result.current).toBeNull();
  });
});
