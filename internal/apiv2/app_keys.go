package apiv2

import (
	"context"
	"errors"
	"net/http"

	"github.com/Silo-Server/silo-server/internal/api/handlers"
	"github.com/Silo-Server/silo-server/internal/appkeys"
	"github.com/Silo-Server/silo-server/internal/auth"
	"github.com/Silo-Server/silo-server/internal/models"
	"github.com/Silo-Server/silo-server/internal/userstore"
)

// AppKeyService signs devices in with app keys and manages a person's own
// keys (docs/architecture/app-keys.md). *handlers.AuthHandler implements it.
type AppKeyService interface {
	AppKeyEnrollmentEnabled() bool
	// SetupCodesIssued reports whether createAppCode makes setup codes; a
	// server of the first release accepts them but makes none.
	SetupCodesIssued() bool
	// AppKeySignInEnabled reads the auth.app_key_sign_in server setting.
	AppKeySignInEnabled(context.Context) (bool, error)
	// SetupLinksAllowed reads the auth.setup_links server setting.
	SetupLinksAllowed(context.Context) (bool, error)
	// IssueKeyChallenge stores a challenge and answers it with the
	// server's clock in Unix seconds.
	IssueKeyChallenge(context.Context) (string, int64, error)
	IntroduceAppKey(context.Context, auth.KeyRequest) (*handlers.AppKeyAnswer, error)
	SignInWithAppKey(context.Context, auth.KeyRequest) (*handlers.AppKeyAnswer, error)
	EnrollAppKeys(context.Context, auth.KeyEnrollRequest) (*handlers.AppKeyAnswer, error)
	RedeemAppKeyGrant(context.Context, auth.KeyRequest) (*handlers.AppKeyAnswer, error)
	ListOwnAppKeys(context.Context, *auth.Claims) (auth.OwnAppKeys, error)
	RevokeOwnDeviceKey(ctx context.Context, claims *auth.Claims, id string) error
	ReplacePersonKey(context.Context, *auth.Claims, appkeys.PublicKey, auth.ActingProfile) error
	PutPasskeyApproval(context.Context, *auth.Claims, appkeys.PasskeyBinding, auth.ActingProfile) error
	ListPendingAppKeys(context.Context, *auth.Claims) ([]*models.AppDeviceKey, error)
	ApprovePendingAppKey(ctx context.Context, claims *auth.Claims, id string, acting auth.ActingProfile) error
	DenyPendingAppKey(ctx context.Context, claims *auth.Claims, id string) error
	// ActsAsVerifiedMainProfile is the main-profile rule of the operations
	// that create lasting access (requireVerifiedMainProfile).
	IssueSessionAppCode(ctx context.Context, claims *auth.Claims, acting auth.ActingProfile, purpose string) (auth.IssuedAppCode, error)
	// ReadSessionAppCode reports a session code's state to the session
	// that issued it (getAppCodeStatus).
	ReadSessionAppCode(ctx context.Context, claims *auth.Claims, handle string) (auth.AppCodeStatus, error)
	// PreviewAppCode answers who a live code signs in as, without spending
	// it (previewAppCode), for the redeem previewFor names.
	PreviewAppCode(ctx context.Context, code string, previewFor auth.AppCodePreviewFor) (auth.AppCodePreview, error)
	// SignInWithSetupCode trades a setup code for a login session
	// (signInWithAppCode).
	SignInWithSetupCode(context.Context, auth.SetupCodeSignIn) (handlers.TokenPairView, error)
	// UndoSetupAppCode revokes what a redeemed session code enrolled
	// (undoAppCodeSetup).
	UndoSetupAppCode(ctx context.Context, claims *auth.Claims, handle string) (bool, error)
	RedeemAppCode(context.Context, auth.KeyRedeemRequest) (*handlers.AppKeyAnswer, error)
	// AppKeySessionAccess answers what the caller's session may do with
	// keys (getAppKeySessionAccess).
	AppKeySessionAccess(context.Context, *auth.Claims) (auth.SessionKeyAccess, error)
	ActsAsVerifiedMainProfile(ctx context.Context, userID int, activeProfileID string, verify func(*userstore.Profile) error) (bool, auth.ActingProfile, error)
	// VerifyProfileSet verifies a signed profile set and spends its
	// challenge.
	VerifyProfileSet(context.Context, auth.KeyRequest) (*auth.ProfileSetAuthority, error)
	// SessionMayManageKeys refuses a login session that may not manage
	// keys or read or send the profile set (auth.ErrSessionNotAllowed).
	SessionMayManageKeys(context.Context, *auth.Claims) error
	// SessionMayIssueCredential answers auth.ErrSessionNotAllowed for a
	// session another app opened with a grant or demo sign-in opened, which
	// must not be handed a personal API key, a linked sign-in or a new
	// password.
	SessionMayIssueCredential(context.Context, *auth.Claims) error
}

