import type { ReactNode } from "react";

import { AdvancedSection } from "@/components/settings/AdvancedSection";
import type { DirectConnectionsHostStatus } from "@/hooks/queries/admin/directConnections";
import { useT } from "@/i18n";
import { joinList } from "@/lib/appLocale";
import { formatDateTime } from "@/lib/datetime";
import { formatFileSize } from "@/lib/mediaFormat";
import { cn } from "@/lib/utils";

import {
  FEATURE_LABELS,
  KNOB_LABELS,
  LISTENER_LABELS,
  NOT_NEEDED_REASON,
  PORT_MAPPING_LABELS,
  REASON_LABELS,
  STATE_LABELS,
  congestionLabel,
  featureDisplay,
  knobValue,
  labelText,
  readableLabel,
  type Feature,
} from "./hostLabels";

function DiagnosticRow({
  label,
  value,
  children,
  detailsUnderValue = false,
}: {
  label: ReactNode;
  value: ReactNode;
  children: ReactNode;
  /** Keeps the detail lines directly under the value when the label runs two lines. */
  detailsUnderValue?: boolean;
}) {
  return (
    <div className="grid grid-cols-[minmax(0,1fr)_auto] items-start gap-x-6 gap-y-1 py-2">
      <dt className={cn("max-w-full min-w-0 break-words", detailsUnderValue && "row-span-2")}>
        {label}
      </dt>
      <dd className="text-end whitespace-nowrap">{value}</dd>
      <dd
        className={cn(
          "min-w-0 space-y-1 text-end break-words empty:hidden",
          detailsUnderValue ? "col-start-2" : "col-span-2",
        )}
      >
        {children}
      </dd>
    </div>
  );
}

/**
 * The probe rows that show the public IP address the probe saw, without its
 * port. A NAT mapping row that lists the engine's endpoints can name one
 * address with several ports; it is shown once.
 */
const PUBLIC_IP_FEATURES: readonly string[] = ["nat_mapping", "ipv4", "ipv6"];

/** The IP address of a `host:port` entry, with no port and no brackets. */
function ipOnly(entry: string) {
  if (entry.startsWith("[")) {
    const end = entry.indexOf("]");
    return end === -1 ? entry : entry.slice(1, end);
  }
  const colon = entry.indexOf(":");
  return colon !== -1 && colon === entry.lastIndexOf(":") ? entry.slice(0, colon) : entry;
}

function FeatureDetail({ feature }: { feature: Feature }) {
  const t = useT();
  if (!feature.detail) return null;
  const entries = feature.detail.split(",");
  let text: string;
  if (PUBLIC_IP_FEATURES.includes(feature.feature)) {
    text = t("web.admin.settings.network.direct.publicIp", {
      address: joinList([...new Set(entries.map(ipOnly))]),
    });
  } else if (feature.feature === "port_mapping") {
    text = joinList(
      entries.map((protocol) => PORT_MAPPING_LABELS[protocol] ?? protocol.toUpperCase()),
    );
  } else {
    text = feature.detail;
  }
  return <p className="text-muted-foreground text-xs">{text}</p>;
}

function FeatureRow({ feature, host }: { feature: Feature; host: DirectConnectionsHostStatus }) {
  const t = useT();
  const unknown = t("web.admin.settings.network.direct.state.unknown");
  const display = featureDisplay(t, feature, host);
  return (
    <DiagnosticRow
      label={
        feature.feature in FEATURE_LABELS
          ? labelText(t, FEATURE_LABELS[feature.feature])
          : feature.feature
      }
      value={display.state}
    >
      {display.reason ? (
        <p className="text-muted-foreground text-xs">
          {readableLabel(t, display.reason, REASON_LABELS)}
        </p>
      ) : null}
      {feature.requested !== undefined || feature.granted !== undefined ? (
        <p className="text-muted-foreground text-xs">
          {t("web.admin.settings.network.direct.requestedGranted", {
            requested: formatFileSize(Number(feature.requested), { fallback: unknown }),
            granted: formatFileSize(Number(feature.granted), { fallback: unknown }),
          })}
        </p>
      ) : null}
      <FeatureDetail feature={feature} />
      {feature.observed_at ? (
        <p className="text-muted-foreground text-xs">
          {t("web.admin.settings.network.direct.outsideObservedAt", {
            time: formatDateTime(feature.observed_at, { seconds: false }),
          })}
        </p>
      ) : null}
    </DiagnosticRow>
  );
}

/**
 * The rows of one kind (`network` or `local`) under a heading. `direct` and `reachability` are in
 * the summary, so they leave both lists; a row the server adds later lands by its own kind.
 */
export function FeatureGroup({
  kind,
  title,
  host,
}: {
  kind: Feature["kind"];
  title: string;
  host: DirectConnectionsHostStatus;
}) {
  const rows = host.features.filter(
    (feature) =>
      feature.kind === kind && feature.feature !== "direct" && feature.feature !== "reachability",
  );
  if (rows.length === 0) return null;
  return (
    <div className="space-y-2 py-4">
      <h4 className="font-medium">{title}</h4>
      <dl className="divide-border divide-y text-sm">
        {rows.map((feature) => (
          <FeatureRow key={feature.feature} feature={feature} host={host} />
        ))}
      </dl>
    </div>
  );
}

