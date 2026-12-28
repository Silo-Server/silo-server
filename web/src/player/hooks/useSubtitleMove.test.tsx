import { act, renderHook } from "@testing-library/react";
import { expect, it, vi } from "vitest";
import { DEFAULT_SUBTITLE_APPEARANCE } from "@/lib/subtitleAppearance";
import { useSubtitleMove } from "./useSubtitleMove";

it("forgets where the last text was drawn on a track that can't be moved", () => {
  const { result, rerender } = renderHook(
    ({ fixedTrack }) =>
      useSubtitleMove({
        appearance: DEFAULT_SUBTITLE_APPEARANCE,
        canMove: true,
        save: vi.fn(),
        videoRef: { current: null },
        subtitlesOn: true,
        fixedTrack,
        captionsElsewhere: false,
        foreground: true,
        interrupted: false,
        moving: false,
        setMoving: vi.fn(),
        onDone: vi.fn(),
      }),
    { initialProps: { fixedTrack: false } },
  );
  act(() => result.current.setMeasured(93));
  expect(result.current.measured).toBe(93);
  rerender({ fixedTrack: true });
  expect(result.current.measured).toBeUndefined();
});
