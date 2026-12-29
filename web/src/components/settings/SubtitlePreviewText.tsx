import { useLayoutEffect, useMemo, useRef, useState } from "react";
import {
  computeSubtitleFontScale,
  computeSubtitlePositionStyle,
  computeSubtitleStyles,
  type SubtitleAppearance,
} from "@/lib/subtitleAppearance";
import {
  keepSameDrawn,
  measureDrawnSubtitle,
  presetHeight,
  previewHeight,
  subtitleBlockStyle,
  UNMOVED,
  type DrawnSubtitle,
  type SubtitlePlace,
} from "@/lib/subtitlePosition";
import { SUBTITLE_BLOCK, SubtitleLines } from "@/player/components/SubtitleLines";
import { useSubtitlePane } from "@/player/hooks/useSubtitlePane";
import { useSidewaysScreenSize } from "@/hooks/useSidewaysScreenSize";

/** Preview height at which text draws at its full reference size. */
const FULL_SIZE_HEIGHT = 360;

interface SubtitlePreviewTextProps {
  settings: SubtitleAppearance;
  place?: SubtitlePlace;
  lines: readonly string[];
  filter?: string;
  /** Told where the text is drawn. */
  onMeasure?: (update: (last: DrawnSubtitle | undefined) => DrawnSubtitle) => void;
}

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
  fontScale,
  presetInPlayer,
}: SubtitlePreviewTextProps & {
  /** Text size against its reference size, for a box that stands for a real player. */
  fontScale?: number;
  /** Height of the preset in a real player, for a box that draws the preset elsewhere. */
  presetInPlayer?: number;
}) {
  const [paneElement, setPaneElement] = useState<HTMLElement | null>(null);
  const stackRef = useRef<HTMLDivElement>(null);
  const pane = useSubtitlePane(paneElement);
  const scale = fontScale ?? (pane.height > 0 ? Math.min(1, pane.height / FULL_SIZE_HEIGHT) : 1);
  const { cueStyle } = useMemo(() => computeSubtitleStyles(settings, scale), [settings, scale]);
  const positionStyle = computeSubtitlePositionStyle(
    settings.position,
    pane.width,
    pane.height,
    16 / 9,
  );
  const [stackHeight, setStackHeight] = useState(0);
  const drawnPlace =
    place.positionY === undefined || presetInPlayer === undefined
      ? place
      : {
          ...place,
          positionY: previewHeight(
            place.positionY,
            presetInPlayer,
            presetHeight(positionStyle, pane, stackHeight),
          ),
        };
  useLayoutEffect(() => {
    if (stackRef.current) setStackHeight(stackRef.current.offsetHeight);
  }, [lines, place, cueStyle, pane]);
  useLayoutEffect(() => {
    const stack = stackRef.current;
    if (!stack || !onMeasure || pane.height <= 0) return;
    onMeasure(keepSameDrawn(measureDrawnSubtitle(pane, stack, place)));
  });
  return (
    <div ref={setPaneElement} className="absolute inset-0">
      <div
        ref={stackRef}
        data-testid="subtitle-preview-stack"
        className={`absolute ${SUBTITLE_BLOCK}`}
        style={{
          ...subtitleBlockStyle(drawnPlace, positionStyle, pane),
          filter,
        }}
      >
        <SubtitleLines lines={lines} cueStyle={cueStyle} />
      </div>
    </div>
  );
}

/**
 * The same lines laid out unseen in a player that fills this screen held
 * sideways, to measure where the preset shows them in films on this device. A
 * 16:9 preview can't tell: on another shape a preset sits at another height.
 */
export function SubtitleScreenMeasure({ place, ...props }: SubtitlePreviewTextProps) {
  const { width, height } = useSidewaysScreenSize();
  return (
    <div aria-hidden="true" className="invisible absolute size-0 overflow-hidden">
      <div className="relative" style={{ width, height }}>
        <SubtitlePreviewText
          {...props}
          place={{ positionX: place?.positionX }}
          fontScale={computeSubtitleFontScale(width, height)}
        />
      </div>
    </div>
  );
}
