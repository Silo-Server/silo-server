import type {
  PluginAdminForm,
  PluginCapability,
  PluginInstallation,
  RequestIntegration,
} from "@/api/types";
import type { RequestRoute, RequestRouteMediaType, RequestRouting } from "@/api/v2/adminRequests";
import { t } from "@/i18n";
import type { Tier } from "./requestRoutingModel";

/** Every request server is fulfilled by a plugin exposing this capability. */
export const REQUEST_ROUTER_CAPABILITY = "request_router.v1";

/** Compatibility fields owned by the built-in router. */
export const ROUTING_OWNED_CONFIG_KEYS = [
  "is_default",
  "is_default_4k",
  "is_4k",
  "anime_enabled",
  "anime_root_folder",
  "anime_quality_profile_id",
  "anime_tags",
];
export const SERVICE_KIND_KEY = "service_kind";

export interface RequestRouterInstallation {
  installationID: number;
  pluginID: string;
  capability: PluginCapability;
}

/**
 * One entry per request_router.v1 capability across the installed plugins, so
 * one installation exposing two capabilities offers two server types.
 */
export function requestRouterInstallations(
  installations: PluginInstallation[],
): RequestRouterInstallation[] {
  const out: RequestRouterInstallation[] = [];
  for (const installation of installations) {
    for (const capability of installation.capabilities ?? []) {
      if (
        capability.type === REQUEST_ROUTER_CAPABILITY ||
        capability.id === REQUEST_ROUTER_CAPABILITY
      ) {
        out.push({ installationID: installation.id, pluginID: installation.plugin_id, capability });
      }
    }
  }
  return out;
}

export function installationOptionLabel(entry: RequestRouterInstallation): string {
  return entry.capability.display_name || entry.pluginID;
}

/**
 * The select value for a server type: installation and capability together,
 * since the installation alone collides when it exposes two capabilities.
 */
export function installationOptionValue(entry: RequestRouterInstallation): string {
  return `${entry.installationID}:${entry.capability.id}`;
}

/**
 * The installed capability a server is bound to. Matches the capability too
 * when one is recorded, and otherwise adopts the installation's capability.
 */
export function serverInstallation(
  installations: readonly RequestRouterInstallation[],
  installationId: number | undefined,
  capabilityId: string | undefined,
): RequestRouterInstallation | undefined {
  if (!installationId) return undefined;
  return (
    installations.find(
      (entry) => entry.installationID === installationId && entry.capability.id === capabilityId,
    ) ?? installations.find((entry) => entry.installationID === installationId)
  );
}

/**
 * Whether servers of this type need an API key: every type does unless its
 * plugin declares it works without one. An unknown type needs one.
 */
export function serverNeedsAPIKey(entry: RequestRouterInstallation | undefined): boolean {
  return !entry?.capability.request_router?.api_key_optional;
}

/**
 * Whether servers of this type need a URL: every type does unless its plugin
 * declares it works without one. An unknown type needs one.
 */
export function serverNeedsBaseURL(entry: RequestRouterInstallation | undefined): boolean {
  return !entry?.capability.request_router?.base_url_optional;
}

export function serverConfigSchema(entry: RequestRouterInstallation | undefined): {
  descriptor?: PluginAdminForm;
  jsonSchema?: string;
} {
  const schema = entry?.capability.config_schema?.[0];
  return { descriptor: schema?.admin_form, jsonSchema: schema?.json_schema };
}

export function serverKind(server: Pick<RequestIntegration, "plugin_config">): string {
  const kind = server.plugin_config?.[SERVICE_KIND_KEY];
  return typeof kind === "string" ? kind.trim() : "";
}

export function serviceKindLabel(kind: string, descriptor?: PluginAdminForm): string {
  return (
    descriptor?.fields
      .find((field) => field.key === SERVICE_KIND_KEY)
      ?.options?.find((option) => option.value === kind)?.label || kind
  );
}

export function serverTypeLabel(
  server: RequestIntegration,
  installations: RequestRouterInstallation[],
): string {
  const entry = serverInstallation(installations, server.installation_id, server.capability_id);
  const kind = serverKind(server);
  if (kind) return serviceKindLabel(kind, serverConfigSchema(entry).descriptor);
  return entry
    ? installationOptionLabel(entry)
    : t("web.admin.settings.requests.servers.typeFallback");
}

