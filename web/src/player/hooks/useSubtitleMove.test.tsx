import { act, renderHook } from "@testing-library/react";
import { expect, it, vi } from "vitest";
import { drawnSubtitleAt } from "@/lib/subtitlePosition";
import { useSubtitleMove } from "./useSubtitleMove";

it("forgets where the last text was drawn on a track that can't be moved", () => {
  const { result, rerender } = renderHook(
    ({ fixedTrack }) =>
      useSubtitleMove({
        position: "bottom",
        place: {},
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
  const top = { height: 93, travels: true };
  act(() => result.current.setMeasured(top));
  expect(result.current.drawn).toEqual(top);
  rerender({ fixedTrack: true });
  expect(result.current.drawn).toEqual(drawnSubtitleAt("bottom"));
});

it("shows a track that can't be moved as such, at its preset", () => {
  const { result, rerender } = renderHook(
    ({ canMove }) =>
      useSubtitleMove({
        position: "bottom",
        place: { positionY: 70 },
        canMove,
        save: vi.fn(),
        videoRef: { current: null },
        subtitlesOn: true,
        fixedTrack: true,
        captionsElsewhere: false,
        foreground: true,
        interrupted: false,
        moving: false,
        setMoving: vi.fn(),
        onDone: vi.fn(),
      }),
    { initialProps: { canMove: true } },
  );
  expect(result.current.row).toMatchObject({
    position: "bottom",
    place: {},
    blocked: "track",
    fixedTrack: true,
  });
  // The row stays on a server that can't store a place.
  rerender({ canMove: false });
  expect(result.current.row).toMatchObject({ canMove: false });
});
