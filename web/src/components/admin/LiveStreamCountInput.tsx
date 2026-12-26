import { useState } from "react";

import { Input } from "@/components/ui/input";
import {
  Select,
  SelectContent,
  SelectItem,
  SelectTrigger,
  SelectValue,
} from "@/components/ui/select";
import { useT } from "@/i18n";
import { cn } from "@/lib/utils";

/** A live stream count without a limit; 0 is none (models.UnlimitedLiveStreams). */
export const UNLIMITED_LIVE_STREAMS = -1;
export const DEFAULT_LIVE_STREAM_PRIORITY = 50;
const MAX_LIVE_STREAM_PRIORITY = 100;
/** The highest count the server stores (AdminAccountPolicyInput). */
const MAX_LIVE_STREAMS = 2147483647;

/** A whole number in a box. While what is typed is none, the last one stays. */
function WholeNumberInput({
  id,
  value,
  min,
  max,
  onChange,
  className,
  ...aria
}: {
  id: string;
  value: number;
  min: number;
  max: number;
  onChange: (value: number) => void;
  className?: string;
  "aria-label"?: string;
  "aria-describedby"?: string;
}) {
  // Kept as typed, so that a box can be emptied to type another number.
  const [text, setText] = useState(String(value));
  // A value that changed from outside, as Discard does, replaces what was typed.
  const [seen, setSeen] = useState(value);
  if (value !== seen) {
    setSeen(value);
    if (text === "" || Number(text) !== value) setText(String(value));
  }
  return (
    <Input
      id={id}
      type="number"
      inputMode="numeric"
      min={min}
      max={max}
      step={1}
      required
      className={cn("w-24", className)}
      value={text}
      onChange={(event) => {
        const raw = event.target.value;
        if (raw === "" ? event.target.validity.badInput : !/^\d+$/.test(raw)) return;
        const next = Math.min(Number(raw), max);
        setText(raw === "" ? "" : String(next));
        if (raw !== "" && next >= min) onChange(next);
      }}
      onBlur={() => setText(String(value))}
      {...aria}
    />
  );
}

/** How many live streams: none, any number, or up to one. */
export function LiveStreamCountInput({
  id,
  label,
  value,
  onChange,
  describedBy,
}: {
  id: string;
  label: string;
  value: number;
  onChange: (value: number) => void;
  describedBy?: string;
}) {
  const t = useT();
  return (
    <div className="flex items-center gap-2">
      <Select
        value={value === 0 ? "off" : value < 0 ? "unlimited" : "limit"}
        onValueChange={(mode) =>
          onChange(mode === "off" ? 0 : mode === "unlimited" ? UNLIMITED_LIVE_STREAMS : 1)
        }
      >
        <SelectTrigger id={id} className="w-36" aria-describedby={describedBy}>
          <SelectValue />
        </SelectTrigger>
        <SelectContent>
          <SelectItem value="off">{t("web.profiles.userPolicy.notAllowed")}</SelectItem>
          <SelectItem value="unlimited">
            {t("web.admin.users.detail.access.value.unlimited")}
          </SelectItem>
          <SelectItem value="limit">{t("web.admin.users.detail.access.playback.upTo")}</SelectItem>
        </SelectContent>
      </Select>
      {value <= 0 ? null : (
        <WholeNumberInput
          id={id + "-count"}
          aria-label={label}
          className="w-20"
          min={1}
          max={MAX_LIVE_STREAMS}
          value={value}
          onChange={onChange}
        />
      )}
    </div>
  );
}

/** How many live streams are reserved: always a number, as every source has a limit. */
export function ReservedLiveStreamsInput({
  id,
  value,
  onChange,
}: {
  id: string;
  value: number;
  onChange: (value: number) => void;
}) {
  return (
    <WholeNumberInput id={id} value={value} min={0} max={MAX_LIVE_STREAMS} onChange={onChange} />
  );
}

export function LiveStreamPriorityInput({
  id,
  value,
  onChange,
  describedBy,
}: {
  id: string;
  value: number;
  onChange: (value: number) => void;
  describedBy?: string;
}) {
  return (
    <WholeNumberInput
      id={id}
      value={value}
      min={0}
      max={MAX_LIVE_STREAM_PRIORITY}
      onChange={onChange}
      aria-describedby={describedBy}
    />
  );
}
