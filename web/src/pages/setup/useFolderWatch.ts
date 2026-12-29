import { useQueries } from "@tanstack/react-query";
import { useEffect, useRef, useState } from "react";

import type { Library } from "@/api/types";
import type { V2Result } from "@/api/v2/request";
import { v2 } from "@/api/v2/request";
import { useLibraryRealtimeMonitoring } from "@/hooks/queries/admin/libraries";

import { folderWatchResult, type FolderWatchResult } from "./watchResult";

const TRY_MS = 60_000;
// The server's longest wait is 25 seconds; a shorter one ends well within a proxy's limit.
const WAIT_SECONDS = 20;
const SETTLE_MS = 4_000;

type Check = V2Result<"GET /api/v2/libraries/realtime-monitoring/check">;

function checkFolder(path: string, waitSeconds: number, signal: AbortSignal): Promise<Check> {
  return v2("GET /api/v2/libraries/realtime-monitoring/check", {
    query: { path, wait_seconds: waitSeconds },
    signal,
  });
}

/** Whether the server can watch each of `paths`, as one answer. */
export function useFolderWatch(paths: string[], enabled: boolean): FolderWatchResult {
  const checks = useQueries({
    queries: paths.map((path) => ({
      queryKey: ["setup", "folder-watch", path],
      queryFn: ({ signal }: { signal: AbortSignal }) => checkFolder(path, 0, signal),
      enabled,
      staleTime: 60_000,
      retry: 1,
    })),
  });
  return folderWatchResult(
    paths.map((path, index) => ({
      path,
      failed: checks[index]?.isError === true,
      check: checks[index]?.data,
    })),
  );
}

export type FolderTry =
  | { state: "idle" }
  | { state: "waiting" | "works" | "no_change" | "failed"; path: string };

/** Waits for a change someone makes in a folder, the only proof that watching works. */
export function useFolderTry() {
  const [attempt, setAttempt] = useState<FolderTry>({ state: "idle" });
  const running = useRef<AbortController>(null);
  useEffect(() => () => running.current?.abort(), []);

  function stop() {
    running.current?.abort();
    setAttempt({ state: "idle" });
  }

  async function start(path: string) {
    running.current?.abort();
    const controller = new AbortController();
    running.current = controller;
    setAttempt({ state: "waiting", path });
    const until = Date.now() + TRY_MS;
    let state: "works" | "no_change" | "failed" = "no_change";
    try {
      while (Date.now() < until) {
        const left = Math.ceil((until - Date.now()) / 1000);
        const check = await checkFolder(path, Math.min(WAIT_SECONDS, left), controller.signal);
        if (check.changed) state = "works";
        // One it can't watch answers at once.
        if (check.changed || check.state !== "monitoring") break;
      }
    } catch {
      state = "failed";
    }
    if (!controller.signal.aborted) setAttempt({ state, path });
  }

  return { attempt, start: (path: string) => void start(path), stop };
}

/** By library ID, whether the server is watching it; missing while that isn't settled. */
export function useWatchedLibraries(libraries: Library[]): Map<number, boolean> {
  const { data, refetch } = useLibraryRealtimeMonitoring();
  const watched = new Map<number, boolean>();
  let settling = false;
  for (const { id } of libraries) {
    const state = data?.libraries.find((entry) => entry.library_id === id)?.state;
    if (state === "monitoring") watched.set(id, true);
    else if (state === undefined || state === "starting" || state === "not_reporting") {
      settling = true;
    } else if (state !== "monitoring_off" && state !== "library_disabled") watched.set(id, false);
  }
  useEffect(() => {
    if (!settling) return;
    const timer = window.setInterval(() => void refetch(), SETTLE_MS);
    return () => window.clearInterval(timer);
  }, [settling, refetch]);
  return watched;
}
