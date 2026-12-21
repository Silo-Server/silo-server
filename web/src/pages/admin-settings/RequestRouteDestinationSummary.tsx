import type { RequestIntegration } from "@/api/types";
import { useT } from "@/i18n";
import type { RoutingScope } from "./RequestRuleEditor";
import { RequestServerBadge } from "./RequestServerBadge";

/** The same destination column for single-server and multi-version rules. */
export function RequestRouteDestinationSummary({
  scope,
  server,
  version,
}: {
  scope: RoutingScope;
  server?: RequestIntegration;
  version: string;
}) {
  const t = useT();
  return (
    <span className="flex min-w-0 items-center gap-2 wrap-anywhere">
      {server ? (
        <RequestServerBadge
          server={server}
          installations={scope.installations}
          className="size-6 text-[0.625rem] sm:size-7 sm:text-[0.6875rem]"
        />
      ) : null}
      <span className="min-w-0 text-sm">
        <span className="text-foreground font-medium">
          {server?.name ?? t("web.admin.settings.requests.model.missingServer")}
        </span>
        <span className="text-muted-foreground block text-xs">{version}</span>
      </span>
    </span>
  );
}
