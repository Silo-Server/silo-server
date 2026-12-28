import { useCallback, useEffect, useMemo, useRef, useState, type RefObject } from "react";
import { useSubtitlePlaceDraft, type SavePlace } from "@/hooks/useSubtitlePlaceDraft";
import type { SubtitleAppearance } from "@/lib/subtitleAppearance";
import {
  DEFAULT_SUBTITLE_PLACE,
  moveSubtitlePlace,
  nudgeSubtitlePlace,
  subtitlePlaceOf,
  type SubtitleMoveDirection,
  type SubtitlePlace,
} from "@/lib/subtitlePosition";

/** Why the text on screen can't be moved right now. */
export type SubtitleMoveBlock = "track" | "output" | null;

/** What the subtitle menu's Position row needs. */
export interface SubtitleMoveRow {
  place: SubtitlePlace;
  /** Where the text is drawn while no height is chosen. */
  measured: number | undefined;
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
  appearance,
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
  appearance: SubtitleAppearance;
  /** Whether the server stores a free position. */
  canMove: boolean;
  save: SavePlace;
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
  const saved = useMemo(() => subtitlePlaceOf(appearance), [appearance]);
  const { place, move, flush } = useSubtitlePlaceDraft(saved, save);
  const outputElsewhere = useOutputElsewhere(videoRef);
  const [drawnHeight, setMeasured] = useState<number>();

  const blocked: SubtitleMoveBlock =
    captionsElsewhere || outputElsewhere ? "output" : fixedTrack ? "track" : null;
  // The overlay last measured a text that could be moved, not the one on now.
  const measured = blocked === null ? drawnHeight : undefined;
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

  const resetPlace = () => move(DEFAULT_SUBTITLE_PLACE);

  return {
    place,
    moving: moving && !lost,
    /** Just done: a press that was meant for the bar may still come. */
    settling,
    done: () => {
      setSettling(true);
      end();
    },
    measured,
    /** Reports the height the text is drawn at while none is chosen. */
    setMeasured,
    nudge: (direction: SubtitleMoveDirection) =>
      move(nudgeSubtitlePlace(place, direction, measured)),
    /** Without `y` the height stays as it is, chosen or not. */
    moveTo: (x: number, y?: number) => move(moveSubtitlePlace(place, x, y)),
    resetPlace,
    row: offered
      ? ({ place, measured, blocked, begin, reset: resetPlace } satisfies SubtitleMoveRow)
      : undefined,
  };
}

export type SubtitleMove = ReturnType<typeof useSubtitleMove>;
