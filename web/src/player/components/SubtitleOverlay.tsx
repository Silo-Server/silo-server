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
import {
  drawnSubtitle,
  isMoved,
  keepSameDrawn,
  subtitleBlockStyle,
  subtitleFrame,
  subtitleLineWidth,
  subtitleShiftFromCentre,
  UNMOVED,
} from "@/lib/subtitlePosition";
import type { SubtitleMove } from "../hooks/useSubtitleMove";
import { useSubtitlePane } from "../hooks/useSubtitlePane";
import { SUBTITLE_BLOCK, SubtitleLines } from "./SubtitleLines";
import { SubtitleMoveBar } from "./SubtitleMoveBar";

/** The device's safe area, as padding: what a place is measured in leaves it out. */
const PANE_STYLE: CSSProperties = {
  paddingTop: "env(safe-area-inset-top)",
  paddingRight: "env(safe-area-inset-right)",
  paddingBottom: "env(safe-area-inset-bottom)",
  paddingLeft: "env(safe-area-inset-left)",
};

/** A press that travels less than this is not a drag. */
const DRAG_START_PX = 3;

interface SubtitleOverlayProps {
  cues: readonly string[];
  move: SubtitleMove;
  /** Where the preset puts text without a chosen height. */
  positionStyle: CSSProperties;
  cueStyle: CSSProperties;
  filter: string | undefined;
  /** How far up from the player's bottom the controls reach while they show. */
  hudInsetPx: number;
  /** An element outside the player that takes the captions as plain text. */
  target: HTMLElement | null;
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
  const { place, moving, settling, drawn, measuring, setMeasured } = move;
  const [paneElement, setPaneElement] = useState<HTMLElement | null>(null);
  const pane = useSubtitlePane(paneElement);
  const frame = subtitleFrame(pane);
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
  const showSample = cues.length === 0 && (moving || measuring);
  const lines = showSample ? [t("web.subtitles.move.sample")] : cues;
  const text = lines.join("\n");

  // The height of text without a chosen one is wherever the preset draws it.
  // The bar and the style panel show it and step from it too.
  // Offsets, not client rects: a lift still settling must not count.
  useLayoutEffect(() => {
    const stack = stackRef.current;
    if (!measuring || !stack || pane.height <= 0) return;
    const { height, travels } = drawnSubtitle(pane, stack.offsetTop, stack.offsetHeight);
    setMeasured(keepSameDrawn({ height: y ?? height, travels }));
  }, [measuring, moving, text, x, y, pane, positionStyle, cueStyle, setMeasured]);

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
    if (!grab || grab.pointerId !== event.pointerId || !paneElement) return;
    if (!grab.moved) {
      if (Math.hypot(event.clientX - grab.x, event.clientY - grab.y) < DRAG_START_PX) return;
      grab.moved = true;
      setDragging(true);
    }
    const stack = event.currentTarget;
    const box = paneElement.getBoundingClientRect();
    const nextX = subtitleShiftFromCentre(frame, event.clientX - grab.dx - box.left);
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
    stack.style.maxWidth = `${subtitleLineWidth(frame, nextX)}px`;
    const at = drawnSubtitle(pane, event.clientY - grab.dy - box.top, stack.offsetHeight);
    move.moveTo(nextX, at.travels ? at.height : undefined);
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
        ref={setPaneElement}
        className={`pointer-events-none absolute inset-0 ${moving ? "z-[55]" : "z-[5]"}`}
        style={PANE_STYLE}
      >
        {moving && dragging && x === 0 && (
          <div
            aria-hidden="true"
            className="absolute w-px bg-white/60"
            style={{ left: frame.left + frame.width / 2, top: frame.top, height: frame.height }}
          />
        )}
        {moving && (
          <div
            aria-hidden="true"
            className="absolute border border-white/30"
            style={{ ...frame }}
          />
        )}
        {moving && isMoved(place) && (
          <div
            aria-hidden="true"
            className={`absolute rounded border border-dashed border-white/70 ${SUBTITLE_BLOCK}`}
            style={subtitleBlockStyle(UNMOVED, positionStyle, pane, { hug: true })}
          >
            <div className={`invisible ${SUBTITLE_BLOCK}`}>
              <SubtitleLines lines={lines} cueStyle={cueStyle} />
            </div>
          </div>
        )}
        {lines.length > 0 && (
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
              ...subtitleBlockStyle(place, positionStyle, pane, {
                insetPx: hudInsetPx,
                hug: moving,
              }),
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
        )}
      </div>
      {moving && (
        <SubtitleMoveBar
          position={move.position}
          place={place}
          drawn={drawn}
          onMove={move.move}
          onNudge={move.nudge}
          onReset={move.resetPlace}
          onDone={move.done}
        />
      )}
    </>
  );
}
