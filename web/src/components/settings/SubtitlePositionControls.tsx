import type { ReactNode } from "react";
import { ArrowDown, ArrowLeft, ArrowRight, ArrowUp } from "lucide-react";
import { numberText, useT } from "@/i18n";
import {
  canNudgeSubtitlePlace,
  DEFAULT_SUBTITLE_PLACE,
  isDefaultSubtitlePlace,
  nudgeSubtitlePlace,
  subtitleHeight,
  SUBTITLE_MOVE_LABELS,
  type SubtitleMoveDirection,
  type SubtitlePlace,
} from "@/lib/subtitlePosition";

interface PlaceControlProps {
  place: SubtitlePlace;
  /** Where the text is drawn while no height is chosen. */
  measured?: number;
  onChange: (place: SubtitlePlace) => void;
  /** Look of the buttons, so the control fits the surface it is on. */
  buttonClassName: string;
  labelId: string;
}

const ICONS = { up: ArrowUp, down: ArrowDown, left: ArrowLeft, right: ArrowRight };

/**
 * A button that can switch itself off. It stays focusable then: a disabled one
 * drops focus, and with it the next key press, out of the editor.
 */
function PlaceButton({
  off,
  onPress,
  className,
  ...props
}: {
  off: boolean;
  onPress: () => void;
  className: string;
  "aria-label"?: string;
  children: ReactNode;
}) {
  return (
    <button
      type="button"
      {...props}
      className={`${className} aria-disabled:cursor-default aria-disabled:opacity-40`}
      aria-disabled={off}
      onClick={() => {
        if (!off) onPress();
      }}
    />
  );
}

/** One step in a direction, off when the text can go no further that way. */
export function SubtitleNudgeButton({
  direction,
  place,
  measured,
  onNudge,
  className,
}: {
  direction: SubtitleMoveDirection;
  place: SubtitlePlace;
  /** Where the text is drawn while no height is chosen. */
  measured?: number;
  onNudge: (direction: SubtitleMoveDirection) => void;
  className: string;
}) {
  const t = useT();
  const Icon = ICONS[direction];
  return (
    <PlaceButton
      className={className}
      aria-label={t(SUBTITLE_MOVE_LABELS[direction])}
      off={!canNudgeSubtitlePlace(place, direction, measured)}
      onPress={() => onNudge(direction)}
    >
      <Icon className="size-4" />
    </PlaceButton>
  );
}

const AXES = { height: ["down", "up"], horizontal: ["left", "right"] } as const;

/** Moves subtitles one step at a time along one axis. */
export function SubtitlePlaceStepper({
  axis,
  place,
  measured,
  onChange,
  buttonClassName,
  labelId,
}: PlaceControlProps & { axis: keyof typeof AXES }) {
  const x = place.positionX ?? 0;
  const value =
    axis === "height"
      ? numberText(subtitleHeight(place, measured))
      : `${x > 0 ? "+" : x < 0 ? "−" : ""}${numberText(Math.abs(x))}`;
  const [back, forward] = AXES[axis].map((direction) => (
    <SubtitleNudgeButton
      key={direction}
      direction={direction}
      place={place}
      measured={measured}
      onNudge={() => onChange(nudgeSubtitlePlace(place, direction, measured))}
      className={buttonClassName}
    />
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
    <PlaceButton
      className={className}
      off={isDefaultSubtitlePlace(place)}
      onPress={() => onChange(DEFAULT_SUBTITLE_PLACE)}
    >
      {t("web.subtitles.move.reset")}
    </PlaceButton>
  );
}
