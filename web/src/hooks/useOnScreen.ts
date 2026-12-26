import { useCallback, useEffect, useRef, useState } from "react";

/**
 * Which of a list's elements are on screen, by a key each one registers
 * under. `observe` is stable; call it from an effect and return what it
 * returns. `keys` is null where the browser cannot tell (no
 * IntersectionObserver): the caller then treats every element as on screen.
 */
export function useOnScreen(
  rootMargin = "200px",
  debounceMs = 0,
): {
  observe: (key: string, element: Element) => () => void;
  keys: ReadonlySet<string> | null;
} {
  const supported = typeof IntersectionObserver !== "undefined";
  const [keys, setKeys] = useState<ReadonlySet<string> | null>(() =>
    supported ? new Set() : null,
  );
  const liveKeysRef = useRef<Set<string>>(new Set());
  const timerRef = useRef<ReturnType<typeof setTimeout> | undefined>(undefined);
  const observerRef = useRef<IntersectionObserver | null>(null);
  const keyOfRef = useRef(new Map<Element, string>());

  const commit = useCallback(() => {
    clearTimeout(timerRef.current);
    timerRef.current = undefined;
    const live = liveKeysRef.current;
    setKeys((current) => {
      if (current !== null && current.size === live.size) {
        let same = true;
        for (const entryKey of live) {
          if (!current.has(entryKey)) {
            same = false;
            break;
          }
        }
        if (same) return current;
      }
      return new Set(live);
    });
  }, []);

  const scheduleCommit = useCallback(() => {
    if (debounceMs <= 0) {
      commit();
      return;
    }
    clearTimeout(timerRef.current);
    timerRef.current = setTimeout(commit, debounceMs);
  }, [commit, debounceMs]);

  useEffect(
    () => () => {
      clearTimeout(timerRef.current);
      timerRef.current = undefined;
      observerRef.current?.disconnect();
      observerRef.current = null;
    },
    [],
  );

  const observe = useCallback(
    (key: string, element: Element) => {
      if (!supported) return () => {};
      const keyOf = keyOfRef.current;
      observerRef.current ??= new IntersectionObserver(
        (entries) => {
          let changed = false;
          const live = liveKeysRef.current;
          for (const entry of entries) {
            const entryKey = keyOf.get(entry.target);
            if (entryKey === undefined) continue;
            if (entry.isIntersecting) {
              if (!live.has(entryKey)) {
                live.add(entryKey);
                changed = true;
              }
            } else if (live.delete(entryKey)) {
              changed = true;
            }
          }
          if (changed) scheduleCommit();
        },
        { rootMargin },
      );
      const observer = observerRef.current;
      keyOf.set(element, key);
      observer.observe(element);
      return () => {
        observer.unobserve(element);
        keyOf.delete(element);
        if (liveKeysRef.current.delete(key)) scheduleCommit();
      };
    },
    [rootMargin, scheduleCommit, supported],
  );

  return { observe, keys };
}
