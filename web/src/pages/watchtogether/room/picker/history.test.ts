import { act, renderHook, waitFor } from "@testing-library/react";
import { setAccessToken, setProfileId } from "@/api/client";
import { usePickerDismissals } from "./usePickerDismissals";

import { expect, it, vi } from "vitest";
import type { PickerEntry } from "@/api/v2/watchTogetherPicker";
import type { SectionItem } from "@/api/types";
import { personalPicks } from "./history";

it("keeps a distinct solo position, respects private dismissals and removes only identical picks", () => {
  const card = (id: string, position_seconds: number) =>
    ({ content_id: id, type: "episode", position_seconds }) as SectionItem;
  const current = card("e4", 1122);
  const shared = [{ item: current, members: [], resume_position_seconds: 1122 }] as PickerEntry[];
  const next = card("e5", 0);
  const solo = card("e4", 467);
  expect(personalPicks([current, next, next, card("e6", 650)], shared, ["e6"])).toEqual([next]);
  expect(personalPicks([solo, next], shared, [])).toEqual([solo, next]);
});

it("keeps a dismissal pending through a failed read and restores the right Undo after reconnect", async () => {
  setAccessToken("login");
  setProfileId("profile");
  const item = { type: "hide_personal" as const, content_id: "solo", key: "solo" };
  const write = vi.fn<() => Promise<boolean | null>>().mockResolvedValue(null);
  const rows = {
    members: [],
    continue_together: [],
    watchlist_union: [],
    hidden_personal: ["solo"],
  };
  const read = vi
    .fn()
    .mockResolvedValueOnce({ isSuccess: false })
    .mockResolvedValue({ isSuccess: true, data: rows });
  const view = renderHook((online: boolean) => usePickerDismissals(write, online, read), {
    initialProps: true,
  });
  try {
    await act(() => view.result.current.dismiss(item, true));
    await waitFor(() => expect(view.result.current.failed).toBe(true));
    expect(view.result.current.dismissals).toEqual([]);
    expect(view.result.current.saving).toBe(true);
    view.rerender(false);
    view.rerender(true);
    await waitFor(() => expect(view.result.current.dismissals).toEqual([item]));
    write.mockResolvedValueOnce(false);
    await act(() => view.result.current.dismiss(item, false));
    expect(view.result.current.dismissals).toEqual([item]);
    read.mockResolvedValueOnce({ isSuccess: true, data: { ...rows, hidden_personal: [] } });
    await act(() => view.result.current.dismiss(item, false));
    await waitFor(() => expect(view.result.current.dismissals).toEqual([]));
  } finally {
    view.unmount();
    localStorage.clear();
    sessionStorage.clear();
  }
});
