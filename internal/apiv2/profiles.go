package apiv2

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"strconv"

	"github.com/danielgtaylor/huma/v2"

	"github.com/Silo-Server/silo-server/internal/api/handlers"
	"github.com/Silo-Server/silo-server/internal/profileavatar"
)

// The profiles domain: household members of a login account.

// ProfileAvatar is a profile's avatar as every profile projection reports it.
type ProfileAvatar struct {
	Avatar       string `json:"avatar" doc:"Avatar reference; empty when none" example:"preset:farm-cow"`
	AvatarURL    string `json:"avatar_url,omitempty" format:"uri-reference" doc:"Where to fetch the avatar; absent when there is none to fetch" example:"/api/v2/profile-avatars/farm-cow.5d41402abc4b2a76b9719d911017c592.png?exp=1767225600&sig=abc"`
	AvatarSource string `json:"avatar_source" enum:"none,preset,upload" example:"preset"`
}

func profileAvatarOf(avatar, url, source string) ProfileAvatar {
	return ProfileAvatar{Avatar: avatar, AvatarURL: url, AvatarSource: source}
}

// Profile is one household member.
type Profile struct {
	ID     ID      `json:"id" example:"1"`
	SyncID *string `json:"sync_id" nullable:"true" format:"uuid" doc:"The profile's shared ID: a lower-case UUID that is the same for this profile on every server its person uses, so apps can line up one person's profiles across servers. null when the profile has none" example:"0f8fad5b-d9cb-469f-a165-70867728950e"`
	Name   string  `json:"name" example:"Alice"`
	ProfileAvatar
	HasPIN                     bool     `json:"has_pin" example:"false"`
	IsChild                    bool     `json:"is_child" example:"false"`
	IsPrimary                  bool     `json:"is_primary" doc:"The household parent (not the server admin role)" example:"true"`
	MaxContentRating           string   `json:"max_content_rating" doc:"Content-rating ceiling; empty means none" example:"PG-13"`
	MaxAdvisoryAge             *int     `json:"max_advisory_age" nullable:"true" minimum:"1" maximum:"21" doc:"Advisory-age limit: titles whose advisory age (for example Common Sense Media's 13+) is above it are hidden from the profile. Titles with no advisory age are limited by max_content_rating alone unless require_advisory_age is set; null means no limit" example:"12"`
	RequireAdvisoryAge         bool     `json:"require_advisory_age" doc:"Hide titles with no advisory age as well, so the profile sees only titles an advisory service rated at or under max_advisory_age. Advisory ages are looked up over time, so on a large library a profile with this set starts with few titles. No effect without max_advisory_age" example:"false"`
	RequestsAllowed            bool     `json:"requests_allowed" doc:"Whether the profile may make and follow requests and use request discovery. False keeps it out of those even when the account may request; it can still list, read and cancel the requests it made before. The account's own requests switch still applies on top. Set by the household manager" example:"true"`
	ExcludedTags               []string `json:"excluded_tags" doc:"Custom tags the profile may not see: a movie or series carrying any of them is hidden from it, with its seasons and episodes, whatever its rating and whatever title allowances say. Each tag is stored trimmed, with inner whitespace collapsed, case-folded to lowercase, in NFC, and once, so tags match without regard to case. Set by the household manager; empty means none" example:"[\"gore\"]"`
	QualityPreference          string   `json:"quality_preference" doc:"Free-form until the vocabulary is ratified (#135). Canonical values today: auto, 720p, 1080p, 2160p, 4k; original is a deprecated alias of auto; empty when unset" example:"auto"`
	Language                   string   `json:"language" pattern:"^(?:[a-z]{2,3}(?:-[0-9A-Za-z]{1,8})*|x(?:-[0-9A-Za-z]{1,8})+)?$" doc:"Preferred audio language: BCP 47 tag, ISO 639-1 where one exists (en, pt-BR), or x-silo-original for each item's original language; empty plays each item's original language too" example:"en"`
	PreferredMetadataLanguage  string   `json:"preferred_metadata_language" pattern:"^(?:[a-z]{2,3}(?:-[0-9A-Za-z]{1,8})*|x(?:-[0-9A-Za-z]{1,8})+)?$" doc:"Metadata language: BCP 47 tag (en, pt-BR), or x-silo-original for each item's original language; empty inherits the library's" example:"en"`
	SubtitleLanguage           string   `json:"subtitle_language" pattern:"^(?:[a-z]{2,3}(?:-[0-9A-Za-z]{1,8})*|x(?:-[0-9A-Za-z]{1,8})+)?$" doc:"Preferred subtitle language: BCP 47 tag, ISO 639-1 where one exists (en, pt-BR); empty inherits" example:"en"`
	SubtitleMode               string   `json:"subtitle_mode" doc:"Free-form until the vocabulary is ratified (#135). Canonical values today: auto, always, off, default, forced_only; empty when unset" example:"auto"`
	AutoSkipIntro              bool     `json:"auto_skip_intro" example:"true"`
	AutoSkipCredits            bool     `json:"auto_skip_credits" example:"false"`
	AutoSkipRecap              bool     `json:"auto_skip_recap" example:"false"`
	AutoPlayNextPreview        bool     `json:"auto_play_next_preview" example:"false"`
	ShowForcedSubtitles        bool     `json:"show_forced_subtitles" example:"false"`
	LibraryRestrictionsEnabled bool     `json:"library_restrictions_enabled" doc:"Whether the profile is limited to allowed_library_ids within its account's libraries. The primary profile is never limited: it sees every library its account can access and hides libraries through its settings instead" example:"false"`
	AllowedLibraryIDs          []ID     `json:"allowed_library_ids" doc:"Libraries the profile may see when restrictions are enabled" example:"[\"1\",\"2\"]"`
	MaxPlaybackQuality         string   `json:"max_playback_quality" doc:"Playback ceiling. Canonical values: 1080p, 2160p; empty means none. Older profiles may carry other stored values" example:"1080p"`
	CreatedAt                  Instant  `json:"created_at" example:"2026-01-02T03:04:05.000Z"`
	UpdatedAt                  Instant  `json:"updated_at" example:"2026-01-02T03:04:05.000Z"`
}

// ProfileUpdate is the updateProfile body. Every member is optional: omitted
// leaves the field unchanged; null clears a nullable one.
type ProfileUpdate struct {
	Name                       *string       `json:"name,omitempty" nullable:"false" minLength:"1" maxLength:"64" doc:"Display name; leading and trailing spaces are trimmed" example:"Alice"`
	Avatar                     Patch[string] `json:"avatar,omitzero" doc:"Preset avatar reference; null removes the avatar" example:"preset:farm-cow"`
	PIN                        Patch[string] `json:"pin,omitzero" minLength:"1" maxLength:"72" doc:"New PIN, 1 to 72 bytes; null removes the PIN. An empty string is rejected, not a clear" example:"1234"`
	IsChild                    *bool         `json:"is_child,omitempty" nullable:"false" example:"false"`
	MaxContentRating           Patch[string] `json:"max_content_rating,omitzero" doc:"Content-rating ceiling; null removes it" example:"PG-13"`
	MaxAdvisoryAge             Patch[int]    `json:"max_advisory_age,omitzero" minimum:"1" maximum:"21" doc:"Advisory-age limit: titles whose advisory age (for example Common Sense Media's 13+) is above it are hidden from the profile. Titles with no advisory age are limited by max_content_rating alone unless require_advisory_age is set; null removes it" example:"12"`
	RequireAdvisoryAge         *bool         `json:"require_advisory_age,omitempty" nullable:"false" doc:"Hide titles with no advisory age as well, so the profile sees only titles an advisory service rated at or under max_advisory_age. Advisory ages are looked up over time, so on a large library a profile with this set starts with few titles. No effect without max_advisory_age" example:"true"`
	RequestsAllowed            *bool         `json:"requests_allowed,omitempty" nullable:"false" doc:"Whether the profile may make and follow requests and use request discovery. False keeps it out of those even when the account may request; it can still list, read and cancel the requests it made before. The account's own requests switch still applies on top. Set by the household manager" example:"false"`
	ExcludedTags               *[]string     `json:"excluded_tags,omitempty" nullable:"false" maxItems:"50" doc:"Replaces the excluded tags. Custom tags the profile may not see: a movie or series carrying any of them is hidden from it, with its seasons and episodes, whatever its rating and whatever title allowances say. Each tag is stored trimmed, with inner whitespace collapsed, case-folded to lowercase, in NFC, and once, so tags match without regard to case. Set by the household manager. At most 50 tags of at most 64 characters; an empty array clears them" example:"[\"gore\"]"`
	QualityPreference          *string       `json:"quality_preference,omitempty" nullable:"false" maxLength:"32" doc:"Free-form until the vocabulary is ratified (#135); v1 never validated it. Canonical values today: auto, 720p, 1080p, 2160p, 4k; original is a deprecated alias of auto" example:"auto"`
	Language                   Patch[string] `json:"language,omitzero" pattern:"^[\\s\\v\\x85\\p{Z}]*(?:[A-Za-z]{2,3}(?:[-_][0-9A-Za-z]{1,8})*|[XxIi](?:[-_][0-9A-Za-z]{1,8})+)?[\\s\\v\\x85\\p{Z}]*$" doc:"Preferred audio language: BCP 47 tag or ISO 639 code, any case (en, eng, pt-BR), stored in canonical form; x-silo-original picks each item's original language; null clears it, which plays each item's original language too" example:"en"`
	PreferredMetadataLanguage  Patch[string] `json:"preferred_metadata_language,omitzero" pattern:"^[\\s\\v\\x85\\p{Z}]*(?:[A-Za-z]{2,3}(?:[-_][0-9A-Za-z]{1,8})*|[XxIi](?:[-_][0-9A-Za-z]{1,8})+)?[\\s\\v\\x85\\p{Z}]*$" doc:"Metadata language: BCP 47 tag or ISO 639 code, any case (en, eng, pt-BR), stored in canonical form; x-silo-original picks each item's original language; null inherits the library's" example:"en"`
	SubtitleLanguage           Patch[string] `json:"subtitle_language,omitzero" pattern:"^[\\s\\v\\x85\\p{Z}]*(?:[A-Za-z]{2,3}(?:[-_][0-9A-Za-z]{1,8})*|[XxIi](?:[-_][0-9A-Za-z]{1,8})+)?[\\s\\v\\x85\\p{Z}]*$" doc:"Preferred subtitle language: BCP 47 tag or ISO 639 code, any case (en, eng, pt-BR), stored in canonical form; null inherits" example:"en"`
	SubtitleMode               *string       `json:"subtitle_mode,omitempty" nullable:"false" maxLength:"32" doc:"Free-form until the vocabulary is ratified (#135); v1 never validated it. Canonical values today: auto, always, off, default, forced_only" example:"auto"`
	AutoSkipIntro              *bool         `json:"auto_skip_intro,omitempty" nullable:"false" example:"true"`
	AutoSkipCredits            *bool         `json:"auto_skip_credits,omitempty" nullable:"false" example:"false"`
	AutoSkipRecap              *bool         `json:"auto_skip_recap,omitempty" nullable:"false" example:"false"`
	AutoPlayNextPreview        *bool         `json:"auto_play_next_preview,omitempty" nullable:"false" example:"false"`
	ShowForcedSubtitles        *bool         `json:"show_forced_subtitles,omitempty" nullable:"false" example:"false"`
	LibraryRestrictionsEnabled *bool         `json:"library_restrictions_enabled,omitempty" nullable:"false" doc:"Limits the profile to allowed_library_ids. The primary profile can't be limited: true, or a non-empty allowed_library_ids, fails validation on it" example:"false"`
	AllowedLibraryIDs          *[]ID         `json:"allowed_library_ids,omitempty" nullable:"false" doc:"Replaces the allowlist with these unique library identifiers; an empty array allows none" example:"[\"1\",\"2\"]"`
	MaxPlaybackQuality         Patch[string] `json:"max_playback_quality,omitzero" enum:"1080p,2160p" doc:"Playback ceiling; null removes it" example:"1080p"`
}

