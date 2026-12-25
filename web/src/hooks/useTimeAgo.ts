import { useSyncExternalStore } from "react";

import { useAppLanguage } from "@/i18n";
import { timeAgo } from "@/lib/timeAgo";

// Often enough that a label is never far behind the minute it should show.
const CHECK_MS = 10_000;

const listeners = new Set<() => void>();
let timer: number | undefined;

// One timer for every label on the page, running only while one is shown.
function subscribe(listener: () => void): () => void {
  listeners.add(listener);
  timer ??= window.setInterval(() => listeners.forEach((notify) => notify()), CHECK_MS);
  return () => {
    listeners.delete(listener);
    if (listeners.size === 0) {
      window.clearInterval(timer);
      timer = undefined;
    }
  };
}

/** `timeAgo`, kept current while the component stays mounted. */
export function useTimeAgo(iso: string): string | null {
  useAppLanguage();
  return useSyncExternalStore(subscribe, () => timeAgo(iso));
}
