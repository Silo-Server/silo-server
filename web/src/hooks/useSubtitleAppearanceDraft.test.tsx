import { act, renderHook } from "@testing-library/react";
import { afterEach, beforeEach, expect, it, vi } from "vitest";
import type { SubtitleAppearance } from "@/lib/subtitleAppearance";
import { DEFAULT_SUBTITLE_PLACE } from "@/lib/subtitlePosition";
import { useSubtitleAppearanceDraft } from "./useSubtitleAppearanceDraft";

beforeEach(() => void vi.useFakeTimers());
afterEach(() => void vi.useRealTimers());

it("keeps the normal place under a sideways step made while its reset is refused", async () => {
  const saved: Partial<SubtitleAppearance>[] = [];
  let refuse = () => {};
  const save = vi.fn((next: Partial<SubtitleAppearance>) => {
    saved.push(next);
    return saved.length > 1
      ? Promise.resolve()
      : new Promise<void>((_, reject) => (refuse = () => reject(new Error("offline"))));
  });
  const { result } = renderHook(() => useSubtitleAppearanceDraft({ position: "top" }, ["device"]));
  act(() => result.current.edit(DEFAULT_SUBTITLE_PLACE, save));
  await act(() => vi.advanceTimersByTimeAsync(400));
  act(() => result.current.edit({ ...DEFAULT_SUBTITLE_PLACE, positionX: 5 }, save));
  await act(async () => refuse());
  await act(() => vi.advanceTimersByTimeAsync(400));
  expect(saved[1]).toMatchObject({ position: "bottom", positionX: 5 });
});
