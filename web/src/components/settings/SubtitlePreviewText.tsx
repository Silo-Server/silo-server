import { useLayoutEffect, useMemo, useRef, useState } from "react";
import {
  computeSubtitlePositionStyle,
  computeSubtitleStyles,
  type SubtitleAppearance,
} from "@/lib/subtitleAppearance";
import {
  drawnSubtitle,
  keepSameDrawn,
  subtitleBlockStyle,
  UNMOVED,
  type DrawnSubtitle,
  type SubtitlePlace,
} from "@/lib/subtitlePosition";
import { SUBTITLE_BLOCK, SubtitleLines } from "@/player/components/SubtitleLines";
import { useSubtitlePane } from "@/player/hooks/useSubtitlePane";

/** Preview height at which text draws at its full reference size. */
const FULL_SIZE_HEIGHT = 360;

/**
 * Sample lines drawn in a preview box the way the player draws them, at the
 * chosen place. Small boxes scale the text down so there is room to see it move.
 */
export function SubtitlePreviewText({
  settings,
  place = UNMOVED,
  lines,
  filter,
  onMeasure,
}: {
  settings: SubtitleAppearance;
  place?: SubtitlePlace;
  lines: readonly string[];
  filter?: string;
  /** Told where the text is drawn. */
  onMeasure?: (update: (last: DrawnSubtitle | undefined) => DrawnSubtitle) => void;
}) {
  const [paneElement, setPaneElement] = useState<HTMLElement | null>(null);
  const stackRef = useRef<HTMLDivElement>(null);
  const pane = useSubtitlePane(paneElement);
  const scale = pane.height > 0 ? Math.min(1, pane.height / FULL_SIZE_HEIGHT) : 1;
  const { cueStyle } = useMemo(() => computeSubtitleStyles(settings, scale), [settings, scale]);
  useLayoutEffect(() => {
    const stack = stackRef.current;
    if (!stack || !onMeasure || pane.height <= 0) return;
    const drawn = drawnSubtitle(pane, stack.offsetTop, stack.offsetHeight);
    onMeasure(keepSameDrawn(drawn));
  });
  return (
    <div ref={setPaneElement} className="absolute inset-0">
      <div
        ref={stackRef}
        data-testid="subtitle-preview-stack"
        className={`absolute ${SUBTITLE_BLOCK}`}
        style={{
          ...subtitleBlockStyle(
            place,
            computeSubtitlePositionStyle(settings.position, pane.width, pane.height, 16 / 9),
            pane,
          ),
          filter,
        }}
      >
        <SubtitleLines lines={lines} cueStyle={cueStyle} />
      </div>
    </div>
  );
}
