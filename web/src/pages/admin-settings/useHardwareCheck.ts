import { useHWAccelDetection, type HWAccelInfo } from "@/hooks/queries/admin/system";
import type { useSettingsForm } from "@/hooks/useSettingsForm";

/** The settings a hardware check runs with. */
const CHECKED_KEYS = ["playback.hw_accel", "playback.hw_device", "playback.ffmpeg_path"] as const;

/** How soon to ask again while the API server still runs with other settings. */
const RETRY_MS = 5_000;

/**
 * What the last hardware check says about the settings on screen. Only
 * "current" verifies them:
 *
 * - "draft": an edit the check has not seen, because the server checks what is saved
 * - "checking": no answer yet for the saved settings
 * - "current": the API server checked exactly the saved settings
 * - "node": a transcode node answered. It can use other settings, so this is
 *   only what that node has
 * - "unknown": hardware is off, or the settings or the check could not be read
 *
 * A pending restart does not matter here: the check, and playback in Silo's own
 * apps, use saved settings without one.
 */
export type HardwareCheckState = "draft" | "checking" | "current" | "node" | "unknown";

/**
 * The hardware check and what it is worth for this form. `detection.data`
 * stays readable in every state, for the device list it carries.
 */
export function useHardwareCheck(
  form: Pick<
    ReturnType<typeof useSettingsForm>,
    "getValue" | "getPersistedValue" | "isDirty" | "isLoading" | "loadError"
  >,
) {
  const enabled =
    !form.isLoading && !form.loadError && form.getValue("playback.hw_accel") !== "none";
  const checkedSaved = (answer: HWAccelInfo) =>
    CHECKED_KEYS.every((key) => answer.checked_settings?.[key] === form.getPersistedValue(key));

  const detection = useHWAccelDetection(
    enabled,
    (latest) => (latest.source === "local" && !checkedSaved(latest) ? RETRY_MS : false),
    CHECKED_KEYS.map((key) => form.getPersistedValue(key)),
  );

  let state: HardwareCheckState = "unknown";
  if (!enabled || detection.isError) state = "unknown";
  else if (detection.data?.source === "transcode_node") state = "node";
  else if (CHECKED_KEYS.some((key) => form.isDirty(key))) state = "draft";
  else if (detection.isSuccess && !detection.isPlaceholderData && checkedSaved(detection.data))
    state = "current";
  else state = "checking";
  return { detection, state };
}