// ProfileUpdateInput is the updateProfile request.
type ProfileUpdateInput struct {
	ID   ID `path:"id" doc:"The profile to update" example:"1"`
	Body ProfileUpdate
	// RawBody is the document as sent: the framework treats null on an
	// optional member as absence, and the contract does not (null clears,
	// and only a nullable member admits clearing), so the handler checks
	// the raw members itself.
	RawBody []byte
}

// fieldMaxPlaybackQuality is the member the v1 handler rejects by name.
const fieldMaxPlaybackQuality = "max_playback_quality"

// fieldMaxAdvisoryAge is the profile's advisory-age limit member.
const fieldMaxAdvisoryAge = "max_advisory_age"

// codeProfileManagement is the v1 error code for a household-management
// check the caller did not pass (an unverified PIN-locked primary profile).
const codeProfileManagement = "profile_management"

// locationAllowedLibraryIDs is the problem location of the profile allowlist
// member; locationLibraryIDs is the account, access group and invitation one.
const (
	locationAllowedLibraryIDs = locationBody + ".allowed_library_ids"
	locationLibraryIDs        = locationBody + ".library_ids"
	locationPIN               = locationBody + ".pin"
)

// profileUpdateNullable names the members whose null is a clearing value;
// null on any other member is a type failure.
// memberAvatar is the profile member the avatar operations address.
const memberAvatar = "avatar"

var profileUpdateNullable = map[string]bool{
	memberAvatar: true, "pin": true, "max_content_rating": true, "language": true,
	"preferred_metadata_language": true, "subtitle_language": true, fieldMaxPlaybackQuality: true,
	// null removes the advisory-age limit, like the other access ceilings.
	fieldMaxAdvisoryAge: true,
}

// ProfileOutput is a single-profile response.
type ProfileOutput struct {
	Body Profile
}

// ProfileCollection is the listProfiles envelope: the whole household, which
// the account's profile limit bounds, so it is not paginated.
type ProfileCollection struct {
	Collection[Profile]
	AvatarUploadEnabled bool `json:"avatar_upload_enabled" doc:"Whether this server accepts avatar uploads (an avatar store is configured)" example:"true"`
	// MaxAdvisoryAgeSupported is the feature flag for the advisory-age limit.
	// updateProfile and createProfile reject unknown members, so a client must
	// not send max_advisory_age to a server that does not report this.
	MaxAdvisoryAgeSupported bool `json:"max_advisory_age_supported" doc:"Whether profiles accept max_advisory_age and the server enforces it" example:"true"`
	// RequireAdvisoryAgeSupported is the same kind of flag for
	// require_advisory_age, which arrived after max_advisory_age: a server can
	// report the first and not the second.
	RequireAdvisoryAgeSupported bool `json:"require_advisory_age_supported" doc:"Whether profiles accept require_advisory_age and the server enforces it" example:"true"`
	// RequestsAllowedSupported is the same kind of flag for requests_allowed.
	RequestsAllowedSupported bool `json:"requests_allowed_supported" doc:"Whether profiles accept requests_allowed and the server enforces it" example:"true"`
	// ExcludedTagsSupported is the same kind of flag for excluded_tags.
	ExcludedTagsSupported bool `json:"excluded_tags_supported" doc:"Whether profiles accept excluded_tags and the server enforces it" example:"true"`
	FarmAvatarsSupported  bool `json:"farm_avatars_supported" doc:"Whether profile writes accept the bundled preset:farm- avatar references" example:"true"`
	// MaxProfiles is the household limit createProfile enforces, so a client
	// can stop offering a new profile the server would refuse.
	MaxProfiles *int `json:"max_profiles,omitempty" nullable:"false" minimum:"1" doc:"How many profiles this account may have, from its effective access policy; createProfile answers 409 once the household holds this many. Omitted on a remote-playback handoff, which lists only its own profile and cannot create one, and when the server could not read the limit; in that second case a client keeps offering new profiles and createProfile stays the check" example:"5"`
}

// ProfileCollectionOutput is the listProfiles response.
type ProfileCollectionOutput struct {
	Body ProfileCollection
}

