import { useLayoutEffect, useMemo, useRef } from "react";
import {
  computeSubtitlePositionStyle,
  computeSubtitleStyles,
  type SubtitleAppearance,
} from "@/lib/subtitleAppearance";
import {
  subtitleBlockStyle,
  subtitleHeightFromTop,
  SUBTITLE_PANE_STYLE,
} from "@/lib/subtitlePosition";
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
  onMeasure,
}: {
  settings: SubtitleAppearance;
  lines: readonly string[];
  filter?: string;
  /** Told where the text is drawn while no height is chosen. */
  onMeasure?: (height: number) => void;
}) {
  const paneRef = useRef<HTMLDivElement>(null);
  const stackRef = useRef<HTMLDivElement>(null);
  const size = useElementSize(paneRef);
  const scale = size.height > 0 ? Math.min(1, size.height / FULL_SIZE_HEIGHT) : 1;
  const { cueStyle } = useMemo(() => computeSubtitleStyles(settings, scale), [settings, scale]);
  useLayoutEffect(() => {
    const stack = stackRef.current;
    if (!stack || !onMeasure || size.height <= 0 || settings.positionY !== undefined) return;
    onMeasure(subtitleHeightFromTop(stack.offsetTop, stack.offsetHeight, size.height));
  });
  return (
    <div ref={paneRef} className="absolute inset-0" style={SUBTITLE_PANE_STYLE}>
      <div
        ref={stackRef}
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
