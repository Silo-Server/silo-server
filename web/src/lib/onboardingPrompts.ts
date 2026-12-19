import { useEffect, useSyncExternalStore } from "react";

/**
 * One onboarding prompt per visit (page load): the introduction sheet, the
 * "Finish setting up" Home card or a tip. The first that asks keeps the slot
 * for the rest of the visit, so two never stack and a dismissed one is not
 * followed by another. A sheet the person opens from Settings is not a
 * prompt and doesn't use the slot.
 */
let holder: string | null = null;
const listeners = new Set<() => void>();

function subscribe(listener: () => void) {
  listeners.add(listener);
  return () => {
    listeners.delete(listener);
  };
}

const currentHolder = () => holder;

/** Claims the visit's prompt slot for `id`; true when `id` holds it. */
export function claimVisitPrompt(id: string): boolean {
  if (holder === null) {
    holder = id;
    for (const listener of listeners) listener();
  }
  return holder === id;
}

/** Whether `id` may show now: it is wanted and holds the visit's slot. */
export function useVisitPrompt(id: string, wanted: boolean): boolean {
  const current = useSyncExternalStore(subscribe, currentHolder, currentHolder);
  useEffect(() => {
    if (wanted) claimVisitPrompt(id);
  }, [id, wanted]);
  return wanted && current === id;
}

/** Tests start each case as a new visit. */
export function resetVisitPromptsForTest(): void {
  holder = null;
}
