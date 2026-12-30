import { adminAuthorityScope } from "@/api/v2/adminAuthority";
import { SubtitleStillMovedError, type SubtitleChange } from "@/hooks/queries/subtitleAppearance";
import { useAutosavedDraft } from "@/hooks/useAutosavedDraft";
import { SUBTITLE_PLACE_SAVE_DELAY_MS } from "@/hooks/useSubtitlePlaceDraft";
import { parseSubtitleAppearance, storedSubtitleAppearance } from "@/lib/subtitleAppearance";
import { parseSubtitlePlace, UNMOVED } from "@/lib/subtitlePosition";

const draftOf = (style: unknown, place: unknown): SubtitleChange => ({
  ...storedSubtitleAppearance(style),
  place: parseSubtitlePlace(place),
});

/**
 * Autosaved draft of one device's subtitle appearance and of where its text was
 * moved to. Keyed by the signed-in session and the stored row `target` names,
 * so reopening during a save continues from it, but a later sign-in or another
 * server never joins a save the earlier one started. Steps of the place save
 * once, when the text rests or the editor closes. A style saves as the stored
 * object with the edited fields over it, so a font this app can't show
 * survives. When only the style of a save was stored, later edits build on it.
 */
export function useSubtitleAppearanceDraft(
  stored: { style: unknown; place: unknown },
  target: readonly (string | number | null | undefined)[],
) {
  const draft = useAutosavedDraft(
    draftOf(stored.style, stored.place),
    JSON.stringify([adminAuthorityScope(), "appearance", ...target]),
    { sendQueuedOnUnmount: true },
  );
  return {
    ...draft,
    value: parseSubtitleAppearance(draft.value),
    place: draft.value.place ?? UNMOVED,
    /** `save` gets what to store: the whole style if any of it changed, and the place if that did. */
    edit: (patch: SubtitleChange, save: (change: SubtitleChange) => Promise<unknown>) =>
      draft.editPatch(
        patch,
        async (changed, next, confirmed) => {
          const { place, ...edited } = changed;
          const { place: _place, ...style } = next;
          try {
            await save({
              ...(Object.keys(edited).length > 0 ? style : {}),
              ...(place ? { place } : {}),
            });
          } catch (error) {
            if (!(error instanceof SubtitleStillMovedError)) throw error;
            const { stored } = error;
            return stored
              ? draftOf(stored.style, stored.place)
              : { ...next, place: confirmed.place };
          }
          return next;
        },
        Object.keys(patch).every((key) => key === "place") ? SUBTITLE_PLACE_SAVE_DELAY_MS : 0,
      ),
    reset: (style: unknown, place: unknown) => draft.reset(draftOf(style, place)),
    /** Clears the style's row. Where the text was moved to stays. */
    clear: (request: () => Promise<unknown>, cleared: () => unknown) =>
      draft.clear(request, ({ place }) => ({ ...storedSubtitleAppearance(cleared()), place }), {
        keep: "place",
      }),
    /** Clears the style's row and the place's, along with every edit not sent yet. */
    clearAll: (request: () => Promise<unknown>, cleared: () => unknown) =>
      draft.clear(request, () => draftOf(cleared(), null)),
  };
}
