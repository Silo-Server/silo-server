import { Minus, Plus } from "lucide-react";

import { Button } from "@/components/ui/button";
import { SUBTITLE_SYNC_MAX_MS } from "@/hooks/queries/subtitleSync";
import { numberText, useT } from "@/i18n";

const SUBTITLE_OFFSET_STEP_MS = 100;

/** The signed offset number ("+100", "−100", "0") the offset message wraps with its unit. */
function formatSubtitleOffset(ms: number): string {
  if (ms === 0) return numberText(0);
  return `${ms > 0 ? "+" : "−"}${numberText(Math.abs(ms))}`;
}

export function SubtitleOffsetControl({
  labelId,
  descriptionId,
  valueMs,
  disabled,
  onChange,
}: {
  labelId: string;
  descriptionId: string;
  valueMs: number;
  disabled: boolean;
  onChange: (ms: number) => void;
}) {
  const t = useT();
  return (
    <div
      role="group"
      aria-labelledby={labelId}
      aria-describedby={descriptionId}
      className="flex items-center gap-1"
    >
      <Button
        variant="outline"
        size="icon"
        aria-label={t("web.settings.subtitleAppearance.timing.earlier", {
          ms: SUBTITLE_OFFSET_STEP_MS,
        })}
        disabled={disabled || valueMs <= -SUBTITLE_SYNC_MAX_MS}
        onClick={() => onChange(valueMs - SUBTITLE_OFFSET_STEP_MS)}
      >
        <Minus className="h-4 w-4" />
      </Button>
      <output
        aria-live="polite"
        className="min-w-[5.5rem] text-center font-mono text-sm tabular-nums"
      >
        {t("web.settings.subtitleAppearance.timing.offsetValue", {
          offset: formatSubtitleOffset(valueMs),
        })}
      </output>
      <Button
        variant="outline"
        size="icon"
        aria-label={t("web.settings.subtitleAppearance.timing.later", {
          ms: SUBTITLE_OFFSET_STEP_MS,
        })}
        disabled={disabled || valueMs >= SUBTITLE_SYNC_MAX_MS}
        onClick={() => onChange(valueMs + SUBTITLE_OFFSET_STEP_MS)}
      >
        <Plus className="h-4 w-4" />
      </Button>
      <Button
        variant="ghost"
        size="sm"
        disabled={disabled || valueMs === 0}
        onClick={() => onChange(0)}
      >
        {t("web.settings.subtitleAppearance.timing.reset")}
      </Button>
    </div>
  );
}
