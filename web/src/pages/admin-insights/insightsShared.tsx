import type { ReactNode } from "react";
import { AlertCircle, ArrowDown, Info } from "lucide-react";

import { Button } from "@/components/ui/button";
import { useT } from "@/i18n";
import { cn } from "@/lib/utils";

import { formatRatePercentNumber } from "./insightsHelpers";

export function InsightKpiCard({
  label,
  value,
  subtext,
  onClick,
  accent,
}: {
  label: string;
  value: string;
  subtext?: ReactNode;
  onClick?: () => void;
  accent?: "default" | "success" | "warning" | "info";
}) {
  return (
    <div
      className={cn(
        "surface-panel rounded-2xl border-0 p-4",
        onClick && "hover:bg-muted/70 relative",
      )}
    >
      {onClick && (
        <button
          type="button"
          aria-label={label}
          onClick={onClick}
          className="text-muted-foreground hover:text-foreground focus-visible:ring-ring absolute inset-0 flex cursor-pointer justify-end rounded-2xl p-4 focus-visible:ring-2 focus-visible:outline-none"
        >
          <ArrowDown className="size-3.5" />
        </button>
      )}
      <div className={cn("text-muted-foreground text-[0.6875rem] font-medium", onClick && "pe-5")}>
        {label}
      </div>
      <div
        className={cn(
          "mt-1 text-2xl font-extrabold tracking-tight tabular-nums",
          accent === "success" && "text-success-label",
          accent === "warning" && "text-warning-label",
          accent === "info" && "text-info-label",
        )}
      >
        {value}
      </div>
      {subtext ? (
        <div className="text-muted-foreground mt-1 text-xs tabular-nums">{subtext}</div>
      ) : null}
    </div>
  );
}

export function InsightNoticeBanner({
  message,
  className,
}: {
  message: string;
  className?: string;
}) {
  return (
    <div
      className={cn(
        "border-border/70 bg-muted/35 text-muted-foreground flex items-start gap-2.5 rounded-xl border px-3.5 py-2.5 text-xs leading-relaxed",
        className,
      )}
    >
      <Info className="mt-0.5 h-3.5 w-3.5 shrink-0" />
      <span>{message}</span>
    </div>
  );
}

export function InsightSectionError({ error, onRetry }: { error: unknown; onRetry?: () => void }) {
  const t = useT();
  const detail = error instanceof Error ? error.message : t("web.admin.insights.loadError");
  return (
    <div className="surface-panel flex flex-col items-center justify-center gap-3 rounded-2xl border-0 px-4 py-10 text-center">
      <AlertCircle className="text-destructive h-7 w-7" />
      <div className="space-y-1">
        <p className="text-sm font-semibold">{t("web.admin.insights.loadError")}</p>
        <p className="text-muted-foreground max-w-md text-xs">{detail}</p>
      </div>
      {onRetry ? (
        <Button variant="outline" size="sm" onClick={onRetry}>
          {t("web.admin.insights.retry")}
        </Button>
      ) : null}
    </div>
  );
}

/** A share of a total as a small bar and a percentage, for table cells. */
export function ShareBar({ share }: { share: number }) {
  const t = useT();
  const pct = Math.max(0, Math.min(100, share * 100));
  return (
    <div className="inline-flex items-center justify-end gap-2">
      <div className="bg-muted h-1.5 w-16 overflow-hidden rounded-full forced-colors:bg-transparent forced-colors:outline forced-colors:outline-[CanvasText]">
        <div
          className="bg-primary h-full rounded-full forced-colors:bg-[CanvasText]"
          style={{ width: `${pct}%` }}
        />
      </div>
      <span className="w-10 text-end">
        {t("web.admin.insights.percent", { value: formatRatePercentNumber(share) })}
      </span>
    </div>
  );
}