// ProfileCreate requires only the name. An omitted subtitle field accepts
// the server's new profile default. No member admits null.
type ProfileCreate struct {
	Name                       string   `json:"name" minLength:"1" maxLength:"64" doc:"Display name; leading and trailing spaces are trimmed" example:"Alice"`
	Avatar                     *string  `json:"avatar,omitempty" nullable:"false" doc:"Preset avatar reference" example:"preset:farm-cow"`
	PIN                        *string  `json:"pin,omitempty" nullable:"false" minLength:"1" maxLength:"72" doc:"PIN, 1 to 72 bytes" example:"1234"`
	IsChild                    *bool    `json:"is_child,omitempty" nullable:"false" example:"false"`
	MaxContentRating           *string  `json:"max_content_rating,omitempty" nullable:"false" doc:"Content-rating ceiling" example:"PG-13"`
	MaxAdvisoryAge             *int     `json:"max_advisory_age,omitempty" nullable:"false" minimum:"1" maximum:"21" doc:"Advisory-age limit: titles whose advisory age (for example Common Sense Media's 13+) is above it are hidden from the profile. Titles with no advisory age are limited by max_content_rating alone unless require_advisory_age is set" example:"12"`
	RequireAdvisoryAge         *bool    `json:"require_advisory_age,omitempty" nullable:"false" doc:"Hide titles with no advisory age as well, so the profile sees only titles an advisory service rated at or under max_advisory_age. Advisory ages are looked up over time, so on a large library a profile with this set starts with few titles. No effect without max_advisory_age" example:"true"`
	RequestsAllowed            *bool    `json:"requests_allowed,omitempty" nullable:"false" doc:"Whether the profile may make and follow requests and use request discovery. False keeps it out of those even when the account may request; it can still list, read and cancel the requests it made before. The account's own requests switch still applies on top. Set by the household manager. Omitted means allowed" example:"false"`
	ExcludedTags               []string `json:"excluded_tags,omitempty" nullable:"false" maxItems:"50" doc:"Custom tags the profile may not see: a movie or series carrying any of them is hidden from it, with its seasons and episodes, whatever its rating and whatever title allowances say. Each tag is stored trimmed, with inner whitespace collapsed, case-folded to lowercase, in NFC, and once, so tags match without regard to case. Set by the household manager. At most 50 tags of at most 64 characters; omitted means none" example:"[\"gore\"]"`
	QualityPreference          *string  `json:"quality_preference,omitempty" nullable:"false" maxLength:"32" doc:"Free-form until the vocabulary is ratified (#135); v1 never validated it. Canonical values today: auto, 720p, 1080p, 2160p, 4k; original is a deprecated alias of auto" example:"auto"`
	Language                   *string  `json:"language,omitempty" nullable:"false" pattern:"^[\\s\\v\\x85\\p{Z}]*(?:[A-Za-z]{2,3}(?:[-_][0-9A-Za-z]{1,8})*|[XxIi](?:[-_][0-9A-Za-z]{1,8})+)?[\\s\\v\\x85\\p{Z}]*$" doc:"Preferred audio language: BCP 47 tag or ISO 639 code, any case (en, eng, pt-BR), stored in canonical form; x-silo-original picks each item's original language; omitted or empty plays each item's original language too" example:"en"`
	PreferredMetadataLanguage  *string  `json:"preferred_metadata_language,omitempty" nullable:"false" pattern:"^[\\s\\v\\x85\\p{Z}]*(?:[A-Za-z]{2,3}(?:[-_][0-9A-Za-z]{1,8})*|[XxIi](?:[-_][0-9A-Za-z]{1,8})+)?[\\s\\v\\x85\\p{Z}]*$" doc:"Metadata language: BCP 47 tag or ISO 639 code, any case (en, eng, pt-BR), stored in canonical form; x-silo-original picks each item's original language; omitted or empty inherits the library's" example:"en"`
	SubtitleLanguage           *string  `json:"subtitle_language,omitempty" nullable:"false" pattern:"^[\\s\\v\\x85\\p{Z}]*(?:[A-Za-z]{2,3}(?:[-_][0-9A-Za-z]{1,8})*|[XxIi](?:[-_][0-9A-Za-z]{1,8})+)?[\\s\\v\\x85\\p{Z}]*$" doc:"Preferred subtitle language (BCP 47 or ISO 639). Omit to use the new profile default. An empty string selects no language." example:"en"`
	SubtitleMode               *string  `json:"subtitle_mode,omitempty" nullable:"false" maxLength:"32" doc:"Subtitle mode (auto, always, off). Omit to use the new profile default. An empty string selects auto." example:"auto"`
	AutoSkipIntro              *bool    `json:"auto_skip_intro,omitempty" nullable:"false" example:"true"`
	AutoSkipCredits            *bool    `json:"auto_skip_credits,omitempty" nullable:"false" example:"false"`
	AutoSkipRecap              *bool    `json:"auto_skip_recap,omitempty" nullable:"false" example:"false"`
	AutoPlayNextPreview        *bool    `json:"auto_play_next_preview,omitempty" nullable:"false" example:"false"`
	ShowForcedSubtitles        *bool    `json:"show_forced_subtitles,omitempty" nullable:"false" doc:"Omit to use the new profile default, initially true." example:"true"`
	LibraryRestrictionsEnabled *bool    `json:"library_restrictions_enabled,omitempty" nullable:"false" doc:"Limits the profile to allowed_library_ids. Must be false or omitted on an account's first profile, which becomes its primary profile" example:"false"`
	AllowedLibraryIDs          *[]ID    `json:"allowed_library_ids,omitempty" nullable:"false" doc:"Unique library identifiers the profile may see when restrictions are enabled. Must be empty on an account's first profile, which becomes its primary profile, even with restrictions off" example:"[\"1\",\"2\"]"`
	MaxPlaybackQuality         *string  `json:"max_playback_quality,omitempty" nullable:"false" enum:"1080p,2160p" doc:"Playback ceiling" example:"1080p"`
}

// ProfileCreateInput is the createProfile request.
type ProfileCreateInput struct {
	Body ProfileCreate
	// RawBody is the document as sent; see ProfileUpdateInput.
	RawBody []byte
}

// ProfileCreatedOutput is the createProfile response: the profile and where
// it now lives.
type ProfileCreatedOutput struct {
	Location string `header:"Location" doc:"The created profile's resource path"`
	Body     Profile
}

type AvatarCatalogInput struct {
	Locale string `query:"locale" maxLength:"64" doc:"Preferred BCP 47 language tag for labels. Defaults to English." example:"fr-CA"`
}

type AvatarCatalogOutput struct {
	Body profileavatar.AvatarCatalog
}

func (reg *Registry) getAvatarCatalog(_ context.Context, in *AvatarCatalogInput) (*AvatarCatalogOutput, error) {
	return &AvatarCatalogOutput{Body: profileavatar.Catalog(in.Locale, reg.deps.PresetAvatars)}, nil
}

