import {
  useEffect,
  useLayoutEffect,
  useRef,
  useState,
  type CSSProperties,
  type PointerEvent as ReactPointerEvent,
} from "react";
import { createPortal } from "react-dom";
import { useT } from "@/i18n";
import { computeSubtitlePositionStyle } from "@/lib/subtitleAppearance";
import {
  DEFAULT_SUBTITLE_PLACE,
  isDefaultSubtitlePlace,
  subtitleBlockStyle,
  subtitleHeightFromTop,
  subtitleLineWidth,
  subtitleShiftFromCentre,
  SUBTITLE_PLAYER_PANE_STYLE,
} from "@/lib/subtitlePosition";
import type { SubtitleMove } from "../hooks/useSubtitleMove";
import { SUBTITLE_BLOCK, SubtitleLines } from "./SubtitleLines";
import { SubtitleMoveBar } from "./SubtitleMoveBar";

/** Where the outline of the normal place goes, whatever the player's size. */
const NORMAL_PLACE_STYLE = computeSubtitlePositionStyle("bottom", 0, 0, 0);

/** A press that travels less than this is not a drag. */
const DRAG_START_PX = 3;

interface SubtitleOverlayProps {
  cues: readonly string[];
  move: SubtitleMove;
  /** The preset place, for text without a chosen height. */
  positionStyle: CSSProperties;
  cueStyle: CSSProperties;
  filter: string | undefined;
  /** How far up from the player's bottom the controls reach while they show. */
  hudInsetPx: number;
  /** An element outside the player that takes the captions as plain text. */
  target: HTMLElement | null;
}

/** The safe area inside the pane, in px, and the pane's own box. */
function measurePane(pane: HTMLElement) {
  const style = getComputedStyle(pane);
  const px = (value: string) => parseFloat(value) || 0;
  const top = px(style.paddingTop);
  const left = px(style.paddingLeft);
  return {
    top,
    left,
    width: pane.clientWidth - left - px(style.paddingRight),
    height: pane.clientHeight - top - px(style.paddingBottom),
  };
}

/**
 * Text subtitles over the picture, and the mode for moving them.
 *
 * The lines on screen are one block, so rolling lines and a second language
 * keep their order and spacing wherever the block goes. While the control bar
 * is up a block it would cover rises just above it and settles back when it
 * hides; the chosen place is never changed by that.
 */
