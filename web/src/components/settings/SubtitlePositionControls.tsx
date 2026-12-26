import { ArrowDown, ArrowLeft, ArrowRight, ArrowUp } from "lucide-react";
import { numberText, useT } from "@/i18n";
import {
  canNudgeSubtitlePlace,
  DEFAULT_SUBTITLE_PLACE,
  isDefaultSubtitlePlace,
  nudgeSubtitlePlace,
  subtitleHeight,
  SUBTITLE_MOVE_LABELS,
  type SubtitlePlace,
} from "@/lib/subtitlePosition";

interface PlaceControlProps {
  place: SubtitlePlace;
  onChange: (place: SubtitlePlace) => void;
  /** Look of the buttons, so the control fits the surface it is on. */
  buttonClassName: string;
  labelId: string;
}

const AXES = {
  height: [
    ["down", ArrowDown],
    ["up", ArrowUp],
  ],
  horizontal: [
    ["left", ArrowLeft],
    ["right", ArrowRight],
  ],
} as const;

/** Moves subtitles one step at a time along one axis. */
export function SubtitlePlaceStepper({
  axis,
  place,
  onChange,
  buttonClassName,
  labelId,
}: PlaceControlProps & { axis: keyof typeof AXES }) {
  const t = useT();
  const x = place.positionX ?? 0;
  const value =
    axis === "height"
      ? numberText(subtitleHeight(place))
      : `${x > 0 ? "+" : x < 0 ? "−" : ""}${numberText(Math.abs(x))}`;
  const [back, forward] = AXES[axis].map(([direction, Icon]) => (
    <button
      key={direction}
      type="button"
      className={buttonClassName}
      aria-label={t(SUBTITLE_MOVE_LABELS[direction])}
      disabled={!canNudgeSubtitlePlace(place, direction)}
      onClick={() => onChange(nudgeSubtitlePlace(place, direction))}
    >
      <Icon className="h-4 w-4" />
    </button>
  ));
  return (
    // Left and right are physical, so they keep their order in every language.
    <div role="group" aria-labelledby={labelId} dir="ltr" className="flex items-center gap-1">
      {back}
      <output aria-live="polite" className="min-w-12 text-center text-sm tabular-nums">
        {value}
      </output>
      {forward}
    </div>
  );
}

/** Puts subtitles back in their normal place, leaving the rest of the style alone. */
export function SubtitlePlaceReset({
  place,
  onChange,
  className,
}: Pick<PlaceControlProps, "place" | "onChange"> & { className: string }) {
  const t = useT();
  return (
    <button
      type="button"
      className={className}
      disabled={isDefaultSubtitlePlace(place)}
      onClick={() => onChange(DEFAULT_SUBTITLE_PLACE)}
    >
      {t("web.subtitles.move.reset")}
    </button>
  );
}