func registerProfiles(reg *Registry) {
	Register(reg, Operation{
		Operation: humaOp(http.MethodGet, Prefix+"/profiles", "listProfiles", "profiles",
			"List the household profiles on the signed-in account."),
		// Profile scoped without a required header, as v1 GET /profiles: the
		// profile picker calls it before any profile is selected.
		Class:           ClassProfileScoped,
		ProfileOptional: true,
		ServiceBacked:   true,
		Origins:         grantedWhoItIs,
	}, reg.listProfiles)

	Register(reg, Operation{
		Operation: humaOp(http.MethodGet, Prefix+"/profiles/avatar-catalog", "getAvatarCatalog", "profiles",
			"List the available profile avatar presets and their localized labels."),
		Class:           ClassProfileScoped,
		ProfileOptional: true,
		Origins:         grantedWhoItIs,
	}, reg.getAvatarCatalog)

	create := humaOp(http.MethodPost, Prefix+"/profiles", "createProfile", "profiles",
		"Create a household profile.")
	create.DefaultStatus = http.StatusCreated
	// v1 CreateProfile answers a taken name (name_conflict) and a full
	// household (profile_limit_reached) with 409.
	create.Errors = []int{http.StatusConflict}
	Register(reg, Operation{
		Operation: create,
		// As v1 POST /profiles: the first profile on an account is
		// bootstrapped by anyone signed in; after that the verified primary
		// profile manages the household, on an admin account too.
		Class:           ClassProfileScoped,
		ProfileOptional: true,
		// Demo restriction is a v2 addition: v1's demo guard does not list
		// profile mutations (recorded in the ledger row).
		DemoRestricted: isMutatingMethod(create.Method),
		RetrySafety:    RetrySafetyNonRetryable,
		ServiceBacked:  true,
		Audited:        true,
		Origins:        grantedRefusedHousehold,
	}, reg.createProfile)

	update := humaOp(http.MethodPatch, Prefix+"/profiles/{id}", "updateProfile", "profiles",
		"Update a household profile; omitted members are unchanged.")
	update.Description = "Only an update that changes avatar takes the account's avatar lock. While another write on the account's avatars holds it for 30 seconds, the update changes nothing and answers 503 dependency_unavailable with Retry-After: 30; repeat it then."
	// v1 UpdateProfile answers a taken name with 409 name_conflict, which
	// serviceProblem carries through as conflict; the status is this
	// operation's own, not one the class implies.
	update.Errors = []int{http.StatusConflict}
	Register(reg, Operation{
		Operation: update,
		// Profile scoped without a required header, as v1 PUT /profiles/{id}:
		// the verified primary profile manages the household (on an admin
		// account too), and any other caller may change only its own active
		// profile's playback preferences. Non-retryable until the profiles
		// section guards it: the profile row converges, but v1 bumps the
		// account-wide access_policy_revision on field presence rather than
		// an effective change, and a retried PIN advances the profile's PIN
		// revision again, ending that profile's tokens minted in between
		// (ledger DEFECT note).
		Class:           ClassProfileScoped,
		ProfileOptional: true,
		// Demo restriction is a v2 addition: v1's demo guard does not list
		// profile mutations (recorded in the ledger row).
		DemoRestricted: isMutatingMethod(update.Method),
		RetrySafety:    RetrySafetyNonRetryable,
		ServiceBacked:  true,
		Audited:        true,
		Origins:        grantedRefusedHousehold,
	}, reg.updateProfile)

	del := humaOp(http.MethodDelete, Prefix+"/profiles/{id}", "deleteProfile", "profiles",
		"Delete a household profile; the primary profile cannot be deleted.")
	del.Description = "The delete takes the account's avatar lock. While another write on the account's avatars holds it for 30 seconds, nothing is deleted and the answer is 503 dependency_unavailable with Retry-After: 30; repeat it then."
	del.DefaultStatus = http.StatusNoContent
	// v1 DeleteProfile answers the primary profile with 409
	// primary_profile_protected.
	del.Errors = []int{http.StatusConflict}
	Register(reg, Operation{
		Operation: del,
		// As v1 DELETE /profiles/{id}: the verified primary profile manages
		// the household, on an admin account too. Repeating the delete
		// answers 404 (already gone).
		Class:           ClassProfileScoped,
		ProfileOptional: true,
		// Demo restriction is a v2 addition: v1's demo guard does not list
		// profile mutations (recorded in the ledger row).
		DemoRestricted: isMutatingMethod(del.Method),
		RetrySafety:    RetrySafetyNonRetryable,
		ServiceBacked:  true,
		Audited:        true,
		Origins:        grantedRefusedHousehold,
	}, reg.deleteProfile)

	household := humaOp(http.MethodGet, Prefix+"/profiles/household/sessions", "listHouseholdSessions", "profiles",
		"List the live playback sessions on the signed-in account, for a household manager.")
	household.Description = "A login session opened by another app the person allowed (its app key was enrolled through a grant) gets only the playback sessions " +
		"that login session started; every other entry is left out, including a stream with no recorded login session, such as one started through " +
		"the Jellyfin-compatible or Audiobookshelf-compatible surface. A session the person's own app key opened, and one opened by device sign-in, get every entry."
	Register(reg, Operation{
		Operation: household,
		// As v1 GET /profiles/household/sessions: the verified primary
		// profile, on an admin account too; a bounded, unpaginated collection.
		Class:           ClassProfileScoped,
		ProfileOptional: true,
		ServiceBacked:   true,
		Origins:         grantedOwnStreamsList,
	}, reg.listHouseholdSessions)

	verify := humaOp(http.MethodPost, Prefix+"/profiles/{id}/verify-pin", "verifyProfilePIN", "profiles",
		"Check a profile's PIN; a match issues the X-Profile-Token that unlocks the profile for this login session.")
	verify.Description = "Wrong PINs are counted per profile, Jellyfin password#PIN sign-ins included. Redis shares the count across server nodes; without Redis, each process counts its own attempts. Up to five attempts are allowed; the fifth wrong one locks the profile for five minutes, during which every check, even with the right PIN, is refused with 429 rate_limited and a Retry-After header giving the seconds left. A correct PIN while not locked clears the count, and an unlocked count expires five minutes after its first attempt. Each check affects the count and must not be automatically retried. A login session opened by another app the person allowed (its app key was enrolled through a grant) counts its attempts apart, per profile and app key, so signing in again with the same key does not reset them: three attempts, then one hour locked, answered with the same 429 rate_limited and Retry-After. Its attempts never count toward the profile's own count, so they cannot lock the profile for anyone else, but it is refused while that count is locked."
	Register(reg, Operation{
		Operation: verify,
		// As v1 POST /profiles/{id}/verify-pin: any signed-in caller on the
		// account may try a PIN; the profile header is not needed because
		// the point is to unlock one. Not demo restricted (a check, not a
		// mutation) and no-store like every v2 response: the token is a
		// credential.
		Class:           ClassProfileScoped,
		ProfileOptional: true,
		RetrySafety:     RetrySafetyNonRetryable,
		ServiceBacked:   true,
		Origins:         grantedVerifyPIN,
	}, reg.verifyProfilePIN)

	upload := humaOp(http.MethodPut, Prefix+"/profiles/{id}/avatar", "uploadProfileAvatar", "profiles",
		"Replace a profile's avatar with an uploaded image (multipart form, part `avatar`: JPEG, PNG or WebP, at most 10 MiB; the whole request, framing included, at most 11 MiB).")
	upload.Description = "Whoever may manage the household in updateProfile (the verified primary profile, or a server administrator acting as no profile where updateProfile accepts that) may replace any profile's avatar. Any other profile may replace only its own, and a request acting as no profile may replace the avatar of an account's only profile. Other callers get 403 permission_denied, or 403 profile_verification_required when the acting primary profile has a PIN that this request has not verified. A server with no avatar store answers 503 dependency_unavailable. The upload takes the account's avatar lock: while another write on the account's avatars holds it for 30 seconds, the avatar is not changed and the answer is 503 dependency_unavailable with Retry-After: 30; repeat it then. An upload that waited behind the deletion of its account is 404 not_found."
	Register(reg, Operation{
		Operation: upload,
		// As updateProfile: the verified primary profile changes any
		// profile's avatar, and any other caller only the avatar of the
		// profile it acts as. The multipart body is bounded by the form
		// parser at the avatar's own limit rather than the JSON default.
		Class:           ClassProfileScoped,
		ProfileOptional: true,
		// Demo restriction is a v2 addition: v1's demo guard does not list
		// profile mutations (recorded in the ledger row).
		DemoRestricted: isMutatingMethod(upload.Method),
		RetrySafety:    RetrySafetyNonRetryable,
		ServiceBacked:  true,
		MaxBodyBytes:   maxAvatarFormBytes,
		Origins:        grantedRefusedHousehold,
	}, reg.uploadProfileAvatar)

	clearAvatar := humaOp(http.MethodDelete, Prefix+"/profiles/{id}/avatar", "deleteProfileAvatar", "profiles",
		"Remove a profile's uploaded avatar; a preset avatar is left as is.")
	clearAvatar.Description = "Whoever may manage the household in updateProfile (the verified primary profile, or a server administrator acting as no profile where updateProfile accepts that) may remove any profile's avatar. Any other profile may remove only its own, and a request acting as no profile may remove the avatar of an account's only profile. Other callers get 403 permission_denied, or 403 profile_verification_required when the acting primary profile has a PIN that this request has not verified. Takes the account's avatar lock. While another write on the account's avatars holds it for 30 seconds, nothing changes and the answer is 503 dependency_unavailable with Retry-After: 30. Nothing changed, so a retry removes whatever upload is current when it runs, including one made after the 503."
	Register(reg, Operation{
		Operation: clearAvatar,
		// As uploadProfileAvatar: the verified primary profile clears any
		// profile's avatar, and any other caller only the avatar of the
		// profile it acts as; a profile with no upload is left unchanged.
		// Non-retryable: a delayed retry would clear an avatar uploaded after
		// the first success (ledger row note).
		Class:           ClassProfileScoped,
		ProfileOptional: true,
		// Demo restriction is a v2 addition: v1's demo guard does not list
		// profile mutations (recorded in the ledger row).
		DemoRestricted: true,
		RetrySafety:    RetrySafetyNonRetryable,
		ServiceBacked:  true,
		Origins:        grantedRefusedHousehold,
	}, reg.deleteProfileAvatar)
}

// maxAvatarBytes is v1's avatar limit (10 MiB). maxAvatarFormBytes is the
// whole-request cap: the file plus maxAvatarFramingBytes of multipart
// framing (boundaries and the client-chosen part headers, filename
// included), so a valid upload at the file limit is judged by the file
// limit and never by the request cap. The framing allowance is part of
// the documented contract.
const (
	maxAvatarBytes        = 10 << 20
	maxAvatarFramingBytes = 1 << 20
	maxAvatarFormBytes    = maxAvatarBytes + maxAvatarFramingBytes
)

// ProfileIDInput is the request of an operation addressing one profile.
type ProfileIDInput struct {
	ID ID `path:"id" doc:"The profile" example:"1"`
}

// deleteProfile runs the same authorization and delete path as v1 DELETE
// /profiles/{id}.
func (reg *Registry) deleteProfile(ctx context.Context, in *ProfileIDInput) (*struct{}, error) {
	if reg.deps.Profiles == nil {
		return nil, unavailable("profile")
	}
	claims := claimsFrom(ctx)
	if claims == nil {
		return nil, NewProblem(TypeAuthenticationRequired, "Authentication is required.")
	}
	err := reg.deps.Profiles.DeleteProfile(ctx, handlers.ProfileDeleteCommand{
		UserID:          claims.UserID,
		ProfileID:       string(in.ID),
		ActiveProfileID: profileFrom(ctx),
		VerifyProfile:   verifyHouseholdProfile(ctx),
	})
	if err != nil {
		return nil, profileProblem(err)
	}
	return nil, nil
}

