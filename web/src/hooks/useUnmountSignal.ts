import { useCallback, useEffect, useRef } from "react";

/** Gives requests a signal that aborts when the component goes away. */
export function useUnmountSignal(): () => AbortSignal | undefined {
  const lifetime = useRef<AbortController | null>(null);
  useEffect(() => {
    const controller = new AbortController();
    lifetime.current = controller;
    return () => controller.abort();
  }, []);
  return useCallback(() => lifetime.current?.signal, []);
}
