import { adminAuthorityScope } from "@/api/v2/adminAuthority";
import { useAutosavedDraft } from "@/hooks/useAutosavedDraft";
import { parseSubtitleAppearance } from "@/lib/subtitleAppearance";

/**
 * Autosaved draft of one device's subtitle appearance. Keyed by the signed-in
 * session and the stored row `target` names, so reopening during a save
 * continues from it, but a later sign-in or another server never joins a save
 * the earlier one started. Steps of the position come faster than saves, so
 * closing the editor still sends the last one.
 */
export function useSubtitleAppearanceDraft(
  value: unknown,
  target: readonly (string | number | null | undefined)[],
) {
  return useAutosavedDraft(
    parseSubtitleAppearance(value),
    JSON.stringify([adminAuthorityScope(), "appearance", ...target]),
    { sendQueuedOnUnmount: true },
  );
}
