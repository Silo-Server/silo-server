package requests

import (
	"maps"
	"slices"
	"strconv"
	"strings"

	"github.com/Silo-Server/silo-plugin-sdk/pkg/pluginsdk/fulfillment"
)

// Only the original providers used these private settings to describe
// routing. The stored plugin ID comes from the installation binding.
// Capability IDs and field names alone are chosen by each plugin.
const (
	configServiceKind  = "service_kind"
	legacyKindField    = "plugin_config." + configServiceKind
	configIsDefault    = "is_default"
	configIsDefault4K  = "is_default_4k"
	configIs4K         = "is_4k"
	configAnimeEnabled = "anime_enabled"
	configSeriesType   = "series_type"
	configSupports4K   = "supports_4k"
	seriesTypeAnime    = "anime"
	kindRadarr         = "radarr"
	kindSonarr         = "sonarr"
)

func isLegacyArr(in Integration) bool {
	return in.PluginID == "silo.requests.arr" && in.CapabilityID == "arr"
}

func isLegacySeerr(in Integration) bool {
	return in.PluginID == "silo.requests.seerr" && in.CapabilityID == "seerr"
}

// The original import copied service settings verbatim. Restore their
// effective values on read so a schema editor can save them and a route
// can override them. Never interpret another provider's private keys.
func restoreImportedSettings(in Integration) {
	if !isLegacyArr(in) {
		return
	}
	if is4KServer(in) {
		in.PluginConfig[configIs4K] = true
	}
	var oldKey string
	switch legacyKind(in) {
	case kindRadarr:
		oldKey = "search_for_movie"
	case kindSonarr:
		oldKey = "search_for_missing_episodes"
	default:
		return
	}
	// The service-specific option took precedence over search_on_add.
	switch v := in.PluginConfig[oldKey].(type) {
	case bool:
		in.PluginConfig["search_on_add"] = v
	case string:
		if on, err := strconv.ParseBool(strings.TrimSpace(v)); err == nil {
			in.PluginConfig["search_on_add"] = on
		}
	}
	delete(in.PluginConfig, oldKey)
}

func legacyKind(in Integration) string {
	if !isLegacyArr(in) {
		return ""
	}
	kind, _ := in.PluginConfig[configServiceKind].(string)
	return kind
}

func legacyMediaType(in Integration) MediaType {
	switch legacyKind(in) {
	case kindRadarr:
		return MediaTypeMovie
	case kindSonarr:
		return MediaTypeSeries
	}
	return ""
}

func serverKindMismatch(in Integration, media MediaType) string {
	if media != "" && legacyMediaType(in) != media {
		return legacyKind(in)
	}
	return ""
}

// A missing kind always leaves destination choice to the plugin.
func selfRouted(in Integration) bool { return legacyKind(in) == "" }

func is4KServer(in Integration) bool {
	if !isLegacyArr(in) && !isLegacySeerr(in) {
		return false
	}
	for _, key := range []string{configIs4K, configIsDefault4K} {
		switch in.PluginConfig[key] {
		case true, "true":
			return true
		}
	}
	return false
}

func legacySupportsUHD(in Integration) bool {
	if isLegacySeerr(in) {
		return in.PluginConfig[configSupports4K] == true
	}
	return isLegacyArr(in) && is4KServer(in)
}

func legacyTierField(in Integration) string {
	if isLegacySeerr(in) {
		return "plugin_config." + configSupports4K
	}
	return "plugin_config." + configIs4K
}

func legacyTierChanged(old, next Integration) bool {
	return old.PluginID != next.PluginID || old.CapabilityID != next.CapabilityID ||
		is4KServer(old) != is4KServer(next) || legacySupportsUHD(old) != legacySupportsUHD(next)
}

func legacyAutoSecondCopy(in Integration) bool {
	return !in.supportsResults && isLegacySeerr(in) && legacySupportsUHD(in)
}

// Imported destinations select a tier without a variant ID. Named slots
// on other providers can mean anything, even when named "standard" or "uhd".
func (a chosenAction) usesTierPolicy(in Integration) bool {
	return (a.Slot == legacyStandardSlot || a.Slot == versionUHD) &&
		(a.VariantID == "" || isLegacyArr(in) || isLegacySeerr(in))
}

// The tier router was the only provider for which the host selected
// defaults and disabled the connection's separate anime overrides.
func legacyRoutingKeys(in Integration) []string {
	if !isLegacyArr(in) {
		return nil
	}
	return []string{configServiceKind, configIsDefault, configIsDefault4K, configIs4K,
		configAnimeEnabled, "anime_root_folder", "anime_quality_profile_id", "anime_tags"}
}

func routedConfig(in Integration, d RouteDecision, q Quality) map[string]any {
	config := maps.Clone(in.PluginConfig)
	if config == nil {
		config = map[string]any{}
	}
	maps.Copy(config, d.Overrides)
	if isLegacyArr(in) {
		config[configIsDefault] = q == Quality1080p
		config[configIsDefault4K] = q == Quality2160p
		config[configIs4K] = q == Quality2160p
		config[configAnimeEnabled] = false
	}
	return config
}

// Older planners apply the connection's anime settings to every series
// classified as anime. The route already selected its settings. Preserve
// that precedence when activating plans for existing connections.
func legacyPlanIntegration(in Integration, media MediaType) Integration {
	if media == MediaTypeSeries && isLegacyArr(in) && !in.supportsResults && in.PluginConfig[configAnimeEnabled] == true {
		in.PluginConfig = maps.Clone(in.PluginConfig)
		in.PluginConfig[configAnimeEnabled] = false
	}
	return in
}

func legacyAnimeDestination(id string) RouteDestination {
	if id == "" {
		return RouteDestination{}
	}
	return RouteDestination{IntegrationID: id, Overrides: map[string]any{configSeriesType: seriesTypeAnime}}
}

// The legacy Fulfill call may send an optional second quality. Remember
// how to decide that without interpreting arbitrary connection settings.
type legacyConnection struct {
	kind        string
	tiered, uhd bool
}

func legacyConnectionFor(in Integration) legacyConnection {
	if !isLegacyArr(in) && !isLegacySeerr(in) {
		return legacyConnection{}
	}
	keys := []string{configIsDefault, configIsDefault4K, configIs4K}
	tiered := isLegacySeerr(in) || slices.ContainsFunc(keys, func(key string) bool {
		_, exists := in.PluginConfig[key]
		return exists
	})
	return legacyConnection{kind: legacyKind(in), tiered: tiered, uhd: legacySupportsUHD(in)}
}

// Policies saved before field roles were available identify the profile
// field by its original provider and key.
func legacyProfileField(in Integration, key string) bool {
	return isLegacyArr(in) && key == "quality_profile_id" || isLegacySeerr(in) && key == "profile_id"
}

// Only original revision 1 providers rely on field names. Negotiated
// providers can use those names for unrelated controls.
func legacyFieldRole(key string) string {
	switch key {
	case "profile_id", "quality_profile_id":
		return fulfillment.FieldRoleProfile
	case "root_folder":
		return fulfillment.FieldRoleFolder
	}
	return ""
}