// credentialSessionProblem refuses handing the account a credential that
// outlives the asking session (a personal API key, a linked sign-in
// provider account, a new password) when another app opened that session
// with a grant, whose access must end when its key is revoked, or demo
// sign-in opened it, whose visitor presented no credential. The refusal
// reads only how the session was opened, never the demo setting. Without app
// keys wired the check cannot run; the server always wires them when it has
// a database.
func (reg *Registry) credentialSessionProblem(ctx context.Context, claims *auth.Claims) *Problem {
	if reg.deps.AppKeys == nil {
		return nil
	}
	err := reg.deps.AppKeys.SessionMayIssueCredential(ctx, claims)
	switch {
	case err == nil:
		return nil
	case errors.Is(err, auth.ErrSetupCodeSessionNotAllowed):
		return NewProblem(TypeSetupCodeSessionNotAllowed, handlers.SetupCodeSessionNotAllowedDetail)
	case errors.Is(err, auth.ErrSessionNotAllowed):
		return NewProblem(TypePermissionDenied, handlers.SessionNotAllowedDetail)
	}
	return serviceProblem(err)
}

// sessionMayIssueCredential is credentialSessionProblem for a capability
// answer: false with no problem where the operation would be refused, and a
// problem only when how the session was opened cannot be read.
func (reg *Registry) sessionMayIssueCredential(ctx context.Context, claims *auth.Claims) (bool, *Problem) {
	if reg.deps.AppKeys == nil {
		return true, nil
	}
	err := reg.deps.AppKeys.SessionMayIssueCredential(ctx, claims)
	switch {
	case err == nil:
		return true, nil
	case errors.Is(err, auth.ErrSessionNotAllowed):
		return false, nil
	}
	return false, serviceProblem(err)
}

// sessionReachesOtherDevices reports whether the caller's session may see or
// change what the account's other devices hold: false for a session another
// app's key opened, true for every other caller, a device sign-in included.
// It reads the claim the authentication gate set from the session lookup
// (auth.Claims.IsGrantedApp), so it costs no query. The *Problem result is
// always nil; it keeps the callers' shape.
func (reg *Registry) sessionReachesOtherDevices(ctx context.Context) (bool, *Problem) {
	return !grantedAppSession(claimsFrom(ctx)), nil
}

// otherDevicesRule is the caller's login session and the rule a playback
// service asks, only for a stream another login session started, whether
// the caller may act on it. The rule is nil for every caller but a session
// another app's key opened, which it refuses with auth.ErrSessionNotAllowed.
func (reg *Registry) otherDevicesRule(ctx context.Context) (string, func(context.Context) error) {
	claims := claimsFrom(ctx)
	if claims == nil {
		return "", nil
	}
	if !grantedAppSession(claims) {
		return claims.SessionID, nil
	}
	return claims.SessionID, func(context.Context) error { return auth.ErrSessionNotAllowed }
}

// appKeyDomain names the capability in its problems.
const appKeyDomain = "app key sign-in"

// Every Sync v2 exchange uses the base signature and reply suites.
// The additional signature suite approves a device with a passkey.
const (
	appKeySignatureSuite   = "ML-DSA-44-SHA256-KID"
	approvalSignatureSuite = "ML-DSA-44-PASSKEY-APPROVAL-V1"
	appKeySealedReplySuite = "MLKEM768-HKDF-SHA256-AES256GCM"
)

// Rate-limit buckets. Every signed request that can open a session spends
// key_sign_in; asking for a challenge spends key_challenge.
const (
	bucketKeyChallenge = "key_challenge"
	bucketKeySignIn    = "key_sign_in"
)

