import type { components } from "@/api/v2/schema";
import type { DirectConnectionsHostStatus } from "@/hooks/queries/admin/directConnections";
import type { MessageKey, Translate } from "@/i18n";
import { formatFileSize } from "@/lib/mediaFormat";

export type Feature = components["schemas"]["DirectConnectionsFeature"];
type Listener = components["schemas"]["DirectConnectionsListener"];
type DirectConnectionsKnob = components["schemas"]["DirectConnectionsKnob"];

/** A catalog key, or a name that stays as written (a protocol or product name). */
type Label = MessageKey | { name: string };

export function labelText(t: Translate, label: Label) {
  return typeof label === "string" ? t(label) : label.name;
}

export const FEATURE_LABELS: Record<Feature["feature"], Label> = {
  direct: "web.admin.settings.network.direct.title",
  engine: "web.admin.settings.network.direct.feature.engine",
  nat_mapping: "web.admin.settings.network.direct.feature.nat_mapping",
  nat_hairpin: "web.admin.settings.network.direct.feature.nat_hairpin",
  ipv4: { name: "IPv4" },
  ipv6: { name: "IPv6" },
  port_mapping: "web.admin.settings.network.direct.portMapping.label",
  reachability: "web.admin.settings.network.direct.feature.reachability",
  socket_receive_buffer: "web.admin.settings.network.direct.feature.socket_receive_buffer",
  socket_send_buffer: "web.admin.settings.network.direct.feature.socket_send_buffer",
  gso: { name: "GSO" },
  gro: { name: "GRO" },
  pmtu_fallback: "web.admin.settings.network.direct.feature.pmtu_fallback",
  cap_net_admin: "web.admin.settings.network.direct.feature.cap_net_admin",
};

export const STATE_LABELS: Record<Feature["state"], MessageKey> = {
  on: "web.admin.settings.network.direct.state.on",
  off: "web.admin.settings.network.direct.state.off",
  capped: "web.admin.settings.network.direct.state.capped",
  fallback: "web.admin.settings.network.direct.state.fallback",
  degraded: "web.admin.settings.network.direct.state.degraded",
  unknown: "web.admin.settings.network.direct.state.unknown",
};

export const REASON_LABELS = {
  disabled: "web.admin.settings.network.direct.reason.disabled",
  admin_off: "web.admin.settings.network.direct.reason.admin_off",
  kernel_unsupported: "web.admin.settings.network.direct.reason.kernel_unsupported",
  limit: "web.admin.settings.network.direct.reason.limit",
  force_failed: "web.admin.settings.network.direct.reason.force_failed",
  no_cap_net_admin: "web.admin.settings.network.direct.reason.no_cap_net_admin",
  net_admin_dropped: "web.admin.settings.network.direct.reason.net_admin_dropped",
  unsupported_platform: "web.admin.settings.network.direct.reason.unsupported_platform",
  probe_failed: "web.admin.settings.network.direct.reason.probe_failed",
  not_available: "web.admin.settings.network.direct.reason.not_available",
  no_gateway: "web.admin.settings.network.direct.reason.no_gateway",
  gateway_unsupported: "web.admin.settings.network.direct.reason.gateway_unsupported",
  mapping_varies: "web.admin.settings.network.direct.reason.mapping_varies",
  not_measured: "web.admin.settings.network.direct.reason.not_measured",
  no_outside_peer: "web.admin.settings.network.direct.reason.no_outside_peer",
  module_missing: "web.admin.settings.network.direct.reason.module_missing",
  module_not_loaded: "web.admin.settings.network.direct.reason.module_not_loaded",
  overridden: "web.admin.settings.network.direct.reason.overridden",
  kernel_error: "web.admin.settings.network.direct.reason.kernel_error",
  not_allowed: "web.admin.settings.network.direct.reason.not_allowed",
  limits_unknown: "web.admin.settings.network.direct.reason.limits_unknown",
  no_net_admin: "web.admin.settings.network.direct.reason.no_net_admin",
  helper_unavailable: "web.admin.settings.network.direct.reason.helper_unavailable",
  granted_below_request: "web.admin.settings.network.direct.reason.granted_below_request",
  not_needed: "web.admin.settings.network.direct.reason.not_needed",
  invalid: "web.admin.settings.network.direct.reason.invalid",
  invalid_default: "web.admin.settings.network.direct.reason.invalid_default",
  clamped: "web.admin.settings.network.direct.reason.clamped",
  multiple_api_replicas: "web.admin.settings.network.direct.reason.multiple_api_replicas",
  replica_census_unavailable: "web.admin.settings.network.direct.reason.replica_census_unavailable",
  replica_lease_pending: "web.admin.settings.network.direct.reason.replica_lease_pending",
  replica_lease_held: "web.admin.settings.network.direct.reason.replica_lease_held",
  udp_port_invalid: "web.admin.settings.network.direct.reason.udp_port_invalid",
  udp_port_bind_failed: "web.admin.settings.network.direct.reason.udp_port_bind_failed",
  engine_start_failed: "web.admin.settings.network.direct.reason.engine_start_failed",
  state_store_unavailable: "web.admin.settings.network.direct.reason.state_store_unavailable",
} satisfies Record<NonNullable<Feature["reason"]>, MessageKey> & Record<string, MessageKey>;

export const PORT_MAPPING_LABELS: Record<string, string> = {
  upnp: "UPnP",
  pmp: "NAT-PMP",
  pcp: "PCP",
};

export const LISTENER_LABELS: Record<Listener["listener"], Label> = {
  api: { name: "API" },
  jellyfin: { name: "Jellyfin" },
  abs: { name: "Audiobookshelf" },
  proxy: "web.admin.settings.network.direct.listener.proxy",
};

