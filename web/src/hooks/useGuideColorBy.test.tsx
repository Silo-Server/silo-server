// @vitest-environment jsdom
import { act, renderHook } from "@testing-library/react";
import { beforeEach, expect, it } from "vitest";

import { readGuideColorBy } from "@/lib/tv/guideView";

import { useGuideColorBy } from "./useGuideColorBy";

beforeEach(() => localStorage.clear());

it("tints the guide by type until a viewer chooses otherwise, which is kept for their profile", () => {
  const { result, unmount } = renderHook(() => useGuideColorBy("p1"));
  expect(result.current.colorBy).toBe("type");
  act(() => result.current.choose("channel"));
  expect(result.current.colorBy).toBe("channel");
  unmount();
  // On the next visit, from the first frame, and for that profile only.
  expect(renderHook(() => useGuideColorBy("p1")).result.current.colorBy).toBe("channel");
  expect(readGuideColorBy("p2")).toBeNull();
  expect(renderHook(() => useGuideColorBy("p2")).result.current.colorBy).toBe("type");
});
