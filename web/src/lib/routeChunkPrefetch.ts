import type { QueryClient } from "@tanstack/react-query";
import { speculationAllowed } from "@/lib/intentPrefetch";

/**
 * Idle-time warm-up for the hottest lazy route chunks.
 *
 * Code-splitting the routes keeps the bootstrap bundle small, but it also puts
 * a network round trip in front of the first navigation to each route: the old
 * page stays frozen (or falls back to the app-level Suspense boundary) while
 * the chunk downloads. Warming the handful of routes practically every session
 * reaches keeps the split and removes that stall.
 *
 * Each idle callback starts one import, which can fetch many chunks in parallel.
 */
export type RouteChunkImport = () => Promise<unknown>;

/** Upper bound on how long a warm-up may sit waiting for an idle window. */
export const ROUTE_CHUNK_IDLE_TIMEOUT_MS = 2_000;

/**
 * Fetches each import in order, one per idle window. Returns a canceller that
 * stops the remaining warm-ups; imports already in flight are left alone since
 * their result lands in the module cache either way.
 */
export function prefetchHomeRoutes(
  imports: readonly RouteChunkImport[],
  client: QueryClient,
): () => void {
  if (!speculationAllowed()) return () => {};

  let cancelled = false;
  let cancelPending: (() => void) | null = null;

  const warmFrom = (index: number) => {
    const load = imports[index];
    if (cancelled || !load || !speculationAllowed()) return;
    cancelPending = scheduleWhenIdle(() => {
      cancelPending = null;
      // A lazy destination can keep Home mounted after the URL has changed.
      if (cancelled || window.location.pathname !== "/" || !speculationAllowed()) return;
      // On Now and the rest of a partial row load outside the main row queue.
      // Yield to reads that started since scheduling, then retry this import.
      if (client.isFetching() > 0) {
        const stop = client.getQueryCache().subscribe(({ type }) => {
          if (type !== "updated" && type !== "removed") return;
          if (client.isFetching() > 0) return;
          stop();
          warmFrom(index);
        });
        cancelPending = stop;
        return;
      }
      void load()
        .catch(() => {
          // A failed warm-up is not an error worth reporting: the route retries
          // the import on navigation, where React.lazy surfaces the failure to
          // the error boundary with the user actually waiting on it.
        })
        .finally(() => warmFrom(index + 1));
    });
  };

  warmFrom(0);

  return () => {
    cancelled = true;
    cancelPending?.();
    cancelPending = null;
  };
}

/** Runs `task` in the next idle window, or after the idle timeout at the latest. */
export function scheduleWhenIdle(task: () => void): () => void {
  if (typeof globalThis.requestIdleCallback === "function") {
    const handle = globalThis.requestIdleCallback(() => task(), {
      timeout: ROUTE_CHUNK_IDLE_TIMEOUT_MS,
    });
    return () => globalThis.cancelIdleCallback?.(handle);
  }
  const handle = globalThis.setTimeout(task, ROUTE_CHUNK_IDLE_TIMEOUT_MS);
  return () => globalThis.clearTimeout(handle);
}
