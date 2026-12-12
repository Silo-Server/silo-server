import { describe, expect, it } from "vitest";

import { estimateLivePlaybackPosition, MAX_EXTRAPOLATION_SECONDS } from "./useLivePlaybackPosition";

const observedAt = "2026-01-02T03:04:05.000Z";
const observedMs = Date.parse(observedAt);

describe("estimateLivePlaybackPosition", () => {
  const playing = {
    position_seconds: 100,
    position_updated_at: observedAt,
    is_paused: false,
    file_duration: 3_600,
  };

  it.each([
    ["advances a playing session by the time since observation", playing, 12_500, 112.5],
    ["holds a paused session", { ...playing, is_paused: true }, 12_500, 100],
    [
      "holds a session with no observation time",
      { ...playing, position_updated_at: undefined },
      12_500,
      100,
    ],
    [
      "holds an unparseable observation time",
      { ...playing, position_updated_at: "nope" },
      12_500,
      100,
    ],
    ["does not run backwards when the browser clock is behind", playing, -5_000, 100],
    [
      "stops after the extrapolation cap",
      playing,
      (MAX_EXTRAPOLATION_SECONDS + 300) * 1_000,
      100 + MAX_EXTRAPOLATION_SECONDS,
    ],
    ["stops at the file's end", { ...playing, position_seconds: 3_590 }, 30_000, 3_600],
    ["runs without a known duration", { ...playing, file_duration: null }, 10_000, 110],
    [
      "never pulls a position already past the reported duration back",
      { ...playing, position_seconds: 3_700 },
      10_000,
      3_700,
    ],
  ])("%s", (_name, session, sinceObservedMs, expected) => {
    expect(estimateLivePlaybackPosition(session, observedMs + sinceObservedMs)).toBe(expected);
  });
});
