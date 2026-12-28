import { useRef, useState } from "react";
import { toast } from "sonner";

import type { AdminServerStatus } from "@/api/types";
import { V2ProblemError, V2TransportError, v2ErrorText } from "@/api/v2/request";
import { settingsRestartPending } from "@/hooks/admin/useSettingsHealth";
import { fetchAdminServerStatus, useAdminServerStatus } from "@/hooks/queries/admin/settings";
import { useRequestServerRestart } from "@/hooks/queries/admin/serverRestart";
import { useMounted } from "@/hooks/useMounted";
import { useT } from "@/i18n";

/** The settings that decide where a library's artwork goes; read at startup. */
const STORAGE_PREFIXES = ["s3.", "artwork."] as const;
const POLL_MS = 1_000;
// Once the restart looks stuck, poll gently: each status read runs health probes.
const SLOW_POLL_MS = 5_000;
// Shutdown drains streams, then startup migrates and opens storage; past a
// minute, nothing is bringing the process back.
const SLOW_AFTER_MS = 60_000;

export type StorageState = "loading" | "unknown" | "restart" | "restarting" | "slow" | "ready";

function stateOf(status: AdminServerStatus): "unknown" | "restart" | "ready" {
  if (status.artwork_storage?.status_known !== true) return "unknown";
  return settingsRestartPending(status, STORAGE_PREFIXES) ? "restart" : "ready";
}

/**
 * Whether a library can be added now. The first stored file fixes where
 * artwork lives (#4418), so a saved storage change has to be in use first, and
 * a status the server couldn't read is never taken as permission.
 */
export function useStorageReady() {
  const t = useT();
  const status = useAdminServerStatus();
  const restartServer = useRequestServerRestart();
  const mounted = useMounted();
  const [phase, setPhase] = useState<"idle" | "restarting" | "slow">("idle");
  // Set at once, so a second click before the next render starts nothing.
  const attempt = useRef(false);
  const stopped = useRef(false);

  async function restart() {
    if (attempt.current) return;
    attempt.current = true;
    stopped.current = false;
    setPhase("restarting");
    try {
      await waitForRestart();
    } finally {
      attempt.current = false;
      if (mounted.current) setPhase("idle");
    }
  }

  /** Resolves once a new process answers, or the server refused to restart. */
  async function waitForRestart() {
    let before: string;
    try {
      before = (await fetchAdminServerStatus()).started_at;
    } catch {
      void status.refetch();
      return;
    }
    if (!mounted.current) return;
    const slowAt = Date.now() + SLOW_AFTER_MS;
    let refused: unknown;
    // Not awaited: the new process answering is the real signal, and a
    // request that never answers must not hold it up. One that fails without
    // an answer may still have been heard, so only an answer ends the wait.
    restartServer.mutateAsync({}).catch((err: unknown) => {
      // A proxy can refuse it too, with a page of its own.
      const answered = err instanceof V2ProblemError || err instanceof V2TransportError;
      if (answered && err.status >= 400 && err.status < 500) refused = err;
    });
    while (mounted.current) {
      const slow = Date.now() >= slowAt;
      if (slow) setPhase("slow");
      await new Promise((resolve) => setTimeout(resolve, slow ? SLOW_POLL_MS : POLL_MS));
      if (!mounted.current) return;
      if (stopped.current) {
        await status.refetch();
        return;
      }
      if (refused) {
        toast.error(v2ErrorText(refused, t("web.admin.common.restartServer.failed")));
        return;
      }
      try {
        const now = await fetchAdminServerStatus();
        if (now.started_at !== before) {
          await status.refetch();
          return;
        }
      } catch {
        // Expected while the old process stops and the new one starts.
      }
    }
  }

  /** Asks the server again, for a change another admin saved since the page read it. */
  async function stillReady(): Promise<boolean> {
    try {
      if (stateOf(await fetchAdminServerStatus()) === "ready") return true;
    } catch {
      // No answer is no permission either.
    }
    void status.refetch();
    return false;
  }

  let state: StorageState;
  if (phase !== "idle") state = phase;
  else if (status.isPending) state = "loading";
  else if (status.isError) state = "unknown";
  else state = stateOf(status.data);

  return {
    state,
    stillReady,
    backend: status.data?.artwork_storage?.backend,
    /** Files are stored already, so moving them is the storage page's job. */
    locked: status.data?.artwork_storage?.locked === true,
    restart: () => void restart(),
    /** Ends the wait and reads the status again, which offers Restart if it is still owed. */
    stopWaiting: () => {
      stopped.current = true;
    },
    retry: () => void status.refetch(),
  };
}
