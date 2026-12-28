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

it("changes only the preset on a track that can't be moved, and shows it as the current one", () => {
  const save = vi.fn(async () => undefined);
  const { result, rerender } = renderHook(
    ({ canMove }) =>
      useSubtitleMove({
        position: "bottom",
        place: { positionY: 70 },
        canMove,
        save,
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
  expect(result.current.row).toMatchObject({ position: "bottom", place: {}, blocked: "track" });
  act(() => result.current.row!.pickPreset("top"));
  expect(save).toHaveBeenCalledWith({ position: "top" }, null);
  // The presets stay on a server that can't store a place.
  rerender({ canMove: false });
  expect(result.current.row).toMatchObject({ canMove: false });
});
