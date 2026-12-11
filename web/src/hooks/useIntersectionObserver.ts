import { useCallback, useRef } from "react";

interface UseIntersectionObserverOptions {
  onIntersect: () => void;
  enabled: boolean;
  /** The scrolling element to watch against; the browser viewport when unset. */
  root?: Element | null;
  rootMargin?: string;
  threshold?: number;
}

export function useIntersectionObserver({
  onIntersect,
  enabled,
  root = null,
  rootMargin = "600px",
  threshold = 0,
}: UseIntersectionObserverOptions) {
  const callbackRef = useRef(onIntersect);
  callbackRef.current = onIntersect;
  const observerRef = useRef<IntersectionObserver | null>(null);

  const sentinelRef = useCallback(
    (node: HTMLDivElement | null) => {
      // Disconnect any previous observer
      if (observerRef.current) {
        observerRef.current.disconnect();
        observerRef.current = null;
      }

      // Environments without the API (server rendering, jsdom) get no
      // observer; callers keep an explicit control for that case.
      if (!node || !enabled || typeof IntersectionObserver === "undefined") return;

      observerRef.current = new IntersectionObserver(
        (entries) => {
          if (entries[0]?.isIntersecting) {
            callbackRef.current();
          }
        },
        { root, rootMargin, threshold },
      );

      observerRef.current.observe(node);
    },
    [enabled, root, rootMargin, threshold],
  );

  return sentinelRef;
}
