import { useContext, useEffect, useSyncExternalStore } from "react";
import { useAudiobookPlaybackController } from "@/pages/audiobooks/player/audiobookPlaybackContext";
import { WatchPlaybackControllerContext } from "@/playback/watchPlaybackContext";

/**
 * One onboarding prompt per visit (page load): the introduction sheet, the
 * "Finish setting up" Home card or a tip. The first that asks keeps the slot
 * for the rest of the visit, so two never stack and a dismissed one is not
 * followed by another. A sheet the person opens from Settings is not a
 * prompt and doesn't use the slot. No prompt claims the slot while a video or
 * audiobook is loaded, minimized to the background bar or not: a prompt must
 * never cover or interrupt playback.
 */
let holder: string | null = null;
/** Prompts answered or dismissed this visit; they stay away until a reload. */
const closed = new Set<string>();
/** Bumped on every change, so subscribers re-read. */
let version = 0;
const listeners = new Set<() => void>();

function notify() {
  version++;
  for (const listener of listeners) listener();
}

function subscribe(listener: () => void) {
  listeners.add(listener);
  return () => {
    listeners.delete(listener);
  };
}

const currentVersion = () => version;

/** Claims the visit's prompt slot for `id`; true when `id` holds it. */
export function claimVisitPrompt(id: string): boolean {
  if (holder === null) {
    holder = id;
    notify();
  }
  return holder === id;
}

/**
 * Closes `id` for the rest of the visit: it won't show again even if its
 * component remounts before the server records the dismissal (or after that
 * write failed), and the slot it held stays taken, so no other prompt
 * replaces it in the same visit.
 */
export function closeVisitPrompt(id: string): void {
  if (closed.has(id)) return;
  closed.add(id);
  notify();
}

/** Whether a video or audiobook is loaded, in the foreground or minimized. */
export function usePlaybackActive(): boolean {
  const watch = useContext(WatchPlaybackControllerContext);
  const audiobook = useAudiobookPlaybackController();
  return Boolean(watch?.state.request) || Boolean(audiobook?.activeRequest);
}

/**
 * Whether `id` may show now: it is wanted, nothing is playing, and it holds
 * the visit's slot.
 */
export function useVisitPrompt(id: string, wanted: boolean): boolean {
  useSyncExternalStore(subscribe, currentVersion, currentVersion);
  const playing = usePlaybackActive();
  const allowed = wanted && !playing && !closed.has(id);
  useEffect(() => {
    if (allowed) claimVisitPrompt(id);
  }, [id, allowed]);
  return allowed && holder === id;
}

/** Tests start each case as a new visit. */
export function resetVisitPromptsForTest(): void {
  holder = null;
  closed.clear();
  version++;
}
