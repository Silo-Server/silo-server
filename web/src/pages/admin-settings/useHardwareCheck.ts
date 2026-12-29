import { useEffect } from "react";
import { skipToken, useQuery, useQueryClient } from "@tanstack/react-query";
import { useHWAccelDetection, type HWAccelInfo } from "@/hooks/queries/admin/system";
import { adminKeys } from "@/hooks/queries/keys";
import type { useSettingsForm } from "@/hooks/useSettingsForm";

/** The settings a hardware check runs with. */
const CHECKED_KEYS = ["playback.hw_accel", "playback.hw_device", "playback.ffmpeg_path"];

/**
 * How long after a save an answer can still describe the settings before it.
 * The API server reloads as soon as the save commits. A transcode node asks
 * for its settings every 30 seconds.
 */
const RELOAD_MS: Record<HWAccelInfo["source"], number> = { local: 2_000, transcode_node: 35_000 };

interface SeenSettings {
  savedKey: string;
  changedAt: number;
}
const SEEN_KEY = [...adminKeys.hwAccel(), "saved-settings"];

/**
 * How the last hardware check relates to the settings on screen. Only
 * "current" lets it speak for them:
 *
 * - "draft": an edit the check has not seen, because the server checks what is saved
 * - "checking": no answer yet that must be about the saved settings
 * - "unknown": hardware is off, the check failed, or a transcode node with its
 *   own settings answered for another backend than the chosen one
 *
 * A pending restart does not matter here: the check, and playback in Silo's own
 * apps, use saved settings without one.
 */
export type HardwareCheckState = "draft" | "checking" | "current" | "unknown";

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
  const enabled = form.getValue("playback.hw_accel") !== "none" && !form.isLoading;
  const saved = CHECKED_KEYS.map((key) => form.getPersistedValue(key));
  const savedKey = form.isLoading ? null : JSON.stringify(saved);

  // When the saved settings last changed; 0 for the first ones seen. In the
  // query cache with the answers, so leaving the page does not forget it.
  const queryClient = useQueryClient();
  const { data: seen } = useQuery<SeenSettings>({ queryKey: SEEN_KEY, queryFn: skipToken });
  useEffect(() => {
    if (savedKey === null) return;
    queryClient.setQueryData<SeenSettings>(SEEN_KEY, (last) =>
      last?.savedKey === savedKey ? last : { savedKey, changedAt: last ? Date.now() : 0 },
    );
  }, [queryClient, savedKey]);
  const reloadedBy = (source: HWAccelInfo["source"]) =>
    seen?.changedAt ? seen.changedAt + RELOAD_MS[source] : 0;

  const detection = useHWAccelDetection(
    enabled,
    (latest, { dataUpdatedAt, status }) => {
      const due = reloadedBy(latest.source);
      if (status === "error" || dataUpdatedAt >= due) return false;
      return Math.max(due - Date.now(), 1_000);
    },
    saved,
  );

  // Auto accepts any backend. A check of a chosen one resolves to it, so
  // another one means the answer came from other settings.
  const chosen = form.getPersistedValue("playback.hw_accel") || "auto";

  let state: HardwareCheckState = "unknown";
  if (!enabled) state = "unknown";
  else if (CHECKED_KEYS.some((key) => form.isDirty(key))) state = "draft";
  else if (detection.isFetching || detection.isPlaceholderData || seen?.savedKey !== savedKey)
    state = "checking";
  else if (detection.isSuccess) {
    if (detection.dataUpdatedAt < reloadedBy(detection.data.source)) state = "checking";
    else if (chosen === "auto" || detection.data.resolved === chosen) state = "current";
  }
  return { detection, state };
}
