import { useAdminServerStatus } from "@/hooks/queries/admin/settings";
import { useHWAccelDetection } from "@/hooks/queries/admin/system";
import { settingsRestartPending } from "@/hooks/admin/useSettingsHealth";
import type { useSettingsForm } from "@/hooks/useSettingsForm";

/** The settings a hardware check runs with. */
const CHECKED_KEYS = ["playback.hw_accel", "playback.hw_device", "playback.ffmpeg_path"];

/**
 * How the last hardware check relates to the settings on screen. Only
 * "current" lets it speak for them:
 *
 * - "draft": an edit the check has not seen, because the server checks what is saved
 * - "restart": a saved change that part of the server does not use yet
 * - "checking": no answer yet for the settings in use
 * - "unknown": the check, or the restart state it depends on, could not be read
 */
export type HardwareCheckState = "draft" | "restart" | "checking" | "current" | "unknown";

/**
 * The hardware check and what it is worth for this form. `detection.data`
 * stays readable in every state, for the device list it carries.
 */
export function useHardwareCheck(
  form: Pick<
    ReturnType<typeof useSettingsForm>,
    "getValue" | "getPersistedValue" | "isDirty" | "isLoading"
  >,
) {
  const status = useAdminServerStatus();
  // A restarted server has a new start time, so an answer from before it is
  // never taken for one about the settings it started with.
  const detection = useHWAccelDetection(
    form.getValue("playback.hw_accel") !== "none" && !form.isLoading && !status.isLoading,
    undefined,
    [status.data?.started_at ?? "", ...CHECKED_KEYS.map((key) => form.getPersistedValue(key))],
  );

  let state: HardwareCheckState = "unknown";
  if (CHECKED_KEYS.some((key) => form.isDirty(key))) state = "draft";
  else if (settingsRestartPending(status.data, CHECKED_KEYS)) state = "restart";
  else if (status.isLoading || detection.isLoading || detection.isPlaceholderData)
    state = "checking";
  else if (status.data && detection.data) state = "current";
  return { detection, state };
}
