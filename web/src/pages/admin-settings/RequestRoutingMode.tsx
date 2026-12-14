import { ChevronDown } from "lucide-react";

import type { RequestIntegration } from "@/api/types";
import type {
  RequestRoute,
  RequestRouteMediaType,
  RequestRouting,
  RequestRoutingMode,
} from "@/api/v2/adminRequests";
import { useT, type MessageKey } from "@/i18n";
import { Button } from "@/components/ui/button";
import {
  DropdownMenu,
  DropdownMenuContent,
  DropdownMenuRadioGroup,
  DropdownMenuRadioItem,
  DropdownMenuSeparator,
  DropdownMenuTrigger,
} from "@/components/ui/dropdown-menu";

import { serverKind } from "./requestServerModel";

const MEDIA_TYPES: readonly { value: RequestRouteMediaType; label: MessageKey; kind: string }[] = [
  { value: "movie", label: "web.admin.settings.requests.routingMode.movies", kind: "Radarr" },
  { value: "series", label: "web.admin.settings.requests.routingMode.series", kind: "Sonarr" },
];

/** Standard or Advanced. Standard is offered only while the servers allow it. */
export function RoutingModeChoice({
  routing,
  pending,
  onChange,
}: {
  routing: RequestRouting;
  pending: boolean;
  onChange: (mode: RequestRoutingMode) => void;
}) {
  const t = useT();
  const reason = routing.standard_unavailable_reason;
  const modeName = t(
    routing.mode === "standard"
      ? "web.admin.settings.requests.routingMode.standard"
      : "web.admin.settings.requests.routingMode.advanced",
  );
  return (
    <DropdownMenu>
      <DropdownMenuTrigger asChild>
        <Button
          type="button"
          variant="ghost"
          size="sm"
          disabled={pending}
          className="text-muted-foreground max-w-full"
        >
          <span className="sr-only">{t("web.admin.settings.requests.routingMode.label")}</span>
          <span className="truncate">{modeName}</span>
          <ChevronDown aria-hidden="true" />
        </Button>
      </DropdownMenuTrigger>
      <DropdownMenuContent align="end" className="w-80 max-w-[calc(100vw-2rem)]">
        <DropdownMenuRadioGroup
          value={routing.mode}
          onValueChange={(value) => {
            if (
              value !== routing.mode &&
              !pending &&
              (value === "advanced" || (value === "standard" && !reason))
            ) {
              onChange(value);
            }
          }}
        >
          <DropdownMenuRadioItem value="standard" disabled={pending || Boolean(reason)}>
            <span>
              {t("web.admin.settings.requests.routingMode.standard")}
              <span className="text-muted-foreground block text-xs">
                {t("web.admin.settings.requests.routingMode.standardDescription")}
              </span>
            </span>
          </DropdownMenuRadioItem>
          <DropdownMenuRadioItem value="advanced" disabled={pending}>
            <span>
              {t("web.admin.settings.requests.routingMode.advanced")}
              <span className="text-muted-foreground block text-xs">
                {t("web.admin.settings.requests.routingMode.advancedDescription")}
              </span>
            </span>
          </DropdownMenuRadioItem>
        </DropdownMenuRadioGroup>
        {reason ? (
          <>
            <DropdownMenuSeparator />
            <p className="text-muted-foreground px-2 py-1.5 text-xs wrap-anywhere">
              {t("web.admin.settings.requests.routingMode.standardUnavailable", { reason })}
            </p>
          </>
        ) : null}
      </DropdownMenuContent>
    </DropdownMenu>
  );
}

/**
 * What Standard does, one line per media type: its server, and where its 4K
 * copies go.
 */
export function StandardRoutingSummary({
  routing,
  servers,
  routes,
}: {
  routing: RequestRouting;
  servers: readonly RequestIntegration[];
  routes: readonly RequestRoute[];
}) {
  const t = useT();
  const name = (id: string | undefined) => servers.find((server) => server.id === id)?.name;
  const pausedRules = routes.filter((route) => !route.is_fallback && route.enabled).length;
  const isArr = (id: string | undefined) => {
    const server = servers.find((candidate) => candidate.id === id);
    return server !== undefined && serverKind(server) !== "";
  };
  // The 4K hint matters only while a Radarr or Sonarr media type has no 4K
  // server; another plugin (Seerr) handles 4K itself.
  const missing4K = routing.standard.some(
    (d) => isArr(d.hd_integration_id) && !d.uhd_integration_id,
  );
  if (routing.standard_unavailable_reason) {
    // Saved as Standard while a server change was being made: the rules decide
    // until an admin picks.
    return (
      <p className="text-muted-foreground pt-3 text-sm">
        {t("web.admin.settings.requests.routingMode.standardBlocked", {
          reason: routing.standard_unavailable_reason,
        })}
      </p>
    );
  }
  return (
    <div className="space-y-3 pt-3">
      <ul
        aria-label={t("web.admin.settings.requests.routingMode.summaryLabel")}
        className="space-y-2"
      >
        {MEDIA_TYPES.map((type) => {
          const destination = routing.standard.find((d) => d.media_type === type.value);
          const hd = name(destination?.hd_integration_id);
          const uhd = name(destination?.uhd_integration_id);
          const problem = t(
            uhd
              ? "web.admin.settings.requests.routingMode.onlyUhdServer"
              : "web.admin.settings.requests.routingMode.noServer",
            { kind: type.kind },
          );
          return (
            <li key={type.value} className="border-border/70 rounded-lg border px-3 py-2 text-sm">
              <span className="font-medium">{t(type.label)}</span>
              {hd ? (
                <>
                  {" → "}
                  {hd}
                </>
              ) : (
                <span className="text-muted-foreground"> {problem}</span>
              )}
              {hd || uhd ? (
                <span className="text-muted-foreground block text-xs">
                  {uhd
                    ? t("web.admin.settings.requests.routingMode.uhdServer", { server: uhd })
                    : t("web.admin.settings.requests.routingMode.noUhd")}
                </span>
              ) : null}
            </li>
          );
        })}
      </ul>
      {routing.standard.some((d) => d.media_type === "series" && isArr(d.hd_integration_id)) ? (
        <p className="text-muted-foreground text-xs">
          {t("web.admin.settings.requests.routingMode.animeNote")}
        </p>
      ) : null}
      {missing4K ? (
        <p className="text-muted-foreground text-xs">
          {t("web.admin.settings.requests.routingMode.uhdNote")}
        </p>
      ) : null}
      {pausedRules > 0 ? (
        <p className="text-muted-foreground text-xs">
          {t("web.admin.settings.requests.routingMode.pausedRules", {
            count: pausedRules,
            count_text: pausedRules,
          })}
        </p>
      ) : null}
    </div>
  );
}
