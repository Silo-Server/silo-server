package access

import "slices"

// Scope is the resolved effective access policy for a viewer request.
type Scope struct {
	UserID    int
	ProfileID string
	// ProfilePINRevision is the selected profile's PIN revision
	// (userstore.Profile.PINRevision), 0 without a profile. A credential that
	// records the revision it was verified at can tell when the PIN changed.
	ProfilePINRevision  int64
	AllowedLibraryIDs   []int
	DisabledLibraryIDs  []int // libraries whose membership globally hides an item
	LibrariesRestricted bool
	// HiddenLibraryIDs are the libraries a restricted scope left out of
	// AllowedLibraryIDs only because the profile hid them
	// (ui.disabled_library_ids). They grant nothing; the library list that
	// lets the profile show them again reads them. Nil when unrestricted,
	// where the hidden libraries travel in DisabledLibraryIDs instead. Kept
	// out of the access fingerprint: a hide or show already changes
	// AllowedLibraryIDs.
	HiddenLibraryIDs []int `json:"-"`
	// MaturityLimits are the profile's maturity restrictions, embedded so a
	// Scope copies them into a catalog filter as one value. JSON flattens the
	// embedded fields, so the access fingerprints that hash a Scope (socket
	// tickets, progress snapshots) see the same keys as before they moved here.
	MaturityLimits
	MaxPlaybackQuality         string
	MaxRemoteStreamBitrateKbps int
	MaxLocalStreamBitrateKbps  int
	// PreferredMetadataLanguage is the profile's metadata (presentation)
	// language; "" inherits the library's metadata language.
	PreferredMetadataLanguage string
	// MetadataLanguageOverrides maps a media item's canonical original-language
	// code to the profile's target metadata language for that source.
	MetadataLanguageOverrides map[string]string
	PolicyRevision            int64
	ProfileVerified           bool
	// PINVerificationSkipped is set when ProfileVerified holds only because
	// the request was exempt from PIN verification (an API-key credential,
	// ResolveInput.SkipPINVerification), not because a profile token proved
	// the PIN. Checks that need an actual verification, such as household
	// management by a PIN-locked primary profile, treat such a scope as
	// unverified.
	PINVerificationSkipped bool
	// NextUpMode is the profile's resolved ui.next_up_mode, or "" when the
	// scope has no profile or its preferences could not be read. It is a
	// presentation preference, not access, so it stays out of the JSON that
	// socket tickets and progress snapshots hash as the access fingerprint:
	// changing the row mid-session must not invalidate either.
	NextUpMode string `json:"-"`
	// NextUpNewReleasesFirst is the profile's resolved
	// ui.next_up_new_releases_first. It is set together with NextUpMode, so a
	// scope whose NextUpMode is "" has not resolved it either.
	NextUpNewReleasesFirst bool `json:"-"`
	// NextUpRewatch is the profile's resolved ui.next_up_rewatch, set together
	// with NextUpMode in the same way.
	NextUpRewatch bool `json:"-"`
	// HideWatchedItemsOnHome is the profile's resolved home.hide_watched_items,
	// set together with NextUpMode in the same way.
	HideWatchedItemsOnHome bool `json:"-"`
	// CardAvailability is the profile's resolved choice to draw the
	// availability poster badge (see ViewerPreferences.CardAvailability), set
	// together with NextUpMode in the same way.
	CardAvailability bool `json:"-"`
	// PreferencesDegraded is set when the profile's viewer preferences could
	// not be read and the scope carries their defaults (see
	// ResolveViewerPreferences). It stays out of the access fingerprint, which
	// therefore does not describe the profile's real scope while it is set.
	PreferencesDegraded bool `json:"-"`
}

// MaturityLimits are the per-viewer maturity restrictions every catalog read
// enforces (see catalog.ApplyMaturityLimits). They travel as one value, embedded
// in Scope and in each catalog filter, so code that narrows a filter down to
// its maturity limits copies all of them at once and cannot keep one limit and
// silently drop another. The zero value restricts nothing.
type MaturityLimits struct {
	// MaxContentRating is the profile's content-rating ceiling ("PG-13",
	// "FSK 16", "12"). Only "" means no ceiling (see HasCeiling).
	MaxContentRating string
	// AllowUnratedContent carries the server-wide decision for titles with no
	// rating (empty, or explicitly unrated). False, the default, hides them
	// from any viewer with a MaxContentRating ceiling; true shows them. It has
	// no effect without a ceiling, never admits an unrecognized rating (see
	// UnrecognizedRatingAge), and does not touch MaxAdvisoryAge. Resolved from
	// the server setting access.unrated_content.
	AllowUnratedContent bool
	// MaxAdvisoryAge is the profile's advisory-age limit: titles whose advisory
	// age (media_items.advisory_age, e.g. Common Sense Media's "13+") is above
	// it are hidden. A title with no advisory age is not hidden by it; the
	// MaxContentRating ceiling alone decides. 0 means no limit.
	//
	// omitempty keeps a Scope without a limit hashing exactly as it did before
	// the field existed, so a deploy does not invalidate every in-flight socket
	// ticket and progress snapshot at once.
	MaxAdvisoryAge int `json:",omitempty"`
	// RequireAdvisoryAge makes the advisory-age limit fail closed: a title
	// with no advisory age is hidden too, so the profile sees only titles an
	// advisory service has rated at or under MaxAdvisoryAge. It has no effect
	// without a limit (see HidesUnadvised). Profiles opt into it because
	// advisory coverage fills in over days on a large library, so a strict
	// profile starts nearly empty.
	//
	// omitempty for the same reason as MaxAdvisoryAge.
	RequireAdvisoryAge bool `json:",omitempty"`
	// AllowedTitleIDs are the movies and series the household's primary
	// profile allowed this profile above its limits, sorted and distinct.
	// A title in the list, and every season and episode of an allowed series,
	// passes the limits above whatever its rating or advisory age. It lifts
	// nothing else: library access still applies. Only a scope with active
	// limits carries it (see WithAllowedTitles).
	//
	// omitempty for the same reason as MaxAdvisoryAge.
	AllowedTitleIDs []string `json:",omitempty"`
	// ExcludedTags are the profile's excluded custom tags, normalized
	// (NormalizeTags) and sorted: a movie or series carrying any of them is
	// hidden, and so is every season and episode of such a series. A title
	// allowance does not lift it; allowances answer rating limits only.
	// Build it with WithExcludedTags.
	//
	// omitempty for the same reason as MaxAdvisoryAge.
	ExcludedTags []string `json:",omitempty"`
}

