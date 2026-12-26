import { useId } from "react";

import { LiveStreamCountInput } from "@/components/admin/LiveStreamCountInput";
import { StreamBitrateLimitInput } from "@/components/StreamBitrateLimitInput";
import { Input } from "@/components/ui/input";
import { Label } from "@/components/ui/label";
import { Switch } from "@/components/ui/switch";
import { numberText, useT } from "@/i18n";
import { cn } from "@/lib/utils";

interface ToggleRowProps {
  label: string;
  description: string;
  checked: boolean;
  onCheckedChange: (checked: boolean) => void;
  disabled?: boolean;
}

/**
 * A labeled switch in a bordered row. Below `lg` the whole row is the switch's
 * `<label>`, so a tap anywhere on it flips the switch; from `lg` up only the
 * switch takes the pointer, as before.
 */
export function ToggleRow({
  label,
  description,
  checked,
  onCheckedChange,
  disabled,
}: ToggleRowProps) {
  const descriptionId = useId();
  return (
    <label
      className={cn(
        "border-border flex items-center justify-between gap-4 rounded-lg border px-3 py-2.5 lg:pointer-events-none",
        !disabled && "max-lg:cursor-pointer",
      )}
    >
      <span className="min-w-0">
        <span className="block text-sm font-medium">{label}</span>
        <span id={descriptionId} className="text-muted-foreground block text-xs">
          {description}
        </span>
      </span>
      <Switch
        checked={checked}
        onCheckedChange={onCheckedChange}
        disabled={disabled}
        aria-label={label}
        aria-describedby={descriptionId}
        className="lg:pointer-events-auto"
      />
    </label>
  );
}

export function StreamBitrateLimitField({
  id,
  label,
  hint,
  value,
  onChange,
}: {
  id: string;
  label: string;
  hint: string;
  value: number | null;
  onChange: (kbps: number | null) => void;
}) {
  return (
    <div className="space-y-2">
      <Label htmlFor={id}>{label}</Label>
      <StreamBitrateLimitInput id={id} label={label} value={value} onValueChange={onChange} />
      <p className="text-muted-foreground text-xs">{hint}</p>
    </div>
  );
}

interface LimitFieldProps {
  id: string;
  label: string;
  hint: string;
  value: number;
  onChange: (value: number) => void;
}

/** A whole number of at least 0; an emptied box is 0. */
function LimitInput({
  id,
  value,
  onChange,
  className,
}: Pick<LimitFieldProps, "id" | "value" | "onChange"> & { className?: string }) {
  return (
    <Input
      id={id}
      aria-describedby={id + "-hint"}
      type="number"
      min={0}
      value={value}
      className={className}
      onChange={(event) => {
        const raw = event.target.value;
        if (raw === "") {
          if (event.target.validity.badInput) return;
          onChange(0);
          return;
        }
        if (!/^\d+$/.test(raw)) return;
        const next = Number(raw);
        if (Number.isSafeInteger(next)) onChange(next);
      }}
    />
  );
}

type LimitControl = Pick<LimitFieldProps, "value" | "onChange">;

interface SwitchControl {
  checked: boolean;
  onCheckedChange: (checked: boolean) => void;
}

/** A limit in a bordered row, beside the switches it is listed with. */
function LimitRow({ id, label, hint, ...input }: LimitFieldProps) {
  return (
    <div className="border-border flex items-center justify-between gap-4 rounded-lg border px-3 py-2.5">
      <div className="min-w-0">
        <Label htmlFor={id}>{label}</Label>
        <p className="text-muted-foreground text-xs" id={id + "-hint"}>
          {hint}
        </p>
      </div>
      <LimitInput id={id} className="w-24 shrink-0" {...input} />
    </div>
  );
}

/** A live stream count in a bordered row. */
function LiveCountRow({ id, label, hint, ...input }: LimitFieldProps) {
  return (
    <div className="border-border flex flex-wrap items-center justify-between gap-x-4 gap-y-2 rounded-lg border px-3 py-2.5">
      <div className="min-w-0">
        <Label htmlFor={id}>{label}</Label>
        <p className="text-muted-foreground text-xs" id={id + "-hint"}>
          {hint}
        </p>
      </div>
      <LiveStreamCountInput id={id} label={label} describedBy={id + "-hint"} {...input} />
    </div>
  );
}

/** The total with the live streams that count toward it, and what may be transcoded. */
export function StreamLimitFields({
  streams,
  live,
  transcodes,
  videoTranscoding,
  audioTranscoding,
}: {
  streams: LimitControl;
  live: LimitControl;
  transcodes: LimitControl;
  videoTranscoding: SwitchControl;
  audioTranscoding: SwitchControl;
}) {
  const t = useT();
  // No more of a kind can play at once than the total allows.
  const within = (limit: number, hint: string) =>
    streams.value > 0 && limit > streams.value
      ? t("web.admin.streamLimits.aboveTotal", { total_text: numberText(streams.value) })
      : hint;
  return (
    <div className="space-y-3">
      <LimitRow
        id="group-streams"
        label={t("web.admin.streamLimits.total")}
        hint={t("web.admin.streamLimits.totalHint")}
        {...streams}
      />
      <div className="border-border ms-3 space-y-3 border-s ps-4 sm:ms-4 sm:ps-5">
        <h3 className="text-xs font-semibold">{t("web.admin.streamLimits.headingLive")}</h3>
        <LiveCountRow
          id="group-live-streams"
          label={t("web.admin.streamLimits.conditional")}
          hint={t("web.admin.streamLimits.conditionalMemberHelp")}
          {...live}
        />
      </div>
      <ToggleRow
        label={t("web.admin.access.groups.streams.videoTranscode")}
        description={t("web.admin.access.groups.streams.videoTranscodeDescription")}
        {...videoTranscoding}
      />
      {videoTranscoding.checked ? (
        <LimitRow
          id="group-transcodes"
          label={t("web.admin.streamLimits.video")}
          hint={within(transcodes.value, t("web.admin.streamLimits.zeroTotal"))}
          {...transcodes}
        />
      ) : null}
      <ToggleRow
        label={t("web.admin.access.groups.streams.audioTranscode")}
        description={t("web.admin.access.groups.streams.audioTranscodeDescription")}
        {...audioTranscoding}
      />
    </div>
  );
}
