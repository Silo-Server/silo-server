import { describe, expect, it } from "vitest";

import {
  TEXT_SCALE_FACTOR_CSS,
  WATCH_STATUS_MAX_TEXT_FACTOR,
  resolveStaticWatchStatus,
  unstartedEpisodeCount,
  watchStatusCss,
  watchStatusMetrics,
} from "./overlayScale";

describe("watchStatusMetrics", () => {
  it("clamps handheld poster sizing and scales with text factor up to 1.35x", () => {
    expect(watchStatusMetrics(116, 174, "poster", 1)).toEqual({
      checkDiameter: 16,
      countHeight: 20,
      fontSize: 11,
      inset: 5,
    });
    expect(watchStatusMetrics(185, 277.5, "poster", 1)).toEqual({
      checkDiameter: 20,
      countHeight: 24,
      fontSize: 13,
      inset: 8,
    });
    expect(watchStatusMetrics(260, 390, "poster", 1)).toEqual({
      checkDiameter: 20,
      countHeight: 24,
      fontSize: 13,
      inset: 9,
    });

    // Smaller-than-default text never shrinks; huge text caps at 1.35x.
    expect(watchStatusMetrics(185, 277.5, "poster", 0.8)).toEqual(
      watchStatusMetrics(185, 277.5, "poster", 1),
    );
    expect(watchStatusMetrics(116, 174, "poster", 2.0)).toEqual({
      checkDiameter: 16 * WATCH_STATUS_MAX_TEXT_FACTOR,
      countHeight: 20 * WATCH_STATUS_MAX_TEXT_FACTOR,
      fontSize: 11 * WATCH_STATUS_MAX_TEXT_FACTOR,
      inset: 5 * WATCH_STATUS_MAX_TEXT_FACTOR,
    });
  });

  it("sizes wide checks from still height rather than width", () => {
    expect(watchStatusMetrics(240, 135, "wide", 1).checkDiameter).toBe(18);
    expect(watchStatusMetrics(280, 158, "wide", 1).checkDiameter).toBe(20);
    expect(watchStatusMetrics(400, 225, "wide", 1).checkDiameter).toBe(24);
  });

  it("emits bounded container-query CSS for poster and wide variants", () => {
    const poster = watchStatusCss("poster", "container");
    expect(poster.checkDiameter).toBe(`calc(clamp(16px, 11cqi, 20px) * ${TEXT_SCALE_FACTOR_CSS})`);
    expect(poster.countHeight).toBe(`calc(clamp(20px, 14cqi, 24px) * ${TEXT_SCALE_FACTOR_CSS})`);
    expect(poster.fontSize).toBe(`calc(clamp(11px, 8.5cqi, 13px) * ${TEXT_SCALE_FACTOR_CSS})`);
    expect(poster.inset).toBe(`calc(clamp(5px, 4.5cqmin, 9px) * ${TEXT_SCALE_FACTOR_CSS})`);

    const wide = watchStatusCss("wide", "container");
    expect(wide.checkDiameter).toBe(`calc(clamp(18px, 12.5cqh, 24px) * ${TEXT_SCALE_FACTOR_CSS})`);
  });
});

describe("wide card watch-status resolution", () => {
  it("shows watched checks on wide cards and suppresses episode counts", () => {
    expect(resolveStaticWatchStatus({ played: true }, "wide")).toEqual({ kind: "played" });
    expect(
      resolveStaticWatchStatus({ played: false, watched_count: 3, unplayed_count: 7 }, "wide"),
    ).toBeNull();
    expect(
      unstartedEpisodeCount({ played: false, watched_count: 0, unplayed_count: 10 }, "wide"),
    ).toBeNull();
  });

  it("keeps started remaining and unstarted counts on posters", () => {
    expect(
      resolveStaticWatchStatus({ played: false, watched_count: 3, unplayed_count: 7 }, "poster"),
    ).toEqual({ kind: "remaining", count: 7 });
    expect(
      unstartedEpisodeCount({ played: false, watched_count: 0, unplayed_count: 10 }, "poster"),
    ).toBe(10);
  });
});