export function serverServesMediaType(
  server: RequestIntegration,
  mediaType: RequestRouteMediaType,
): boolean {
  const types = server.supported_media_types ?? [];
  return types.length === 0 || types.includes(mediaType);
}

/**
 * Whether the server is marked 4K ("4K server" on, or the plugin's older 4K
 * default switch). Routing sends 4K versions only to these, and HD versions
 * only to the others.
 */
export function serverIs4K(server: Pick<RequestIntegration, "plugin_config">): boolean {
  return ["is_4k", "is_default_4k"].some((key) => {
    const flag = server.plugin_config?.[key];
    return flag === true || flag === "true";
  });
}

/** Plugins that choose their own destination can handle either tier. */
export function serverFitsTier(
  server: Pick<RequestIntegration, "plugin_config">,
  tier: Tier,
): boolean {
  return serverKind(server) === "" || serverIs4K(server) === (tier === "uhd");
}

/**
 * Whether the server could take a request right now: switched on, bound to a
 * plugin, and holding an API key unless its plugin needs none. Anything less
 * reads "Needs setup".
 */
export function serverReady(
  server: RequestIntegration,
  installations: readonly RequestRouterInstallation[],
): boolean {
  if (!server.enabled || !server.installation_id) return false;
  return (
    Boolean(server.has_api_key) ||
    !serverNeedsAPIKey(
      serverInstallation(installations, server.installation_id, server.capability_id),
    )
  );
}

function routeUsage(route: RequestRoute, serverId: string): string | null {
  const hd = route.hd.integration_id === serverId;
  const uhd = route.uhd.integration_id === serverId;
  if (!hd && !uhd) return null;
  const name = route.is_fallback
    ? t("web.admin.settings.requests.shared.everythingElse")
    : route.name;
  return t("web.admin.settings.requests.servers.routeUsage", {
    route: name,
    tier: hd ? "hd" : "uhd",
    media_type: route.media_type,
  });
}

/**
 * Where a server is used, for its tile: "Everything else (movies) · Anime
 * (series)", with "4K" when only a route's 4K copies go there. Empty when no
 * route points at it.
 */
export function serverRouteUsage(serverId: string, routes: RequestRoute[]): string {
  return routes
    .map((route) => routeUsage(route, serverId))
    .filter(Boolean)
    .join(" · ");
}

/**
 * Where Standard routing uses a server, for its tile: "Movies", "4K series".
 * Empty when Standard does not send there.
 */
export function standardServerUsage(serverId: string, routing: RequestRouting): string {
  return routing.standard
    .flatMap((destination) => {
      const values = { media_type: destination.media_type };
      return [
        destination.hd_integration_id === serverId
          ? t("web.admin.settings.requests.servers.standardUsageHd", values)
          : null,
        destination.uhd_integration_id === serverId
          ? t("web.admin.settings.requests.servers.standardUsageUhd", values)
          : null,
      ];
    })
    .filter(Boolean)
    .join(" · ");
}

/**
 * The routes that stop a server from being deleted, as the server decides:
 * every route sending to it, except an Everything else when it is the only
 * server for that media type and no rules apply to that media type.
 * The server removes that one with it. Under Standard, Everything else
 * is hidden and never keeps a server: the server clears it instead.
 */
export function serverDeleteBlockers(
  serverId: string,
  routes: RequestRoute[],
  servers: readonly RequestIntegration[],
  standard: boolean,
): string {
  return routes
    .filter((route) => {
      if (route.hd.integration_id !== serverId && route.uhd.integration_id !== serverId) {
        return false;
      }
      if (!route.is_fallback) return true;
      if (standard) return false;
      const onlyThis = [route.hd.integration_id, route.uhd.integration_id].every(
        (id) => !id || id === serverId,
      );
      const noRules = !routes.some((r) => r.media_type === route.media_type && !r.is_fallback);
      const lastForMediaType = !servers.some(
        (server) => server.id !== serverId && serverServesMediaType(server, route.media_type),
      );
      return !(onlyThis && noRules && lastForMediaType);
    })
    .map((route) => routeUsage(route, serverId))
    .join(" · ");
}
