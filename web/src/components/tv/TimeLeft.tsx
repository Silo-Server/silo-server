import { useServerNow } from "@/hooks/useServerNow";
import { useT } from "@/i18n";
import { timeLeft, timeLeftExact } from "./programText";

const MINUTE_MS = 60_000;

interface TimeLeftProps {
  /** When the program ends, on the server's clock. */
  endMs: number;
  /** Now, as the page has it: good to its own tick, which can be many seconds. */
  nowMs: number;
  className?: string;
}

/**
 * "37m left", and under a minute "12s left", counted by the second. The
 * page's clock ticks every twenty seconds, which is right for minutes and
 * says "1m left" all through a twelve-second clip; the last minute and a
 * half keeps a clock of its own.
 */
export function TimeLeft({ endMs, nowMs, className }: TimeLeftProps) {
  const t = useT();
  if (endMs - nowMs < 1.5 * MINUTE_MS) return <SecondsLeft endMs={endMs} className={className} />;
  return (
    <span className={className}>
      {t("web.tv.progress.timeLeft", { time: timeLeft(endMs, nowMs) })}
    </span>
  );
}

function SecondsLeft({ endMs, className }: Omit<TimeLeftProps, "nowMs">) {
  const t = useT();
  const nowMs = useServerNow(1_000);
  // Ended: nothing is left to say until the caller draws what follows.
  if (nowMs >= endMs) return null;
  return (
    <span className={className}>
      {t("web.tv.progress.timeLeft", { time: timeLeftExact(t, endMs, nowMs) })}
    </span>
  );
}