// PlaybackSession is one live playback session on the account, as the
// household sessions listing reports it. Every member the reporting node
// may not know is nullable or omitted; the list is a monitoring view, so
// the v1 row's members are carried as they are.
type PlaybackSession struct {
	ID                       ID      `json:"id" doc:"The playback session" example:"ps_7f3a"`
	UserID                   ID      `json:"user_id" example:"1"`
	Username                 string  `json:"username" example:"laura"`
	ProfileID                *ID     `json:"profile_id" nullable:"true" doc:"The profile playing; null when the session carries none" example:"1"`
	ProfileName              string  `json:"profile_name" doc:"Empty when unknown" example:"Laura"`
	MediaFileID              ID      `json:"media_file_id" example:"42"`
	RequestedMediaFileID     ID      `json:"requested_media_file_id" doc:"The file the client asked for before any version substitution" example:"42"`
	MediaItemID              string  `json:"media_item_id" doc:"Catalog content id of what is playing: the episode for an episode; empty when unknown" example:"tt0111161"`
	MediaTitle               string  `json:"media_title" doc:"Episode or item title; empty when unknown" example:"The Shawshank Redemption"`
	MediaType                string  `json:"media_type" doc:"episode, or the catalog item type; empty when unknown" example:"movie"`
	SeriesTitle              string  `json:"series_title" doc:"Series title for an episode; empty otherwise" example:""`
	SeasonNumber             *int    `json:"season_number" nullable:"true" doc:"null unless an episode" example:"1"`
	EpisodeNumber            *int    `json:"episode_number" nullable:"true" doc:"null unless an episode" example:"1"`
	PosterURL                string  `json:"poster_url" format:"uri-reference" doc:"Card-size poster of the title as a path on this server (a signed getArtwork path for cached art, or a signed getItemPoster link); empty when there is none" example:"/api/v2/item-posters/movie-tmdb-278?exp=1795503600&sig=example"`
	PlayMethod               string  `json:"play_method" doc:"The negotiated method as the node reported it" example:"direct"`
	ReportingNode            string  `json:"reporting_node" doc:"Identifier of the node serving the stream" example:"api"`
	NodeDisplayName          string  `json:"node_display_name" doc:"Empty when the node has no display name" example:""`
	FileDuration             *int    `json:"file_duration" nullable:"true" doc:"Length in seconds of what position_seconds is measured against: the file, or the whole book for a multi-file audiobook; null when unknown" example:"8520"`
	StartedAt                Instant `json:"started_at" example:"2026-01-02T03:04:05.000Z"`
	UpdatedAt                Instant `json:"updated_at" example:"2026-01-02T03:04:05.000Z"`
	PositionSeconds          float64 `json:"position_seconds" example:"1234.5"`
	IsPaused                 bool    `json:"is_paused" example:"false"`
	HasPlaybackControl       bool    `json:"has_playback_control" doc:"Whether the serving node accepts remote control of this session" example:"true"`
	ClientIP                 string  `json:"client_ip" doc:"Empty when unknown" example:"192.0.2.10"`
	ClientName               string  `json:"client_name" doc:"Empty when unknown" example:"Silo for Apple TV"`
	ClientVersion            string  `json:"client_version" doc:"Empty when unknown" example:"1.4.0"`
	ClientBuild              string  `json:"client_build" doc:"Empty when unknown" example:"1400"`
	ClientChannel            string  `json:"client_channel" doc:"Empty when unknown" example:"release"`
	ClientLabel              string  `json:"client_label" doc:"Display label derived from the client name and version; empty when unknown" example:"Silo for Apple TV 1.4"`
	ClientLabelFull          string  `json:"client_label_full" doc:"Display label with the exact build; empty when unknown" example:"Silo for Apple TV 1.4.0 (1400)"`
	ClientUserAgent          string  `json:"client_user_agent" doc:"Empty when unknown" example:""`
	AudioTrackIndex          int     `json:"audio_track_index" example:"0"`
	TranscodeAudio           bool    `json:"transcode_audio" example:"false"`
	StreamBitrateKbps        *int    `json:"stream_bitrate_kbps" nullable:"true" doc:"null when unknown" example:"12000"`
	TargetResolution         string  `json:"target_resolution" doc:"Empty when not transcoding" example:""`
	TargetVideoCodec         string  `json:"target_video_codec" doc:"Empty when not transcoding" example:""`
	TargetAudioCodec         string  `json:"target_audio_codec" doc:"Empty when not transcoding" example:""`
	TargetAudioChannels      *int    `json:"target_audio_channels" nullable:"true" doc:"Channels the transcode encodes; null when the reporting node did not know" example:"6"`
	TargetBitrateKbps        *int    `json:"target_bitrate_kbps" nullable:"true" doc:"null when not transcoding" example:"8000"`
	TranscodeHWAccel         string  `json:"transcode_hw_accel" doc:"Confirmed transcode executor; empty when not transcoding" example:""`
	ToneMapMode              string  `json:"tone_map_mode" doc:"Confirmed tone-map executor; empty when none" example:""`
	SourceContainer          string  `json:"source_container" doc:"Empty when unknown" example:"mkv"`
	SourceBitrateKbps        *int    `json:"source_bitrate_kbps" nullable:"true" doc:"null when unknown" example:"24000"`
	SourceVideoCodec         string  `json:"source_video_codec" doc:"Empty when unknown" example:"hevc"`
	SourceVideoResolution    string  `json:"source_video_resolution" doc:"Empty when unknown" example:"2160p"`
	SourceAudioCodec         string  `json:"source_audio_codec" doc:"Empty when unknown" example:"truehd"`
	SourceAudioChannels      *int    `json:"source_audio_channels" nullable:"true" doc:"null when unknown" example:"8"`
	SourceAudioLanguage      string  `json:"source_audio_language" doc:"Language of the source audio track as the file tags it (BCP 47; older scans may carry an ISO 639-2 code or the raw tag); empty when unknown" example:"en"`
	SourceAudioTitle         string  `json:"source_audio_title" doc:"Empty when unknown" example:""`
	SourceAudioLayout        string  `json:"source_audio_layout" doc:"Empty when unknown" example:"7.1"`
	RequestedVideoCodec      string  `json:"requested_video_codec" doc:"Empty when the client did not ask for one" example:""`
	RequestedVideoResolution string  `json:"requested_video_resolution" doc:"Empty when the client did not ask for one" example:""`
	VideoDecision            string  `json:"video_decision" doc:"Empty when unknown" example:"copy"`
	AudioDecision            string  `json:"audio_decision" doc:"Empty when unknown" example:"copy"`
	EffectivePlayMethod      string  `json:"effective_play_method" doc:"Bucketed method: direct, remux, direct_stream or transcode; empty when unknown" example:"direct"`
	IsJellyfinClient         bool    `json:"is_jellyfin_client" example:"false"`
	RoutingWorkload          string  `json:"routing_workload" doc:"Empty when routing is unresolved" example:""`
	RoutingExecution         string  `json:"routing_execution" doc:"Empty when routing is unresolved" example:""`
	RoutingExecutionNodeID   *ID     `json:"routing_execution_node_id" nullable:"true" doc:"null when routing is unresolved" example:"3"`
	RoutingExecutionNodeName string  `json:"routing_execution_node_name" doc:"Empty when routing is unresolved" example:""`
	RoutingEgress            string  `json:"routing_egress" doc:"Empty when routing is unresolved" example:""`
	RoutingEgressNodeID      *ID     `json:"routing_egress_node_id" nullable:"true" doc:"null when routing is unresolved" example:"3"`
	RoutingEgressNodeName    string  `json:"routing_egress_node_name" doc:"Empty when routing is unresolved" example:""`
}

// PlaybackSessionCollection is the listHouseholdSessions envelope: the
// account's live sessions, bounded by the account's stream limit, so it is
// not paginated.
type PlaybackSessionCollection struct {
	Collection[PlaybackSession]
}

// PlaybackSessionCollectionOutput is the listHouseholdSessions response.
type PlaybackSessionCollectionOutput struct {
	Body PlaybackSessionCollection
}

// listHouseholdSessions runs the same authorization and read as v1 GET
// /profiles/household/sessions.
func (reg *Registry) listHouseholdSessions(ctx context.Context, _ *struct{}) (*PlaybackSessionCollectionOutput, error) {
	if reg.deps.Profiles == nil {
		return nil, unavailable("profile")
	}
	claims := claimsFrom(ctx)
	if claims == nil {
		return nil, NewProblem(TypeAuthenticationRequired, "Authentication is required.")
	}
	q := handlers.HouseholdSessionsQuery{
		UserID:          claims.UserID,
		ActiveProfileID: profileFrom(ctx),
		VerifyProfile:   verifyHouseholdProfile(ctx),
	}
	// Another app the person allowed sees only the streams its own login
	// session started: the others belong to the person's devices.
	reaches, p := reg.sessionReachesOtherDevices(ctx)
	if p != nil {
		return nil, p
	}
	if !reaches {
		q.OnlyLoginSessionID = claims.SessionID
	}
	rows, err := reg.deps.Profiles.ListHouseholdSessions(ctx, q)
	if err != nil {
		return nil, profileProblem(err)
	}
	items := make([]PlaybackSession, 0, len(rows))
	for _, row := range rows {
		items = append(items, playbackSessionOf(row))
	}
	return &PlaybackSessionCollectionOutput{Body: PlaybackSessionCollection{Collection: NewCollection(items)}}, nil
}

// optionalID renders an internal string key as an ID, or nil when it is empty.
func optionalID(v string) *ID {
	if v == "" {
		return nil
	}
	id := ID(v)
	return &id
}

