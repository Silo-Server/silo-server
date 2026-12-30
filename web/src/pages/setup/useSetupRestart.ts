import { useRef, useState } from "react";
import { toast } from "sonner";

import type { AdminServerStatus } from "@/api/types";
import { V2ProblemError, V2TransportError, v2ErrorText } from "@/api/v2/request";
import { fetchAdminServerStatus, useAdminServerStatus } from "@/hooks/queries/admin/settings";
import { useRequestServerRestart } from "@/hooks/queries/admin/serverRestart";
import { useMounted } from "@/hooks/useMounted";
import { useT } from "@/i18n";

const POLL_MS = 1_000;
// Once the restart looks stuck, poll gently: each status read runs health probes.
const SLOW_POLL_MS = 5_000;
// Shutdown drains streams, then startup migrates and opens storage; past a
// minute, nothing is bringing the process back.
const SLOW_AFTER_MS = 60_000;

/**
 * Whether `now` comes from a process that has read the saved settings. Another
 * node of a cluster can answer too, so when the change is known to be waiting,
 * the process has to have started after it was saved.
 */
function startedSince(before: AdminServerStatus, now: AdminServerStatus): boolean {
  if (!before.restart_required_at) return now.started_at !== before.started_at;
  return Date.parse(now.started_at) > Date.parse(before.restart_required_at);
}

/** Restarts the server and waits for the new process, without leaving setup. */
export function useSetupRestart() {
  const t = useT();
  const status = useAdminServerStatus();
  const restartServer = useRequestServerRestart();
  const mounted = useMounted();
  const [phase, setPhase] = useState<"idle" | "restarting" | "slow">("idle");
  // Set at once, so a second click before the next render starts nothing.
  const attempt = useRef(false);
  const stopped = useRef(false);

  /** Resolves true once a new process answers, false when the wait ended without one. */
  async function restart(): Promise<boolean> {
    if (attempt.current) return false;
    attempt.current = true;
    stopped.current = false;
    setPhase("restarting");
    try {
      return await waitForRestart();
    } finally {
      attempt.current = false;
      if (mounted.current) setPhase("idle");
    }
  }

  async function waitForRestart(): Promise<boolean> {
    let before: AdminServerStatus;
    try {
      before = await fetchAdminServerStatus();
    } catch {
      void status.refetch();
      return false;
    }
    if (!mounted.current) return false;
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
      if (!mounted.current) return false;
      if (stopped.current) {
        await status.refetch();
        return false;
      }
      if (refused) {
        toast.error(v2ErrorText(refused, t("web.admin.common.restartServer.failed")));
        return false;
      }
      try {
        const now = await fetchAdminServerStatus();
        if (startedSince(before, now)) {
          await status.refetch();
          return true;
        }
      } catch {
        // Expected while the old process stops and the new one starts.
      }
    }
    return false;
  }

  return {
    phase,
    restart,
    /** Ends the wait and reads the status again. */
    stopWaiting: () => {
      stopped.current = true;
    },
  };
}
