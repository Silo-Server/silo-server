import { useSyncExternalStore } from "react";

function subscribe(listener: () => void) {
  window.addEventListener("resize", listener);
  return () => window.removeEventListener("resize", listener);
}

/** This screen's size in px held sideways, however it is held now: the way films play. */
export function useSidewaysScreenSize(): { width: number; height: number } {
  const width = useSyncExternalStore(subscribe, () => Math.max(screen.width, screen.height));
  const height = useSyncExternalStore(subscribe, () => Math.min(screen.width, screen.height));
  return { width, height };
}
