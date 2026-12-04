import { RotateCw } from "lucide-react";

import { useT } from "@/i18n";
import { cn } from "@/lib/utils";

/**
 * Small amber chip marking a setting whose value is only read at startup.
 * Driven by the compiled restart-required key list (see `useRestartKeys`) so
 * the fact never has to be hand-copied into a field hint.
 *
 * It never grows wider than its row: a label longer than the row, such as one
 * long word at a large text size, wraps inside the chip instead of running
 * past the screen.
 */
export function RestartBadge({ className }: { className?: string }) {
  const t = useT();
  const restartTitle = t("web.settings.restartBadge.title");
  return (
    <span
      title={restartTitle}
      aria-label={restartTitle}
      className={cn(
        "inline-flex max-w-full shrink-0 items-center gap-1 rounded-md border border-amber-500/25",
        "bg-amber-500/10 px-1.5 py-0.5 text-xs font-medium tracking-wide",
        "text-amber-600 dark:text-amber-400",
        className,
      )}
    >
      {/* One label line tall, so a wrapped label keeps the icon beside its first line. */}
      <span className="flex h-lh shrink-0 items-center self-start">
        <RotateCw className="size-2.5" aria-hidden="true" />
      </span>
      {/* The label, not the icon, is the badge's baseline, so text aligned on it lines up. */}
      <span className="min-w-0 self-baseline break-words">
        {t("web.settings.restartBadge.label")}
      </span>
    </span>
  );
}