/** The label for a state or reason; a value this build does not know shows as the server sent it. */
export function readableLabel(
  t: Translate,
  value: string,
  labels: Partial<Record<string, MessageKey>>,
) {
  const key = labels[value];
  return key ? t(key) : value.replaceAll("_", " ");
}

export function congestionLabel(t: Translate, value: string) {
  return value === "off"
    ? t("web.admin.settings.network.direct.state.off")
    : value.toUpperCase() || t("web.admin.settings.network.direct.state.unknown");
}

const ENV_TCP_CONGESTION = "SILO_NET_TCP_CONGESTION";
const ENV_TCP_SEND_BUFFER = "SILO_NET_TCP_SEND_BUFFER";
export const ENV_DIRECT_UDP_PORT = "SILO_NET_DIRECT_UDP_PORT";
const ENV_DIRECT_GSO = "SILO_NET_DIRECT_GSO";
const ENV_DIRECT_BBR_LOSS = "SILO_NET_DIRECT_BBR_LOSS";
const ENV_DIRECT_RECEIVE_WINDOW = "SILO_NET_DIRECT_RECEIVE_WINDOW";
const ENV_DIRECT_ACK_DECIMATION = "SILO_NET_DIRECT_ACK_DECIMATION";

/** The plain name of a host tuning variable; a variable with no entry shows by its name alone. */
export const KNOB_LABELS: Partial<Record<string, MessageKey>> = {
  [ENV_TCP_CONGESTION]: "web.admin.settings.network.direct.knob.tcpCongestion",
  [ENV_TCP_SEND_BUFFER]: "web.admin.settings.network.direct.knob.tcpSendBuffer",
  [ENV_DIRECT_UDP_PORT]: "web.admin.settings.network.direct.knob.directUdpPort",
  [ENV_DIRECT_GSO]: "web.admin.settings.network.direct.knob.directGso",
  [ENV_DIRECT_BBR_LOSS]: "web.admin.settings.network.direct.knob.directBbrLoss",
  [ENV_DIRECT_RECEIVE_WINDOW]: "web.admin.settings.network.direct.knob.directReceiveWindow",
  [ENV_DIRECT_ACK_DECIMATION]: "web.admin.settings.network.direct.knob.directAckDecimation",
};

/** The state a knob's on or off value reads as; any other value shows as sent. */
function onOffLabel(t: Translate, value: string) {
  if (value === "on") return t("web.admin.settings.network.direct.state.on");
  if (value === "off") return t("web.admin.settings.network.direct.state.off");
  return value;
}

/**
 * A host tuning value as people read it: an algorithm name in capitals, a byte size with its
 * unit, on and off as states, and the receive window, which the server sends in MiB, as a size. A value the server sent that is none of these (a rejected
 * request, a variable this build does not know) shows as sent.
 */
export function knobValue(t: Translate, knob: DirectConnectionsKnob, value: string) {
  if (knob.env === ENV_TCP_CONGESTION) {
    return value === "off" || knob.allowed?.includes(value) ? congestionLabel(t, value) : value;
  }
  if (knob.env === ENV_TCP_SEND_BUFFER) {
    if (value === "off") return t("web.admin.settings.network.direct.state.off");
    return /^\d+$/.test(value) ? formatFileSize(Number(value), { fallback: value }) : value;
  }
  if (knob.env === ENV_DIRECT_GSO || knob.env === ENV_DIRECT_ACK_DECIMATION) {
    return onOffLabel(t, value);
  }
  if (knob.env === ENV_DIRECT_BBR_LOSS) {
    return value === "off" ? t("web.admin.settings.network.direct.state.off") : value;
  }
  if (knob.env === ENV_DIRECT_RECEIVE_WINDOW) {
    return /^\d+$/.test(value)
      ? formatFileSize(Number(value) * 1024 ** 2, { fallback: value })
      : value;
  }
  return value;
}

/** The reason a send buffer reports when it needs no increase; the row shows the Not needed state. */
export const NOT_NEEDED_REASON = "not_needed";
/** The reasons the NET_ADMIN capability row and the buffer feature rows give for a missing capability. */
const NET_ADMIN_REASONS: readonly string[] = ["no_cap_net_admin", "net_admin_dropped"];
/** A listener send buffer gives its own reason when the capability is missing. */
const LISTENER_NET_ADMIN_REASON = "no_net_admin";

/**
 * The state and reason lines a feature row shows. The NET_ADMIN capability row never repeats its
 * own name as a reason: the buffer rows that needed the capability, feature rows and listener
 * send buffers alike, say it is missing or dropped.
 */
export function featureDisplay(t: Translate, feature: Feature, host: DirectConnectionsHostStatus) {
  if (
    feature.feature === "cap_net_admin" &&
    feature.state === "off" &&
    feature.reason &&
    NET_ADMIN_REASONS.includes(feature.reason)
  ) {
    const needed =
      host.features.some(
        (other) =>
          other.feature !== "cap_net_admin" &&
          other.reason &&
          NET_ADMIN_REASONS.includes(other.reason),
      ) ||
      (host.listeners ?? []).some(
        (listener) => listener.send_buffer.reason === LISTENER_NET_ADMIN_REASON,
      );
    return {
      state: needed
        ? readableLabel(t, feature.state, STATE_LABELS)
        : t("web.admin.settings.network.direct.state.notNeeded"),
      reason: undefined,
    };
  }
  return { state: readableLabel(t, feature.state, STATE_LABELS), reason: feature.reason };
}
