/**
 * Counts the access changes the events connection has reported; Ask forgets its question at each.
 * A store of its own and no cached query: it holds nothing from the server, and the player that
 * reads it also renders where no query client is provided.
 */
import { useSyncExternalStore } from "react";

let changes = 0;
const listeners = new Set<() => void>();

const count = () => changes;

function subscribe(onChange: () => void): () => void {
  listeners.add(onChange);
  return () => void listeners.delete(onChange);
}

/** The events connection alone reports one. */
export function noteAccessChange(): void {
  changes += 1;
  for (const listener of listeners) listener();
}

export function useAccessChanges(): number {
  return useSyncExternalStore(subscribe, count, count);
}
