import { renderHook } from "@testing-library/react";
import { describe, expect, it, vi } from "vitest";
import type { ItemDetail } from "@/api/types";
import { useDetailWatchedActions } from "./useDetailWatchedActions";

vi.mock("@/hooks/queries/items", () => ({
  useWatchedStateMutation: () => ({ mutate: vi.fn(), isPending: false }),
}));

function season(episodeCount: number): ItemDetail {
  return {
    content_id: "season-2",
    type: "season",
    title: "Season 2",
    episode_count: episodeCount,
    user_data: { played: false },
  } as unknown as ItemDetail;
}

describe("useDetailWatchedActions", () => {
  it("offers no watched action on a season the library has no episodes of", () => {
    const { result } = renderHook(() => useDetailWatchedActions(season(0)));
    expect(result.current.onToggleWatched).toBeUndefined();
  });

  it("offers the watched action on a season with library episodes", () => {
    const { result } = renderHook(() => useDetailWatchedActions(season(3)));
    expect(result.current.onToggleWatched).toBeTypeOf("function");
  });
});
