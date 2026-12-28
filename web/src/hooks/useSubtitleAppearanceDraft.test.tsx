import { act, renderHook } from "@testing-library/react";
import { afterEach, beforeEach, expect, it, vi } from "vitest";
import type { SubtitleChange } from "@/hooks/queries/subtitleAppearance";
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

it("sends a reset of the whole device and one of the style made after it", async () => {
  const { result, requests, edit } = setup("device-3");
  const sent: string[] = [];
  const reset = (what: string) => async () => void sent.push(what);
  edit({ fontSize: "large" });
  act(() => result.current.clearAll(reset("device"), () => ({ fontSize: "small" })));
  act(() => result.current.clear(reset("style"), () => ({ fontSize: "small" })));
  expect(sent).toEqual([]);
  await act(async () => requests[0]!.settle());
  expect(sent).toEqual(["device", "style"]);
  expect(result.current.saving).toBe(false);
  expect(result.current.place).toEqual({});
});
