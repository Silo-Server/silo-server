import { useLayoutEffect, useSyncExternalStore } from "react";

/**
 * A page that wants the room the app sidebar takes: while it asks, the
 * sidebar is the narrow rail it is on an item's page, by the same mechanism.
 * The rail still opens over the page when the viewer points at it, so asking
 * never takes the sidebar away from someone who wants it.
 *
 * The item pages are known by their address; a page whose need depends on
 * what it shows (Live TV's Full Guide, not its On Now view) asks here.
 */
let asking = 0;
const listeners = new Set<() => void>();

function ask(): () => void {
  asking += 1;
  listeners.forEach((listener) => listener());
  let released = false;
  return () => {
    if (released) return;
    released = true;
    asking -= 1;
    listeners.forEach((listener) => listener());
  };
}

function subscribe(listener: () => void): () => void {
  listeners.add(listener);
  return () => void listeners.delete(listener);
}

/** Asks for the sidebar's room while `wanted`, and gives it back on leaving. */
export function useSidebarImmersion(wanted: boolean) {
  // Before paint: asked a frame late, the page would be drawn beside the wide
  // sidebar first and jump.
  useLayoutEffect(() => (wanted ? ask() : undefined), [wanted]);
}

/** Whether a page on screen is asking for the sidebar's room. */
export function useSidebarImmersionAsked(): boolean {
  return useSyncExternalStore(
    subscribe,
    () => asking > 0,
    () => false,
  );
}
