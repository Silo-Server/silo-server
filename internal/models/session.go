package models

import "time"

// Login session purposes (auth_sessions.purpose).
const (
	// SessionPurposeAccount is an ordinary sign-in of the account.
	SessionPurposeAccount = "account"
	// SessionPurposeRemotePlayback is a remote-playback handoff: a temporary
	// session bound to one profile, with no admin or account-management
	// powers, that ends at AbsoluteExpiresAt.
	SessionPurposeRemotePlayback = "remote_playback"
)

// How a login session was opened (auth_sessions.opened_via). A session
// older than the column has none, and is treated as the least trusted kind.
const (
	SessionOpenedPassword      = "password"
	SessionOpenedProvider      = "provider"
	SessionOpenedDeviceLogin   = "device_login"
	SessionOpenedAppKey        = "app_key"
	SessionOpenedImpersonation = "impersonation"
	// SessionOpenedDemo is a session demo sign-in opened, which presented
	// no credential, or one a device collected after such a session
	// approved it. It may never create lasting access to the account
	// (auth.SessionOrigin.Allows), with demo mode on or off.
	SessionOpenedDemo = "demo"
	// SessionOpenedSetupCode is a session a Silo app opened by trading a
	// setup code (an app code issued with purpose setup) without app keys.
	// The code may have traveled in a link, so the session may never create
	// access that outlives it (auth.SessionOrigin.Allows), and "Not you?
	// Remove it" on the panel that showed the code ends it.
	SessionOpenedSetupCode = "setup_code"
)

// AuthSession represents a row in the auth_sessions table.
type AuthSession struct {
	VerifiedLoginBinding   string     `json:"-"` // Public fingerprint verified at device login.
	ID                     string     // UUID session ID (included in JWT claims)
	UserID                 int        // FK to users.id
	DeviceName             string     // human-readable device name: the reported one, else the User-Agent
	IPAddress              string     // optional IP address
	CreatedAt              time.Time  // when the session was created
	LastSeenAt             *time.Time // last authenticated request; nil until recorded
	ExpiresAt              time.Time  // when the session expires
	RevokedAt              *time.Time // nil if active, set when revoked
	ImpersonatorUserID     *int
	ImpersonationStartedAt *time.Time
	// IdentityID is the external sign-in identity the session came from
	// (plugin_auth_identities.id); nil for a local session. A refresh of such
	// a session re-checks the identity with its provider.
	IdentityID *int64
	// ProviderSince is when the external provider last vouched for the chain
	// of sign-ins this session belongs to (auth_sessions.provider_since); nil
	// for a session the provider never vouched for. When the provider cannot
	// re-check the identity, or the identity is gone, the session ends the
	// refresh expiry after this instant instead of sliding.
	ProviderSince *time.Time
	// DeviceID and DevicePlatform are the device the session was opened from,
	// as the client reported it in X-Silo-Device-Id and
	// X-Silo-Device-Platform; empty when it sent none. Client-reported audit
	// data: never authorize with them. Native push retention also reads DeviceID
	// as evidence of which of an account's registrations has no live login.
	DeviceID       string
	DevicePlatform string
	// Purpose is SessionPurposeAccount or SessionPurposeRemotePlayback; empty
	// is read as an account session.
	Purpose string
	// BoundProfileID is the only profile a remote-playback session may act
	// as; empty for an account session.
	BoundProfileID string
	// AbsoluteExpiresAt is the latest ExpiresAt may reach: a refresh never
	// extends the session past it. nil for a session without a fixed end.
	AbsoluteExpiresAt *time.Time
	// DeviceKeyID is the app device key that opened the session
	// (auth_sessions.device_key_id); nil for every other sign-in. Revoking
	// the key ends the session.
	DeviceKeyID *string
	// OpenedVia is how the session was opened, one of the SessionOpened
	// values; written once at creation. It is the one record of that:
	// auth_sessions.via_device_sign_in, which a server of the previous
	// release reads and writes, is stored from it (SessionOpenedDeviceLogin
	// or not) and a check constraint keeps the two equal.
	OpenedVia string
}

// IsRemotePlayback reports whether the session is a remote-playback handoff.
func (s *AuthSession) IsRemotePlayback() bool {
	return s != nil && s.Purpose == SessionPurposeRemotePlayback
}
