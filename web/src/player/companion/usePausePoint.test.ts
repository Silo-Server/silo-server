import { act, renderHook } from "@testing-library/react";
import { afterEach, beforeEach, expect, it, vi } from "vitest";

import { PAUSE_HOLD_MS, usePausePoint } from "./usePausePoint";

beforeEach(() => {
  vi.useFakeTimers();
});

afterEach(() => {
  vi.useRealTimers();
});

const hold = () => act(() => vi.advanceTimersByTimeAsync(PAUSE_HOLD_MS));

// The video pauses itself at the end. A seek back from there leaves it paused, with the end's pause
// number and report still the last ones.
it("takes no point from the end of the media, nor from a seek back that leaves the video paused", async () => {
  const playing: Parameters<typeof usePausePoint>[0] = {
    resetKey: "episode:1",
    paused: false,
    pauseId: 0,
    ended: false,
    receipt: null,
    seek: null,
    currentTime: 1298,
    inRoom: false,
    enabled: true,
  };
  const { result, rerender } = renderHook(usePausePoint, { initialProps: playing });
  const atEnd = { ...playing, paused: true, pauseId: 1, receipt: { pauseId: 1, position: 1298 } };

  // The pause and the end can reach the hook in one render.
  rerender({ ...atEnd, ended: true });
  await hold();
  expect(result.current, "at the end").toMatchObject({ point: null, holding: false });

  rerender(atEnd);
  await hold();
  expect(result.current, "after a seek back").toMatchObject({ point: null, holding: false });

  rerender({ ...playing, pauseId: 1 });
  rerender({ ...atEnd, pauseId: 2, receipt: { pauseId: 2, position: 603 } });
  await hold();
  expect(result.current, "a later pause").toMatchObject({ point: 603, holding: true });
});