func playbackSessionOf(v handlers.PlaybackSessionView) PlaybackSession {
	return PlaybackSession{
		ID: ID(v.SessionID), UserID: IDFromInt(int64(v.UserID)), Username: v.Username,
		ProfileID: optionalID(v.ProfileID), ProfileName: v.ProfileName,
		MediaFileID: IDFromInt(int64(v.MediaFileID)), RequestedMediaFileID: IDFromInt(int64(v.RequestedMediaFileID)),
		MediaItemID: v.MediaItemID, MediaTitle: v.MediaTitle, MediaType: v.MediaType,
		SeriesTitle: v.SeriesTitle, SeasonNumber: v.SeasonNumber, EpisodeNumber: v.EpisodeNumber,
		PosterURL: v.PosterURL, PlayMethod: v.PlayMethod, ReportingNode: v.ReportingNode, NodeDisplayName: v.NodeDisplayName,
		FileDuration: v.MeasuredDuration(), StartedAt: NewInstant(v.StartedAt), UpdatedAt: NewInstant(v.UpdatedAt),
		PositionSeconds: v.PositionSeconds, IsPaused: v.IsPaused, HasPlaybackControl: v.HasPlaybackControl,
		ClientIP: v.ClientIP, ClientName: v.ClientName, ClientVersion: v.ClientVersion, ClientBuild: v.ClientBuild,
		ClientChannel: v.ClientChannel, ClientLabel: v.ClientLabel, ClientLabelFull: v.ClientLabelFull, ClientUserAgent: v.ClientUserAgent,
		AudioTrackIndex: v.AudioTrackIndex, TranscodeAudio: v.TranscodeAudio, StreamBitrateKbps: v.StreamBitrateKbps,
		TargetResolution: v.TargetResolution, TargetVideoCodec: v.TargetVideoCodec, TargetAudioCodec: v.TargetAudioCodec,
		TargetAudioChannels: v.TargetAudioChannels, TargetBitrateKbps: v.TargetBitrateKbps,
		TranscodeHWAccel: v.TranscodeHWAccel, ToneMapMode: v.ToneMapMode,
		SourceContainer: v.SourceContainer, SourceBitrateKbps: v.SourceBitrateKbps, SourceVideoCodec: v.SourceVideoCodec,
		SourceVideoResolution: v.SourceVideoResolution, SourceAudioCodec: v.SourceAudioCodec, SourceAudioChannels: v.SourceAudioChannels,
		SourceAudioLanguage: v.SourceAudioLanguage, SourceAudioTitle: v.SourceAudioTitle, SourceAudioLayout: v.SourceAudioLayout,
		RequestedVideoCodec: v.RequestedVideoCodec, RequestedVideoResolution: v.RequestedVideoResolution,
		VideoDecision: v.VideoDecision, AudioDecision: v.AudioDecision, EffectivePlayMethod: nativeEffectivePlayMethod(v.EffectivePlayMethod),
		IsJellyfinClient: v.IsJellyfinClient,
		RoutingWorkload:  v.RoutingWorkload, RoutingExecution: v.RoutingExecution, RoutingExecutionNodeID: idOfIntPtr(v.RoutingExecutionNodeID),
		RoutingExecutionNodeName: v.RoutingExecutionNodeName, RoutingEgress: v.RoutingEgress, RoutingEgressNodeID: idOfIntPtr(v.RoutingEgressNodeID),
		RoutingEgressNodeName: v.RoutingEgressNodeName,
	}
}

func idOfIntPtr(v *int) *ID {
	if v == nil {
		return nil
	}
	id := IDFromInt(int64(*v))
	return &id
}

// ProfilePINCheck is the verifyProfilePIN body.
type ProfilePINCheck struct {
	PIN string `json:"pin" minLength:"1" maxLength:"72" doc:"The PIN to check" example:"1234"`
}

// ProfilePINCheckInput is the verifyProfilePIN request.
type ProfilePINCheckInput struct {
	ID   ID `path:"id" doc:"The profile whose PIN is checked" example:"1"`
	Body ProfilePINCheck
}

// ProfileVerification is the verifyProfilePIN response. A wrong PIN is not
// an error: valid is false and no token is issued.
type ProfileVerification struct {
	Valid        bool            `json:"valid" doc:"Whether the PIN matched" example:"true"`
	ProfileToken string          `json:"profile_token,omitempty" doc:"Send as X-Profile-Token with X-Profile-Id to act as the unlocked profile; bound to this login session and the profile's current PIN, so it stops being accepted when the session ends or the profile's PIN changes. Absent when the PIN did not match" example:"pvt_5f3a9c1e7b2d4e8fa0c6"`
	ExpiresAt    NullableInstant `json:"expires_at" doc:"When the token stops being accepted; null when no token was issued or it does not expire" example:"2026-01-02T15:04:05.000Z"`
}

// ProfileVerificationOutput is the verifyProfilePIN response.
type ProfileVerificationOutput struct {
	Body ProfileVerification
}

// verifyProfilePIN runs the same check and mint as v1 POST
// /profiles/{id}/verify-pin. The token semantics are v1's: bound to the
// caller's login session and the profile's PIN revision (see
// docs/architecture/profile-verification-tokens.md).
func (reg *Registry) verifyProfilePIN(ctx context.Context, in *ProfilePINCheckInput) (*ProfileVerificationOutput, error) {
	if reg.deps.Profiles == nil {
		return nil, unavailable("profile")
	}
	claims := claimsFrom(ctx)
	if claims == nil {
		return nil, NewProblem(TypeAuthenticationRequired, "Authentication is required.")
	}
	if p := pinTooLongProblem(in.Body.PIN); p != nil {
		return nil, p
	}
	result, err := reg.deps.Profiles.VerifyPIN(ctx, handlers.ProfileVerifyPINCommand{
		UserID: claims.UserID, SessionID: claims.SessionID, ProfileID: string(in.ID), PIN: in.Body.PIN,
		GrantedApp: claims.IsGrantedApp(), GrantedAppKeyID: claims.GrantedAppKeyID,
	})
	if err != nil {
		return nil, profileProblem(err)
	}
	out := ProfileVerification{Valid: result.Valid, ProfileToken: result.ProfileToken}
	if !result.ExpiresAt.IsZero() {
		out.ExpiresAt = NullableInstant{Valid: true, Time: NewInstant(result.ExpiresAt)}
	}
	return &ProfileVerificationOutput{Body: out}, nil
}

// pinTooLongProblem refuses a PIN past bcrypt's byte limit; the schema's
// maxLength counts characters.
func pinTooLongProblem(pin string) *Problem {
	if len(pin) <= maxPINBytes {
		return nil
	}
	return NewProblem(TypeValidationFailed, "The request did not pass validation; see errors.").
		WithErrors(ProblemError{Location: locationPIN, Code: codeOutOfRange, Detail: detailPINTooLong})
}

// ProfileAvatarForm is the uploadProfileAvatar multipart form.
type ProfileAvatarForm struct {
	Avatar       huma.FormFile `form:"avatar" contentType:"image/jpeg,image/png,image/webp" required:"true" doc:"The image; resized server-side to the avatar variants"`
	SourceSHA256 string        `form:"source_sha256" required:"false" pattern:"^[0-9a-f]{64}$" doc:"SHA-256 of the picture's file as it was first uploaded, on this server or another, as 64 lower-case hexadecimal characters. A device copying a profile's picture from another server sends it so both servers name the picture by the same hash. Without it the server stores the hash of the bytes it received"`
}

// ProfileAvatarUploadInput is the uploadProfileAvatar request.
type ProfileAvatarUploadInput struct {
	ID      ID `path:"id" doc:"The profile" example:"1"`
	RawBody huma.MultipartFormFiles[ProfileAvatarForm]
}

// uploadProfileAvatar runs the same store, resize and profile write as v1
// PUT /profiles/{id}/avatar. The framework has already parsed the form and
// refused a part outside the declared image types (422 at avatar); the
// service re-checks the type and the 10 MiB file limit.
func (reg *Registry) uploadProfileAvatar(ctx context.Context, in *ProfileAvatarUploadInput) (*ProfileOutput, error) {
	if reg.deps.Profiles == nil {
		return nil, unavailable("profile")
	}
	claims := claimsFrom(ctx)
	if claims == nil {
		return nil, NewProblem(TypeAuthenticationRequired, "Authentication is required.")
	}
	return reg.putProfileAvatar(ctx, handlers.ProfileAvatarUpload{
		UserID:          claims.UserID,
		ProfileID:       string(in.ID),
		ActiveProfileID: profileFrom(ctx),
		VerifyProfile:   verifyHouseholdProfile(ctx),
	}, in.RawBody.Data())
}

// putProfileAvatar stores form's avatar as up (the account, profile and
// caller) describes and answers the profile; uploadProfileAvatar and
// uploadAdminUserProfileAvatar share it.
func (reg *Registry) putProfileAvatar(ctx context.Context, up handlers.ProfileAvatarUpload, form *ProfileAvatarForm) (*ProfileOutput, error) {
	if form == nil || !form.Avatar.IsSet || form.Avatar.File == nil {
		return nil, NewProblem(TypeValidationFailed, "The request did not pass validation; see errors.").
			WithErrors(ProblemError{Location: locationAvatarPart, Code: codeRequired, Detail: "The avatar part is required."})
	}
	defer func() { _ = form.Avatar.Close() }()
	up.SourceSHA256 = form.SourceSHA256
	up.ContentType, up.File = form.Avatar.ContentType, form.Avatar.File
	view, err := reg.deps.Profiles.UploadAvatar(ctx, up)
	if err != nil {
		return nil, avatarProblem(err)
	}
	profile, p := profileOf(view)
	if p != nil {
		return nil, p
	}
	return &ProfileOutput{Body: profile}, nil
}

// locationAvatarPart names the multipart part in a validation problem.
const locationAvatarPart = locationBody + ".avatar"

// avatarProblem maps the v1 upload decisions: an unsupported or undecodable
// image is a validation failure at the part, the file limit is the
// payload-too-large problem naming it, a missing upload store is the
// service's own 503.
func avatarProblem(err error) *Problem {
	var apiErr *handlers.APIError
	if !errors.As(err, &apiErr) {
		return serviceProblem(err)
	}
	switch apiErr.Status {
	case http.StatusBadRequest:
		return NewProblem(TypeValidationFailed, "The request did not pass validation; see errors.").
			WithErrors(ProblemError{Location: locationAvatarPart, Code: codeInvalid, Detail: apiErr.Message})
	case http.StatusForbidden:
		// The household check: the same problem types updateProfile answers.
		return profileProblem(err)
	case http.StatusRequestEntityTooLarge:
		return NewProblem(TypePayloadTooLarge, fmt.Sprintf("The avatar exceeds the %d-byte limit.", maxAvatarBytes))
	case http.StatusServiceUnavailable:
		// A busy avatar lock tells the caller when to retry; a missing upload
		// store has no such hint.
		if apiErr.RetryAfter > 0 {
			return serviceProblem(err)
		}
		return unavailable("avatar upload")
	}
	return serviceProblem(err)
}

