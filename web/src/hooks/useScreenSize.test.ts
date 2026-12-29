import { renderHook } from "@testing-library/react";
import { afterEach, expect, it, vi } from "vitest";
import { useScreenSize } from "./useScreenSize";

afterEach(() => vi.restoreAllMocks());

it.each([
  ["a phone held upright", [390, 844], [390, 760], [390, 844]],
  ["an iPhone on its side, which still reports it upright", [390, 844], [844, 340], [844, 390]],
  ["a window smaller than the screen", [1440, 900], [500, 800], [1440, 900]],
  ["a page zoomed out on an upright monitor", [1080, 1920], [2160, 3600], [1080, 1920]],
])("reads %s", (_which, reported, page, expected) => {
  vi.spyOn(window.screen, "width", "get").mockReturnValue(reported[0]!);
  vi.spyOn(window.screen, "height", "get").mockReturnValue(reported[1]!);
  vi.spyOn(window, "innerWidth", "get").mockReturnValue(page[0]!);
  vi.spyOn(window, "innerHeight", "get").mockReturnValue(page[1]!);
  const { width, height } = renderHook(() => useScreenSize()).result.current;
  expect([width, height]).toEqual(expected);
});