export function SubtitleOverlay({
  cues,
  move,
  positionStyle,
  cueStyle,
  filter,
  hudInsetPx,
  target,
}: SubtitleOverlayProps) {
  const t = useT();
  const { place, moving, settling, measured, setMeasured } = move;
  const paneRef = useRef<HTMLDivElement>(null);
  const stackRef = useRef<HTMLDivElement>(null);
  const grabRef = useRef<{
    pointerId: number;
    dx: number;
    dy: number;
    x: number;
    y: number;
    moved: boolean;
    /** The pointer went up or down, not only sideways. */
    vertical: boolean;
  }>(null);
  const [dragging, setDragging] = useState(false);
  // The mode can end with the button still down, and its release is never seen.
  useEffect(() => {
    if (!moving) return;
    return () => {
      grabRef.current = null;
      setDragging(false);
    };
  }, [moving]);

  const x = place.positionX ?? 0;
  const y = place.positionY;
  // Between lines a sample stands in: seen while moving, else only measured.
  const measuring = y === undefined && move.row?.blocked === null;
  const showSample = cues.length === 0 && (moving || measuring);
  const lines = showSample ? [t("web.subtitles.move.sample")] : cues;
  const text = lines.join("\n");

  // The height of text that was never moved is wherever it is drawn. The menu
  // and the style panel show it and step from it too.
  // Offsets, not client rects: a lift still settling must not count.
  useLayoutEffect(() => {
    const pane = paneRef.current;
    const stack = stackRef.current;
    if (!measuring || !pane || !stack) return;
    const safe = measurePane(pane);
    if (safe.height <= 0) return;
    setMeasured(subtitleHeightFromTop(stack.offsetTop - safe.top, stack.offsetHeight, safe.height));
  }, [measuring, moving, text, x, positionStyle, cueStyle, setMeasured]);

  if (target) {
    if (cues.length === 0) return null;
    return createPortal(<span dir="auto">{cues.join("\n")}</span>, target);
  }
  // Takes every press on the picture, so none plays, pauses or seeks.
  const shield = (moving || settling) && (
    <div
      data-testid="subtitle-move-shield"
      className="absolute inset-0 z-[54] cursor-default touch-none"
      onClick={(event) => event.stopPropagation()}
    />
  );
  if (lines.length === 0) return shield || null;

  const startDrag = (event: ReactPointerEvent<HTMLDivElement>) => {
    if (event.button !== 0) return;
    // The first finger keeps the text until it lifts.
    if (grabRef.current && event.currentTarget.hasPointerCapture(grabRef.current.pointerId)) return;
    event.preventDefault();
    const rect = event.currentTarget.getBoundingClientRect();
    event.currentTarget.setPointerCapture(event.pointerId);
    grabRef.current = {
      pointerId: event.pointerId,
      dx: event.clientX - (rect.left + rect.width / 2),
      dy: event.clientY - rect.top,
      x: event.clientX,
      y: event.clientY,
      moved: false,
      vertical: false,
    };
  };
  const drag = (event: ReactPointerEvent<HTMLDivElement>) => {
    const grab = grabRef.current;
    const pane = paneRef.current;
    if (!grab || grab.pointerId !== event.pointerId || !pane) return;
    if (!grab.moved) {
      if (Math.hypot(event.clientX - grab.x, event.clientY - grab.y) < DRAG_START_PX) return;
      grab.moved = true;
      setDragging(true);
    }
    const stack = event.currentTarget;
    const box = pane.getBoundingClientRect();
    const safe = measurePane(pane);
    const nextX = subtitleShiftFromCentre(
      event.clientX - grab.dx - box.left - safe.left,
      safe.width,
    );
    if (!grab.vertical) {
      // Sideways only: the height stays as chosen, or not chosen.
      if (Math.abs(event.clientY - grab.y) < DRAG_START_PX) {
        move.moveTo(nextX);
        return;
      }
      grab.vertical = true;
      // Rewrapping may have moved the top edge since the press.
      grab.dy = grab.y - stack.getBoundingClientRect().top;
    }
    // Lines wrap for the new shift before the height is worked out from them.
    stack.style.maxWidth = `${subtitleLineWidth(nextX)}cqw`;
    move.moveTo(
      nextX,
      subtitleHeightFromTop(
        event.clientY - grab.dy - box.top - safe.top,
        stack.offsetHeight,
        safe.height,
      ),
    );
  };
  const endDrag = (event: ReactPointerEvent<HTMLDivElement>) => {
    if (grabRef.current?.pointerId !== event.pointerId) return;
    grabRef.current = null;
    setDragging(false);
  };

  return (
    <>
      {shield}
      {/* Under the controls (z-10), so text they still touch tucks behind them;
          above everything but the bar while it is being moved. */}
      <div
        ref={paneRef}
        className={`pointer-events-none absolute inset-0 ${moving ? "z-[55]" : "z-[5]"}`}
        style={SUBTITLE_PLAYER_PANE_STYLE}
      >
        {moving && dragging && x === 0 && (
          <div aria-hidden="true" className="absolute inset-y-0 left-1/2 w-px bg-white/60" />
        )}
        {moving && !isDefaultSubtitlePlace(place) && (
          <div
            aria-hidden="true"
            className={`absolute rounded border border-dashed border-white/70 ${SUBTITLE_BLOCK}`}
            style={subtitleBlockStyle(DEFAULT_SUBTITLE_PLACE, NORMAL_PLACE_STYLE, { hug: true })}
          >
            <div className={`invisible ${SUBTITLE_BLOCK}`}>
              <SubtitleLines lines={lines} cueStyle={cueStyle} />
            </div>
          </div>
        )}
        <div
          ref={stackRef}
          data-testid="subtitle-stack"
          aria-hidden={showSample && !moving}
          className={`absolute ${SUBTITLE_BLOCK} ${
            moving
              ? "pointer-events-auto cursor-grab touch-none rounded outline-2 outline-white select-none active:cursor-grabbing"
              : showSample
                ? "invisible"
                : ""
          }`}
          style={{
            ...subtitleBlockStyle(place, positionStyle, { insetPx: hudInsetPx, hug: moving }),
            filter,
            transition: moving ? undefined : "transform 200ms ease",
          }}
          {...(moving && {
            onPointerDown: startDrag,
            onPointerMove: drag,
            onPointerUp: endDrag,
            onPointerCancel: endDrag,
          })}
        >
          <SubtitleLines lines={lines} cueStyle={cueStyle} />
        </div>
      </div>
      {moving && (
        <SubtitleMoveBar
          place={place}
          measured={measured}
          onNudge={move.nudge}
          onReset={move.resetPlace}
          onDone={move.done}
        />
      )}
    </>
  );
}
