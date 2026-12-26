import { useEffect, useRef, useState } from "react";
import { useLocation, useNavigate } from "react-router";

/** Navigation state of a source or guide source just added: its page reads it at once. */
export const JUST_ADDED = { justAdded: true } as const;

/**
 * Whether the page was opened by adding what it shows. It is true for as long
 * as the page stays open, and said once: a reload or a way back is not an add.
 */
export function useJustAdded(): boolean {
  const { state } = useLocation();
  const navigate = useNavigate();
  const [added] = useState(
    () => typeof state === "object" && state !== null && "justAdded" in state,
  );
  const forget = useRef(() => navigate(".", { replace: true, state: null }));
  useEffect(() => {
    if (added) void forget.current();
  }, [added]);
  return added;
}

/** Runs `start` once, the first time `ready` is true. */
export function useStartOnce(ready: boolean, start: () => void) {
  const latest = useRef(start);
  useEffect(() => {
    latest.current = start;
  });
  const started = useRef(false);
  useEffect(() => {
    if (!ready || started.current) return;
    // In a task of its own: an effect that is undone at once starts nothing.
    const timer = setTimeout(() => {
      started.current = true;
      latest.current();
    }, 0);
    return () => clearTimeout(timer);
  }, [ready]);
}
