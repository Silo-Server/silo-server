import { expect, it } from "vitest";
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
