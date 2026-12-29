package apiv2

import (
	"net/http"
	"testing"
)

// registerHouseholdProbes registers one operation per shape the household
// profile gate can sit on, next to a profile-optional operation without it.
func registerHouseholdProbes(reg *Registry) {
	for _, op := range []Operation{
		{Operation: humaOp(http.MethodPost, Prefix+"/probe/household", "probeHousehold", "probe", "household-gated"), Class: ClassProfileScoped, ProfileOptional: true, HouseholdProfileGate: true},
		{Operation: humaOp(http.MethodPost, Prefix+"/probe/account", "probeAccount", "probe", "profile optional"), Class: ClassProfileScoped, ProfileOptional: true},
		{Operation: humaOp(http.MethodPost, Prefix+"/probe/household-permission", "probeHouseholdPermission", "probe", "household-gated permission"), Class: ClassPermissionGated, Permission: "marker_edit", HouseholdProfileGate: true},
	} {
		op.RetrySafety = RetrySafetyNaturalIdempotent
		Register(reg, op, probeHandler)
	}
}

func householdProbeHandler(t *testing.T, deps Dependencies) http.Handler {
	t.Helper()
	deps.testRegister = registerHouseholdProbes
	return NewHandler(deps)
}

// requireProfileHeaderProblem asserts the missing-header problem v2 answers
// on profile-required operations: 422 validation_failed at the header.
func requireProfileHeaderProblem(t *testing.T, p problemDoc) {
	t.Helper()
	if len(p.Errors) != 1 || p.Errors[0].Location != locationProfileHeader || p.Errors[0].Code != codeRequired {
		t.Fatalf("profile header error: %+v", p.Errors)
	}
}

// TestHouseholdProfileGate: an operation declaring the household profile gate
// refuses a request without X-Profile-Id, with the same problem a
// profile-required operation answers, when a profile on the account is
// PIN-protected or access-restricted. An unrestricted household, a named
// profile, an API key, and an operation without the gate keep account scope.
func TestHouseholdProfileGate(t *testing.T) {
	h := householdProbeHandler(t, parityDeps(false))
	body := `{"name":"x","cleared":null}`
	for _, tc := range []struct {
		name    string
		path    string
		headers map[string]string
		refused bool
	}{
		{"limited household without header", "/api/v2/probe/household", bearer(householdToken), true},
		// Apple sends an empty X-Profile-Id when no profile is selected; it
		// is no profile, exactly as viewer access reads it.
		{"limited household with empty header", "/api/v2/probe/household", with(bearer(householdToken), "X-Profile-Id", ""), true},
		{"limited household naming the child", "/api/v2/probe/household", with(bearer(householdToken), "X-Profile-Id", "p-kid"), false},
		{"limited household on an ungated operation", "/api/v2/probe/account", bearer(householdToken), false},
		{"unrestricted household without header", "/api/v2/probe/household", bearer(memberToken), false},
		{"api key without header", "/api/v2/probe/household", bearer(householdAPIKeyToken), false},
		{"permission operation without header", "/api/v2/probe/household-permission", bearer(householdToken), true},
		{"permission operation naming the child", "/api/v2/probe/household-permission", with(bearer(householdToken), "X-Profile-Id", "p-kid"), false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			rec := do(t, h, http.MethodPost, tc.path, body, tc.headers)
			if !tc.refused {
				if rec.Code != http.StatusOK {
					t.Fatalf("status %d: %s", rec.Code, rec.Body.String())
				}
				return
			}
			requireProfileHeaderProblem(t, requireProblem(t, rec, TypeValidationFailed))
		})
	}

	// The PIN still guards a named locked profile: the household gate
	// passes a request naming one, and viewer access judges it.
	requireProblem(t, do(t, h, http.MethodPost, "/api/v2/probe/household", body, with(bearer(householdToken), "X-Profile-Id", "p-primary-locked")), TypeProfileVerificationRequired)
}

// TestHouseholdProfileGateFailsClosed: an operation declaring the gate is not
// served without it, while profile-optional operations without it are.
func TestHouseholdProfileGateFailsClosed(t *testing.T) {
	deps := parityDeps(false)
	deps.HouseholdProfile = nil
	h := householdProbeHandler(t, deps)
	body := `{"name":"x","cleared":null}`
	for _, path := range []string{"/api/v2/probe/household", "/api/v2/probe/household-permission"} {
		requireProblem(t, do(t, h, http.MethodPost, path, body, with(bearer(memberToken), "X-Profile-Id", "p-owner")), TypeDependencyUnavailable)
	}
	if rec := do(t, h, http.MethodPost, "/api/v2/probe/account", body, bearer(memberToken)); rec.Code != http.StatusOK {
		t.Fatalf("ungated operation: %d %s", rec.Code, rec.Body.String())
	}
}

