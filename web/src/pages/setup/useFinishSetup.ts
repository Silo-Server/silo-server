import { useRef, useState } from "react";

import { v2ErrorText } from "@/api/v2/request";
import { settingsRestartPending } from "@/hooks/admin/useSettingsHealth";
import {
  fetchAdminServerStatus,
  useAdminServerStatus,
  useSaveSetupAnswers,
} from "@/hooks/queries/admin/settings";
import { useRestartKeys } from "@/hooks/useRestartKeys";
import type { useSettingsForm } from "@/hooks/useSettingsForm";
import { useT } from "@/i18n";

import { useSetupRestart } from "./useSetupRestart";

/** Whether any saved setting is waiting for a restart. */
const ANY_SETTING = [""] as const;

/**
 * Saves the staged choices and ends setup. Choices the server only reads at
 * startup need a restart in between, so the last page never opens on a server
 * that isn't using them yet.
 */
export function useFinishSetup(form: ReturnType<typeof useSettingsForm>) {
  const t = useT();
  const restartKeys = useRestartKeys();
  const { data: status } = useAdminServerStatus();
  const { phase, restart, stopWaiting } = useSetupRestart();
  const save = useSaveSetupAnswers();
  const [busy, setBusy] = useState(false);
  const [error, setError] = useState<{ message: string; reload: boolean } | null>(null);
  /** The choices are saved, but the server didn't restart. */
  const [held, setHeld] = useState(false);
  const skipWait = useRef(false);

  /** Whether saving `values` with the staged choices should end in a restart. */
  function needsRestart(values: Record<string, string>): boolean {
    return (
      form.dirtyKeys.some((key) => restartKeys.has(key)) ||
      Object.entries(values).some(
        ([key, value]) => restartKeys.has(key) && value !== form.getPersistedValue(key),
      ) ||
      // Saved earlier, such as storage chosen before "Add media later".
      settingsRestartPending(status, ANY_SETTING)
    );
  }

  /** Resolves true once setup has ended and the wizard can move on. */
  async function end(values: Record<string, string>, wait: boolean): Promise<boolean> {
    const staged = Object.fromEntries(form.dirtyKeys.map((key) => [key, form.getValue(key)]));
    const { restartRequired } = await save({ ...staged, ...values });
    skipWait.current = !wait;
    if (
      wait &&
      // Asked of the server: what this page knows may be missing or out of date.
      (restartRequired || settingsRestartPending(await fetchAdminServerStatus(), ANY_SETTING)) &&
      !(await restart()) &&
      !skipWait.current
    ) {
      setHeld(true);
      return false;
    }
    const { current } = await save({ "setup.completed": "true" });
    // Setup is over all the same: offer the read that failed, not the save.
    if (!current) setError({ message: t("web.setup.choices.loadFailed"), reload: true });
    return current;
  }

  async function finish(values: Record<string, string>, { wait = true } = {}) {
    setBusy(true);
    setError(null);
    setHeld(false);
    try {
      // The page stays locked once setup has ended.
      if (await end(values, wait)) return;
    } catch (err) {
      setError({ message: v2ErrorText(err, t("web.setup.choices.saveFailed")), reload: false });
    }
    setBusy(false);
  }

  return {
    busy,
    error,
    needsRestart,
    /** Without `wait`, a restart is still owed, and the admin pages keep saying so. */
    finish,
    restarting: held ? ("held" as const) : phase,
    /** Ends setup without waiting for the restart that is on its way. */
    stopWaiting: () => {
      skipWait.current = true;
      stopWaiting();
    },
    reload: () => {
      setError(null);
      void form.retryLoad();
    },
  };
}
