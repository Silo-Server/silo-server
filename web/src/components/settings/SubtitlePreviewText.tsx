import { useEffect, useMemo, useRef, useState } from "react";
import {
  computeSubtitlePositionStyle,
  computeSubtitleStyles,
  type SubtitleAppearance,
} from "@/lib/subtitleAppearance";
import {
  legacySubtitleStyle,
  movedSubtitleStyle,
  SUBTITLE_PANE_STYLE,
} from "@/lib/subtitlePosition";

/** Preview height at which text draws at its full reference size. */
const FULL_SIZE_HEIGHT = 360;

/**
 * Sample lines drawn in a preview box the way the player draws them, at the
 * chosen place. Small boxes scale the text down so there is room to see it move.
 */
export function SubtitlePreviewText({
  settings,
  lines,
  filter,
}: {
  settings: SubtitleAppearance;
  lines: readonly string[];
  filter?: string;
}) {
  const paneRef = useRef<HTMLDivElement>(null);
  const [size, setSize] = useState({ width: 0, height: 0 });
  useEffect(() => {
    const pane = paneRef.current;
    if (!pane) return;
    const update = () => setSize({ width: pane.clientWidth, height: pane.clientHeight });
    update();
    if (typeof ResizeObserver === "undefined") return;
    const observer = new ResizeObserver(update);
    observer.observe(pane);
    return () => observer.disconnect();
  }, []);

  const scale = size.height > 0 ? Math.min(1, size.height / FULL_SIZE_HEIGHT) : 1;
  const { cueStyle } = useMemo(() => computeSubtitleStyles(settings, scale), [settings, scale]);
  const x = settings.positionX ?? 0;
  return (
    <div ref={paneRef} className="absolute inset-0" style={SUBTITLE_PANE_STYLE}>
      <div
        data-testid="subtitle-preview-stack"
        className="absolute flex flex-col items-center gap-1"
        style={{
          ...(settings.positionY === undefined
            ? legacySubtitleStyle(
                computeSubtitlePositionStyle(settings.position, size.width, size.height, 16 / 9),
                x,
                0,
              )
            : movedSubtitleStyle(x, settings.positionY)),
          filter,
        }}
      >
        {lines.map((line) => (
          <span
            key={line}
            className="inline-block max-w-full rounded px-3 py-1 text-center leading-snug break-words"
            style={{ ...cueStyle, whiteSpace: "pre-line" }}
          >
            {line}
          </span>
        ))}
      </div>
    </div>
  );
}
