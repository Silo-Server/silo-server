package abs

import (
	"bytes"
	"encoding/json"
	"io"
	"net/http"
	"net/url"
	"reflect"
	"strings"
)

// This listener signs Audiobookshelf clients in with a username and password
// only. Silo's external sign-in cannot back Audiobookshelf's OpenID flow: the
// auth-provider plugin keeps its own PKCE verifier and nonce in its provider
// state, while the Audiobookshelf app rebuilds the authorization URL with its
// own code_challenge and without the nonce, and redeems the provider's code
// itself with its verifier. The provider would refuse the plugin's exchange,
// and the flow skips the browser binding Silo's OAuth flows rely on. So /status
// and the settings advertise local sign-in, and the OpenID routes answer as
// Audiobookshelf does with OpenID off.

// absSamplePermissions is Audiobookshelf's User.getSampleAbsPermissions, the
// example of an OpenID permissions claim its settings page shows.
const absSamplePermissions = `{
  "canDownload": false,
  "canUpload": false,
  "canDelete": false,
  "canUpdate": false,
  "canAccessExplicitContent": false,
  "canAccessAllLibraries": false,
  "canAccessAllTags": false,
  "canCreateEReader": false,
  "tagsAreDenylist": false,
  "allowedLibraries": [
    "5406ba8a-16e1-451d-96d7-4931b0a0d966",
    "918fd848-7c1d-4a02-818a-847435a879ca"
  ],
  "allowedTags": [
    "ExampleTag",
    "AnotherTag",
    "ThirdTag"
  ]
}`

// absAuthSettings is ServerSettings.authenticationSettings in its key order.
type absAuthSettings struct {
	AuthLoginCustomMessage          *string  `json:"authLoginCustomMessage"`
	AuthActiveAuthMethods           []string `json:"authActiveAuthMethods"`
	AuthOpenIDIssuerURL             *string  `json:"authOpenIDIssuerURL"`
	AuthOpenIDAuthorizationURL      *string  `json:"authOpenIDAuthorizationURL"`
	AuthOpenIDTokenURL              *string  `json:"authOpenIDTokenURL"`
	AuthOpenIDUserInfoURL           *string  `json:"authOpenIDUserInfoURL"`
	AuthOpenIDJwksURL               *string  `json:"authOpenIDJwksURL"`
	AuthOpenIDLogoutURL             *string  `json:"authOpenIDLogoutURL"`
	AuthOpenIDClientID              *string  `json:"authOpenIDClientID"`
	AuthOpenIDClientSecret          *string  `json:"authOpenIDClientSecret"`
	AuthOpenIDTokenSigningAlgorithm string   `json:"authOpenIDTokenSigningAlgorithm"`
	AuthOpenIDButtonText            string   `json:"authOpenIDButtonText"`
	AuthOpenIDAutoLaunch            bool     `json:"authOpenIDAutoLaunch"`
	AuthOpenIDAutoRegister          bool     `json:"authOpenIDAutoRegister"`
	AuthOpenIDMatchExistingBy       *string  `json:"authOpenIDMatchExistingBy"`
	AuthOpenIDMobileRedirectURIs    []string `json:"authOpenIDMobileRedirectURIs"`
	AuthOpenIDGroupClaim            string   `json:"authOpenIDGroupClaim"`
	AuthOpenIDAdvancedPermsClaim    string   `json:"authOpenIDAdvancedPermsClaim"`
	AuthOpenIDSamplePermissions     string   `json:"authOpenIDSamplePermissions"`
}

// authSettings are this listener's settings: local sign-in, OpenID unset.
func authSettings() absAuthSettings {
	return absAuthSettings{
		AuthActiveAuthMethods:           []string{authMethodLocal},
		AuthOpenIDTokenSigningAlgorithm: "RS256",
		AuthOpenIDButtonText:            "Login with OpenId",
		AuthOpenIDMobileRedirectURIs:    []string{"audiobookshelf://oauth"},
		AuthOpenIDSamplePermissions:     absSamplePermissions,
	}
}

// handleAuthSettings — GET /api/auth-settings (admin)
// MiscController.getAuthSettings.
func (h *Handler) handleAuthSettings(w http.ResponseWriter, r *http.Request) {
	if _, _, ok := h.requireAdminCaller(w, r); !ok {
		return
	}
	writeJSON(w, http.StatusOK, authSettings())
}