// deleteProfileAvatar runs the same clear as v1 DELETE /profiles/{id}/avatar
// and answers 204 rather than the profile (a plain removal).
func (reg *Registry) deleteProfileAvatar(ctx context.Context, in *ProfileIDInput) (*struct{}, error) {
	if reg.deps.Profiles == nil {
		return nil, unavailable("profile")
	}
	claims := claimsFrom(ctx)
	if claims == nil {
		return nil, NewProblem(TypeAuthenticationRequired, "Authentication is required.")
	}
	if _, err := reg.deps.Profiles.DeleteAvatar(ctx, handlers.ProfileAvatarDeleteCommand{
		UserID:          claims.UserID,
		ProfileID:       string(in.ID),
		ActiveProfileID: profileFrom(ctx),
		VerifyProfile:   verifyHouseholdProfile(ctx),
	}); err != nil {
		return nil, profileProblem(err)
	}
	return nil, nil
}

// listProfiles answers from the same household read v1 GET /profiles uses.
func (reg *Registry) listProfiles(ctx context.Context, _ *struct{}) (*ProfileCollectionOutput, error) {
	if reg.deps.Profiles == nil {
		return nil, unavailable("profile")
	}
	claims := claimsFrom(ctx)
	if claims == nil {
		return nil, NewProblem(TypeAuthenticationRequired, "Authentication is required.")
	}
	view, err := reg.deps.Profiles.ListProfiles(ctx, claims.UserID)
	if err != nil {
		return nil, serviceProblem(err)
	}
	items := make([]Profile, 0, len(view.Profiles))
	for _, v := range view.Profiles {
		// A remote-playback handoff sees only the profile it is bound to.
		if claims.IsRemotePlayback() && v.ID != claims.ProfileID {
			continue
		}
		// So does a profile-bound API key.
		if claims.APIKeyProfileID != "" && v.ID != claims.APIKeyProfileID {
			continue
		}
		profile, p := profileOf(v)
		if p != nil {
			return nil, p
		}
		profile.RequestsAllowed = profile.RequestsAllowed && reg.memberPermitted(ctx, "listProfiles items[].requests_allowed")
		items = append(items, profile)
	}
	var maxProfiles *int
	// The handoff list is filtered to one profile, so its length says nothing
	// about room left in the household.
	if view.MaxProfiles >= 1 && !claims.IsRemotePlayback() && claims.APIKeyProfileID == "" {
		maxProfiles = &view.MaxProfiles
	}
	return &ProfileCollectionOutput{Body: ProfileCollection{
		Collection:                  NewCollection(items),
		AvatarUploadEnabled:         view.AvatarUploadEnabled,
		MaxAdvisoryAgeSupported:     true,
		RequireAdvisoryAgeSupported: true,
		RequestsAllowedSupported:    true,
		ExcludedTagsSupported:       true,
		FarmAvatarsSupported:        true,
		MaxProfiles:                 maxProfiles,
	}}, nil
}

// createProfile runs the same authorization and write path as v1 POST
// /profiles; the household-manager check verifies a PIN-locked primary
// profile as updateProfile does.
func (reg *Registry) createProfile(ctx context.Context, in *ProfileCreateInput) (*ProfileCreatedOutput, error) {
	if reg.deps.Profiles == nil {
		return nil, unavailable("profile")
	}
	claims := claimsFrom(ctx)
	if claims == nil {
		return nil, NewProblem(TypeAuthenticationRequired, "Authentication is required.")
	}
	req, p := reg.profileCreateRequest(ctx, in.RawBody, in.Body)
	if p != nil {
		return nil, p
	}
	view, err := reg.deps.Profiles.CreateProfile(ctx, handlers.ProfileCreateCommand{
		UserID:          claims.UserID,
		ActiveProfileID: profileFrom(ctx),
		Request:         req,
		VerifyProfile:   verifyHouseholdProfile(ctx),
	})
	if err != nil {
		return nil, profileProblem(err)
	}
	profile, p := profileOf(view)
	if p != nil {
		return nil, p
	}
	return &ProfileCreatedOutput{Location: Prefix + "/profiles/" + string(profile.ID), Body: profile}, nil
}

// profileCreateRequest validates a createProfile body and lowers it onto the
// service request; createProfile and createAdminUserProfile share it.
func (reg *Registry) profileCreateRequest(ctx context.Context, raw []byte, body ProfileCreate) (handlers.ProfileCreateRequest, *Problem) {
	if p := rejectNonNullableNulls(raw, nil); p != nil {
		return handlers.ProfileCreateRequest{}, p
	}
	req, p := body.toRequest()
	if p != nil {
		return req, p
	}
	if len(req.AllowedLibraryIDs) > 0 {
		if p := reg.rejectUnknownLibraries(ctx, &req.AllowedLibraryIDs, locationAllowedLibraryIDs); p != nil {
			return req, p
		}
	}
	return req, nil
}

// Keep subtitle fields optional so an empty choice can override a default.
func (c ProfileCreate) toRequest() (handlers.ProfileCreateRequest, *Problem) {
	if c.PIN != nil {
		if p := validatePIN(Patch[string]{Present: true, Value: *c.PIN}); p != nil {
			return handlers.ProfileCreateRequest{}, p
		}
	}
	str := func(p *string) string {
		if p == nil {
			return ""
		}
		return *p
	}
	flag := func(p *bool) bool { return p != nil && *p }
	number := func(p *int) int {
		if p == nil {
			return 0
		}
		return *p
	}
	req := handlers.ProfileCreateRequest{
		Name:                       c.Name,
		Avatar:                     str(c.Avatar),
		PIN:                        str(c.PIN),
		IsChild:                    flag(c.IsChild),
		MaxContentRating:           str(c.MaxContentRating),
		MaxAdvisoryAge:             number(c.MaxAdvisoryAge),
		RequireAdvisoryAge:         flag(c.RequireAdvisoryAge),
		RequestsBlocked:            c.RequestsAllowed != nil && !*c.RequestsAllowed,
		ExcludedTags:               c.ExcludedTags,
		QualityPreference:          str(c.QualityPreference),
		Language:                   str(c.Language),
		PreferredMetadataLanguage:  str(c.PreferredMetadataLanguage),
		SubtitleLanguage:           c.SubtitleLanguage,
		SubtitleMode:               c.SubtitleMode,
		AutoSkipIntro:              flag(c.AutoSkipIntro),
		AutoSkipCredits:            flag(c.AutoSkipCredits),
		AutoSkipRecap:              flag(c.AutoSkipRecap),
		AutoPlayNextPreview:        flag(c.AutoPlayNextPreview),
		ShowForcedSubtitles:        c.ShowForcedSubtitles,
		LibraryRestrictionsEnabled: flag(c.LibraryRestrictionsEnabled),
		MaxPlaybackQuality:         str(c.MaxPlaybackQuality),
	}
	if c.AllowedLibraryIDs != nil {
		ids, p := libraryIDsOf(*c.AllowedLibraryIDs)
		if p != nil {
			return req, p
		}
		req.AllowedLibraryIDs = ids
	}
	return req, nil
}

// updateProfile runs the same authorization and write path as v1 PUT
// /profiles/{id}; the household-manager check is scopeVerifier.
func (reg *Registry) updateProfile(ctx context.Context, in *ProfileUpdateInput) (*ProfileOutput, error) {
	if reg.deps.Profiles == nil {
		return nil, unavailable("profile")
	}
	claims := claimsFrom(ctx)
	if claims == nil {
		return nil, NewProblem(TypeAuthenticationRequired, "Authentication is required.")
	}
	req, p := reg.profileUpdateRequest(ctx, in.RawBody, in.Body)
	if p != nil {
		return nil, p
	}
	view, err := reg.deps.Profiles.UpdateProfile(ctx, handlers.ProfileUpdateCommand{
		UserID:          claims.UserID,
		ProfileID:       string(in.ID),
		ActiveProfileID: profileFrom(ctx),
		Request:         req,
		VerifyProfile:   verifyHouseholdProfile(ctx),
	})
	if err != nil {
		return nil, profileProblem(err)
	}
	profile, p := profileOf(view)
	if p != nil {
		return nil, p
	}
	return &ProfileOutput{Body: profile}, nil
}

// profileUpdateRequest validates an updateProfile body and lowers it onto the
// service request; updateProfile and updateAdminUserProfile share it.
func (reg *Registry) profileUpdateRequest(ctx context.Context, raw []byte, body ProfileUpdate) (handlers.ProfileUpdateRequest, *Problem) {
	if p := rejectNonNullableNulls(raw, profileUpdateNullable); p != nil {
		return handlers.ProfileUpdateRequest{}, p
	}
	req, p := body.toRequest()
	if p != nil {
		return req, p
	}
	if p := reg.rejectUnknownLibraries(ctx, req.AllowedLibraryIDs, locationAllowedLibraryIDs); p != nil {
		return req, p
	}
	return req, nil
}

