import { useRef, useState, type KeyboardEvent, type PointerEvent } from "react";

import { useT } from "@/i18n";
import { SNAP_TO_LIVE_SECONDS, type LiveTimelineView } from "@/lib/tv/liveTimeline";
import { behindClock, behindText } from "./liveTimelineText";

/**
 * The timeline of a live channel. The whole bar is the session's rewind
 * window and its right end is live, so the bar does not change size as the
 * channel's playlist fills; the part that can be reached now is the lit part.
 * A viewer at live has the thumb at the end. Time runs left to right in
 * every language, as on the library player's bar.
 *
 * With no window worth dragging, the bar is shown full and is not a control.
 */
export function LiveTimeline({
  view,
  onSeekBehind,
  onGoLive,
  onDraggingChange,
}: {
  view: LiveTimelineView;
  /** Go to this many seconds behind live. */
  onSeekBehind: (seconds: number) => void;
  onGoLive: () => void;
  /** A pointer took hold of the bar, or let it go. */
  onDraggingChange?: (dragging: boolean) => void;
}) {
  const t = useT();
  const track = useRef<HTMLDivElement>(null);
  // Seconds behind live under the pointer: while it hovers, and while it drags.
  const [hover, setHover] = useState<number | null>(null);
  const [drag, setDrag] = useState<number | null>(null);
  // The one pointer that holds the bar; a second finger does not take it over.
  const held = useRef<number | null>(null);

  if (!view.seekable) {
    return (
      <div aria-hidden="true" data-testid="live-timeline-fixed" className="px-1.5 py-[1.1875rem]">
        <div className="hud-track hud-track-played" />
      </div>
    );
  }

  const { span, available } = view;
  /** Where on the bar a pointer is, as seconds behind live that can be reached. */
  const behindAt = (clientX: number) => {
    const box = track.current?.getBoundingClientRect();
    if (!box || box.width <= 0) return 0;
    const fraction = Math.min(1, Math.max(0, (clientX - box.left) / box.width));
    const behind = Math.min(available, (1 - fraction) * span);
    return behind <= SNAP_TO_LIVE_SECONDS ? 0 : behind;
  };
  const commit = (behind: number) => (behind <= 0 ? onGoLive() : onSeekBehind(behind));

  const onPointerDown = (event: PointerEvent<HTMLDivElement>) => {
    if (event.button !== 0 || held.current !== null) return;
    held.current = event.pointerId;
    event.currentTarget.setPointerCapture?.(event.pointerId);
    setDrag(behindAt(event.clientX));
    onDraggingChange?.(true);
  };
  const onPointerMove = (event: PointerEvent<HTMLDivElement>) => {
    const holding = held.current === event.pointerId;
    if (held.current !== null && !holding) return;
    const behind = behindAt(event.clientX);
    // A finger has no hover: its bubble is the drag's.
    if (event.pointerType !== "touch") setHover(behind);
    if (holding) setDrag(behind);
  };
  /** The hold is over: by a release, which moves the picture, or by anything else, which does not. */
  const letGo = (event: PointerEvent<HTMLDivElement>, seek: boolean) => {
    if (held.current === null || held.current !== event.pointerId) return;
    held.current = null;
    if (event.currentTarget.hasPointerCapture?.(event.pointerId))
      event.currentTarget.releasePointerCapture(event.pointerId);
    setDrag(null);
    if (event.pointerType === "touch" || !seek) setHover(null);
    onDraggingChange?.(false);
    // The picture moves once, where the drag ends: each seek of a live stream is a new load.
    if (seek) commit(behindAt(event.clientX));
  };
  const onKeyDown = (event: KeyboardEvent<HTMLDivElement>) => {
    // The arrows are the player's skips and End its way to live, for the bar
    // as for the whole page; the page's own handler hears them from here.
    if (event.key !== "Home" || event.altKey || event.ctrlKey || event.metaKey) return;
    onSeekBehind(Number.POSITIVE_INFINITY);
    event.preventDefault();
  };

  const shown = drag ?? view.behind;
  // Under a second behind is the live point itself, to the eye and to a screen reader.
  const atLive = drag === null ? view.atLive || Math.round(view.behind) < 1 : drag <= 0;
  const percent = (behind: number) => `${(1 - Math.min(span, behind) / span) * 100}%`;
  const bubble = drag ?? hover;

  return (
    <div dir="ltr" className="player-seekbar group/seek relative w-full px-1.5">
      {bubble !== null ? (
        <div
          aria-hidden="true"
          className="pointer-events-none absolute bottom-full z-10 flex -translate-x-1/2 flex-col items-center"
          style={{ left: `clamp(2rem, ${percent(bubble)}, calc(100% - 2rem))` }}
        >
          <div className="hud-preview px-3 py-1.5 text-sm font-semibold tabular-nums">
            {bubble <= 0 ? t("web.tv.player.live") : behindClock(bubble)}
          </div>
          <div className="hud-preview-caret" />
        </div>
      ) : null}
      <div
        ref={track}
        role="slider"
        tabIndex={0}
        aria-label={t("web.tv.live.rewind")}
        aria-orientation="horizontal"
        aria-valuemin={-Math.round(span)}
        aria-valuemax={0}
        aria-valuenow={-Math.round(shown)}
        aria-valuetext={atLive ? t("web.tv.live.atLive") : behindText(t, shown)}
        className="relative flex min-h-[2.75rem] w-full cursor-pointer touch-none items-center rounded-md outline-none focus-visible:ring-2 focus-visible:ring-[var(--hud-paper)]"
        onPointerDown={onPointerDown}
        onPointerMove={onPointerMove}
        onPointerUp={(event) => letGo(event, true)}
        onPointerCancel={(event) => letGo(event, false)}
        onLostPointerCapture={(event) => letGo(event, false)}
        onPointerLeave={() => setHover(null)}
        onKeyDown={onKeyDown}
      >
        <div className="relative w-full">
          {/* The window. What the channel does not hold yet, or no longer, stays dim. */}
          <div className="hud-track bg-white/10" data-active={drag !== null}>
            <div
              data-testid="live-timeline-available"
              className="hud-track-base absolute inset-y-0 rounded-full"
              style={{ left: percent(available), right: 0 }}
            />
            <div
              className="hud-track-played absolute inset-y-0 rounded-full"
              style={{ left: percent(available), right: `calc(100% - ${percent(shown)})` }}
            />
          </div>
          <div
            aria-hidden="true"
            data-testid="live-timeline-thumb"
            className="hud-thumb absolute top-1/2 z-[3] -translate-x-1/2 -translate-y-1/2 transition-transform duration-150 group-hover/seek:scale-110 motion-reduce:transition-none motion-reduce:group-hover/seek:scale-100"
            style={{ left: percent(shown) }}
          />
        </div>
      </div>
    </div>
  );
}
