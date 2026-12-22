import { Lock } from "lucide-react";
import { useT } from "@/i18n";
import { ROW_ORIGIN_LABELS, type RowOrigin } from "@/lib/homeRows/rowOrigin";
import { cn } from "@/lib/utils";

/**
 * Tag telling a profile whether a Home row comes from the server or was added
 * by this profile itself, and whether this profile's changes locked a server
 * row, so the server's updates no longer reach it. Never shown on the admin surface, where every row
 * belongs to the server.
 */
export function RowOriginBadge({ origin, className }: { origin: RowOrigin; className?: string }) {
  const t = useT();
  if (origin === "yours") {
    return (
      <span
        className={cn(
          "bg-info/15 text-info ring-info/30 inline-flex h-[22px] shrink-0 items-center rounded-full px-2 text-xs font-semibold ring-1 ring-inset",
          className,
        )}
      >
        {t(ROW_ORIGIN_LABELS.yours)}
      </span>
    );
  }
  if (origin === "locked") {
    return (
      <span
        title={t("web.home.rows.line.lockedHint")}
        className={cn(
          "bg-warning/15 text-warning ring-warning/30 inline-flex h-[22px] shrink-0 items-center gap-1 rounded-full px-2 text-xs font-semibold ring-1 ring-inset",
          className,
        )}
      >
        <Lock className="size-3" aria-hidden />
        {t(ROW_ORIGIN_LABELS.locked)}
      </span>
    );
  }
  return (
    <span
      className={cn(
        "bg-muted/70 text-muted-foreground ring-border inline-flex h-[22px] shrink-0 items-center rounded-full px-2 text-xs font-semibold ring-1 ring-inset",
        className,
      )}
    >
      {t(ROW_ORIGIN_LABELS.server)}
    </span>
  );
}
