import { memo } from "react";
import { fromColumn } from "@/lib/tv/guideColumn";
import { useT } from "@/i18n";
import type { SheetBlock } from "@/lib/tv/guideSheet";
import type { GuideSpan } from "@/lib/tv/guideTimeline";

/** Rows drawn one after the other whose time is held alike: one block, or rows not read yet. */
export interface GuideBandRows {
  /** The block that holds them; undefined for rows not read yet. */
  block: SheetBlock | undefined;
  fromRow: number;
  toRow: number;
  /** Where they are in the grid, in pixels from its top. */
  top: number;
  height: number;
  /** The time held for them; null when none is. */
  held: GuideSpan | null;
  /** Their time whose read failed. */
  failed: GuideSpan[];
}

interface GuideBandsProps {
  parts: readonly GuideBandRows[];
  /** The time the lanes span. */
  originMs: number;
  lastMs: number;
  /** The time on screen. */
  shownFromMs: number;
  shownToMs: number;
  onRetry?: () => void;
  pxPerMs: number;
}

/**
 * What the lanes say about time on screen that has no rows to draw: on its
 * way, or failed. Each block of rows holds its own time, so this is said for
 * each run of rows drawn: a failed part says so where it is, with a way to
 * retry; the rest of the grid stays.
 */
export const GuideBands = memo(function GuideBands({
  parts,
  originMs,
  lastMs,
  shownFromMs,
  shownToMs,
  onRetry,
  pxPerMs,
}: GuideBandsProps) {
  const t = useT();
  type Style = { left: string; width: number; top: number; height: number };
  const place = (part: GuideBandRows, fromMs: number, toMs: number): Style | null => {
    const from = Math.max(fromMs, shownFromMs);
    const to = Math.min(toMs, shownToMs);
    return to > from
      ? {
          left: fromColumn((from - originMs) * pxPerMs),
          width: (to - from) * pxPerMs,
          top: part.top,
          height: part.height,
        }
      : null;
  };
  const waiting: Style[] = [];
  const failing: Style[] = [];
  for (const part of parts) {
    // Time that is on its way: what is not held, less what has failed.
    const open: [number, number][] = part.held
      ? [
          [originMs, part.held.fromMs],
          [part.held.toMs, lastMs],
        ]
      : [[originMs, lastMs]];
    for (const [fromMs, toMs] of open) {
      let at = fromMs;
      for (const span of [...part.failed, { fromMs: toMs, toMs }]) {
        if (span.toMs <= at || span.fromMs > toMs) continue;
        const style = place(part, at, Math.min(span.fromMs, toMs));
        if (style) waiting.push(style);
        at = Math.max(at, span.toMs);
      }
    }
    for (const span of part.failed) {
      const style = place(part, span.fromMs, span.toMs);
      if (style) failing.push(style);
    }
  }
  return (
    <>
      {waiting.map((style, index) => (
        <div
          key={`loading:${index}`}
          role="status"
          data-testid="guide-loading"
          className="bg-muted/40 text-muted-foreground pointer-events-none absolute animate-pulse text-xs font-semibold motion-reduce:animate-none"
          style={style}
        >
          <span className="sticky inline-block p-3" style={{ left: fromColumn() }}>
            {t("web.tv.guide.loadingMore")}
          </span>
        </div>
      ))}
      {failing.map((style, index) => {
        return (
          <div
            key={`failed:${index}`}
            role="alert"
            data-testid="guide-failed"
            className="bg-card text-muted-foreground absolute z-[6] text-sm"
            style={style}
          >
            <span
              className="sticky inline-flex flex-wrap items-center gap-3 p-3"
              style={{ left: fromColumn() }}
            >
              {t("web.tv.guide.loadFailed")}
              <button
                type="button"
                className="bg-secondary text-secondary-foreground hover:bg-secondary/80 focus-visible:ring-ring rounded-full px-3 py-1.5 text-xs font-semibold outline-none focus-visible:ring-2"
                onClick={onRetry}
              >
                {t("common.tryAgain")}
              </button>
            </span>
          </div>
        );
      })}
    </>
  );
});
