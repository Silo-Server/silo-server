import { useCallback, useEffect, useMemo, useRef, useState, type RefObject } from "react";
import type { Translate } from "@/i18n";
import { useSubtitlePlaceDraft, type SavePosition } from "@/hooks/useSubtitlePlaceDraft";
import {
  drawnSubtitleAt,
  nudgeSubtitlePlace,
  subtitlePlaceAt,
  UNMOVED,
  type DrawnSubtitle,
  type SubtitleMoveDirection,
  type SubtitlePlace,
  type SubtitlePreset,
} from "@/lib/subtitlePosition";

/** Why the text on screen can't be moved right now. */
export type SubtitleMoveBlock = "track" | "output" | null;

export function moveBlockedText(t: Translate, blocked: NonNullable<SubtitleMoveBlock>): string {
  return blocked === "track"
    ? t("web.subtitles.move.unavailableTrack")
    : t("web.subtitles.move.unavailableOutput");
}

/** What the subtitle menu's position controls need. */
export interface SubtitleMoveRow {
  position: SubtitlePreset;
  /** Where the subtitles on screen were moved to; a fixed track is never moved. */
  place: SubtitlePlace;
  /** Where the text is drawn, once that is known. */
  drawn: DrawnSubtitle | undefined;
  pickPreset: (position: SubtitlePreset) => void;
  /** Whether the server stores a place, so moving is offered at all. */
  canMove: boolean;
  blocked: SubtitleMoveBlock;
  /** Starts moving; focus returns to the element when it ends. */
  begin: (returnFocus: HTMLElement | null) => void;
  reset: () => void;
}

/** How long presses stay off the player after Done, for the second click of a double. */
const SETTLE_MS = 500;

type WirelessVideo = HTMLVideoElement & { webkitCurrentPlaybackTargetIsWireless?: boolean };

/** Whether the picture has left the page, so the page's text is not on it. */
function useOutputElsewhere(videoRef: RefObject<HTMLVideoElement | null>): boolean {
  const [elsewhere, setElsewhere] = useState(false);
  useEffect(() => {
    const video = videoRef.current as WirelessVideo | null;
    if (!video) return;
    const update = () =>
      setElsewhere(
        (document.pictureInPictureElement ?? null) === video ||
          video.webkitCurrentPlaybackTargetIsWireless === true,
      );
    const events = [
      "enterpictureinpicture",
      "leavepictureinpicture",
      "webkitcurrentplaybacktargetiswirelesschanged",
    ];
    update();
    for (const event of events) video.addEventListener(event, update);
    return () => {
      for (const event of events) video.removeEventListener(event, update);
    };
  }, [videoRef]);
  return elsewhere;
}

/**
 * Moving the text subtitles over the picture. The player owns `moving`, which
 * also hides its controls; this ends the mode when the text can no longer be
 * moved, and keeps the place until it is saved.
 */
export function useSubtitleMove({
  position: savedPosition,
  place: savedPlace,
  canMove,
  save,
  videoRef,
  subtitlesOn,
  fixedTrack,
  captionsElsewhere,
  foreground,
  interrupted,
  moving,
  setMoving,
  onDone,
}: {
  position: SubtitlePreset;
  /** Where this browser moved the text to. */
  place: SubtitlePlace;
  /** Whether the server stores a free position. */
  canMove: boolean;
  save: SavePosition;
  videoRef: RefObject<HTMLVideoElement | null>;
  subtitlesOn: boolean;
  /** A bitmap, styled or burned-in track. */
  fixedTrack: boolean;
  /** Captions are drawn outside the player. */
  captionsElsewhere: boolean;
  foreground: boolean;
  /** A card over the picture needs an answer, such as a lost connection. */
  interrupted: boolean;
  moving: boolean;
  setMoving: (moving: boolean) => void;
  /** Brings the controls back, so focus has somewhere to return to. */
  onDone: () => void;
}) {
  const saved = useMemo(
    () => ({ position: savedPosition, place: savedPlace }),
    [savedPosition, savedPlace],
  );
  const { position, place, move, pickPreset, flush } = useSubtitlePlaceDraft(saved, save);
  const outputElsewhere = useOutputElsewhere(videoRef);
  const [measured, setMeasured] = useState<DrawnSubtitle>();

  const blocked: SubtitleMoveBlock =
    captionsElsewhere || outputElsewhere ? "output" : fixedTrack ? "track" : null;
  // The overlay last measured a text that could be moved, not the one on now.
  const drawnOnScreen = blocked === null ? measured : undefined;
  const drawn = drawnOnScreen ?? drawnSubtitleAt(position);
  const offered = foreground && canMove && subtitlesOn;
  const lost = !offered || blocked !== null || interrupted;

  const returnFocusRef = useRef<HTMLElement | null>(null);
  const begin = useCallback(
    (returnFocus: HTMLElement | null) => {
      returnFocusRef.current = returnFocus;
      setMoving(true);
    },
    [setMoving],
  );
  const [settling, setSettling] = useState(false);
  useEffect(() => {
    if (!settling) return;
    const timer = setTimeout(() => setSettling(false), SETTLE_MS);
    return () => clearTimeout(timer);
  }, [settling]);
  const end = useCallback(() => {
    flush();
    onDone();
    setMoving(false);
  }, [flush, onDone, setMoving]);

  useEffect(() => {
    if (!moving || !lost) return;
    // Focus belongs to the card then, not to the button that opened the mode.
    if (interrupted) returnFocusRef.current = null;
    end();
  }, [end, interrupted, lost, moving]);

  // After the commit that brings the controls back.
  const wasMovingRef = useRef(false);
  useEffect(() => {
    if (wasMovingRef.current && !moving) returnFocusRef.current?.focus({ preventScroll: true });
    wasMovingRef.current = moving;
  }, [moving]);

  const resetPlace = () => move(UNMOVED);

  return {
    position,
    place,
    moving: moving && !lost,
    /** Just done: a press that was meant for the bar may still come. */
    settling,
    done: () => {
      setSettling(true);
      end();
    },
    drawn,
    /** Whether to keep `setMeasured` told of where the text is drawn. */
    measuring: offered && blocked === null,
    setMeasured,
    nudge: (direction: SubtitleMoveDirection) => {
      const next = nudgeSubtitlePlace(place, direction, drawn);
      if (next) move(next);
    },
    /** Without `y` the height stays as it is, chosen or not. */
    moveTo: (x: number, y = place.positionY) => move(subtitlePlaceAt(x, y)),
    move,
    resetPlace,
    row:
      foreground && subtitlesOn
        ? ({
            position,
            place: fixedTrack ? UNMOVED : place,
            drawn: drawnOnScreen,
            // Subtitles that follow only the preset leave the text's place be.
            pickPreset: (next) => pickPreset(next, { keepPlace: fixedTrack }),
            canMove,
            blocked,
            begin,
            reset: resetPlace,
          } satisfies SubtitleMoveRow)
        : undefined,
  };
}

export type SubtitleMove = ReturnType<typeof useSubtitleMove>;