function ListenerRows({ host }: { host: DirectConnectionsHostStatus }) {
  const t = useT();
  const unknown = t("web.admin.settings.network.direct.state.unknown");
  if (!host.listeners?.length) return null;
  return (
    <div className="space-y-2">
      <h4 className="font-medium">{t("web.admin.settings.network.direct.listeners")}</h4>
      <dl className="divide-border divide-y text-sm">
        {host.listeners.map((listener) => (
          <DiagnosticRow
            key={listener.listener}
            label={
              listener.listener in LISTENER_LABELS
                ? labelText(t, LISTENER_LABELS[listener.listener])
                : listener.listener
            }
            value={t("web.admin.settings.network.direct.congestionControl", {
              state:
                listener.requested === "off"
                  ? t("web.admin.settings.network.direct.state.off")
                  : readableLabel(t, listener.state, STATE_LABELS),
            })}
          >
            {listener.requested !== "off" ? (
              <p className="text-muted-foreground text-xs">
                {t("web.admin.settings.network.direct.algorithm", {
                  algorithm:
                    listener.requested === listener.granted
                      ? congestionLabel(t, listener.granted)
                      : t("web.admin.settings.network.direct.algorithmRequestedActive", {
                          requested: congestionLabel(t, listener.requested),
                          active: congestionLabel(t, listener.granted),
                        }),
                })}
              </p>
            ) : null}
            {listener.reason ? (
              <p className="text-muted-foreground text-xs">
                {listener.errno
                  ? t("web.admin.settings.network.direct.reasonWithErrno", {
                      reason: readableLabel(t, listener.reason, REASON_LABELS),
                      errno: listener.errno,
                    })
                  : readableLabel(t, listener.reason, REASON_LABELS)}
              </p>
            ) : null}
            <p className="text-muted-foreground text-xs">
              {t("web.admin.settings.network.direct.sendBuffer", {
                state:
                  listener.send_buffer.reason === NOT_NEEDED_REASON
                    ? t("web.admin.settings.network.direct.state.notNeeded")
                    : readableLabel(t, listener.send_buffer.state, STATE_LABELS),
              })}
            </p>
            {listener.send_buffer.requested > 0 ? (
              <p className="text-muted-foreground text-xs">
                {t("web.admin.settings.network.direct.requestedGranted", {
                  requested: formatFileSize(listener.send_buffer.requested),
                  granted: formatFileSize(listener.send_buffer.granted, {
                    fallback: unknown,
                  }),
                })}
              </p>
            ) : null}
            {listener.send_buffer.reason && listener.send_buffer.reason !== NOT_NEEDED_REASON ? (
              <p className="text-muted-foreground text-xs">
                {listener.send_buffer.errno
                  ? t("web.admin.settings.network.direct.reasonWithErrno", {
                      reason: readableLabel(t, listener.send_buffer.reason, REASON_LABELS),
                      errno: listener.send_buffer.errno,
                    })
                  : readableLabel(t, listener.send_buffer.reason, REASON_LABELS)}
              </p>
            ) : null}
          </DiagnosticRow>
        ))}
      </dl>
    </div>
  );
}

function KnobRows({ host }: { host: DirectConnectionsHostStatus }) {
  const t = useT();
  return (
    <div className="space-y-2">
      <h4 className="font-medium">{t("web.admin.settings.network.direct.hostTuning")}</h4>
      <dl className="divide-border divide-y text-sm">
        {host.knobs.map((knob) => {
          const label = KNOB_LABELS[knob.env];
          return (
            <DiagnosticRow
              key={knob.env}
              detailsUnderValue
              label={
                label ? (
                  <>
                    <span className="block">{t(label)}</span>
                    <span className="text-muted-foreground block font-mono text-xs break-all">
                      {knob.env}
                    </span>
                  </>
                ) : (
                  <span className="font-mono text-xs break-all">{knob.env}</span>
                )
              }
              value={t("web.admin.settings.network.direct.effective", {
                value: knobValue(t, knob, knob.effective),
              })}
            >
              <p className="text-muted-foreground text-xs">
                {t("web.admin.settings.network.direct.defaultValue", {
                  value: knobValue(t, knob, knob.default),
                })}
              </p>
              {knob.requested !== undefined ? (
                <p className="text-muted-foreground text-xs">
                  {t("web.admin.settings.network.direct.requested", {
                    value: knobValue(t, knob, knob.requested),
                  })}
                </p>
              ) : null}
              {knob.allowed?.length ? (
                <p className="text-muted-foreground text-xs">
                  {t("web.admin.settings.network.direct.allowed", {
                    values: joinList(knob.allowed.map((value) => knobValue(t, knob, value))),
                  })}
                </p>
              ) : null}
              {knob.min !== undefined && knob.max !== undefined ? (
                <p className="text-muted-foreground text-xs">
                  {t("web.admin.settings.network.direct.range", {
                    min: knobValue(t, knob, knob.min),
                    max: knobValue(t, knob, knob.max),
                  })}
                </p>
              ) : null}
              {knob.reason ? (
                <p className="text-muted-foreground text-xs">
                  {readableLabel(t, knob.reason, REASON_LABELS)}
                </p>
              ) : null}
            </DiagnosticRow>
          );
        })}
      </dl>
    </div>
  );
}

/** The fold holding the host tuning values and the listeners, closed until it is opened. */
export function TuningAndListeners({ host }: { host: DirectConnectionsHostStatus }) {
  const t = useT();
  return (
    <AdvancedSection
      id="network-access.direct-connections.tuning"
      title={t("web.admin.settings.network.direct.hostTuningAndListeners")}
      count={host.knobs.length + (host.listeners?.length ?? 0)}
    >
      <div className="space-y-4 py-3">
        <KnobRows host={host} />
        <ListenerRows host={host} />
      </div>
    </AdvancedSection>
  );
}
