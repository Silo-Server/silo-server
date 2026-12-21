import { joinList } from "@/lib/appLocale";
import type { Translate, MessageKey } from "@/i18n";
import type { RequestIntegration, RequestIntegrationOptions } from "@/api/types";

// Only the two original routers used these private settings to describe
// destinations. Other plugins may reuse any of the keys for different data.
type Owner = Pick<RequestIntegration, "plugin_id" | "capability_id">;
type Connection = Owner & Pick<RequestIntegration, "plugin_config">;

export function isLegacyArr(owner?: Owner) {
  return owner?.plugin_id === "silo.requests.arr" && owner.capability_id === "arr";
}

export function isLegacySeerr(owner?: Owner) {
  return owner?.plugin_id === "silo.requests.seerr" && owner.capability_id === "seerr";
}

export const SERVICE_KIND_KEY = "service_kind";
export const FOUR_K_KEY = "is_4k";
export const RETIRED_DEFAULT_KEYS = ["is_default", "is_default_4k"] as const;
export const ROUTING_OWNED_CONFIG_KEYS: readonly string[] = [
  ...RETIRED_DEFAULT_KEYS,
  FOUR_K_KEY,
  "anime_enabled",
  "anime_root_folder",
  "anime_quality_profile_id",
  "anime_tags",
];

export function serverKind(server: Connection) {
  if (!isLegacyArr(server)) return "";
  const kind = server.plugin_config?.[SERVICE_KIND_KEY];
  return kind === "radarr" || kind === "sonarr" ? kind : "";
}

export function serviceKindLabel(kind: string) {
  return kind === "radarr" ? "Radarr" : kind === "sonarr" ? "Sonarr" : "";
}

export function legacyMediaType(server: Connection) {
  const kind = serverKind(server);
  return kind === "radarr" ? "movie" : kind === "sonarr" ? "series" : undefined;
}

export function serverIs4K(server: Connection): boolean {
  if (!isLegacyArr(server) && !isLegacySeerr(server)) return false;
  return [FOUR_K_KEY, "is_default_4k"].some((key) => {
    const flag = server.plugin_config?.[key];
    return flag === true || flag === "true";
  });
}

export function legacySupportsUHD(server: Connection) {
  return isLegacySeerr(server) ? server.plugin_config?.supports_4k === true : serverIs4K(server);
}

export function detectedService(options: RequestIntegrationOptions) {
  const found = options[SERVICE_KIND_KEY];
  return found?.length === 1 ? found[0] : undefined;
}

export function isLegacyProfileKey(key: string) {
  return key === "profile_id" || key === "quality_profile_id";
}

export function legacyConnectedMessage(t: Translate, options: RequestIntegrationOptions): string {
  const profiles = options.quality_profile_id?.length;
  const folders = options.root_folder?.length;
  const parts = [
    profiles !== undefined
      ? t("web.admin.settings.requests.serverEditor.qualityProfiles", {
          count: profiles,
          count_text: profiles,
        })
      : null,
    folders !== undefined
      ? t("web.admin.settings.requests.serverEditor.rootFolders", {
          count: folders,
          count_text: folders,
        })
      : null,
  ].filter((part): part is string => Boolean(part));
  const detected = detectedService(options);
  const lead = detected
    ? t("web.admin.settings.requests.serverEditor.testDetected", { service: detected.label })
    : t("web.admin.settings.requests.serverEditor.testConnected");
  return parts.length > 0
    ? t("web.admin.settings.requests.serverEditor.testResult", {
        result: lead,
        details: joinList(parts),
      })
    : lead;
}

export const LEGACY_OVERRIDE_LABELS: Record<string, MessageKey> = {
  root_folder: "web.admin.settings.requests.model.override.rootFolder",
  quality_profile_id: "web.admin.settings.requests.model.override.qualityProfile",
  tags: "web.admin.settings.requests.model.override.tags",
  series_type: "web.admin.settings.requests.model.override.seriesType",
  minimum_availability: "web.admin.settings.requests.model.override.minimumAvailability",
  search_on_add: "web.admin.settings.requests.model.override.searchOnAdd",
  season_folder: "web.admin.settings.requests.model.override.seasonFolder",
};

/** The overrides shown on a destination's own rows; the rest go under More settings. */
export const LEGACY_INLINE_OVERRIDES: readonly string[] = [
  "root_folder",
  "quality_profile_id",
  "tags",
];
