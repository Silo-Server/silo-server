import type { SectionItem } from "@/api/types";

export interface PickEdit {
  item: SectionItem;
  picked: boolean;
  saved: boolean;
}

// Preserve click order and the original card even when a saved pick
// disappears from the current ranking. Only the baseline changes.
export function reconcilePicks(
  edits: ReadonlyMap<string, PickEdit>,
  membership: ReadonlyMap<string, boolean>,
  skipped: readonly string[] = [],
) {
  const next = new Map(edits);
  // Skipping an uncertain addition abandons the edit. It makes no
  // assertion about whether the original write reached Favorites.
  for (const id of skipped) next.delete(id);
  for (const [id, saved] of membership) {
    const edit = next.get(id);
    if (edit) next.set(id, { ...edit, saved });
  }
  return next;
}
