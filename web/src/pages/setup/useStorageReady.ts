import type { AdminServerStatus } from "@/api/types";
import { settingsRestartPending } from "@/hooks/admin/useSettingsHealth";
import { fetchAdminServerStatus, useAdminServerStatus } from "@/hooks/queries/admin/settings";

import { useSetupRestart } from "./useSetupRestart";

/** The settings that decide where a library's artwork goes; read at startup. */
const STORAGE_PREFIXES = ["s3.", "artwork."] as const;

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
  const status = useAdminServerStatus();
  const { phase, restart, stopWaiting } = useSetupRestart();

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
    /** The same for private files, which S3 would move too. */
    privateLocked: status.data?.artwork_storage?.private_locked === true,
    restart: () => void restart(),
    /** After this, Restart is offered again if it is still owed. */
    stopWaiting,
    retry: () => void status.refetch(),
  };
}
