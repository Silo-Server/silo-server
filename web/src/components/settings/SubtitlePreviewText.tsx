import { useMemo, useRef } from "react";
import {
  computeSubtitlePositionStyle,
  computeSubtitleStyles,
  type SubtitleAppearance,
} from "@/lib/subtitleAppearance";
import { subtitleBlockStyle, SUBTITLE_PANE_STYLE } from "@/lib/subtitlePosition";
import { SUBTITLE_BLOCK, SubtitleLines } from "@/player/components/SubtitleLines";
import { useElementSize } from "@/player/hooks/useElementSize";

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
  const size = useElementSize(paneRef);
  const scale = size.height > 0 ? Math.min(1, size.height / FULL_SIZE_HEIGHT) : 1;
  const { cueStyle } = useMemo(() => computeSubtitleStyles(settings, scale), [settings, scale]);
  return (
    <div ref={paneRef} className="absolute inset-0" style={SUBTITLE_PANE_STYLE}>
      <div
        data-testid="subtitle-preview-stack"
        className={`absolute ${SUBTITLE_BLOCK}`}
        style={{
          ...subtitleBlockStyle(
            settings,
            computeSubtitlePositionStyle(settings.position, size.width, size.height, 16 / 9),
          ),
          filter,
        }}
      >
        <SubtitleLines lines={lines} cueStyle={cueStyle} />
      </div>
    </div>
  );
}
