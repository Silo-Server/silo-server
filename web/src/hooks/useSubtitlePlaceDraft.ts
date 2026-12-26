import { useCallback, useEffect, useSyncExternalStore } from "react";
import { toast } from "sonner";
import {
  captureProfileRequestContext,
  StaleApiRequestContextError,
  type ProfileRequestContextSnapshot,
} from "@/api/client";
import { adminAuthorityScope } from "@/api/v2/adminAuthority";
import { t } from "@/i18n";
import { isDefaultSubtitlePlace, type SubtitlePlace } from "@/lib/subtitlePosition";

/** How long the text must rest before its place is saved. */
export const SUBTITLE_PLACE_SAVE_DELAY_MS = 400;

/** What choosing a place writes: a move leaves the preset older apps draw alone. */
export function subtitlePlaceChange(place: SubtitlePlace): Partial<SubtitlePlace> {
  const { position, ...coordinates } = place;
  return isDefaultSubtitlePlace(place) ? { position, ...coordinates } : coordinates;
}

type SavePlace = (
  change: Partial<SubtitlePlace>,
  authority: ProfileRequestContextSnapshot | null,
  /** The page is going away: nothing can be read first. */
  leaving?: boolean,
) => Promise<unknown>;

/**
 * One profile's place while someone moves the text, shared by every surface
 * that moves or draws it.
 *
 * idle      nothing here; the saved place shows
 * moved     `unsent` waits for the text to rest, or for `sent` to settle
 * saving    `sent` is on its way, perhaps with newer steps in `unsent`
 *
 * A save that fails returns to idle, unless newer steps wait: they go out next.
 */
interface Draft {
  place: SubtitlePlace | null;
  unsent: Partial<SubtitlePlace> | null;
  sent: Partial<SubtitlePlace> | null;
  timer: ReturnType<typeof setTimeout> | undefined;
  authority: ProfileRequestContextSnapshot | null;
  save: SavePlace;
  listeners: Set<() => void>;
}

const drafts = new Map<string, Draft>();

function draftFor(scope: string): Draft {
  let draft = drafts.get(scope);
  if (!draft) {
    draft = {
      place: null,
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

function show(d: Draft, place: SubtitlePlace | null) {
  d.place = place;
  for (const listener of d.listeners) listener();
}

function wait(d: Draft, ms?: number) {
  clearTimeout(d.timer);
  d.timer = ms === undefined ? undefined : setTimeout(() => send(d), ms);
}

function moveTo(d: Draft, place: SubtitlePlace, save: SavePlace) {
  d.unsent = { ...d.unsent, ...subtitlePlaceChange(place) };
  d.save = save;
  d.authority = captureProfileRequestContext();
  show(d, place);
  wait(d, SUBTITLE_PLACE_SAVE_DELAY_MS);
}

/** Saves the draft now, or behind the save in flight. */
function send(d: Draft) {
  wait(d);
  if (!d.unsent || d.sent) return;
  const change = d.unsent;
  d.sent = change;
  d.unsent = null;
  const settle = (failure?: { error: unknown }) => {
    d.sent = null;
    if (d.unsent) {
      // A reset that failed still counts for the steps made after it.
      if (failure) d.unsent = { ...change, ...d.unsent };
      if (d.timer === undefined) send(d);
      return;
    }
    if (!d.place) return;
    show(d, null);
    if (failure && !(failure.error instanceof StaleApiRequestContextError)) {
      toast.error(t("web.subtitles.move.saveFailed"));
    }
  };
  d.save(change, d.authority).then(
    () => settle(),
    // A closing page fails its requests just before it says it is closing. The
    // change must still be here then, and a page that goes away runs no timer.
    (error: unknown) => setTimeout(() => settle({ error })),
  );
}

/**
 * Forgets a place not sent yet, for when the whole appearance is being reset:
 * it would otherwise be saved after the reset and undo it.
 */
export function discardSubtitlePlace(scope: string) {
  const d = drafts.get(scope);
  if (!d) return;
  wait(d);
  d.unsent = null;
  show(d, null);
}

/**
 * Local copy of the profile's subtitle place while someone moves the text.
 * Every step shows at once, in every open editor; the place is saved when the
 * text rests, on `flush`, and when an editor goes away. Saves go out one at a
 * time and only ever carry the latest place. When that one fails the text
 * returns to the saved place and the viewer is told; an older failed save is
 * left to the newer one behind it.
 */
export function useSubtitlePlaceDraft(saved: SubtitlePlace, save: SavePlace) {
  const d = draftFor(adminAuthorityScope());
  const place = useSyncExternalStore(
    useCallback(
      (listener) => {
        d.listeners.add(listener);
        return () => d.listeners.delete(listener);
      },
      [d],
    ),
    () => d.place,
  );

  const flush = useCallback(() => send(d), [d]);

  const move = useCallback((next: SubtitlePlace) => moveTo(d, next, save), [d, save]);

  useEffect(() => {
    // Also repeats a save in flight, which ends with the page.
    const leave = () => {
      if (d.sent || d.unsent) {
        void d.save({ ...d.sent, ...d.unsent }, d.authority, true).catch(() => undefined);
      }
    };
    window.addEventListener("pagehide", leave);
    return () => {
      window.removeEventListener("pagehide", leave);
      flush();
    };
  }, [d, flush]);

  return { place: place ?? saved, move, flush };
}
