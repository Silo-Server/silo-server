import { useState } from "react";

import { settingsRestartPending } from "@/hooks/admin/useSettingsHealth";
import { fetchAdminServerStatus, useAdminServerStatus } from "@/hooks/queries/admin/settings";
import { useRequestServerRestart } from "@/hooks/queries/admin/serverRestart";
import { useMounted } from "@/hooks/useMounted";

/** The settings that decide where a library's artwork goes; read at startup. */
const STORAGE_PREFIXES = ["s3.", "artwork."] as const;
const POLL_MS = 1_000;
// Once the restart looks stuck, poll gently: each status read runs health probes.
const SLOW_POLL_MS = 5_000;
// Shutdown drains streams, then startup migrates and opens storage; past a
// minute, nothing is bringing the process back.
const SLOW_AFTER_MS = 60_000;

export type StorageState = "loading" | "unknown" | "restart" | "restarting" | "slow" | "ready";

/**
 * Whether a library can be added now. The first stored file fixes where
 * artwork lives (#4418), so a saved storage change has to be in use first, and
 * a status the server couldn't read is never taken as permission.
 */
export function useStorageReady() {
  const status = useAdminServerStatus();
  const restartServer = useRequestServerRestart();
  const mounted = useMounted();
  const [phase, setPhase] = useState<"idle" | "restarting" | "slow">("idle");

  async function restart() {
    setPhase("restarting");
    let before: string | undefined;
    try {
      before = (await fetchAdminServerStatus()).started_at;
    } catch {
      setPhase("idle");
      void status.refetch();
      return;
    }
    const slowAt = Date.now() + SLOW_AFTER_MS;
    let slow = false;
    const markSlow = () => {
      slow = true;
      if (mounted.current) setPhase("slow");
    };
    // Not awaited: the new process answering is the real signal, and a
    // request that never answers must not hold it up.
    restartServer.mutateAsync({}).catch(markSlow);
    while (mounted.current) {
      await new Promise((resolve) => setTimeout(resolve, slow ? SLOW_POLL_MS : POLL_MS));
      try {
        const now = await fetchAdminServerStatus();
        if (now.started_at !== before) {
          await status.refetch();
          if (mounted.current) setPhase("idle");
          return;
        }
      } catch {
        // Expected while the old process stops and the new one starts.
      }
      if (!slow && Date.now() >= slowAt) markSlow();
    }
  }

  const artwork = status.data?.artwork_storage;
  let state: StorageState;
  if (phase !== "idle") state = phase;
  else if (status.isPending) state = "loading";
  else if (status.isError || artwork?.status_known !== true) state = "unknown";
  else if (settingsRestartPending(status.data, STORAGE_PREFIXES)) state = "restart";
  else state = "ready";

  return {
    state,
    backend: artwork?.backend,
    /** Files are stored already, so moving them is the storage page's job. */
    locked: artwork?.locked === true,
    restart: () => void restart(),
    retry: () => void status.refetch(),
  };
}
