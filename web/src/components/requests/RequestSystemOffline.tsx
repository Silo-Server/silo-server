import { CircleAlert } from "lucide-react";
import type { RequestSystemStatus } from "@/api/requestSystem";
import { useT } from "@/i18n";
import { cn } from "@/lib/utils";

/** Says that the plugin that runs requests can't take any now. */
export function RequestSystemOffline({
  status,
  className,
}: {
  status: RequestSystemStatus | undefined;
  className?: string;
}) {
  const t = useT();
  if (!status?.active || status.ready) return null;
  return (
    <p
      role="status"
      className={cn("bg-muted/50 flex items-start gap-2 rounded-lg px-3 py-2.5 text-sm", className)}
    >
      <CircleAlert className="mt-0.5 size-4 shrink-0" aria-hidden="true" />
      <span className="wrap-anywhere">
        {status.name
          ? t("web.requests.system.offline", { name: status.name })
          : t("web.requests.system.offlineUnnamed")}
      </span>
    </p>
  );
}
