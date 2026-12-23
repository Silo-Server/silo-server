import { isRemoteBack } from "@/hooks/useRemoteBackKey";
import { useCallback, useEffect, useRef, useState } from "react";
import { Minus, Plus } from "lucide-react";
import { useT, type Translate } from "@/i18n";
import {
  AUDIOBOOK_RATE_MAX,
  AUDIOBOOK_RATE_MIN,
  AUDIOBOOK_RATE_PRESETS,
  AUDIOBOOK_RATE_STEP,
  clampAudiobookRate,
} from "./useAudiobookPrefs";
import { formatDecimal } from "@/lib/numberFormat";

const HOLD_DELAY_MS = 250;
const HOLD_REPEAT_MS = 80;

export function formatRate(t: Translate, rate: number): string {
  return t("web.audiobooks.player.rate", { rate: formatDecimal(rate, 2, 0) });
}

interface SpeedControlProps {
  value: number;
  onChange: (rate: number) => void;
}

/**
 * Audiobook playback speed popover: fine ±0.05 stepper (press-and-hold to
 * repeat) plus quick presets. The chosen rate is remembered per book by the
 * playback engine.
 */
export function SpeedControl({ value, onChange }: SpeedControlProps) {
  const t = useT();
  const [open, setOpen] = useState(false);
  const containerRef = useRef<HTMLDivElement>(null);
  const valueRef = useRef(value);
  const holdTimerRef = useRef<number | null>(null);
  const holdIntervalRef = useRef<number | null>(null);
  valueRef.current = value;

  const handleBlur = useCallback((e: React.FocusEvent) => {
    if (!containerRef.current?.contains(e.relatedTarget as Node)) {
      setOpen(false);
    }
  }, []);

  useEffect(() => {
    if (!open) return;
    const onKey = (e: KeyboardEvent) => {
      if (!isRemoteBack(e)) return;
      // Claimed, so the page-level Back key doesn't also leave the page.
      e.preventDefault();
      setOpen(false);
    };
    document.addEventListener("keydown", onKey);
    return () => document.removeEventListener("keydown", onKey);
  }, [open]);

  const step = useCallback(
    (direction: 1 | -1) => {
      onChange(clampAudiobookRate(valueRef.current + direction * AUDIOBOOK_RATE_STEP));
    },
    [onChange],
  );

  const stopHold = useCallback(() => {
    if (holdTimerRef.current != null) window.clearTimeout(holdTimerRef.current);
    if (holdIntervalRef.current != null) window.clearInterval(holdIntervalRef.current);
    holdTimerRef.current = null;
    holdIntervalRef.current = null;
  }, []);

  const startHold = useCallback(
    (direction: 1 | -1) => {
      step(direction);
      stopHold();
      holdTimerRef.current = window.setTimeout(() => {
        holdIntervalRef.current = window.setInterval(() => step(direction), HOLD_REPEAT_MS);
      }, HOLD_DELAY_MS);
    },
    [step, stopHold],
  );

  useEffect(() => stopHold, [stopHold]);

  const handlePopoverKeyDown = useCallback(
    (e: React.KeyboardEvent) => {
      if (e.key === "ArrowUp" || e.key === "ArrowRight") {
        e.preventDefault();
        step(1);
      } else if (e.key === "ArrowDown" || e.key === "ArrowLeft") {
        e.preventDefault();
        step(-1);
      }
    },
    [step],
  );

  return (
    <div ref={containerRef} className="relative" onBlur={handleBlur}>
      <button
        type="button"
        className="player-utility-btn min-w-[3.25rem] px-2 text-xs tabular-nums"
        onClick={() => setOpen((v) => !v)}
        aria-label={t("web.audiobooks.player.speed")}
        aria-expanded={open}
        aria-haspopup="dialog"
        title={t("web.audiobooks.player.speedTitle")}
      >
        {formatRate(t, value)}
      </button>

      {open && (
        <div
          role="dialog"
          aria-label={t("web.audiobooks.player.speed")}
          className="absolute end-0 bottom-full mb-2 flex w-[230px] flex-col gap-3 rounded-lg bg-black/90 px-4 py-3 shadow-xl backdrop-blur-sm"
          onKeyDown={handlePopoverKeyDown}
        >
          <div className="flex items-center justify-between">
            <StepperButton
              direction={-1}
              disabled={value <= AUDIOBOOK_RATE_MIN}
              onHoldStart={startHold}
              onHoldStop={stopHold}
            />
            <span className="min-w-[4.5rem] text-center font-mono text-lg text-white tabular-nums">
              {formatRate(t, value)}
            </span>
            <StepperButton
              direction={1}
              disabled={value >= AUDIOBOOK_RATE_MAX}
              onHoldStart={startHold}
              onHoldStop={stopHold}
            />
          </div>

          <div className="flex flex-wrap justify-center gap-1.5">
            {AUDIOBOOK_RATE_PRESETS.map((preset) => (
              <button
                key={preset}
                type="button"
                data-active={preset === value ? "true" : undefined}
                className={`rounded-full px-2.5 py-1 text-xs tabular-nums transition-colors hover:bg-white/10 focus-visible:ring-2 focus-visible:ring-white/70 focus-visible:outline-none ${
                  preset === value ? "bg-white/15 text-white" : "text-white/60"
                }`}
                onClick={() => onChange(preset)}
              >
                {formatRate(t, preset)}
              </button>
            ))}
          </div>

          <p className="text-center text-[0.6875rem] text-white/40">
            {t("web.audiobooks.player.speedRemembered")}
          </p>
        </div>
      )}
    </div>
  );
}

function StepperButton({
  direction,
  disabled,
  onHoldStart,
  onHoldStop,
}: {
  direction: 1 | -1;
  disabled: boolean;
  onHoldStart: (direction: 1 | -1) => void;
  onHoldStop: () => void;
}) {
  const t = useT();
  const Icon = direction === 1 ? Plus : Minus;
  return (
    <button
      type="button"
      aria-label={
        direction === 1 ? t("web.audiobooks.player.faster") : t("web.audiobooks.player.slower")
      }
      disabled={disabled}
      className="flex h-8 w-8 items-center justify-center rounded-full text-white/75 transition-colors hover:bg-white/10 hover:text-white focus-visible:ring-2 focus-visible:ring-white/70 focus-visible:outline-none disabled:cursor-not-allowed disabled:opacity-40"
      onPointerDown={(e) => {
        // Keep focus behavior; only pointer presses start the hold-repeat.
        if (e.button === 0 || e.pointerType !== "mouse") onHoldStart(direction);
      }}
      onPointerUp={onHoldStop}
      onPointerLeave={onHoldStop}
      onPointerCancel={onHoldStop}
      onKeyDown={(e) => {
        if (e.key === "Enter" || e.key === " ") {
          e.preventDefault();
          onHoldStart(direction);
        }
      }}
      onKeyUp={onHoldStop}
    >
      <Icon className="h-4 w-4" />
    </button>
  );
}
