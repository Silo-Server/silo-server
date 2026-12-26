import { adminAuthorityScope } from "@/api/v2/adminAuthority";
import { useAutosavedDraft } from "@/hooks/useAutosavedDraft";
import { SUBTITLE_PLACE_SAVE_DELAY_MS, subtitlePlaceChange } from "@/hooks/useSubtitlePlaceDraft";
import {
  parseSubtitleAppearance,
  storedSubtitleAppearance,
  type SubtitleAppearance,
} from "@/lib/subtitleAppearance";
import { subtitlePlaceOf } from "@/lib/subtitlePosition";

/**
 * Autosaved draft of one device's subtitle appearance. Keyed by the signed-in
 * session and the stored row `target` names, so reopening during a save
 * continues from it, but a later sign-in or another server never joins a save
 * the earlier one started. Steps of the position save once, when the text
 * rests or the editor closes. Every save is the stored object as it is with
 * the edited fields over it, so a font this app can't show survives.
 */
export function useSubtitleAppearanceDraft(
  stored: unknown,
  target: readonly (string | number | null | undefined)[],
) {
  const draft = useAutosavedDraft(
    storedSubtitleAppearance(stored),
    JSON.stringify([adminAuthorityScope(), "appearance", ...target]),
    { sendQueuedOnUnmount: true },
  );
  const value = parseSubtitleAppearance(draft.value);
  const edit = (
    patch: Partial<SubtitleAppearance>,
    save: (next: Partial<SubtitleAppearance>) => Promise<unknown>,
  ) => {
    if ("position" in patch) {
      const place = subtitlePlaceOf({ ...value, ...patch });
      // A preset that isn't the stored one is a reset still on its way. The step
      // carries it: were the reset refused, it would start from the old one again.
      const resetting = place.position !== parseSubtitleAppearance(stored).position;
      const change = resetting ? place : subtitlePlaceChange(place);
      draft.edit(change, save, SUBTITLE_PLACE_SAVE_DELAY_MS);
    } else {
      draft.edit(patch, save);
    }
  };
  return {
    ...draft,
    value,
    edit,
    reset: (stored: unknown) => draft.reset(storedSubtitleAppearance(stored)),
    clear: (request: () => Promise<unknown>, cleared: () => unknown) =>
      draft.clear(request, () => storedSubtitleAppearance(cleared())),
  };
}
