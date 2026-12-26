import { useEffect, useRef, type KeyboardEvent, type PointerEvent } from "react";

import { useT } from "@/i18n";
import {
  clampGuideColumn,
  GUIDE_COLUMN,
  GUIDE_COLUMN_VAR,
  setGuideColumnWidth,
  useGuideColumnMax,
} from "@/lib/tv/guideColumn";

import { RULER_HEIGHT } from "./GuideRuler";

/**
 * The handle on the channel column's right edge, over the grid's header. It
 * stands beside the grid in the grid's frame, not inside it: the grid stays
 * one tab stop, and this is the next.
 *
 * A drag moves the column by setting the frame's custom property, which
 * draws no row again; the width becomes state, and is remembered, where the
 * drag ends. Arrow keys step it, Home and End go to its limits, and Enter or
 * a double click puts it back. The column is on the left in every language,
 * as time runs left to right, so right is always wider.
 */
export function GuideColumnResizer({ width }: { width: number }) {
  const t = useT();
  const max = useGuideColumnMax();
  // The drag in progress: where it began, the width it has reached, and the frame it moves.
  const drag = useRef<{
    pointerId: number;
    fromX: number;
    fromWidth: number;
    to: number;
    handle: HTMLElement;
  } | null>(null);

  const show = (handle: HTMLElement, px: number) => {
    handle.parentElement?.style.setProperty(GUIDE_COLUMN_VAR, `${px}px`);
    handle.setAttribute("aria-valuenow", String(px));
  };
  // A handle that goes away mid-drag leaves the column as it was before the drag.
  useEffect(
    () => () => {
      if (drag.current) show(drag.current.handle, drag.current.fromWidth);
      drag.current = null;
    },
    [],
  );

  const onPointerDown = (event: PointerEvent<HTMLDivElement>) => {
    if (event.button !== 0 || drag.current) return;
    const handle = event.currentTarget;
    try {
      handle.setPointerCapture?.(event.pointerId);
    } catch {
      // A pointer that is already gone: the drag ends at its first cancel.
    }
    drag.current = {
      pointerId: event.pointerId,
      fromX: event.clientX,
      fromWidth: width,
      to: width,
      handle,
    };
  };
  const onPointerMove = (event: PointerEvent<HTMLDivElement>) => {
    const held = drag.current;
    if (!held || held.pointerId !== event.pointerId) return;
    held.to = clampGuideColumn(held.fromWidth + event.clientX - held.fromX, max);
    show(event.currentTarget, held.to);
  };
  /** The drag is over: by a release, which keeps the width, or by anything else, which does not. */
  const letGo = (event: PointerEvent<HTMLDivElement>, keep: boolean) => {
    const held = drag.current;
    if (!held || held.pointerId !== event.pointerId) return;
    drag.current = null;
    if (event.currentTarget.hasPointerCapture?.(event.pointerId))
      event.currentTarget.releasePointerCapture(event.pointerId);
    if (keep && held.to !== held.fromWidth) setGuideColumnWidth(held.to);
    else show(event.currentTarget, held.fromWidth);
  };
  const onKeyDown = (event: KeyboardEvent<HTMLDivElement>) => {
    // Not while a pointer holds it: the drag would end on a width the key had already replaced.
    if (drag.current || event.altKey || event.ctrlKey || event.metaKey) return;
    if (event.key === "ArrowLeft") setGuideColumnWidth(width - GUIDE_COLUMN.step);
    else if (event.key === "ArrowRight")
      setGuideColumnWidth(Math.min(max, width + GUIDE_COLUMN.step));
    else if (event.key === "Home") setGuideColumnWidth(GUIDE_COLUMN.min);
    else if (event.key === "End") setGuideColumnWidth(max);
    else if (event.key === "Enter") setGuideColumnWidth(null);
    else return;
    event.preventDefault();
  };

  return (
    <div
      role="separator"
      aria-orientation="vertical"
      aria-label={t("web.tv.guide.resizeChannels")}
      aria-valuenow={width}
      aria-valuemin={GUIDE_COLUMN.min}
      aria-valuemax={max}
      tabIndex={0}
      title={t("web.tv.guide.resizeChannelsHint")}
      className="group/resize focus-visible:ring-ring absolute top-px z-40 flex w-4 cursor-col-resize touch-none justify-center rounded outline-none select-none focus-visible:ring-2"
      // Physical on purpose, as the grid is: the channel column is on the left in every language.
      style={{ left: `calc(var(${GUIDE_COLUMN_VAR}) - 7px)`, height: RULER_HEIGHT }}
      onPointerDown={onPointerDown}
      onPointerMove={onPointerMove}
      onPointerUp={(event) => letGo(event, true)}
      onPointerCancel={(event) => letGo(event, false)}
      onLostPointerCapture={(event) => letGo(event, false)}
      onDoubleClick={() => setGuideColumnWidth(null)}
      onKeyDown={onKeyDown}
    >
      <span
        aria-hidden="true"
        className="bg-border group-hover/resize:bg-primary group-focus-visible/resize:bg-primary group-active/resize:bg-primary my-1.5 w-0.5 rounded-full transition-colors motion-reduce:transition-none"
      />
    </div>
  );
}