// WithExcludedTags returns the limits excluding tags, normalized and sorted
// so that one set of tags always renders and caches alike; nil when none.
func (m MaturityLimits) WithExcludedTags(tags []string) MaturityLimits {
	m.ExcludedTags = nil
	if tags = NormalizeTags(tags); len(tags) > 0 {
		slices.Sort(tags)
		m.ExcludedTags = tags
	}
	return m
}

// WithAllowedTitles returns the limits carrying ids as their allowed titles
// when a rating limit is set (RatingActive), and unchanged otherwise: an
// allowance above no rating limit means nothing, and leaving it out keeps unrestricted scopes
// and their cache keys exactly as they were.
func (m MaturityLimits) WithAllowedTitles(ids []string) MaturityLimits {
	if !m.RatingActive() || len(ids) == 0 {
		m.AllowedTitleIDs = nil
		return m
	}
	m.AllowedTitleIDs = slices.Clone(ids)
	return m
}

// HidesUnadvised reports whether titles with no advisory age are hidden: a
// limit is set and the profile requires an advisory age. Everything that
// renders or keys the limit reads this rather than RequireAdvisoryAge alone,
// so a stored flag without a limit never changes a predicate or a key.
func (m MaturityLimits) HidesUnadvised() bool {
	return m.MaxAdvisoryAge > 0 && m.RequireAdvisoryAge
}

// Active reports whether the limits restrict anything at all.
func (m MaturityLimits) Active() bool {
	return m.RatingActive() || len(m.ExcludedTags) > 0
}

// RatingActive reports whether a rating limit is set: a content-rating
// ceiling or an advisory-age limit, the limits a title allowance lifts.
func (m MaturityLimits) RatingActive() bool {
	return HasCeiling(m.MaxContentRating) || m.MaxAdvisoryAge > 0
}

// Advisory-age limit bounds a profile may store. They match the range the host
// accepts for a title's advisory age, so every storable limit can bite.
const (
	MinAdvisoryAgeLimit = 1
	MaxAdvisoryAgeLimit = 21
)

// ValidAdvisoryAgeLimit reports whether age is a storable advisory-age limit.
// 0, "no limit", is not a stored value: callers represent it as absent/null.
func ValidAdvisoryAgeLimit(age int) bool {
	return age >= MinAdvisoryAgeLimit && age <= MaxAdvisoryAgeLimit
}

// ResolveInput is the request input for resolving a viewer access scope.
type ResolveInput struct {
	UserID              int
	SessionID           string
	ProfileID           string
	ProfileToken        string
	SkipPINVerification bool
	// ContentAccessOnly resolves what the profile may access, leaving out
	// the libraries it hides from its own browsing (ui.disabled_library_ids).
	// Reading another profile's shared personal collection uses it: the
	// owner's browsing preference does not limit what the collection shows.
	ContentAccessOnly bool
	// SkipViewerPreferences omits browsing-only viewer preferences (Next Up,
	// card availability, metadata language, disabled library filters) on
	// routes that only serve bytes for an already-authorized playback session.
	SkipViewerPreferences bool
	// EffectivePolicyOut, when non-nil, receives the resolved EffectiveUserPolicy
	// so downstream request handlers (e.g. playback admission limits) can reuse
	// it without repeating the user and access-group DB queries.
	EffectivePolicyOut *ResolvedUserPolicy
}

// ResolvedUserPolicy carries the account-level EffectiveUserPolicy computed
// during viewer access resolution for reuse within the same request.
type ResolvedUserPolicy struct {
	UserID   int
	Policy   EffectiveUserPolicy
	Resolved bool
	// Enabled and Permissions are the account's own, before its access group.
	Enabled     bool
	Permissions []string
}

// ProfileTokenClaims are the claims embedded in a verified profile token.
type ProfileTokenClaims struct {
	UserID    int
	SessionID string
	ProfileID string
	// PINRevision is the profile's userstore.Profile.PINRevision when its PIN
	// was verified. A token is accepted only while it still matches, so
	// changing the profile's PIN invalidates it and nothing else does.
	PINRevision int64
	// PolicyRevision is the account's access_policy_revision at mint time.
	// Validation ignores it; it is still written so a node running a release
	// from before PINRevision, which compares this claim, accepts the token
	// during a rolling deploy. It can be dropped once no such node remains.
	PolicyRevision int64
}