// Reasons a profile-optional or permission-gated operation keeps account
// scope without X-Profile-Id instead of declaring HouseholdProfileGate.
const (
	exemptAdminCuration   = "admin metadata curation behind a server permission"
	exemptAccount         = "account-level operation"
	exemptProfiles        = "profile selection and management, before a profile is chosen"
	exemptProbe           = "capability or status probe"
	exemptPlaybackSession = "bound to a playback session started with a verified profile"
)

// householdGateExemptOperations lists every profile-optional or
// permission-gated operation that does not run the household profile gate,
// with the reason it may keep account scope.
var householdGateExemptOperations = map[string]string{
	"createPersonalAPIKey":             exemptAccount,
	"applyAdminItemMatch":              exemptAdminCuration,
	"getAdminItemMatchHints":           exemptAdminCuration,
	"listAdminMetadataItems":           exemptAdminCuration,
	"cancelAdminMetadataTranslation":   exemptAdminCuration,
	"listAdminMetadataTranslationJobs": exemptAdminCuration,
	"refreshAdminItemMetadata":         exemptAdminCuration,
	"getAdminBooksCapability":          exemptAdminCuration,
	"listAdminBookEditions":            exemptAdminCuration,
	"linkAdminBookEdition":             exemptAdminCuration,
	"moveAdminBookEditionOut":          exemptAdminCuration,
	"chooseAdminBookEdition":           exemptAdminCuration,
	"undoAdminBookEditionChange":       exemptAdminCuration,
	"getAdminEpisodeOrder":             exemptAdminCuration,
	"setAdminEpisodeOrder":             exemptAdminCuration,
	"getAdminCustomSeasons":            exemptAdminCuration,
	"setAdminCustomSeasons":            exemptAdminCuration,
	"uploadAdminCustomSeasonPoster":    exemptAdminCuration,
	"searchAdminItemMatches":           exemptAdminCuration,
	"translateAdminItemMetadata":       exemptAdminCuration,
	"updateAdminItemMetadata":          exemptAdminCuration,
	"patchAdminItemsCustomTags":        exemptAdminCuration,

	"addAccountPassword":                   exemptAccount,
	"approvePendingAppKey":                 exemptAccount,
	"beginNotificationDiscordLink":         exemptAccount,
	"changePassword":                       exemptAccount,
	"checkPlexPin":                         exemptAccount,
	"createAppCode":                        exemptAccount,
	"createEventsSocketTicket":             exemptAccount,
	"createHistoryImportRun":               exemptAccount,
	"createPlexPin":                        exemptAccount,
	"createPluginLaunch":                   exemptAccount,
	"createWebhookConnection":              exemptAccount,
	"deleteAccountIdentity":                exemptAccount,
	"deleteWebhookConnection":              exemptAccount,
	"enrollAppKeys":                        exemptAccount,
	"getHistoryImportRun":                  exemptAccount,
	"getNotificationDiscordPreferences":    exemptAccount,
	"getOverlayConfig":                     exemptAccount,
	"getPluginSettings":                    exemptAccount,
	"getSettingsContract":                  exemptAccount,
	"getSubtitleAIQuota":                   exemptAccount,
	"getWebhookMappings":                   exemptAccount,
	"listAccountIdentities":                exemptAccount,
	"listHistoryImportRuns":                exemptAccount,
	"listHistoryImportSources":             exemptAccount,
	"listPluginSettings":                   exemptAccount,
	"listWebhookConnections":               exemptAccount,
	"listWebhookEvents":                    exemptAccount,
	"loginEmbyConnect":                     exemptAccount,
	"preapproveDeviceLogin":                exemptAccount,
	"putPasskeyApproval":                   exemptAccount,
	"replacePersonKey":                     exemptAccount,
	"rotateWebhookConnection":              exemptAccount,
	"unlinkNotificationDiscord":            exemptAccount,
	"updateNotificationDiscordPreferences": exemptAccount,
	"updatePluginSettings":                 exemptAccount,
	"updateWebhookConnection":              exemptAccount,
	"updateWebhookMappings":                exemptAccount,

	"createProfile":         exemptProfiles,
	"deleteProfile":         exemptProfiles,
	"deleteProfileAvatar":   exemptProfiles,
	"listHouseholdSessions": exemptProfiles,
	"getAvatarCatalog":      exemptProfiles,
	"listProfiles":          exemptProfiles,
	"getProfileSet":         "the person's app reads the household's own set without a profile; the key-management session rule decides",
	"updateProfile":         exemptProfiles,
	"uploadProfileAvatar":   exemptProfiles,
	"verifyProfilePIN":      exemptProfiles,
	// Library names and posters only; Apple and Android call it before a
	// profile is chosen.
	"listUserLibraries": exemptProfiles,

	"getAccountPasswordCapability":    exemptProbe,
	"getAppKeySessionAccess":          exemptProbe,
	"getImageCapabilities":            exemptProbe,
	"getPolicyCapability":             exemptProbe,
	"getSettingsContractCapabilities": exemptProbe,
	"getSubtitleAIStatus":             exemptProbe,
	"getSubtitleProviderStatus":       exemptProbe,
	"getSubtitleSyncStatus":           exemptProbe,
	"getUserLibraryCapabilities":      exemptProbe,

	"getPlaybackManifest":             exemptPlaybackSession,
	"getPlaybackManifestByReference":  exemptPlaybackSession,
	"getPlaybackMedia":                exemptPlaybackSession,
	"getPlaybackSegment":              exemptPlaybackSession,
	"getPlaybackSegmentByReference":   exemptPlaybackSession,
	"getPlaybackSubtitle":             exemptPlaybackSession,
	"getPlaybackSubtitleFonts":        exemptPlaybackSession,
	"headPlaybackManifest":            exemptPlaybackSession,
	"headPlaybackManifestByReference": exemptPlaybackSession,
	"headPlaybackMedia":               exemptPlaybackSession,
	"headPlaybackSubtitle":            exemptPlaybackSession,

	// Job polls read no catalog content. A declared profile is verified only
	// so the acting-admin decision can see it; that decision already refuses
	// a profile-less admin on a household that requires a profile.
	"getAdminJob":   "job poll; admin reach follows the acting-admin decision",
	"getLibraryJob": "job poll; admin reach follows the acting-admin decision",

	"detectSubtitleLanguage":          "file-less language detection",
	"getNotificationApplePushDisplay": "a display token binds the profile from its claims",
	"listSectionRecipeCandidates":     "section recipe gallery metadata",
	"listSectionRecipes":              "section recipe gallery metadata",
	"listSeasonalThemes":              "static seasonal holiday and vibe catalog",
}

