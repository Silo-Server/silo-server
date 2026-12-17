import type { PickerEntry } from "@/api/v2/watchTogetherPicker";
import type { SectionItem } from "@/api/types";

/** Match by episode and resume point. Someone can watch ahead alone. */
export function personalPicks(items: SectionItem[], shared: PickerEntry[], hidden: string[]) {
  const seen = new Set(hidden);
  const positions = new Map(
    shared.map((entry) => [entry.item.content_id, entry.resume_position_seconds ?? 0]),
  );
  return items.filter((item) => {
    if (
      (item.type !== "episode" && item.type !== "movie") ||
      seen.has(item.content_id) ||
      positions.get(item.content_id) === (item.position_seconds ?? 0)
    )
      return false;
    seen.add(item.content_id);
    return true;
  });
}
