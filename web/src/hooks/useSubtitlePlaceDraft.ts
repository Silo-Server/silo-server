import { useCallback, useEffect, useRef, useState } from "react";
import { toast } from "sonner";
import {
  captureProfileRequestContext,
  StaleApiRequestContextError,
  type ProfileRequestContextSnapshot,
} from "@/api/client";
import { useT } from "@/i18n";
import { isDefaultSubtitlePlace, type SubtitlePlace } from "@/lib/subtitlePosition";

/** How long the text must rest before its place is saved. */
const SAVE_DELAY_MS = 400;

interface Machine {
  draft: SubtitlePlace | null;
  authority: ProfileRequestContextSnapshot | null;
  /** The draft holds steps no save carries yet. */
  unsent: boolean;
  /** The text was put back in its normal place, which no save carries yet. */
  resetting: boolean;
  sending: boolean;
  timer: ReturnType<typeof setTimeout> | undefined;
  save: (
    change: Partial<SubtitlePlace>,
    authority: ProfileRequestContextSnapshot | null,
  ) => Promise<unknown>;
  /** The latest draft is stored, or was refused. */
  settled: (error?: unknown) => void;
}

/** Saves the draft now, or behind the save in flight. */
function send(m: Machine) {
  clearTimeout(m.timer);
  m.timer = undefined;
  if (!m.unsent || m.sending || !m.draft) return;
  const sent = m.draft;
  const { position, ...coordinates } = sent;
  const { resetting } = m;
  m.unsent = false;
  m.resetting = false;
  m.sending = true;
  const finish = (error?: unknown) => {
    m.sending = false;
    if (error !== undefined && m.draft !== sent) m.resetting ||= resetting;
    if (m.draft === sent) {
      m.draft = null;
      m.settled(error);
    } else if (m.timer === undefined) {
      send(m);
    }
  };
  // A move leaves the preset older apps draw alone; only a reset writes it.
  m.save(resetting ? { position, ...coordinates } : coordinates, m.authority).then(
    () => finish(),
    (error: unknown) => finish(error ?? new Error("save failed")),
  );
}

/**
 * Local copy of a subtitle place while someone moves the text. Every step
 * shows at once; the place is saved when the text rests, on `flush`, and when
 * the editor goes away. Saves go out one at a time and only ever carry the
 * latest place. When that one fails the text returns to the saved place and the
 * viewer is told; an older failed save is left to the newer one behind it.
 */
export function useSubtitlePlaceDraft(saved: SubtitlePlace, save: Machine["save"]) {
  const t = useT();
  const [draft, setDraft] = useState<SubtitlePlace | null>(null);
  const machine = useRef<Machine>({
    draft: null,
    authority: null,
    unsent: false,
    resetting: false,
    sending: false,
    timer: undefined,
    save,
    settled: () => undefined,
  });
  useEffect(() => {
    const m = machine.current;
    m.save = save;
    m.settled = (error) => {
      setDraft(null);
      if (error !== undefined && !(error instanceof StaleApiRequestContextError)) {
        toast.error(t("web.subtitles.move.saveFailed"));
      }
    };
  }, [save, t]);

  const flush = useCallback(() => send(machine.current), []);

  const move = useCallback(
    (place: SubtitlePlace) => {
      const m = machine.current;
      m.draft = place;
      m.authority = captureProfileRequestContext();
      m.unsent = true;
      m.resetting ||= isDefaultSubtitlePlace(place);
      setDraft(place);
      clearTimeout(m.timer);
      m.timer = setTimeout(flush, SAVE_DELAY_MS);
    },
    [flush],
  );

  /** Forget a place not sent yet, for when the whole appearance is being reset. */
  const discard = useCallback(() => {
    const m = machine.current;
    clearTimeout(m.timer);
    m.timer = undefined;
    m.unsent = false;
    m.resetting = false;
    m.draft = null;
    setDraft(null);
  }, []);

  useEffect(() => {
    window.addEventListener("pagehide", flush);
    return () => {
      window.removeEventListener("pagehide", flush);
      flush();
    };
  }, [flush]);

  return { place: draft ?? saved, move, flush, discard };
}
