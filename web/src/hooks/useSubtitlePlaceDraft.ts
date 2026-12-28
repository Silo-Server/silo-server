import { useCallback, useEffect, useSyncExternalStore } from "react";
import { toast } from "sonner";
import {
  captureProfileRequestContext,
  StaleApiRequestContextError,
  type ProfileRequestContextSnapshot,
} from "@/api/client";
import { adminAuthorityScope } from "@/api/v2/adminAuthority";
import { SubtitleStillMovedError } from "@/hooks/queries/subtitleAppearance";
import { t, type MessageKey } from "@/i18n";
import { isMoved, UNMOVED, type SubtitlePlace, type SubtitlePreset } from "@/lib/subtitlePosition";

/** How long the text must rest before its place is saved. */
export const SUBTITLE_PLACE_SAVE_DELAY_MS = 400;

/** The preset, and where this device moved the text from it. */
export interface SubtitlePosition {
  position: SubtitlePreset;
  place: SubtitlePlace;
}

export type SavePosition = (
  change: Partial<SubtitlePosition>,
  authority: ProfileRequestContextSnapshot | null,
) => Promise<unknown>;

/**
 * One profile's subtitle position in this browser while someone changes it,
 * shared by every surface that changes or draws it.
 *
 * idle      nothing here; the saved position shows
 * changed   `unsent` waits for the text to rest, or for `sent` to settle
 * saving    `sent` is on its way, perhaps with newer changes in `unsent`
 *
 * A preset and the place it clears are one change, so neither goes out without
 * the other, and it replaces a move not sent yet. A save that fails returns to
 * idle, unless newer changes wait: they go out next, over the failed ones.
 */
interface Draft {
  shown: Partial<SubtitlePosition> | null;
  unsent: Partial<SubtitlePosition> | null;
  sent: Partial<SubtitlePosition> | null;
  timer: ReturnType<typeof setTimeout> | undefined;
  authority: ProfileRequestContextSnapshot | null;
  save: SavePosition;
  listeners: Set<() => void>;
}

const drafts = new Map<string, Draft>();

function draftFor(scope: string): Draft {
  let draft = drafts.get(scope);
  if (!draft) {
    draft = {
      shown: null,
      unsent: null,
      sent: null,
      timer: undefined,
      authority: null,
      save: () => Promise.resolve(),
      listeners: new Set(),
    };
    drafts.set(scope, draft);
  }
  return draft;
}

function show(d: Draft, shown: Draft["shown"]) {
  d.shown = shown;
  for (const listener of d.listeners) listener();
}

function wait(d: Draft, ms?: number) {
  clearTimeout(d.timer);
  d.timer = ms === undefined ? undefined : setTimeout(() => send(d), ms);
}

function change(d: Draft, next: Partial<SubtitlePosition>, save: SavePosition) {
  d.unsent = { ...d.unsent, ...next };
  d.save = save;
  d.authority = captureProfileRequestContext();
  show(d, { ...d.shown, ...next });
}

function dropPreset(d: Draft) {
  if (!d.unsent) return;
  const { position: _position, ...rest } = d.unsent;
  d.unsent = rest;
  show(d, { ...d.sent, ...rest });
}

function failureMessage(change: Partial<SubtitlePosition>, error: unknown): MessageKey {
  if (error instanceof SubtitleStillMovedError) return "web.subtitles.move.clearFailed";
  const reset = change.position === undefined && change.place && !isMoved(change.place);
  return reset ? "web.subtitles.move.resetFailed" : "web.subtitles.move.saveFailed";
}

/** Saves the draft now, or behind the save in flight. */
function send(d: Draft) {
  wait(d);
  if (!d.unsent || d.sent) return;
  const sent = d.unsent;
  d.sent = sent;
  d.unsent = null;
  const settle = (failure?: { error: unknown }) => {
    d.sent = null;
    if (d.unsent) {
      // A preset that failed still counts for the steps made after it.
      if (failure) d.unsent = { ...sent, ...d.unsent };
      if (d.timer === undefined) send(d);
      return;
    }
    show(d, null);
    if (failure && !(failure.error instanceof StaleApiRequestContextError)) {
      toast.error(t(failureMessage(sent, failure.error)));
    }
  };
  d.save(sent, d.authority).then(
    () => settle(),
    (error: unknown) => settle({ error }),
  );
}

/**
 * Local copy of this browser's subtitle position while someone changes it.
 * Every step shows at once, in every open editor; the place is saved when the
 * text rests, on `flush`, and when an editor goes away. Saves go out one at a
 * time and only ever carry the latest position. When that one fails the text
 * returns to the saved position and the viewer is told; an older failed save is
 * left to the newer one behind it. A page closed before the text rests loses
 * that move, like any other setting still being saved.
 */
export function useSubtitlePlaceDraft(saved: SubtitlePosition, save: SavePosition) {
  const d = draftFor(adminAuthorityScope());
  const shown = useSyncExternalStore(
    useCallback(
      (listener) => {
        d.listeners.add(listener);
        return () => d.listeners.delete(listener);
      },
      [d],
    ),
    () => d.shown,
  );

  const flush = useCallback(() => send(d), [d]);

  const move = useCallback(
    (place: SubtitlePlace) => {
      change(d, { place }, save);
      wait(d, SUBTITLE_PLACE_SAVE_DELAY_MS);
    },
    [d, save],
  );

  /**
   * Picks a preset, which also takes back a move, unless `keepPlace`: a
   * picture subtitle follows only the preset, so the text's place stays.
   */
  const pickPreset = useCallback(
    (position: SubtitlePreset, { keepPlace = false } = {}) => {
      change(d, keepPlace ? { position } : { position, place: UNMOVED }, save);
      send(d);
    },
    [d, save],
  );

  /** Drops a preset not sent yet, for when the appearance is being reset. */
  const discardPreset = useCallback(() => dropPreset(d), [d]);

  useEffect(() => flush, [flush]);

  return {
    position: shown?.position ?? saved.position,
    place: shown?.place ?? saved.place,
    move,
    pickPreset,
    discardPreset,
    flush,
  };
}
