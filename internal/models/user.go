package models

import "time"

// User represents a row in the users table.
//
// Policy fields follow inherit/override semantics: a nil pointer (or nil
// LibraryIDs) means the field is unset on the account and the value is
// inherited from the user's access group; a non-nil value is an explicit
// per-user override that replaces the group value for that field. Nothing
// outside internal/access should read these raw — resolve them through
// access.EffectivePolicyForUser.
type User struct {
	ID                        int
	Email                     string
	Username                  string
	PasswordHash              string
	LocalPasswordLoginEnabled bool
	// PasswordChangeRequired marks a temporary password: until the account
	// chooses a new one, its sessions may only change the password.
	PasswordChangeRequired     bool
	Role                       string
	Permissions                []string
	Enabled                    bool
	LibraryIDs                 []int   // nil = inherit; non-nil = explicit library list (empty = none)
	MaxPlaybackQuality         *string // nil = inherit; "" = explicit "no ceiling"
	AccessPolicyRevision       int64
	MaxStreams                 *int  // nil = inherit; 0 = explicit unlimited
	ReservedLiveStreams        int   // 0 = none, never unlimited; no group sets it
	ConditionalLiveStreams     *int  // nil = inherit; -1 = unlimited, 0 = none
	LiveStreamPriority         int   // 0 to 100, the higher goes first
	MaxTranscodes              *int  // nil = inherit; 0 = explicit unlimited
	MaxRemoteStreamBitrateKbps *int  // nil = inherit; 0 = explicit unlimited
	MaxLocalStreamBitrateKbps  *int  // nil = inherit; 0 = explicit unlimited
	TranscodeAllowed           *bool // nil = inherit
	AudioTranscodeAllowed      *bool // nil = inherit
	MaxProfiles                *int  // nil = inherit; at least 1
	DownloadAllowed            *bool // nil = inherit
	DownloadTranscodeAllowed   *bool // nil = inherit
	RequestsAllowed            *bool // nil = inherit
	WatchPartyGuestsAllowed    *bool // nil = inherit
	AccessGroupID              *int64
	// IsOwner marks the server Owner: the account that claimed the server at
	// first-run setup. Only the Owner may change its own account.
	IsOwner bool
	// BreakGlass marks a local admin account that keeps password sign-in
	// when the server turns local passwords off (auth.local_password_login).
	// Only admin accounts may hold it.
	BreakGlass bool
	CreatedAt  time.Time
	UpdatedAt  time.Time
}

// HasLocalPassword reports whether the account has a usable local password:
// a stored hash, and local password sign-in on for the account. An account
// with no password (password_hash NULL, local sign-in off) and an account a
// provider manages (local sign-in off) both answer false. Whether the server
// accepts local passwords at all is a separate setting.
func (u *User) HasLocalPassword() bool {
	return u.LocalPasswordLoginEnabled && u.PasswordHash != ""
}

// CreateUserInput contains the fields required to create a new user.
//
// Account roles. An admin account is never a member of an access group: group
// ceilings (stream caps, library lists) must not apply to the server operator,
// so the repository keeps admins ungrouped and the policy resolver ignores any
// group an admin row still carries.
const (
	RoleAdmin = "admin"
	RoleUser  = "user"
)

// Policy pointers: nil = inherit from the access group (stored as NULL);
// non-nil = explicit override.
type CreateUserInput struct {
	Email    string // required
	Username string // required
	Password string // plaintext, will be bcrypt-hashed
	// NoPassword creates the account with no password: password_hash NULL
	// and local password sign-in off. Password must be empty, and
	// LocalPasswordLoginEnabled nil or false.
	NoPassword                 bool
	PasswordChangeRequired     bool  // Password is temporary; see User.PasswordChangeRequired
	Enabled                    *bool // nil defaults to true (enabled)
	LocalPasswordLoginEnabled  *bool
	Role                       string // e.g. "admin", "user"
	Permissions                []string
	LibraryIDs                 []int
	MaxPlaybackQuality         *string
	MaxStreams                 *int
	ReservedLiveStreams        *int
	ConditionalLiveStreams     *int
	LiveStreamPriority         *int // nil = DefaultLiveStreamPriority
	MaxTranscodes              *int
	MaxRemoteStreamBitrateKbps *int
	MaxLocalStreamBitrateKbps  *int
	TranscodeAllowed           *bool
	AudioTranscodeAllowed      *bool
	MaxProfiles                *int // minimum 1
	DownloadAllowed            *bool
	DownloadTranscodeAllowed   *bool
	RequestsAllowed            *bool
	WatchPartyGuestsAllowed    *bool
	AccessGroupID              *int64
}

// Optional is a tri-state update field: Set=false leaves the column alone,
// Set=true with a nil Value clears it to NULL (inherit), Set=true with a
// non-nil Value stores an explicit override.
type Optional[T any] struct {
	Set   bool
	Value *T
}

// SetValue returns an Optional that stores value.
func SetValue[T any](value T) Optional[T] {
	return Optional[T]{Set: true, Value: &value}
}

// ClearValue returns an Optional that clears the column (inherit).
func ClearValue[T any]() Optional[T] {
	return Optional[T]{Set: true}
}

// UpdateUserInput contains optional fields for updating a user.
// Plain pointer fields: nil means "don't update", non-nil means "set to this
// value". Optional fields carry the tri-state needed by nullable policy
// columns (leave / clear to inherit / set override).
type UpdateUserInput struct {
	Email    *string
	Username *string
	Password *string // plaintext, will be bcrypt-hashed if provided
	// PasswordChangeRequired applies only with Password: a new password is
	// temporary when true and settled otherwise, so every password write
	// decides the flag and none can leave a stale one behind.
	PasswordChangeRequired     bool
	LocalPasswordLoginEnabled  *bool
	Role                       *string
	Permissions                *[]string
	Enabled                    *bool
	LibraryIDs                 Optional[[]int]
	MaxPlaybackQuality         Optional[string]
	MaxStreams                 Optional[int]
	ReservedLiveStreams        *int // nil = leave as it is
	ConditionalLiveStreams     Optional[int]
	LiveStreamPriority         *int
	MaxTranscodes              Optional[int]
	MaxRemoteStreamBitrateKbps Optional[int]
	MaxLocalStreamBitrateKbps  Optional[int]
	TranscodeAllowed           Optional[bool]
	AudioTranscodeAllowed      Optional[bool]
	MaxProfiles                Optional[int]
	DownloadAllowed            Optional[bool]
	DownloadTranscodeAllowed   Optional[bool]
	RequestsAllowed            Optional[bool]
	WatchPartyGuestsAllowed    Optional[bool]
	AccessGroupID              Optional[int64]
	// AccessGroupPinned sets whether an administrator owns the account's
	// access group (true), or a sign-in provider's group rules may change it.
	AccessGroupPinned *bool
	// BreakGlass sets or clears the break-glass flag. A role change away
	// from admin always clears it.
	BreakGlass *bool
}

// UnlimitedLiveStreams is a conditional live stream count without a limit, 0
// being none. A reserved count always has one, as every source does.
const UnlimitedLiveStreams = -1

// Bounds and default of an account's live stream priority.
const (
	DefaultLiveStreamPriority = 50
	MaxLiveStreamPriority     = 100
)