// TestHouseholdProfileGateCoversProfileOptionalOperations: every operation
// whose gates accept an absent X-Profile-Id (profile-optional profile-scoped,
// and permission-gated) either runs the household profile gate or is exempt
// above with a reason. A new operation that copies ProfileOptional without
// choosing fails here instead of answering at account scope.
func TestHouseholdProfileGateCoversProfileOptionalOperations(t *testing.T) {
	doc := generatedDocument(t)
	seen := map[string]bool{}
	for _, item := range doc["paths"].(map[string]any) {
		for _, raw := range item.(map[string]any) {
			op, ok := raw.(map[string]any)
			if !ok {
				continue
			}
			id, _ := op["operationId"].(string)
			class, _ := op[extClass].(string)
			params, _ := op["parameters"].([]any)
			var header map[string]any
			for _, p := range params {
				if param := p.(map[string]any); param["in"] == "header" && param["name"] == profileHeader {
					header = param
				}
			}
			if header == nil {
				continue
			}
			profileOptional := Class(class) == ClassProfileScoped && header["required"] != true
			if !profileOptional && Class(class) != ClassPermissionGated {
				continue
			}
			seen[id] = true
			gated := header["description"] == householdProfileHeaderDescription
			_, exempt := householdGateExemptOperations[id]
			switch {
			case gated && exempt:
				t.Errorf("%s runs the household gate but is listed as exempt", id)
			case !gated && !exempt:
				t.Errorf("%s accepts a request without X-Profile-Id but neither declares HouseholdProfileGate nor is exempt", id)
			}
		}
	}
	for id := range householdGateExemptOperations {
		if !seen[id] {
			t.Errorf("exemption %s matches no profile-optional or permission-gated operation; remove it", id)
		}
	}
}