// rejectUnknownLibraries refuses a library list naming a library that does not
// exist, reporting it at location. A profile allowlist's row-by-row insert
// would otherwise hit the library foreign key (a 500) on Postgres; the
// database silently drops an unknown id from account, access group and
// invitation lists, so the client hears about it here. A nil or empty list
// has nothing to check.
func (reg *Registry) rejectUnknownLibraries(ctx context.Context, ids *[]int, location string) *Problem {
	if ids == nil || len(*ids) == 0 {
		return nil
	}
	if reg.deps.Libraries == nil {
		return unavailable("library")
	}
	existing, err := reg.deps.Libraries.ExistingIDs(ctx, *ids)
	if err != nil {
		return serviceProblem(err)
	}
	known := make(map[int]bool, len(existing))
	for _, id := range existing {
		known[id] = true
	}
	for _, id := range *ids {
		if !known[id] {
			return NewProblem(TypeValidationFailed, "The request did not pass validation; see errors.").
				WithErrors(ProblemError{Location: location, Code: codeInvalid, Detail: "unknown library identifier: " + strconv.Itoa(id)})
		}
	}
	return nil
}

// profileProblem maps the v1 decision onto problem types: a rejected member
// is a validation failure naming it, a household-permission failure keeps
// the profile_verification_required type clients branch on.
func profileProblem(err error) *Problem {
	apiErr, ok := err.(*handlers.APIError) //nolint:errorlint // UpdateProfile returns the value directly
	if !ok {
		return serviceProblem(err)
	}
	switch {
	case apiErr.Field != "":
		return NewProblem(TypeValidationFailed, "The request did not pass validation; see errors.").
			WithErrors(ProblemError{Location: "body." + apiErr.Field, Code: codeInvalid, Detail: apiErr.Message})
	case apiErr.Status == http.StatusBadRequest:
		return NewProblem(TypeValidationFailed, "The request did not pass validation; see errors.").
			WithErrors(ProblemError{Location: locationBody, Code: codeInvalid, Detail: apiErr.Message})
	case apiErr.Status == http.StatusForbidden && apiErr.Code == codeProfileManagement:
		return NewProblem(TypeProfileVerificationRequired, apiErr.Message)
	}
	return serviceProblem(err)
}

// maxPINBytes is bcrypt's input limit; a longer PIN fails to hash.
const (
	maxPINBytes      = 72
	detailPINTooLong = "PIN must be at most 72 bytes"
)

// validatePIN rejects a present, non-null PIN that would otherwise be lowered
// to the "" clearing sentinel (only null clears) or overflow bcrypt. The
// schema's minLength/maxLength count runes, so the byte bound is enforced
// here.
func validatePIN(p Patch[string]) *Problem {
	if !p.Present || p.Null {
		return nil
	}
	var detail string
	switch {
	case p.Value == "":
		detail = "PIN must not be empty"
	case len(p.Value) > maxPINBytes:
		detail = detailPINTooLong
	default:
		return nil
	}
	return NewProblem(TypeValidationFailed, "The request did not pass validation; see errors.").
		WithErrors(ProblemError{Location: locationPIN, Code: codeOutOfRange, Detail: detail})
}

// toRequest lowers the presence-aware body onto the v1 request, where "" is
// the clearing value the store already understands.
func (u ProfileUpdate) toRequest() (handlers.ProfileUpdateRequest, *Problem) {
	if p := validatePIN(u.PIN); p != nil {
		return handlers.ProfileUpdateRequest{}, p
	}
	clear := func(p Patch[string]) *string {
		if !p.Present {
			return nil
		}
		return ptr(p.Value) // Null leaves the zero value: the v1 clearing form
	}
	req := handlers.ProfileUpdateRequest{
		Name:                       u.Name,
		Avatar:                     clear(u.Avatar),
		PIN:                        clear(u.PIN),
		IsChild:                    u.IsChild,
		MaxContentRating:           clear(u.MaxContentRating),
		MaxAdvisoryAge:             advisoryAgePatch(u.MaxAdvisoryAge),
		RequireAdvisoryAge:         u.RequireAdvisoryAge,
		RequestsBlocked:            negate(u.RequestsAllowed),
		ExcludedTags:               u.ExcludedTags,
		QualityPreference:          u.QualityPreference,
		Language:                   clear(u.Language),
		PreferredMetadataLanguage:  clear(u.PreferredMetadataLanguage),
		SubtitleLanguage:           clear(u.SubtitleLanguage),
		SubtitleMode:               u.SubtitleMode,
		AutoSkipIntro:              u.AutoSkipIntro,
		AutoSkipCredits:            u.AutoSkipCredits,
		AutoSkipRecap:              u.AutoSkipRecap,
		AutoPlayNextPreview:        u.AutoPlayNextPreview,
		ShowForcedSubtitles:        u.ShowForcedSubtitles,
		LibraryRestrictionsEnabled: u.LibraryRestrictionsEnabled,
		MaxPlaybackQuality:         clear(u.MaxPlaybackQuality),
	}
	if u.AllowedLibraryIDs != nil {
		ids, p := libraryIDsOf(*u.AllowedLibraryIDs)
		if p != nil {
			return req, p
		}
		req.AllowedLibraryIDs = &ids
	}
	return req, nil
}

// negate lowers requests_allowed onto the stored block: nil stays nil (leave
// it untouched), and a value flips.
func negate(b *bool) *bool {
	if b == nil {
		return nil
	}
	v := !*b
	return &v
}

// advisoryAgePatch lowers the advisory-age member onto the v1 request, where
// nil leaves the limit unchanged and 0 clears it.
func advisoryAgePatch(p Patch[int]) *int {
	if !p.Present {
		return nil
	}
	return ptr(p.Value) // Null leaves 0: the clearing form
}

// advisoryAgeOf renders a stored advisory-age limit, 0 meaning none.
func advisoryAgeOf(age int) *int {
	if age <= 0 {
		return nil
	}
	return &age
}

// libraryIDsOf lowers an allowlist onto store identifiers. The store
// replaces the allowlist row by row under a (user, profile, library) primary
// key, so a repeated identifier is the client's error, not a 500.
func libraryIDsOf(raw []ID) ([]int, *Problem) {
	ids := make([]int, 0, len(raw))
	seen := make(map[int]bool, len(raw))
	for _, id := range raw {
		n, err := intOfID(id)
		if err != nil || n <= 0 {
			return nil, NewProblem(TypeValidationFailed, "The request did not pass validation; see errors.").
				WithErrors(ProblemError{Location: locationAllowedLibraryIDs, Code: codeInvalid, Detail: "expected library identifiers"})
		}
		if seen[n] {
			return nil, NewProblem(TypeValidationFailed, "The request did not pass validation; see errors.").
				WithErrors(ProblemError{Location: locationAllowedLibraryIDs, Code: codeInvalid, Detail: "duplicate library identifier"})
		}
		seen[n] = true
		ids = append(ids, n)
	}
	return ids, nil
}

// syncIDOf is a profile's sync_id on the wire: null for a profile in no set.
func syncIDOf(id string) *string {
	if id == "" {
		return nil
	}
	return &id
}

func profileOf(v handlers.ProfileView) (Profile, *Problem) {
	created, p := storeInstant(v.CreatedAt)
	if p != nil {
		return Profile{}, p
	}
	updated, p := storeInstant(v.UpdatedAt)
	if p != nil {
		return Profile{}, p
	}
	return Profile{
		ID:                         ID(v.ID),
		SyncID:                     syncIDOf(v.SyncID),
		Name:                       v.Name,
		ProfileAvatar:              profileAvatarOf(v.Avatar, v.AvatarURL, v.AvatarSource),
		HasPIN:                     v.HasPIN,
		IsChild:                    v.IsChild,
		IsPrimary:                  v.IsPrimary,
		MaxContentRating:           v.MaxContentRating,
		MaxAdvisoryAge:             advisoryAgeOf(v.MaxAdvisoryAge),
		RequireAdvisoryAge:         v.RequireAdvisoryAge,
		RequestsAllowed:            !v.RequestsBlocked,
		ExcludedTags:               NonNil(v.ExcludedTags),
		QualityPreference:          v.QualityPreference,
		Language:                   v.Language,
		PreferredMetadataLanguage:  v.PreferredMetadataLanguage,
		SubtitleLanguage:           v.SubtitleLanguage,
		SubtitleMode:               v.SubtitleMode,
		AutoSkipIntro:              v.AutoSkipIntro,
		AutoSkipCredits:            v.AutoSkipCredits,
		AutoSkipRecap:              v.AutoSkipRecap,
		AutoPlayNextPreview:        v.AutoPlayNextPreview,
		ShowForcedSubtitles:        v.ShowForcedSubtitles,
		LibraryRestrictionsEnabled: v.LibraryRestrictionsEnabled,
		AllowedLibraryIDs:          NonNil(idsOfInts(v.AllowedLibraryIDs)),
		MaxPlaybackQuality:         v.MaxPlaybackQuality,
		CreatedAt:                  created,
		UpdatedAt:                  updated,
	}, nil
}