// AppKeyCapability is the app key capability document.
type AppKeyCapability struct {
	Capability
	Protocol          string   `json:"protocol" enum:"silo-sync-v2" doc:"The app key protocol this server speaks" example:"silo-sync-v2"`
	ServerID          string   `json:"server_id" doc:"This server's identity, which every signed payload names (getServerIdentity)" example:"3f2a9d5e-6b1c-4c7e-9a0d-2f4b8c1e7a35"`
	Introduce         bool     `json:"introduce" doc:"Whether a person key can introduce a new device key and open its first session" example:"true"`
	SignIn            bool     `json:"sign_in" doc:"Whether an enrolled device key can open a login session" example:"true"`
	Enroll            bool     `json:"enroll" doc:"Whether a signed-in account can enroll a person key and a device key" example:"true"`
	AppCodes          bool     `json:"app_codes" doc:"Whether this server enrolls app keys with one-time app codes: redeemAppCode, the app-key redeem, and Open in Silo codes (createAppCode with no purpose) are available. Setup codes and signInWithAppCode don't depend on it; setup_codes and setup_code_sign_in report them" example:"false"`
	Grants            bool     `json:"grants" doc:"Whether another app can enroll its own key with a grant signed by the person key" example:"false"`
	SetupCodes        bool     `json:"setup_codes,omitempty" doc:"Present and true when this server issues setup codes: createAppCode takes purpose setup and answers id, link_allowed and setup for it, and the web shows the Set up a phone or tablet panel. It doesn't depend on app key enrollment or the auth.app_key_sign_in switch; it is false in demo mode. A server can accept setup codes without issuing them (setup_code_sign_in true, setup_codes false): the first release with setup codes does, so offer nothing that sends the person to a setup panel unless both are true. Absent means false, as on a server from before setup codes" example:"true"`
	SetupCodeSignIn   bool     `json:"setup_code_sign_in,omitempty" doc:"Present and true when this server accepts setup codes: signInWithAppCode trades one for a login session, so an app can offer \"Continue as <name>\", and previewAppCode, getAppCodeStatus and undoAppCodeSetup serve them. With setup_codes false it accepts a setup code but doesn't make one. It doesn't depend on app key enrollment or the auth.app_key_sign_in switch; it is false in demo mode. Every app trades a setup code here, also one that holds app keys: redeemAppCode refuses setup codes. Without it an app opens normal sign-in with the server filled in. Absent means false, as on a server from before it" example:"true"`
	SignInLinks       bool     `json:"sign_in_links" doc:"Whether an administrator can make single-use sign-in links on this server (createAdminUserSignInLink, redeemSignInLink): the server has a public URL to build them on. Whether one can be made for a given account is that account's too: it must pass password sign-in's server-and-account-state rule (a break-glass account always; any other while the server-wide switch is on and no network sign-in provider refuses it), the admin account view's local_password_allowed; otherwise the refusal is 409 provider_sign_in_required (the switch off) or 403 not_permitted (a network provider's refusal)" example:"true"`
	ProfileSet        bool     `json:"profile_set" doc:"Whether the account's profile set is available. Check profile_set_v2 before writing" example:"false"`
	ProfileSetV2      bool     `json:"profile_set_v2" doc:"Supports explicit profile selection, consent, detachment and deletion" example:"true"`
	SignatureSuites   []string `json:"signature_suites" doc:"Signature suites signed requests may use. ML-DSA-44-PASSKEY-APPROVAL-V1 permits the additional passkey proof on introduce and sign-in" example:"[\"ML-DSA-44-SHA256-KID\",\"ML-DSA-44-PASSKEY-APPROVAL-V1\"]"`
	SealedReplySuites []string `json:"sealed_reply_suites" doc:"Suites a sealed reply may use" example:"[\"MLKEM768-HKDF-SHA256-AES256GCM\"]"`
}

// AppKeyCapabilityOutput is the getAppKeyCapability response.
type AppKeyCapabilityOutput struct {
	Status       int
	ETag         string `header:"ETag"`
	CacheControl string `header:"Cache-Control"`
	Body         AppKeyCapability
}

func registerAppKeys(reg *Registry) {
	op := humaOp(http.MethodGet, Prefix+"/auth/keys/capability", "getAppKeyCapability", "app-keys",
		"Describe app key sign-in support.")
	op.Description = "Public, so an app can ask before it signs in. state is available while the auth.app_key_sign_in server setting is on and disabled while it is off; it is always disabled on a server in demo mode, where every visitor shares one account. Check both state and the operation flag. New setup requires the server to allow enrollment. It can report enroll, app_codes and grants as false while existing devices can still sign in and recover. setup_codes and setup_code_sign_in follow neither state nor enrollment: a server whose app keys don't enroll, or whose switch is off, still issues setup codes and signs an app in with one (signInWithAppCode)."
	Register(reg, Operation{Operation: op, Class: ClassPublic, ServiceBacked: true}, reg.getAppKeyCapability)
	registerAppKeySignIn(reg)
	registerAppKeyManagement(reg)
	registerAppKeyPending(reg)
	registerPasskeyApproval(reg)
	registerAppCodes(reg)
}