// handleUpdateAuthSettings — PATCH /api/auth-settings (admin)
// MiscController.updateAuthSettings. Silo's sign-in methods are server-wide
// settings of Silo itself, so nothing here changes them: a body that leaves
// every setting as it is answers {updated: false}, as Audiobookshelf does,
// and so does a value of the wrong type, which Audiobookshelf skips. A body
// that would change a setting is refused with 400.
func (h *Handler) handleUpdateAuthSettings(w http.ResponseWriter, r *http.Request) {
	if _, _, ok := h.requireAdminCaller(w, r); !ok {
		return
	}
	body, err := io.ReadAll(io.LimitReader(r.Body, 1<<20))
	if err != nil {
		writeABSText(w, http.StatusBadRequest, "Invalid auth settings update object")
		return
	}
	var update map[string]json.RawMessage
	if json.Unmarshal(bytes.TrimSpace(body), &update) != nil || update == nil {
		writeABSText(w, http.StatusBadRequest, "Invalid auth settings update object")
		return
	}
	settings, _ := json.Marshal(authSettings())
	var current map[string]any
	_ = json.Unmarshal(settings, &current)
	for key, raw := range update {
		was, known := current[key]
		if !known || key == "authOpenIDSamplePermissions" {
			continue
		}
		var value any
		if json.Unmarshal(raw, &value) != nil || !authSettingTypeOK(key, value) || authSettingSame(key, was, value) {
			continue
		}
		writeABSText(w, http.StatusBadRequest, "Sign-in methods are managed in Silo's settings and cannot be changed here")
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"updated":        false,
		"serverSettings": h.serverSettings(r.Context()),
	})
}

// authSettingTypeOK is the type check updateAuthSettings makes before it
// applies a key; Audiobookshelf skips a value that fails it.
func authSettingTypeOK(key string, value any) bool {
	switch key {
	case "authActiveAuthMethods":
		list, ok := value.([]any)
		if !ok {
			return false
		}
		supported := 0
		for _, m := range list {
			if m == authMethodLocal || m == "openid" {
				supported++
			}
		}
		return supported > 0
	case "authOpenIDMobileRedirectURIs":
		_, ok := value.([]any)
		return ok
	case "authOpenIDAutoLaunch", "authOpenIDAutoRegister":
		_, ok := value.(bool)
		return ok
	default:
		_, ok := value.(string)
		return ok || value == nil
	}
}

// authSettingSame reports whether value leaves the setting as it is, by
// Audiobookshelf's comparison: auth methods as a set of the supported ones,
// and an empty string as null.
func authSettingSame(key string, was, value any) bool {
	if key == "authActiveAuthMethods" {
		next := map[any]bool{}
		list, _ := value.([]any)
		for _, m := range list {
			if m == authMethodLocal || m == "openid" {
				next[m] = true
			}
		}
		return len(next) == 1 && next[authMethodLocal]
	}
	if value == "" {
		value = nil
	}
	if was == "" {
		was = nil
	}
	return reflect.DeepEqual(was, value)
}

// expressErrorPage is the page Express answers an unhandled error with.
const expressErrorPage = "<!DOCTYPE html>\n<html lang=\"en\">\n<head>\n<meta charset=\"utf-8\">\n<title>Error</title>\n</head>\n<body>\n<pre>Internal Server Error</pre>\n</body>\n</html>\n"

// handleOpenIDOff — GET /auth/openid and /auth/openid/callback. With OpenID
// off Audiobookshelf has no OpenID client, and both routes fail with Express's
// error page.
func (h *Handler) handleOpenIDOff(w http.ResponseWriter, _ *http.Request) {
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.WriteHeader(http.StatusInternalServerError)
	_, _ = io.WriteString(w, expressErrorPage)
}

// handleOpenIDMobileRedirect — GET /auth/openid/mobile-redirect. No sign-in
// was started here, so no state matches.
func (h *Handler) handleOpenIDMobileRedirect(w http.ResponseWriter, _ *http.Request) {
	writeABSText(w, http.StatusBadRequest, "State parameter mismatch")
}

// handleOpenIDConfig — GET /auth/openid/config?issuer= (admin)
// Audiobookshelf fetches the issuer's discovery document to fill in its
// OpenID settings. This listener has no OpenID settings to fill in and makes
// no outbound request for it: a well-formed issuer answers Audiobookshelf's
// refusal for a document it could not read.
func (h *Handler) handleOpenIDConfig(w http.ResponseWriter, r *http.Request) {
	if _, _, ok := h.requireAdminCaller(w, r); !ok {
		return
	}
	issuer, sent := r.URL.Query()["issuer"]
	if !sent || len(issuer) != 1 || issuer[0] == "" {
		writeABSText(w, http.StatusBadRequest, "Invalid request. Query param 'issuer' is required")
		return
	}
	u, err := url.Parse(strings.TrimSuffix(issuer[0], "/") + "/.well-known/openid-configuration")
	if err != nil || u.Scheme == "" || (u.Host == "" && u.Opaque == "") {
		writeABSText(w, http.StatusBadRequest, "Invalid request. Query param 'issuer' is invalid")
		return
	}
	writeABSText(w, http.StatusBadRequest, "Failed to get openid configuration")
}
