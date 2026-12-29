import { useHWAccelDetection } from "@/hooks/queries/admin/system";
import type { useSettingsForm } from "@/hooks/useSettingsForm";

/** The settings a hardware check runs with. */
const CHECKED_KEYS = ["playback.hw_accel", "playback.hw_device", "playback.ffmpeg_path"] as const;

/**
 * A server reloads right after a save, so an answer about other settings is
 * asked again soon, a few times. An older server never names what it checked,
 * and one that cannot read or load the saved settings may not for a long time.
 */
const RETRY_MS = 5_000;
const MAX_UNMATCHED = 3;

/**
 * What the last hardware check says about the settings on screen. Only
 * "current" verifies them:
 *
 * - "draft": an edit the check has not seen, because the server checks what is saved
 * - "checking": no answer yet for the saved settings
 * - "current": the API server checked exactly the saved settings
 * - "node": a transcode node answered. It can use other settings, so this is
 *   only what that node has
 * - "unknown": hardware is off, the settings or the check could not be read, or
 *   the server did not confirm which settings it checked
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
  const detection = useHWAccelDetection(
    enabled,
    ({ source, unmatched = 0 }, failed) =>
      source === "local" && !failed && unmatched > 0 && unmatched < MAX_UNMATCHED
        ? RETRY_MS
        : false,
    Object.fromEntries(CHECKED_KEYS.map((key) => [key, form.getPersistedValue(key)])),
  );

  let state: HardwareCheckState = "unknown";
  if (!enabled || detection.isError) state = "unknown";
  else if (detection.data?.source === "transcode_node") state = "node";
  else if (CHECKED_KEYS.some((key) => form.isDirty(key))) state = "draft";
  else if (!detection.data || detection.isPlaceholderData) state = "checking";
  else if (!detection.data.unmatched) state = "current";
  else if (detection.data.unmatched < MAX_UNMATCHED) state = "checking";
  return { detection, state };
}
