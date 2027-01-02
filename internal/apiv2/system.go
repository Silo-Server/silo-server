package apiv2

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"net/http"

	contracts "github.com/Silo-Server/silo-server/contracts/api/v2"
	"github.com/Silo-Server/silo-server/internal/buildinfo"
	"github.com/Silo-Server/silo-server/internal/clientip"
)

// The system domain: discovery before login or profile selection.

// SystemInfo is the discovery document. It is a small document with no
// per-account or deployment-topology detail; the one per-request member is
// `request_origin`, the origin this request reached. `server_version` and
// `contract_digest` are diagnostic only — for support, cache identity and
// last-resort compatibility messages — and are never a substitute for the
// capability documents linked from `links.capabilities`.
type SystemInfo struct {
	ServerVersion  string          `json:"server_version" doc:"Server build identity: the release version for a release build (for example 0.24.0, 1.0.0-beta.1 or 1.0.0-rc.1), otherwise the short revision; +dirty when built from a modified tree, or \"unavailable\". Diagnostic only: never feature-detect on it." example:"1.0.0-rc.1"`
	APIMajor       int             `json:"api_major" doc:"The native API major this server serves at this path" example:"2"`
	ContractDigest string          `json:"contract_digest" doc:"SHA-256 (hex) of the exact committed OpenAPI artifact served at links.openapi. Diagnostic and cache-identity only: never feature-detect on it." example:"3b8f0c2d9e1a4f6b7c8d9e0f1a2b3c4d5e6f7a8b9c0d1e2f3a4b5c6d7e8f9a0b"`
	Links          SystemInfoLinks `json:"links" doc:"Stable links to the contract and to capability documents"`
	RequestOrigin  string          `json:"request_origin,omitempty" doc:"The origin this request reached, scheme://host[:port]: scheme and host in lower case, the scheme's default port omitted, IPv6 hosts in brackets, no path or trailing slash. It is the transport scheme and Host header. X-Forwarded-Proto replaces the scheme only when the request came from a configured trusted proxy or through a network access provider the server validated; X-Forwarded-Host replaces the host only when it came from a configured trusted proxy. It is derived the same way as the OAuth iss. A client compares it with its configured server origin before sending credentials, to detect a redirect or a proxy that delivered the request elsewhere. Always present on servers that serve it; absent on older servers." example:"https://silo.example.com"`
}

// SystemInfoLinks are the discovery links.
type SystemInfoLinks struct {
	OpenAPI      string `json:"openapi" doc:"Path of the committed OpenAPI artifact" example:"/api/v2/openapi.json"`
	Capabilities string `json:"capabilities" doc:"Path prefix of the per-domain capability documents" example:"/api/v2/capabilities"`
	Identity     string `json:"identity" doc:"Path of the public server identity document (getServerIdentity)" example:"/api/v2/system/identity"`
}

// SystemInfoOutput is the getSystemInfo response.
type SystemInfoOutput struct {
	// The document is public, but request_origin is per-request: a shared
	// cache keyed without the request's origin could hand one origin's value
	// to a client of another. It therefore takes the capability documents'
	// `private, no-cache` posture.
	CacheControl string `header:"Cache-Control"`
	Body         SystemInfo
}

// contractDigest is computed once from the embedded bytes, never from live
// wiring, so the value is build-reproducible.
var contractDigest = func() string {
	sum := sha256.Sum256(contracts.OpenAPI)
	return hex.EncodeToString(sum[:])
}()

// SetupStatus reports whether the server still needs its first administrator
// and whether the first-run wizard has already been completed.
type SetupStatus struct {
	NeedsSetup bool `json:"needs_setup" doc:"True until the first administrator account exists" example:"false"`
	// WizardCompleted is additive: older clients that only read needs_setup
	// keep working, and a server without a settings store reports false.
	WizardCompleted bool `json:"wizard_completed" doc:"True once the first-run setup wizard has been finished; the web client refuses to reopen it afterwards" example:"true"`
}

// SetupStatusOutput is the getSetupStatus response.
type SetupStatusOutput struct {
	Body SetupStatus
}

func registerSystem(reg *Registry) {
	Register(reg, Operation{
		Operation: humaOp(http.MethodGet, Prefix+"/system/info", "getSystemInfo", "system",
			"Get server and contract identity for discovery before login."),
		Class: ClassPublic,
	}, getSystemInfo)
	Register(reg, Operation{
		Operation: humaOp(http.MethodGet, Prefix+"/system/setup", "getSetupStatus", "system",
			"Report whether the server still needs its first administrator."),
		Class:         ClassPublic,
		ServiceBacked: true,
	}, reg.getSetupStatus)
}

// getSetupStatus answers from the same account count v1 GET /auth/setup uses.
func (reg *Registry) getSetupStatus(ctx context.Context, _ *struct{}) (*SetupStatusOutput, error) {
	if reg.deps.Accounts == nil {
		return nil, unavailable("account")
	}
	needsSetup, err := reg.deps.Accounts.NeedsSetup(ctx)
	if err != nil {
		return nil, NewProblem(TypeInternalError, "An unexpected error occurred.")
	}
	status := SetupStatus{NeedsSetup: needsSetup}
	// The marker only matters once an account exists; a fresh install has
	// nothing to complete yet. A settings read failure degrades to "not
	// completed" rather than failing public discovery.
	if !needsSetup {
		if completed, err := reg.deps.Accounts.SetupWizardCompleted(ctx); err == nil {
			status.WizardCompleted = completed
		}
	}
	return &SetupStatusOutput{Body: status}, nil
}

func getSystemInfo(ctx context.Context, _ *struct{}) (*SystemInfoOutput, error) {
	origin := ""
	if r := requestFrom(ctx); r != nil {
		origin = clientip.RequestOrigin(r)
	}
	return &SystemInfoOutput{
		CacheControl: cachePrivateNoCache,
		Body: SystemInfo{
			ServerVersion:  buildinfo.Current().Display,
			APIMajor:       APIMajor,
			ContractDigest: contractDigest,
			RequestOrigin:  origin,
			Links: SystemInfoLinks{
				OpenAPI:      Prefix + "/openapi.json",
				Capabilities: Prefix + "/capabilities",
				Identity:     Prefix + "/system/identity",
			},
		},
	}, nil
}
