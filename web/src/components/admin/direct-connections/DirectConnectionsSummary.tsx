import type { ReactNode } from "react";

import { Skeleton } from "@/components/ui/skeleton";
import {
  useAdminDirectConnectionPeers,
  type DirectConnectionsHostStatus,
} from "@/hooks/queries/admin/directConnections";
import { useT } from "@/i18n";
import { joinList } from "@/lib/appLocale";
import { formatDateTime } from "@/lib/datetime";
import { cn } from "@/lib/utils";

import {
  ENV_DIRECT_UDP_PORT,
  REASON_LABELS,
  featureDisplay,
  readableLabel,
  type Feature,
} from "./hostLabels";

/** The dot beside a state: green when it works, amber when it works in part, grey otherwise. */
const STATE_DOT: Record<Feature["state"], string> = {
  on: "bg-emerald-500",
  degraded: "bg-amber-500",
  fallback: "bg-amber-500",
  capped: "bg-amber-500",
  off: "bg-muted-foreground/40",
  unknown: "bg-muted-foreground/40",
};

function Tile({
  label,
  className,
  children,
}: {
  label: string;
  className?: string;
  children: ReactNode;
}) {
  return (
    <div className={cn("min-w-0 space-y-1", className)}>
      <p className="text-muted-foreground text-xs">{label}</p>
      {children}
    </div>
  );
}

function Detail({ children }: { children: ReactNode }) {
  return <p className="text-muted-foreground text-xs wrap-anywhere">{children}</p>;
}

/** A state as a dot and its text, the look of the host state on the Network Access page. */
function StateValue({ state, text }: { state: Feature["state"]; text: string }) {
  return (
    <p className="inline-flex items-center gap-1.5 text-sm">
      <span aria-hidden="true" className={cn("size-2 shrink-0 rounded-full", STATE_DOT[state])} />
      {text}
    </p>
  );
}

function DeviceCount() {
  const t = useT();
  const peers = useAdminDirectConnectionPeers();
  if (peers.isLoading) return <Skeleton className="h-4 w-48" aria-busy="true" />;
  // A failed poll keeps the last count in the query; the count is hidden until a read succeeds. A
  // failed Load more leaves the count, which the first page carries. A replica that does not run
  // the engine counts nothing, which says nothing about the devices, so there is no count to show.
  const first = peers.data?.pages[0];
  if ((peers.isError && !peers.isFetchNextPageError) || !first?.engine_running) return null;
  const total = first.total;
  return (
    <p className="text-muted-foreground text-sm">
      {t("web.admin.settings.network.direct.summary.devicesConnected", {
        count: total,
        shown: total,
      })}
    </p>
  );
}

export interface DirectConnectionsSummaryProps {
  /** The saved setting is on: the direct and reachability tiles and the device count show. */
  enabled: boolean;
  /** The status read is still loading. */
  loading: boolean;
  /** The status read failed; its message shows under the tiles while the feature is off. */
  error: Error | null;
  host: DirectConnectionsHostStatus | undefined;
}

/**
 * The tiles at the top of the section: the UDP port, always; and while the feature is on, the
 * direct connections state, reachability, and the count of devices connected directly. The grid
 * sizes by its own width: one column below 22rem, port and state side by side from 22rem with
 * reachability under them, all three in a row from 40rem.
 */
export function DirectConnectionsSummary({
  enabled,
  loading,
  error,
  host,
}: DirectConnectionsSummaryProps) {
  const t = useT();
  const unavailable = t("web.admin.settings.network.direct.reason.not_available");
  const knob = host?.knobs.find((entry) => entry.env === ENV_DIRECT_UDP_PORT);
  const direct = host?.features.find((feature) => feature.feature === "direct");
  const reachability = host?.features.find((feature) => feature.feature === "reachability");

  function tileValue(show: (current: DirectConnectionsHostStatus) => ReactNode) {
    if (loading) return <Skeleton className="h-5 w-24" aria-busy="true" />;
    return host ? show(host) : <p className="text-sm">{unavailable}</p>;
  }

  const stateTile = (feature: Feature | undefined, current: DirectConnectionsHostStatus) => {
    if (!feature) return <p className="text-sm">{unavailable}</p>;
    const display = featureDisplay(t, feature, current);
    return (
      <>
        <StateValue state={feature.state} text={display.state} />
        {display.reason ? <Detail>{readableLabel(t, display.reason, REASON_LABELS)}</Detail> : null}
      </>
    );
  };

  return (
    <div className="@container space-y-3 py-4">
      <div className="grid items-start gap-x-8 gap-y-3 @[22rem]:grid-cols-[repeat(2,minmax(9rem,max-content))] @[40rem]:grid-cols-[repeat(2,minmax(9rem,max-content))_minmax(0,1fr)]">
        <Tile label={t("web.admin.settings.network.direct.knob.directUdpPort")}>
          {tileValue(() =>
            !knob ? (
              <p className="text-sm">{unavailable}</p>
            ) : knob.reason === "invalid" ? (
              <>
                <p className="text-sm">
                  {t("web.admin.settings.network.direct.reason.udp_port_invalid")}
                </p>
                {knob.requested !== undefined ? (
                  <Detail>
                    {t("web.admin.settings.network.direct.requested", { value: knob.requested })}
                  </Detail>
                ) : null}
              </>
            ) : (
              <p className="text-sm">{knob.effective}</p>
            ),
          )}
        </Tile>
        {enabled ? (
          <>
            <Tile label={t("web.admin.settings.network.direct.title")}>
              {tileValue((current) => stateTile(direct, current))}
            </Tile>
            <Tile
              label={t("web.admin.settings.network.direct.feature.reachability")}
              className="@[22rem]:col-span-2 @[40rem]:col-span-1"
            >
              {tileValue((current) => (
                <>
                  {stateTile(reachability, current)}
                  {reachability?.observed_at ? (
                    <Detail>
                      {t("web.admin.settings.network.direct.outsideObservedAt", {
                        time: formatDateTime(reachability.observed_at, { seconds: false }),
                      })}
                    </Detail>
                  ) : null}
                  {reachability?.detail ? (
                    <Detail>
                      {t("web.admin.settings.network.direct.observedAddress", {
                        address: joinList(reachability.detail.split(",")),
                      })}
                    </Detail>
                  ) : null}
                </>
              ))}
            </Tile>
          </>
        ) : null}
      </div>
      {enabled ? <DeviceCount /> : null}
      {!enabled && error ? (
        <p className="text-destructive text-sm" role="alert">
          {error.message}
        </p>
      ) : null}
    </div>
  );
}
