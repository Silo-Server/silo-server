import { act, renderHook } from "@testing-library/react";
import { afterEach, beforeEach, expect, it, vi } from "vitest";
import type { SubtitleChange } from "@/hooks/queries/subtitleAppearance";
import { UNMOVED } from "@/lib/subtitlePosition";
import { useSubtitleAppearanceDraft } from "./useSubtitleAppearanceDraft";

beforeEach(() => void vi.useFakeTimers());
afterEach(() => void vi.useRealTimers());

function setup(device: string) {
  const requests: { change: SubtitleChange; settle: (error?: Error) => void }[] = [];
  const save = vi.fn(
    (change: SubtitleChange) =>
      new Promise<void>((resolve, reject) =>
        requests.push({ change, settle: (error) => (error ? reject(error) : resolve()) }),
      ),
  );
  const { result } = renderHook(() =>
    useSubtitleAppearanceDraft({ style: { fontFamily: "Avenir Next" }, place: { positionY: 30 } }, [
      device,
    ]),
  );
  const edit = (patch: SubtitleChange) => act(() => result.current.edit(patch, save));
  const rest = () => act(() => vi.advanceTimersByTimeAsync(400));
  return { result, requests, edit, rest };
}

it("saves a place alone, and a style whole, with fonts this app can't show", async () => {
  const { requests, edit, rest } = setup("device-1");
  edit({ place: { positionY: 31 } });
  edit({ place: { positionY: 32 } });
  await rest();
  expect(requests.map((r) => r.change)).toEqual([{ place: { positionY: 32 } }]);
  await act(async () => requests[0]!.settle());
  edit({ position: "top", place: UNMOVED });
  expect(requests[1]!.change).toEqual({
    fontFamily: "Avenir Next",
    position: "top",
    place: UNMOVED,
  });
});

it("keeps the place, saved or not, when the style is reset", async () => {
  const { result, requests, edit, rest } = setup("device-2");
  const request = vi.fn(async () => undefined);
  edit({ fontSize: "large" });
  edit({ place: { positionY: 60 } });
  act(() => result.current.clear(request, () => ({ fontSize: "small" })));
  await act(async () => requests[0]!.settle());
  await rest();
  expect(request).toHaveBeenCalledTimes(1);
  expect(requests[1]!.change).toEqual({ place: { positionY: 60 } });
  await act(async () => requests[1]!.settle());
  expect(result.current.place).toEqual({ positionY: 60 });
  expect(result.current.value.fontSize).toBe("small");
});
