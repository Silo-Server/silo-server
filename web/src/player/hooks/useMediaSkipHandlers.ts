import { useEffect, useRef } from "react";

type MediaActions = Partial<Record<MediaSessionAction, () => void>>;

/** Installs the media key handlers and returns what removes them again. */
function installMediaActions(actions: MediaActions): (() => void) | undefined {
  if (typeof navigator === "undefined" || !navigator.mediaSession) return;
  const session = navigator.mediaSession;
  const installed: MediaSessionAction[] = [];
  for (const [name, handler] of Object.entries(actions)) {
    const action = name as MediaSessionAction;
    try {
      session.setActionHandler(action, handler);
      installed.push(action);
    } catch {
      // A browser can expose MediaSession without implementing this action.
    }
  }
  return () => {
    for (const action of installed) session.setActionHandler(action, null);
  };
}

/**
 * Own only relative-seek actions; leave absolute seeks and play/pause untouched.
 *
 * Handlers are read through refs so callers can pass fresh closures each
 * render without the OS-facing registration being torn down and re-installed
 * on every time update.
 */
export function useMediaSkipHandlers(enabled: boolean, back: () => void, forward: () => void) {
  const backRef = useRef(back);
  const forwardRef = useRef(forward);
  useEffect(() => {
    backRef.current = back;
    forwardRef.current = forward;
  });
  useEffect(() => {
    if (!enabled) return;
    // The profile preference wins over an OS-provided default seekOffset.
    return installMediaActions({
      seekbackward: () => backRef.current(),
      seekforward: () => forwardRef.current(),
    });
  }, [enabled]);
}

const ignore = () => {};
const INERT_ACTIONS: MediaActions = {
  play: ignore,
  pause: ignore,
  stop: ignore,
  seekto: ignore,
  previoustrack: ignore,
  nexttrack: ignore,
};

/**
 * Takes the transport media keys and does nothing with them, for a viewer who
 * must not pause or move playback. Without a handler the browser would act on
 * the media element itself.
 */
export function useInertMediaKeys(enabled: boolean) {
  useEffect(() => {
    if (enabled) return installMediaActions(INERT_ACTIONS);
  }, [enabled]);
}
