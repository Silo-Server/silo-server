import type { ReactNode } from "react";
import { ArrowDown, ArrowLeft, ArrowRight, ArrowUp } from "lucide-react";
import { numberText, useT } from "@/i18n";
import {
  isMoved,
  nudgeSubtitlePlace,
  subtitleHeight,
  SUBTITLE_MOVE_LABELS,
  UNMOVED,
  type DrawnSubtitle,
  type SubtitleMoveDirection,
  type SubtitlePlace,
} from "@/lib/subtitlePosition";

interface PlaceControlProps {
  place: SubtitlePlace;
  /** Where the text is drawn now. */
  drawn: DrawnSubtitle;
  onChange: (place: SubtitlePlace) => void;
  /** The text on screen can't be moved, so every button is off. */
  disabled?: boolean;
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
  drawn,
  onChange,
  disabled = false,
  className,
}: PlaceControlProps & { direction: SubtitleMoveDirection; className: string }) {
  const t = useT();
  const Icon = ICONS[direction];
  const next = nudgeSubtitlePlace(place, direction, drawn);
  return (
    <PlaceButton
      className={className}
      aria-label={t(SUBTITLE_MOVE_LABELS[direction])}
      off={disabled || next === null}
      onPress={() => next && onChange(next)}
    >
      <Icon className="size-4" />
    </PlaceButton>
  );
}

const AXES = { height: ["down", "up"], horizontal: ["left", "right"] } as const;

/** Moves subtitles one step at a time along one axis. */
export function SubtitlePlaceStepper({
  axis,
  labelId,
  buttonClassName,
  ...control
}: PlaceControlProps & {
  axis: keyof typeof AXES;
  labelId: string;
  /** Look of the buttons, so the control fits the surface it is on. */
  buttonClassName: string;
}) {
  const { place, drawn } = control;
  const x = place.positionX ?? 0;
  const value =
    axis === "height"
      ? numberText(subtitleHeight(place, drawn))
      : `${x > 0 ? "+" : x < 0 ? "−" : ""}${numberText(Math.abs(x))}`;
  const [back, forward] = AXES[axis].map((direction) => (
    <SubtitleNudgeButton
      key={direction}
      direction={direction}
      {...control}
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

/** Takes a move back: the text returns to the preset. */
export function SubtitlePlaceReset({
  place,
  onChange,
  disabled = false,
  className,
}: Omit<PlaceControlProps, "drawn"> & { className: string }) {
  const t = useT();
  return (
    <PlaceButton
      className={className}
      off={disabled || !isMoved(place)}
      onPress={() => onChange(UNMOVED)}
    >
      {t("web.subtitles.move.reset")}
    </PlaceButton>
  );
}