func (reg *Registry) getAppKeyCapability(ctx context.Context, _ *CapabilityInput) (*AppKeyCapabilityOutput, error) {
	state := StateNotConfigured
	if svc := reg.deps.AppKeys; svc != nil {
		enabled, err := reg.appKeySwitch(ctx, svc)
		if err != nil {
			return nil, serviceProblem(err)
		}
		state = enabledCapabilityState(enabled)
	}
	serverID, err := reg.serverID(ctx)
	if err != nil {
		return nil, err
	}
	signInLinks := false
	if links := reg.deps.SignInLinks; links != nil {
		caps, err := links.SignInLinkCapabilities(ctx)
		if err != nil {
			return nil, serviceProblem(err)
		}
		signInLinks = caps.Links
	}
	enroll := reg.deps.AppKeys != nil && reg.deps.AppKeys.AppKeyEnrollmentEnabled()
	// Setup codes need neither enrollment nor the switch, only the service,
	// and never a demo server's shared account.
	demo, err := demoMode(ctx, reg.deps.DemoSettings)
	if err != nil {
		return nil, serviceProblem(err)
	}
	setupCodes := reg.deps.AppKeys != nil && !demo
	// A server of the first release accepts setup codes but makes none.
	issued := setupCodes && reg.deps.AppKeys.SetupCodesIssued()
	profiles := reg.deps.ProfileSet != nil && reg.deps.ProfileSet.ProfileSetSupported()
	return &AppKeyCapabilityOutput{
		Body: AppKeyCapability{
			Capability:        Capability{State: state},
			Protocol:          appkeys.Protocol,
			ServerID:          serverID,
			Introduce:         true,
			SignIn:            true,
			Enroll:            enroll,
			AppCodes:          enroll,
			SetupCodes:        issued,
			SetupCodeSignIn:   setupCodes,
			Grants:            enroll,
			SignInLinks:       signInLinks,
			ProfileSet:        profiles,
			ProfileSetV2:      profiles,
			SignatureSuites:   []string{appKeySignatureSuite, approvalSignatureSuite},
			SealedReplySuites: []string{appKeySealedReplySuite},
		},
	}, nil
}

// appKeySwitch reports whether app key sign-in is on: the
// auth.app_key_sign_in server setting, and never in demo mode. A demo
// server's visitors share one account, and a key any of them enrolled would
// be a lasting credential on an account that isn't theirs, so there the
// capability says disabled and no key is enrolled or signs in, for
// administrators too.
func (reg *Registry) appKeySwitch(ctx context.Context, svc AppKeyService) (bool, error) {
	if demo, err := demoMode(ctx, reg.deps.DemoSettings); err != nil || demo {
		return false, err
	}
	return svc.AppKeySignInEnabled(ctx)
}

// appKeysOn answers the service while the switch is on, and the
// capability problem otherwise: not_configured without the service,
// capability_disabled while auth.app_key_sign_in is off or the server is in
// demo mode.
func (reg *Registry) appKeysOn(ctx context.Context) (AppKeyService, error) {
	svc, err := reg.appKeysWired()
	if err != nil {
		return nil, err
	}
	enabled, err := reg.appKeySwitch(ctx, svc)
	if err != nil {
		return nil, serviceProblem(err)
	}
	if !enabled {
		return nil, CapabilityProblem(StateDisabled, appKeyDomain)
	}
	return svc, nil
}

// appKeyEnrollment checks setup before issuing or consuming a code, enrolling
// an account or granting a new app access. Keep the sign-in and management
// routes available to existing devices.
func (reg *Registry) appKeyEnrollment(ctx context.Context) (AppKeyService, error) {
	svc, err := reg.appKeysOn(ctx)
	if err != nil {
		return nil, err
	}
	if !svc.AppKeyEnrollmentEnabled() {
		return nil, CapabilityProblem(StateDisabled, "app key enrollment")
	}
	return svc, nil
}

// appKeysWired answers the service whatever the switch says, for the
// routes that stay open while it is off: a person's own key list and its
// deletes.
func (reg *Registry) appKeysWired() (AppKeyService, error) {
	if reg.deps.AppKeys == nil {
		return nil, CapabilityProblem(StateNotConfigured, appKeyDomain)
	}
	return reg.deps.AppKeys, nil
}
