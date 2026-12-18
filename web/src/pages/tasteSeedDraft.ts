import type { SectionItem } from "@/api/types";

export interface PickEdit {
  item: SectionItem;
  picked: boolean;
  saved: boolean;
  locked?: boolean;
}

// Preserve click order and the original card even when a saved pick
// disappears from the current ranking. Only the baseline changes.
export function reconcilePicks(
  edits: ReadonlyMap<string, PickEdit>,
  membership: ReadonlyMap<string, boolean>,
  interrupted: readonly string[] = [],
) {
  const next = new Map(edits);
  // A membership read cannot tell us whether a lost request has finished.
  // Permit a retry in the same direction only for the rest of this draft.
  for (const id of interrupted) {
    const edit = next.get(id);
    if (edit) next.set(id, { ...edit, locked: true });
  }
  for (const [id, saved] of membership) {
    const edit = next.get(id);
    if (!edit) continue;
    if (!saved && !edit.picked && !edit.locked) next.delete(id);
    else next.set(id, { ...edit, saved });
  }
  return next;
}
