import { useId, useState } from "react";
import { Input } from "@/components/ui/input";
import { Label } from "@/components/ui/label";
import {
  Select,
  SelectContent,
  SelectItem,
  SelectTrigger,
  SelectValue,
} from "@/components/ui/select";
import { useT } from "@/i18n";
import { TOUCH_TARGETS } from "@/lib/touchTargets";
import { TvFieldError } from "./tvPresentation";

/** The durations offered by name, in seconds. Any other is typed under Custom. */
const CHOICES = [0, 60, 120, 300, 600, 900, 1800, 3600] as const;
const CUSTOM = "custom";

interface GuideMinDurationFieldProps {
  /** The field's own id, for whoever moves focus into it. */
  id?: string;
  /** The duration in seconds, as text: a custom one is typed. */
  value: string;
  onChange: (value: string) => void;
  /** What is wrong with the value: the form's own check, or the server's refusal. */
  error?: string;
}

/**
 * A channel's minimum guide duration: programs shorter than it that follow
 * one another are shown as one entry in the guide. A few durations by name,
 * "Show every program" for none, and Custom for any number of seconds the
 * server takes.
 */
export function GuideMinDurationField({ id, value, onChange, error }: GuideMinDurationFieldProps) {
  const t = useT();
  const selectId = useId();
  const customId = useId();
  const helpId = useId();
  const errorId = useId();
  const named = CHOICES.some((seconds) => String(seconds) === value.trim());
  // Custom stays open once chosen, though the number typed is one of the named ones.
  const [custom, setCustom] = useState(!named);
  const showCustom = custom || !named;
  const describedBy = error ? `${helpId} ${errorId}` : helpId;

  return (
    <div id={id} className="min-w-0 space-y-1.5">
      <Label htmlFor={selectId}>{t("web.admin.tv.channels.field.guideMin")}</Label>
      <div className="flex min-w-0 flex-wrap items-center gap-2">
        <Select
          value={showCustom ? CUSTOM : value.trim()}
          onValueChange={(next) => {
            if (next === CUSTOM) {
              setCustom(true);
              return;
            }
            setCustom(false);
            onChange(next);
          }}
        >
          <SelectTrigger
            id={selectId}
            className="w-56 max-w-full"
            aria-invalid={error && !showCustom ? true : undefined}
            aria-describedby={describedBy}
          >
            <SelectValue />
          </SelectTrigger>
          <SelectContent className={TOUCH_TARGETS}>
            {CHOICES.map((seconds) => (
              <SelectItem key={seconds} value={String(seconds)}>
                {seconds === 0
                  ? t("web.admin.tv.channels.guideMin.everyProgram")
                  : t("web.admin.tv.channels.guideMin.minutes", { count: seconds / 60 })}
              </SelectItem>
            ))}
            <SelectItem value={CUSTOM}>{t("web.admin.tv.channels.guideMin.custom")}</SelectItem>
          </SelectContent>
        </Select>
        {showCustom ? (
          <>
            <Label htmlFor={customId} className="sr-only">
              {t("web.admin.tv.channels.guideMin.seconds")}
            </Label>
            <Input
              id={customId}
              value={value}
              inputMode="numeric"
              autoComplete="off"
              maxLength={4}
              className="w-24"
              aria-invalid={error ? true : undefined}
              aria-describedby={describedBy}
              onChange={(event) => onChange(event.target.value)}
            />
            <span aria-hidden="true" className="text-muted-foreground text-sm">
              {t("web.admin.tv.channels.guideMin.seconds")}
            </span>
          </>
        ) : null}
      </div>
      <p id={helpId} className="text-muted-foreground text-xs wrap-anywhere">
        {t("web.admin.tv.builder.identity.guideMinHelp")}
      </p>
      <TvFieldError id={errorId}>{error}</TvFieldError>
    </div>
  );
}
