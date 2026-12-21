import type {
  PluginAdminForm,
  PluginCapability,
  PluginInstallation,
  RequestIntegration,
} from "@/api/types";
import type { RequestRoute, RequestRouteMediaType, RequestRouting } from "@/api/v2/adminRequests";
import { t } from "@/i18n";
import {
  isLegacySeerr,
  legacyMediaType,
  legacySupportsUHD,
  serverIs4K,
  serverKind,
  serviceKindLabel,
} from "@/lib/adminRequestRouterLegacy";
import type { Tier } from "./requestRoutingModel";

/** Every request server is fulfilled by a plugin exposing this capability. */
export const REQUEST_ROUTER_CAPABILITY = "request_router.v1";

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
  return installations.find(
    (entry) =>
      entry.installationID === installationId &&
      (!capabilityId || entry.capability.id === capabilityId),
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
  const schemas = entry?.capability.config_schema;
  const schema = entry?.capability.request_router?.fulfillment_revision
    ? schemas?.find((candidate) => candidate.key === "connection")
    : schemas?.[0];
  return { descriptor: schema?.admin_form, jsonSchema: schema?.json_schema };
}

/** Only fill unset, declared, public fields. A refreshed description must
 * never replace an administrator's selection, even if an option disappeared. */
export function applyConnectionSuggestions(
  descriptor: PluginAdminForm | undefined,
  current: Record<string, unknown>,
  suggestions: Record<string, unknown>,
) {
  const patch = Object.fromEntries(
    (descriptor?.fields ?? [])
      .filter(
        (field) =>
          !field.secret &&
          field.control !== "PASSWORD" &&
          !Object.hasOwn(current, field.key) &&
          Object.hasOwn(suggestions, field.key),
      )
      .map((field) => [field.key, suggestions[field.key]]),
  );
  return Object.keys(patch).length ? { ...current, ...patch } : current;
}

export function serverTypeLabel(
  server: RequestIntegration,
  installations: RequestRouterInstallation[],
): string {
  const kind = serviceKindLabel(serverKind(server));
  if (kind) return kind;
  const entry = serverInstallation(installations, server.installation_id, server.capability_id);
  return entry
    ? installationOptionLabel(entry)
    : t("web.admin.settings.requests.servers.typeFallback");
}

export function serverServesMediaType(
  server: RequestIntegration,
  mediaType: RequestRouteMediaType,
): boolean {
  const legacyType = legacyMediaType(server);
  const types = server.supported_media_types ?? [];
  return (
    (!legacyType || legacyType === mediaType) && (types.length === 0 || types.includes(mediaType))
  );
}

export function supportsResultSelection(
  server: RequestIntegration,
  installations: readonly RequestRouterInstallation[],
) {
  const entry = serverInstallation(installations, server.installation_id, server.capability_id);
  return (
    !!server.capability_id &&
    !!entry?.capability.request_router?.supports_results &&
    (!server.plugin_id || server.plugin_id === entry.pluginID)
  );
}

export function resultsOnly(
  servers: readonly RequestIntegration[],
  installations: readonly RequestRouterInstallation[],
) {
  const enabled = servers.filter((server) => server.enabled);
  return (
    enabled.length > 0 && enabled.every((server) => supportsResultSelection(server, installations))
  );
}

export function serverFitsTier(
  server: RequestIntegration,
  tier: Tier,
  installations: readonly RequestRouterInstallation[] = [],
): boolean {
  if (isLegacySeerr(server) && tier === "uhd") {
    return supportsResultSelection(server, installations) || legacySupportsUHD(server);
  }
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

  const name = route.is_fallback
    ? t("web.admin.settings.requests.shared.everythingElse")
    : route.name;
  const slots = route.actions
    ?.filter((a) => !a.skip && a.integration_id === serverId)
    .map((a) => a.slot);
  if (slots?.length) return [name, ...slots].join(" · ");
  if (!hd && !uhd) return null;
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
 * every route sending to it, except an Everything else that only this server
 * serves when it is the last server of its kind and its media type has no
 * rules. The server removes that one with it. Under Standard, Everything else
 * is hidden and never keeps a server: the server clears it instead.
 */
export function serverDeleteBlockers(
  serverId: string,
  routes: RequestRoute[],
  servers: readonly RequestIntegration[],
  standard: boolean,
): string {
  const removed = servers.find((server) => server.id === serverId);
  const tiered = removed && serverKind(removed) !== "";
  return routes
    .filter((route) => {
      if (route.actions?.some((a) => !a.skip && a.integration_id === serverId)) return true;
      if (route.hd.integration_id !== serverId && route.uhd.integration_id !== serverId) {
        return false;
      }
      if (!route.is_fallback) return true;
      if (standard) return false;
      const onlyThis = [route.hd.integration_id, route.uhd.integration_id].every(
        (id) => !id || id === serverId,
      );
      const noRules = !routes.some((r) => r.media_type === route.media_type && !r.is_fallback);
      const lastOfKind = !servers.some(
        (server) =>
          server.id !== serverId &&
          (!tiered || serverKind(server) !== "") &&
          serverServesMediaType(server, route.media_type),
      );
      return !(onlyThis && noRules && lastOfKind);
    })
    .map((route) => routeUsage(route, serverId))
    .join(" · ");
}

export function profileKey(catalog: { media_type: string; variant_id: string }) {
  return `${catalog.media_type}:${catalog.variant_id}`;
}
