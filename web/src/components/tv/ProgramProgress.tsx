import { useT } from "@/i18n";
import { cn } from "@/lib/utils";
import { timeLeft } from "./programText";

interface ProgramProgressProps {
  /** The program the bar is for, for its accessible name. */
  title: string;
  /** How far through the program the channel is, 0 to 1. */
  value: number;
  endMs: number;
  nowMs: number;
  className?: string;
  /** The bar's fill; the channel's accent on a page surface, plain over artwork. */
  fillClassName?: string;
}

/** How far through a program a channel is, as a bar a screen reader can read. */
export function ProgramProgress({
  title,
  value,
  endMs,
  nowMs,
  className,
  fillClassName = "bg-primary",
}: ProgramProgressProps) {
  const t = useT();
  const percent = Math.round(Math.min(1, Math.max(0, value)) * 100);
  return (
    <div
      role="progressbar"
      aria-label={t("web.tv.progress.label", { title })}
      aria-valuemin={0}
      aria-valuemax={100}
      aria-valuenow={percent}
      aria-valuetext={t("web.tv.progress.timeLeft", { time: timeLeft(endMs, nowMs) })}
      className={cn("h-1 overflow-hidden rounded-full", className)}
    >
      <div
        className={cn(
          "h-full rounded-full transition-[width] duration-500 motion-reduce:transition-none",
          fillClassName,
        )}
        style={{ width: `${percent}%` }}
      />
    </div>
  );
}
