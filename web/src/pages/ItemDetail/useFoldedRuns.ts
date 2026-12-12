import { useEffect, useRef, useState } from "react";

/**
 * Which folded runs of missing cards are open, and which card takes focus
 * next because the one that had it is gone: a run's leading Fold card when it
 * unfolds, the run's card when it folds back. A change of resetKey folds every
 * run again.
 */
export function useFoldedRuns(resetKey?: string) {
  const [unfolded, setUnfolded] = useState<ReadonlySet<string>>(() => new Set());
  const [refocus, setRefocus] = useState<string | null>(null);
  const [stateKey, setStateKey] = useState(resetKey);
  if (stateKey !== resetKey) {
    setStateKey(resetKey);
    setUnfolded(new Set());
    setRefocus(null);
  }
  const setFolded = (key: string, open: boolean) => {
    setRefocus(open ? `${key}:start` : key);
    setUnfolded((prev) => {
      const next = new Set(prev);
      if (open) next.add(key);
      else next.delete(key);
      return next;
    });
  };
  return { isUnfolded: (key: string) => unfolded.has(key), setFolded, refocus };
}

/** A ref that takes focus when its element mounts with focusOnMount set. */
export function useFocusOnMount<T extends HTMLElement>(focusOnMount: boolean) {
  const ref = useRef<T>(null);
  useEffect(() => {
    if (focusOnMount) ref.current?.focus();
  }, [focusOnMount]);
  return ref;
}
