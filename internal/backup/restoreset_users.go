package backup

import (
	"context"
	"crypto/rand"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"slices"
	"strconv"
	"strings"
	"sync"
	"unicode/utf8"

	"github.com/jackc/pgx/v5"
	"golang.org/x/crypto/bcrypt"

	"github.com/Silo-Server/silo-server/internal/access"
	"github.com/Silo-Server/silo-server/internal/auth/passwordhash"
	"github.com/Silo-Server/silo-server/internal/backup/userdata"
	"github.com/Silo-Server/silo-server/internal/historyimport"
	"github.com/Silo-Server/silo-server/internal/models"
	"github.com/Silo-Server/silo-server/internal/playback"
	"github.com/Silo-Server/silo-server/internal/tv"
)

// UserDocument is users/<account id>.json: one account, its profiles with
// their chosen data, and the items that data references.
type UserDocument struct {
	Account  AccountEntry   `json:"account"`
	Profiles []ProfileEntry `json:"profiles"`
	// Items describe every content id the profiles' data references, with
	// provider ids, so another server can match what its catalog lacks.
	Items []ItemRef `json:"items"`
	// lockedCredentials counts the password and PIN hashes the reader
	// replaced (lockCredentials); a restore reports them.
	lockedCredentials int
}

// AccountEntry is one users row: identity, login, and every policy override
// the access resolver reads. The owner and break-glass flags are not
// carried: a restore never sets them.
type AccountEntry struct {
	ID                        int      `json:"id"`
	Username                  string   `json:"username"`
	Email                     string   `json:"email"`
	PasswordHash              string   `json:"password_hash"`
	LocalPasswordLoginEnabled bool     `json:"local_password_login_enabled"`
	PasswordChangeRequired    bool     `json:"password_change_required"`
	Enabled                   bool     `json:"enabled"`
	Role                      string   `json:"role"`
	Permissions               []string `json:"permissions"`
	// Policy holds the account's overrides; a null field inherits.
	Policy AccountPolicy `json:"policy"`
	// Group is the account's access group in the backup, nil when it had
	// none.
	Group *GroupEntry `json:"group"`
	// Effective is the account's resolved policy in the backup, against its
	// group, with the backup's library ids.
	Effective EffectivePolicy `json:"effective_policy"`
	// ReservedLiveStreams is the account's own; a backup made before it has none.
	ReservedLiveStreams int `json:"reserved_live_streams,omitempty"`
	// LiveStreamPriority is the account's own; a backup made before it has none.
	LiveStreamPriority *int `json:"live_stream_priority,omitempty"`
	// LiveTVTargets holds "all" or the digests of the targets granted
	// through the group and account. Empty means none. Only a legacy
	// document can omit the field, when every account had access.
	LiveTVTargets []string `json:"live_tv_targets,omitzero"`
}

// AccountPolicy is an account's policy overrides. LibraryIDs null inherits
// and an empty list grants no library.
type AccountPolicy struct {
	LibraryIDs             []int   `json:"library_ids"`
	MaxPlaybackQuality     *string `json:"max_playback_quality"`
	MaxStreams             *int    `json:"max_streams"`
	ConditionalLiveStreams *int    `json:"conditional_live_streams,omitempty"`
	// OldMaxLiveStreams is the one limit a backup made before the two counts
	// has, 0 being unlimited. It is read and never written.
	OldMaxLiveStreams          *int  `json:"max_live_streams,omitempty"`
	MaxTranscodes              *int  `json:"max_transcodes"`
	MaxRemoteStreamBitrateKbps *int  `json:"max_remote_stream_bitrate_kbps"`
	MaxLocalStreamBitrateKbps  *int  `json:"max_local_stream_bitrate_kbps"`
	TranscodeAllowed           *bool `json:"transcode_allowed"`
	AudioTranscodeAllowed      *bool `json:"audio_transcode_allowed"`
	MaxProfiles                *int  `json:"max_profiles"`
	DownloadAllowed            *bool `json:"download_allowed"`
	DownloadTranscodeAllowed   *bool `json:"download_transcode_allowed"`
	RequestsAllowed            *bool `json:"requests_allowed"`
	WatchPartyGuestsAllowed    *bool `json:"watch_party_guests_allowed"`
}

// GroupEntry is an access group's name and policy in the backup.
type GroupEntry struct {
	Name   string      `json:"name"`
	Policy GroupPolicy `json:"policy"`
}

// GroupPolicy is access.GroupPolicy as a restore set carries it.
// LibraryIDs and AllowedPermissions null mean unrestricted.
type GroupPolicy struct {
	LibraryIDs                 []int    `json:"library_ids"`
	MaxPlaybackQuality         string   `json:"max_playback_quality"`
	DownloadAllowed            bool     `json:"download_allowed"`
	DownloadTranscodeAllowed   bool     `json:"download_transcode_allowed"`
	TranscodeAllowed           bool     `json:"transcode_allowed"`
	AudioTranscodeAllowed      bool     `json:"audio_transcode_allowed"`
	MaxStreams                 int      `json:"max_streams"`
	ConditionalLiveStreams     *int     `json:"conditional_live_streams,omitempty"`
	OldMaxLiveStreams          int      `json:"max_live_streams,omitempty"`
	MaxTranscodes              int      `json:"max_transcodes"`
	MaxRemoteStreamBitrateKbps int      `json:"max_remote_stream_bitrate_kbps"`
	MaxLocalStreamBitrateKbps  int      `json:"max_local_stream_bitrate_kbps"`
	MaxProfiles                int      `json:"max_profiles"`
	AllowedPermissions         []string `json:"allowed_permissions"`
	RequestsAllowed            bool     `json:"requests_allowed"`
	// WatchPartyGuestsAllowed is nil in a set older than the setting, whose
	// accounts nothing restricted.
	WatchPartyGuestsAllowed *bool `json:"watch_party_guests_allowed,omitempty"`
}

// EffectivePolicy is access.EffectiveUserPolicy as a restore set carries it.
// LibraryIDs null is unrestricted; 0 caps are unlimited.
type EffectivePolicy struct {
	LibraryIDs                 []int    `json:"library_ids"`
	MaxPlaybackQuality         string   `json:"max_playback_quality"`
	DownloadAllowed            bool     `json:"download_allowed"`
	DownloadTranscodeAllowed   bool     `json:"download_transcode_allowed"`
	TranscodeAllowed           bool     `json:"transcode_allowed"`
	AudioTranscodeAllowed      bool     `json:"audio_transcode_allowed"`
	MaxStreams                 int      `json:"max_streams"`
	ReservedLiveStreams        int      `json:"reserved_live_streams,omitempty"`
	ConditionalLiveStreams     *int     `json:"conditional_live_streams,omitempty"`
	OldMaxLiveStreams          int      `json:"max_live_streams,omitempty"`
	LiveStreamPriority         *int     `json:"live_stream_priority,omitempty"`
	MaxTranscodes              int      `json:"max_transcodes"`
	MaxRemoteStreamBitrateKbps int      `json:"max_remote_stream_bitrate_kbps"`
	MaxLocalStreamBitrateKbps  int      `json:"max_local_stream_bitrate_kbps"`
	MaxProfiles                int      `json:"max_profiles"`
	Permissions                []string `json:"permissions"`
	RequestsAllowed            bool     `json:"requests_allowed"`
	// WatchPartyGuestsAllowed is nil in a set older than the setting, whose
	// accounts nothing restricted.
	WatchPartyGuestsAllowed *bool `json:"watch_party_guests_allowed,omitempty"`
}

// ProfileEntry is one user_profiles row: name, avatar, primary flag, PIN
// hash, and every field the access resolver reads, with the profile's data
// by data type.
type ProfileEntry struct {
	ID                 string `json:"id"`
	Name               string `json:"name"`
	Avatar             string `json:"avatar"`
	IsPrimary          bool   `json:"is_primary"`
	PINHash            string `json:"pin_hash"`
	IsChild            bool   `json:"is_child"`
	MaxContentRating   string `json:"max_content_rating"`
	MaxAdvisoryAge     int    `json:"max_advisory_age"`
	RequireAdvisoryAge bool   `json:"require_advisory_age"`
	RequestsBlocked    bool   `json:"requests_blocked"`
	// ExcludedTags are the custom tags whose titles the profile may not
	// see; absent from a backup taken before custom tags.
	ExcludedTags               []string `json:"excluded_tags,omitempty"`
	LibraryRestrictionsEnabled bool     `json:"library_restrictions_enabled"`
	AllowedLibraryIDs          []int    `json:"allowed_library_ids"`
	MaxPlaybackQuality         string   `json:"max_playback_quality"`
	// Data holds each data type's document by data type id.
	// Data is each type's own document, which the type bounds itself
	// (userdata.DecodeStrict).
	Data map[string]json.RawMessage `json:"data" bound:"-"`
	// validated is each data type's summary, recorded when the reader
	// validated Data, so a preview or restore does not decode the
	// documents again to count their entries or list their items.
	validated map[string]userdata.Summary
}

// ItemRef describes one catalog item a profile's data names.
type ItemRef struct {
	ContentID string `json:"content_id"`
	// Kind is movie, series, episode, or the item's own type; empty when
	// the item was not in the catalog when the backup was taken.
	Kind   string     `json:"kind"`
	Title  string     `json:"title"`
	Year   int        `json:"year"`
	IMDbID string     `json:"imdb_id"`
	TMDBID string     `json:"tmdb_id"`
	TVDBID string     `json:"tvdb_id"`
	Series *SeriesRef `json:"series"`
	// Season and Episode are an episode's numbers in its provider's default order
	// (format version 8 and later), the numbers restore matches by, not the
	// ones a series shown in another order shows.
	Season  int `json:"season"`
	Episode int `json:"episode"`
}

// SeriesRef is an episode's series.
type SeriesRef struct {
	ContentID string `json:"content_id"`
	Title     string `json:"title"`
	Year      int    `json:"year"`
	IMDbID    string `json:"imdb_id"`
	TMDBID    string `json:"tmdb_id"`
	TVDBID    string `json:"tvdb_id"`
}

// label is how reports name an item.
func (r ItemRef) label() string {
	title := strings.TrimSpace(r.Title)
	if r.Series != nil && r.Kind == historyimport.KindEpisode {
		series := strings.TrimSpace(r.Series.Title)
		if series != "" {
			title = fmt.Sprintf("%s S%02dE%02d", series, r.Season, r.Episode)
		}
	}
	if title == "" {
		return r.ContentID
	}
	if r.Year > 0 && r.Kind != "episode" {
		return fmt.Sprintf("%s (%d)", title, r.Year)
	}
	return title
}

const uploadedAvatarPrefix = "upload:"

// avatarBlob is the blob key an uploaded avatar names, or "".
func avatarBlob(avatar string) string {
	key, ok := strings.CutPrefix(avatar, uploadedAvatarPrefix)
	if !ok || !strings.HasPrefix(key, "profile-avatars/") || strings.Contains(key, "://") {
		return ""
	}
	return key
}

// ---- Writing ----

// addUsers writes one document per account, read from the snapshot. An
// account the restore set cannot carry (its document would exceed the
// reader's limit, or reading it failed) is left out and recorded in the
// index's omitted list, which the manifest, the backup list, and the preview
// show; the dump still holds it.
func (b *restoreSetBuild) addUsers(ctx context.Context, tx pgx.Tx, spec sectionSpec) error {
	accounts, err := readBackupAccounts(ctx, tx)
	if err != nil {
		return err
	}
	si := SectionIndex{ID: spec.id, Files: []FileDigest{}, Blobs: []string{}}
	for _, account := range accounts {
		data, blobs, err := exportUserIsolated(ctx, tx, account)
		if err == nil && len(data) > maxUserDocument {
			err = userdata.ErrTooLarge
		}
		if err != nil {
			if ctx.Err() != nil {
				return err
			}
			if errors.Is(err, userdata.ErrTooLarge) {
				// The admin page groups by this text, so it names no size of
				// the account's own.
				b.omit(spec, account, OmittedTooLarge, fmt.Sprintf("Its data is more than the %d bytes a restore set document may hold.", maxUserDocument))
				continue
			}
			slog.WarnContext(ctx, "an account could not be read into the restore set; the dump still holds it",
				"component", "backup", "account_id", account.ID, "error", err)
			b.omitFailed(spec, account, err)
			continue
		}
		name := spec.itemDir + strconv.Itoa(account.ID) + spec.itemExt
		si.Files = append(si.Files, b.addFile(name, data))
		si.Blobs, b.blobs = appendSectionBlobs(spec, si.Blobs, b.blobs, blobs)
		si.Count++
	}
	b.index.Sections = append(b.index.Sections, si)
	return nil
}

// omit records an account the restore set leaves out. Every text field is
// cut to the length the reader accepts (validateOmitted): one long name
// must not make the whole index unreadable.
func (b *restoreSetBuild) omit(spec sectionSpec, account AccountEntry, reason, message string) {
	label := account.Username
	if label == "" {
		label = account.Email
	}
	b.index.Omitted = append(b.index.Omitted, OmittedItem{Section: spec.id, ID: strconv.Itoa(account.ID),
		Label: truncateText(label, maxAccountField), Reason: reason, Message: truncateText(message, maxOmittedText)})
}

// omitFailed records an account whose export failed, with what failed and
// the underlying error as separate fields a client can group by.
func (b *restoreSetBuild) omitFailed(spec sectionSpec, account AccountEntry, err error) {
	b.omit(spec, account, OmittedExportFailed, "Its data could not be read: "+err.Error())
	last := &b.index.Omitted[len(b.index.Omitted)-1]
	last.Cause, last.Error = exportCause(err), truncateText(rootError(err).Error(), maxOmittedText)
}

// maxOmittedText bounds an omitted item's message, cause, and error.
const maxOmittedText = 4096

// exportError is an export step that failed: the part being read (a data
// type, or "profiles" and "items" around them) and its error.
type exportError struct {
	part    string
	profile string
	err     error
}

func (e *exportError) Error() string {
	if e.profile != "" {
		return fmt.Sprintf("profile %s %s: %s", e.profile, e.part, e.err)
	}
	return e.err.Error()
}

func (e *exportError) Unwrap() error { return e.err }

// exportCause names what failed without ids: the part, and the step its
// error names first ("notifications: reading notification preferences").
func exportCause(err error) string {
	failure, ok := errors.AsType[*exportError](err)
	if !ok {
		return "account"
	}
	cause := failure.part
	if step, _, found := strings.Cut(failure.err.Error(), ": "); found && rootError(failure.err).Error() != failure.err.Error() {
		cause += ": " + step
	}
	return truncateText(cause, 256)
}

// rootError is the innermost error err wraps.
func rootError(err error) error {
	for {
		next := errors.Unwrap(err)
		if next == nil {
			return err
		}
		err = next
	}
}

// exportUserIsolated reads one account under a savepoint, so a failing
// query leaves the snapshot transaction usable for the next account.
func exportUserIsolated(ctx context.Context, tx pgx.Tx, account AccountEntry) ([]byte, []blobRef, error) {
	sp, err := tx.Begin(ctx)
	if err != nil {
		return nil, nil, err
	}
	doc, blobs, err := exportUser(ctx, sp, account)
	if err != nil {
		_ = sp.Rollback(ctx)
		return nil, nil, err
	}
	if err := sp.Commit(ctx); err != nil {
		return nil, nil, err
	}
	data, err := json.Marshal(doc)
	if err != nil {
		return nil, nil, err
	}
	// A document the reader would refuse makes the whole set unreadable, so
	// it is checked as the reader checks it and left out here instead.
	written, err := decodeUserDocument(data, restoreSetVersion)
	if err != nil {
		return nil, nil, err
	}
	if _, err := checkUserDocument(written); err != nil {
		return nil, nil, &exportError{part: "document", err: fmt.Errorf("the restore set reader would refuse it: %w", err)}
	}
	return data, blobs, nil
}

func readBackupAccounts(ctx context.Context, tx pgx.Tx) ([]AccountEntry, error) {
	allowances, err := tableExists(ctx, tx, "tv_access_allowances")
	if err != nil {
		return nil, err
	}
	// A snapshot taken before the live stream counts has one limit or none.
	hasLiveLimit, err := columnExists(ctx, tx, "users", "reserved_live_streams")
	if err != nil {
		return nil, err
	}
	liveUser, liveGroup := "0, NULL::integer, NULL::integer", "NULL::integer"
	if hasLiveLimit {
		liveUser = "u.reserved_live_streams, u.conditional_live_streams, u.live_stream_priority"
		liveGroup = "g.conditional_live_streams"
	} else if hadLimit, err := columnExists(ctx, tx, "users", "max_live_streams"); err != nil {
		return nil, err
	} else if hadLimit {
		// 0 was unlimited, as the migration to the two counts reads it.
		liveUser = "0, CASE WHEN u.max_live_streams = 0 THEN -1 ELSE u.max_live_streams END, NULL::integer"
		liveGroup = "CASE WHEN g.max_live_streams = 0 THEN -1 ELSE g.max_live_streams END"
	}
	rows, err := tx.Query(ctx, `
		SELECT u.id, COALESCE(u.username, ''), COALESCE(u.email, ''), COALESCE(u.password_hash, ''), u.local_password_login_enabled,
			u.password_change_required, u.enabled, u.role, u.permissions, u.library_ids, u.max_playback_quality, u.max_streams, `+liveUser+`,
			u.max_transcodes, u.max_remote_stream_bitrate_kbps, u.max_local_stream_bitrate_kbps, u.transcode_allowed,
			u.audio_transcode_allowed, u.max_profiles, u.download_allowed, u.download_transcode_allowed, u.requests_allowed, u.watch_party_guests_allowed,
			g.name, g.library_ids, g.max_playback_quality, g.download_allowed, g.download_transcode_allowed, g.transcode_allowed,
			g.audio_transcode_allowed, g.max_streams, `+liveGroup+`, g.max_transcodes, g.max_remote_stream_bitrate_kbps, g.max_local_stream_bitrate_kbps,
			g.max_profiles, g.allowed_permissions, g.requests_allowed, g.watch_party_guests_allowed, `+tvAccountTargetsSQL(allowances)+`
		FROM users u LEFT JOIN access_groups g ON g.id = u.access_group_id
		ORDER BY u.id`)
	if err != nil {
		return nil, fmt.Errorf("reading accounts: %w", err)
	}
	defer rows.Close()
	var out []AccountEntry
	for rows.Next() {
		var a AccountEntry
		var p AccountPolicy
		var name, quality *string
		var gLibraries []int
		var gPermissions []string
		var gDownload, gDownloadTranscode, gTranscode, gAudio, gRequests, gGuests *bool
		var gStreams, gConditional, gTranscodes, gRemote, gLocal, gProfiles *int
		if err := rows.Scan(&a.ID, &a.Username, &a.Email, &a.PasswordHash, &a.LocalPasswordLoginEnabled, &a.PasswordChangeRequired, &a.Enabled,
			&a.Role, &a.Permissions, &p.LibraryIDs, &p.MaxPlaybackQuality, &p.MaxStreams, &a.ReservedLiveStreams, &p.ConditionalLiveStreams, &a.LiveStreamPriority, &p.MaxTranscodes, &p.MaxRemoteStreamBitrateKbps,
			&p.MaxLocalStreamBitrateKbps, &p.TranscodeAllowed, &p.AudioTranscodeAllowed, &p.MaxProfiles, &p.DownloadAllowed,
			&p.DownloadTranscodeAllowed, &p.RequestsAllowed, &p.WatchPartyGuestsAllowed,
			&name, &gLibraries, &quality, &gDownload, &gDownloadTranscode, &gTranscode, &gAudio, &gStreams, &gConditional, &gTranscodes, &gRemote, &gLocal,
			&gProfiles, &gPermissions, &gRequests, &gGuests, &a.LiveTVTargets); err != nil {
			return nil, err
		}
		if a.Permissions == nil {
			a.Permissions = []string{}
		}
		a.Policy = p
		user := a.user()
		var group *access.GroupPolicy
		if name != nil {
			g := GroupPolicy{LibraryIDs: gLibraries, MaxPlaybackQuality: deref(quality), DownloadAllowed: deref(gDownload),
				DownloadTranscodeAllowed: deref(gDownloadTranscode), TranscodeAllowed: deref(gTranscode), AudioTranscodeAllowed: deref(gAudio),
				MaxStreams: deref(gStreams), ConditionalLiveStreams: gConditional, MaxTranscodes: deref(gTranscodes), MaxRemoteStreamBitrateKbps: deref(gRemote),
				MaxLocalStreamBitrateKbps: deref(gLocal), MaxProfiles: deref(gProfiles), AllowedPermissions: gPermissions, RequestsAllowed: deref(gRequests), WatchPartyGuestsAllowed: gGuests}
			if a.Role != models.RoleAdmin {
				a.Group = &GroupEntry{Name: *name, Policy: g}
				gp := g.access()
				group = &gp
			}
		}
		a.Effective = effectivePolicyOf(access.ApplyGroupPolicy(user, group))
		out = append(out, a)
	}
	return out, rows.Err()
}

func deref[T any](v *T) T {
	var zero T
	if v == nil {
		return zero
	}
	return *v
}

func allowedUnlessSet(v *bool) bool { return v == nil || *v }

// user is the account as the access resolver reads it. Library ids are as
// in the entry; a caller remaps them first when it resolves here.
func (a AccountEntry) user() *models.User {
	p := a.Policy
	return &models.User{ID: a.ID, Role: a.Role, Permissions: a.Permissions, LibraryIDs: p.LibraryIDs, MaxPlaybackQuality: p.MaxPlaybackQuality,
		MaxStreams: p.MaxStreams, ReservedLiveStreams: a.ReservedLiveStreams, ConditionalLiveStreams: p.conditionalLiveStreams(), LiveStreamPriority: liveStreamPriority(a.LiveStreamPriority),
		MaxTranscodes: p.MaxTranscodes, MaxRemoteStreamBitrateKbps: p.MaxRemoteStreamBitrateKbps,
		MaxLocalStreamBitrateKbps: p.MaxLocalStreamBitrateKbps, TranscodeAllowed: p.TranscodeAllowed, AudioTranscodeAllowed: p.AudioTranscodeAllowed,
		MaxProfiles: p.MaxProfiles, DownloadAllowed: p.DownloadAllowed, DownloadTranscodeAllowed: p.DownloadTranscodeAllowed,
		RequestsAllowed: p.RequestsAllowed, WatchPartyGuestsAllowed: p.WatchPartyGuestsAllowed}
}

func (g GroupPolicy) access() access.GroupPolicy {
	return access.GroupPolicy{LibraryIDs: g.LibraryIDs, MaxPlaybackQuality: g.MaxPlaybackQuality, DownloadAllowed: g.DownloadAllowed,
		DownloadTranscodeAllowed: g.DownloadTranscodeAllowed, TranscodeAllowed: g.TranscodeAllowed, AudioTranscodeAllowed: g.AudioTranscodeAllowed,
		MaxStreams: g.MaxStreams, ConditionalLiveStreams: conditionalLiveStreams(g.ConditionalLiveStreams, g.OldMaxLiveStreams), MaxTranscodes: g.MaxTranscodes, MaxRemoteStreamBitrateKbps: g.MaxRemoteStreamBitrateKbps,
		MaxLocalStreamBitrateKbps: g.MaxLocalStreamBitrateKbps, MaxProfiles: g.MaxProfiles, AllowedPermissions: g.AllowedPermissions,
		RequestsAllowed: g.RequestsAllowed, WatchPartyGuestsAllowed: allowedUnlessSet(g.WatchPartyGuestsAllowed)}
}

// conditionalLiveStreams is the conditional count of a backup's policy. One
// without it has the single limit of before, 0 being unlimited, or was made
// before that.
func conditionalLiveStreams(conditional *int, oldLimit int) int {
	switch {
	case conditional != nil:
		return *conditional
	case oldLimit > 0:
		return oldLimit
	}
	return models.UnlimitedLiveStreams
}

func (p AccountPolicy) conditionalLiveStreams() *int {
	if p.ConditionalLiveStreams == nil && p.OldMaxLiveStreams != nil {
		return new(conditionalLiveStreams(nil, *p.OldMaxLiveStreams))
	}
	return p.ConditionalLiveStreams
}

// liveStreamPriority is a backup's priority; one made before it has the default.
func liveStreamPriority(stored *int) int {
	if stored == nil {
		return models.DefaultLiveStreamPriority
	}
	return *stored
}

func effectivePolicyOf(p access.EffectiveUserPolicy) EffectivePolicy {
	return EffectivePolicy{LibraryIDs: p.LibraryIDs, MaxPlaybackQuality: p.MaxPlaybackQuality, DownloadAllowed: p.DownloadAllowed,
		DownloadTranscodeAllowed: p.DownloadTranscodeAllowed, TranscodeAllowed: p.TranscodeAllowed, AudioTranscodeAllowed: p.AudioTranscodeAllowed,
		MaxStreams: p.MaxStreams, ReservedLiveStreams: p.ReservedLiveStreams, ConditionalLiveStreams: new(p.ConditionalLiveStreams),
		LiveStreamPriority: new(p.LiveStreamPriority), MaxTranscodes: p.MaxTranscodes, MaxRemoteStreamBitrateKbps: p.MaxRemoteStreamBitrateKbps,
		MaxLocalStreamBitrateKbps: p.MaxLocalStreamBitrateKbps, MaxProfiles: p.MaxProfiles, Permissions: p.Permissions, RequestsAllowed: p.RequestsAllowed, WatchPartyGuestsAllowed: &p.WatchPartyGuestsAllowed}
}

func (p EffectivePolicy) access() access.EffectiveUserPolicy {
	return access.EffectiveUserPolicy{LibraryIDs: p.LibraryIDs, MaxPlaybackQuality: p.MaxPlaybackQuality, DownloadAllowed: p.DownloadAllowed,
		DownloadTranscodeAllowed: p.DownloadTranscodeAllowed, TranscodeAllowed: p.TranscodeAllowed, AudioTranscodeAllowed: p.AudioTranscodeAllowed,
		MaxStreams: p.MaxStreams, ReservedLiveStreams: p.ReservedLiveStreams, ConditionalLiveStreams: conditionalLiveStreams(p.ConditionalLiveStreams, p.OldMaxLiveStreams),
		LiveStreamPriority: liveStreamPriority(p.LiveStreamPriority), MaxTranscodes: p.MaxTranscodes, MaxRemoteStreamBitrateKbps: p.MaxRemoteStreamBitrateKbps,
		MaxLocalStreamBitrateKbps: p.MaxLocalStreamBitrateKbps, MaxProfiles: p.MaxProfiles, Permissions: p.Permissions, RequestsAllowed: p.RequestsAllowed, WatchPartyGuestsAllowed: allowedUnlessSet(p.WatchPartyGuestsAllowed)}
}

// exportUser reads one account's profiles and every data type of each.
func exportUser(ctx context.Context, tx pgx.Tx, account AccountEntry) (UserDocument, []blobRef, error) {
	doc := UserDocument{Account: account, Profiles: []ProfileEntry{}, Items: []ItemRef{}}
	profiles, err := readBackupProfiles(ctx, tx, account.ID)
	if err != nil {
		return doc, nil, &exportError{part: "profiles", err: err}
	}
	var blobs []blobRef
	var items []string
	size := 0
	for _, p := range profiles {
		if key := avatarBlob(p.Avatar); key != "" {
			blobs = append(blobs, blobRef{store: storeOperational, key: key, ladder: true, source: "profile avatar"})
		}
		p.Data = map[string]json.RawMessage{}
		for _, t := range userDataTypes {
			exp, err := t.Export(ctx, tx, userdata.Owner{UserID: account.ID, ProfileID: p.ID}, userdata.Keep{MaxBytes: max(maxUserDocument-size, 1)})
			if err != nil {
				return doc, nil, &exportError{part: t.ID(), profile: p.ID, err: err}
			}
			// The document holds every profile's data, so once that is over
			// the limit nothing more is read for it.
			if size += len(exp.Data); size > maxUserDocument {
				return doc, nil, &exportError{part: t.ID(), profile: p.ID, err: userdata.ErrTooLarge}
			}
			p.Data[t.ID()] = exp.Data
			items = append(items, exp.Items...)
			for _, b := range exp.Blobs {
				store := storeAssets
				if b.Store == userdata.StoreOperational {
					store = storeOperational
				}
				blobs = append(blobs, blobRef{store: store, key: b.Key, ladder: true, source: t.ID()})
			}
		}
		doc.Profiles = append(doc.Profiles, p)
	}
	if doc.Items, err = readItemRefs(ctx, tx, items); err != nil {
		return doc, nil, &exportError{part: "items", err: err}
	}
	return doc, blobs, nil
}

func readBackupProfiles(ctx context.Context, tx pgx.Tx, userID int) ([]ProfileEntry, error) {
	rows, err := tx.Query(ctx, `
		SELECT p.id, p.name, p.avatar, p.is_primary, p.pin_hash, p.is_child, p.max_content_rating, COALESCE(p.max_advisory_age, 0),
			p.require_advisory_age, p.requests_blocked, p.excluded_tags, p.library_restrictions_enabled, p.max_playback_quality,
			COALESCE((SELECT array_agg(l.library_id ORDER BY l.library_id) FROM user_profile_allowed_libraries l
				WHERE l.user_id = p.user_id AND l.profile_id = p.id), '{}')
		FROM user_profiles p WHERE p.user_id = $1 ORDER BY p.created_at, p.id`, userID)
	if err != nil {
		return nil, fmt.Errorf("reading profiles: %w", err)
	}
	defer rows.Close()
	var out []ProfileEntry
	for rows.Next() {
		var p ProfileEntry
		if err := rows.Scan(&p.ID, &p.Name, &p.Avatar, &p.IsPrimary, &p.PINHash, &p.IsChild, &p.MaxContentRating, &p.MaxAdvisoryAge,
			&p.RequireAdvisoryAge, &p.RequestsBlocked, &p.ExcludedTags, &p.LibraryRestrictionsEnabled, &p.MaxPlaybackQuality, &p.AllowedLibraryIDs); err != nil {
			return nil, err
		}
		out = append(out, p)
	}
	return out, rows.Err()
}

// readItemRefs describes every item named by an administrative backup.
func readItemRefs(ctx context.Context, q queryer, ids []string) ([]ItemRef, error) {
	list := slices.Compact(slices.Sorted(slices.Values(ids)))
	return describeItemRefs(ctx, q, list, list)
}

// describeItemRefs returns a reference for every distinct ID in list, but
// fetches catalog metadata only for lookup. Missing and inaccessible items
// both carry just their content ID.
func describeItemRefs(ctx context.Context, q queryer, list, lookup []string) ([]ItemRef, error) {
	if len(list) == 0 {
		return []ItemRef{}, nil
	}
	found := map[string]ItemRef{}
	rows, err := q.Query(ctx, `
		SELECT content_id, type, COALESCE(title, ''), COALESCE(year, 0), COALESCE(imdb_id, ''), COALESCE(tmdb_id, ''), COALESCE(tvdb_id, '')
		FROM media_items WHERE content_id = ANY($1)`, lookup)
	if err != nil {
		return nil, fmt.Errorf("describing items: %w", err)
	}
	for rows.Next() {
		var r ItemRef
		if err := rows.Scan(&r.ContentID, &r.Kind, &r.Title, &r.Year, &r.IMDbID, &r.TMDBID, &r.TVDBID); err != nil {
			rows.Close()
			return nil, err
		}
		found[r.ContentID] = r
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return nil, err
	}
	rows, err = q.Query(ctx, `
		SELECT e.content_id, COALESCE(e.title, ''), COALESCE(e.imdb_id, ''), COALESCE(e.tmdb_id, ''), COALESCE(e.tvdb_id, ''),
			COALESCE(e.provider_season_number, e.season_number, 0), COALESCE(e.provider_episode_number, e.episode_number, 0),
			e.series_id, COALESCE(s.title, ''), COALESCE(s.year, 0),
			COALESCE(s.imdb_id, ''), COALESCE(s.tmdb_id, ''), COALESCE(s.tvdb_id, '')
		FROM episodes e LEFT JOIN media_items s ON s.content_id = e.series_id
		WHERE e.content_id = ANY($1)`, lookup)
	if err != nil {
		return nil, fmt.Errorf("describing episodes: %w", err)
	}
	defer rows.Close()
	for rows.Next() {
		r := ItemRef{Kind: historyimport.KindEpisode, Series: &SeriesRef{}}
		if err := rows.Scan(&r.ContentID, &r.Title, &r.IMDbID, &r.TMDBID, &r.TVDBID, &r.Season, &r.Episode, &r.Series.ContentID,
			&r.Series.Title, &r.Series.Year, &r.Series.IMDbID, &r.Series.TMDBID, &r.Series.TVDBID); err != nil {
			return nil, err
		}
		found[r.ContentID] = r
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	out := make([]ItemRef, 0, len(list))
	for _, id := range list {
		r, ok := found[id]
		if !ok {
			r = ItemRef{ContentID: id}
		}
		out = append(out, r)
	}
	return out, nil
}

// ---- Reading ----

// maxUserDocument is the largest account document a restore set carries:
// what the reader accepts. A variable so a test can lower it.
var maxUserDocument = maxRestoreSetDocument

// Bounds on a user document's fields; documents are untrusted.
const (
	maxAccountField  = 512
	maxProfilesInDoc = 1000
)

func (p *restoreSetParser) decodeUsers(spec sectionSpec) (int, error) {
	ids := p.itemIDs(spec)
	type checked struct {
		doc   *UserDocument
		blobs []string
		// invalid is why the document cannot be restored, with doc set.
		invalid error
	}
	names := make([]string, len(ids))
	for i, id := range ids {
		names[i] = spec.itemDir + id + spec.itemExt
		if _, ok := p.userFiles[names[i]]; !ok {
			return 0, fmt.Errorf("%s is missing", names[i])
		}
	}
	// Documents decode and validate ahead on other cores; what they add to
	// the set is recorded here, in order.
	loads := loadAhead(len(ids), func(i int) int64 { return p.files[names[i]].Size }, func(i int) (checked, error) {
		doc, err := decodeUserFile(p.userFiles[names[i]], p.files[names[i]].SHA256, p.index.Version)
		if err != nil {
			return checked{}, fmt.Errorf("%s: %w", names[i], err)
		}
		if strconv.Itoa(doc.Account.ID) != ids[i] {
			return checked{doc: doc}, nil
		}
		if a := doc.Account; p.index.Version < restoreSetWatchPartyGuests && (a.Policy.WatchPartyGuestsAllowed != nil || a.Effective.WatchPartyGuestsAllowed != nil ||
			a.Group != nil && a.Group.Policy.WatchPartyGuestsAllowed != nil) {
			return checked{}, fmt.Errorf("%s: watch_party_guests_allowed is not part of this format version", names[i])
		}
		blobs, err := checkUserDocument(doc)
		return checked{doc: doc, blobs: blobs, invalid: err}, nil
	})
	defer loads.close()
	for i, id := range ids {
		name := names[i]
		c, err := loads.take()
		if err != nil {
			return 0, err
		}
		doc := c.doc
		label := doc.Account.Username
		if label == "" {
			label = doc.Account.Email
		}
		if strconv.Itoa(doc.Account.ID) != id {
			p.unusable(SectionUsers, KindAccount, label, "Its document names another account than its file.")
			continue
		}
		if c.invalid != nil {
			p.unusable(SectionUsers, KindAccount, label, truncateText("It cannot be restored: "+c.invalid.Error(), 500))
			continue
		}
		blobs := c.blobs
		// The keys stay in memory with the account, so they count against
		// the set's decoded bound as the document no longer does.
		slices.Sort(blobs)
		blobs = slices.Compact(blobs)
		for _, key := range blobs {
			if err := p.requireReferenced(SectionUsers, key); err != nil {
				return 0, err
			}
			if p.decoded += int64(len(key)) + blobRefCost; p.decoded > maxRestoreSetDecoded {
				return 0, fmt.Errorf("the accounts' blob references hold more than the %d bytes a restore set may hold", int64(maxRestoreSetDecoded))
			}
		}
		if p.rs.accountBlobs == nil {
			p.rs.accountBlobs = map[string][]string{}
		}
		p.rs.accountBlobs[id] = blobs
		// Only what matching reads stays in memory: the policy lists can be
		// large, and the whole entry is in the document.
		identity := AccountEntry{ID: doc.Account.ID, Username: doc.Account.Username, Email: doc.Account.Email}
		p.rs.Users = append(p.rs.Users, UserRef{Account: identity, file: p.userFiles[name], sha256: p.files[name].SHA256, size: p.files[name].Size})
		p.rs.metadataBytes += userRefCost
	}
	return len(ids), nil
}

// validateUserDocument checks an untrusted user document and returns the
// blob keys it references.
func validateUserDocument(doc *UserDocument) ([]string, error) {
	if err := validateAccountEntry(doc.Account); err != nil {
		return nil, err
	}
	if err := doc.lockCredentials(); err != nil {
		return nil, err
	}
	if len(doc.Profiles) > maxProfilesInDoc {
		return nil, fmt.Errorf("account %d has too many profiles", doc.Account.ID)
	}
	var blobs []string
	seen := map[string]bool{}
	for i := range doc.Profiles {
		p := &doc.Profiles[i]
		// A profile must not pass for a Watch Party guest of its account.
		if !userdata.ValidContentID(p.ID) || strings.HasPrefix(p.ID, playback.PartyGuestProfilePrefix) || seen[p.ID] {
			return nil, fmt.Errorf("profile id %q is not valid or is listed twice", p.ID)
		}
		seen[p.ID] = true
		bounded := *p
		bounded.Data = nil // each data type bounds its own document
		if entryTooLarge(bounded) {
			return nil, fmt.Errorf("profile %q holds more than this server's editors accept in one request", p.ID)
		}
		keys, err := validateProfileEntry(p)
		if err != nil {
			return nil, err
		}
		blobs = append(blobs, keys...)
	}
	if len(doc.Items) > userdata.MaxEntries {
		return nil, fmt.Errorf("account %d lists too many items", doc.Account.ID)
	}
	items := map[string]bool{}
	for _, r := range doc.Items {
		if !userdata.ValidContentID(r.ContentID) || items[r.ContentID] {
			return nil, fmt.Errorf("item %q is not valid or is listed twice", r.ContentID)
		}
		items[r.ContentID] = true
		if len(r.Title) > maxAccountField*4 || len(r.IMDbID) > 64 || len(r.TMDBID) > 64 || len(r.TVDBID) > 64 {
			return nil, fmt.Errorf("item %q is not valid", r.ContentID)
		}
	}
	return blobs, nil
}

func validateAccountEntry(a AccountEntry) error {
	if a.ID <= 0 {
		return fmt.Errorf("account id %d is not valid", a.ID)
	}
	if entryTooLarge(a) {
		return fmt.Errorf("account %d holds more than this server's editors accept in one request", a.ID)
	}
	for _, s := range []string{a.Username, a.Email, a.PasswordHash} {
		if len(s) > maxAccountField || !utf8.ValidString(s) {
			return fmt.Errorf("account %d has a field that is too long or not text", a.ID)
		}
	}
	switch {
	case strings.TrimSpace(a.Username) == "" && strings.TrimSpace(a.Email) == "":
		return fmt.Errorf("account %d has neither a username nor an email", a.ID)
	case a.Role != models.RoleAdmin && a.Role != models.RoleUser:
		return fmt.Errorf("account %d has role %q", a.ID, a.Role)
	case len(a.Permissions) > 64:
		return fmt.Errorf("account %d lists too many permissions", a.ID)
	case a.Group != nil && (strings.TrimSpace(a.Group.Name) == "" || len(a.Group.Name) > maxAccountField):
		return fmt.Errorf("account %d names an invalid group", a.ID)
	case len(a.LiveTVTargets) > 2*tv.MaxAllowances:
		return fmt.Errorf("account %d lists more Live targets than a group and an account may hold", a.ID)
	}
	for _, key := range a.LiveTVTargets {
		if key != tvReachAll && !sha256Hex.MatchString(key) {
			return fmt.Errorf("account %d lists an invalid Live target", a.ID)
		}
	}
	return nil
}

// summary is a data type's summary: the one the reader recorded, or, for a
// profile no reader validated, the document's own.
func (p *ProfileEntry) summary(t userdata.Type, raw json.RawMessage) (userdata.Summary, error) {
	if sum, ok := p.validated[t.ID()]; ok {
		return sum, nil
	}
	return t.Validate(raw)
}

// validateProfileEntry checks one profile and its data, records each data
// type's summary, and returns the blob keys they reference.
func validateProfileEntry(p *ProfileEntry) ([]string, error) {
	if strings.TrimSpace(p.Name) == "" || len(p.Name) > maxAccountField || len(p.PINHash) > maxAccountField || len(p.Avatar) > 2048 ||
		len(p.MaxContentRating) > 64 || len(p.MaxPlaybackQuality) > 64 || p.MaxAdvisoryAge < 0 || p.MaxAdvisoryAge > 21 {
		return nil, fmt.Errorf("profile %q is not valid", p.ID)
	}
	var blobs []string
	if key := avatarBlob(p.Avatar); key != "" {
		blobs = append(blobs, key)
	} else if strings.HasPrefix(p.Avatar, uploadedAvatarPrefix) {
		return nil, fmt.Errorf("profile %q names an avatar outside its store", p.ID)
	}
	for typeID, raw := range p.Data {
		t, ok := userDataType(typeID)
		if !ok {
			return nil, fmt.Errorf("profile %q carries unknown data %q", p.ID, typeID)
		}
		sum, err := t.Validate(raw)
		if err != nil {
			return nil, fmt.Errorf("profile %q %s: %w", p.ID, typeID, err)
		}
		if p.validated == nil {
			p.validated = make(map[string]userdata.Summary, len(p.Data))
		}
		p.validated[typeID] = sum
		for _, b := range sum.Blobs {
			blobs = append(blobs, b.Key)
		}
	}
	return blobs, nil
}

// maxRestoredHashCost bounds the bcrypt cost of a restored password or PIN
// hash: this server hashes at bcrypt.DefaultCost, and a little above leaves
// room for another release's. Every sign-in with a hash pays its cost, in a
// slot sign-ins share (passwordhash.Admit), so a document must not choose it.
const maxRestoredHashCost = bcrypt.DefaultCost + 2

// lockCredentials replaces each password and PIN hash that is not a bcrypt
// hash within maxRestoredHashCost with one of a secret nobody knows, so the
// account or profile is restored locked rather than open: an admin sets a
// new password, a household parent a new PIN.
func (doc *UserDocument) lockCredentials() error {
	check := func(hash *string) error {
		if *hash == "" {
			return nil
		}
		if cost, err := bcrypt.Cost([]byte(*hash)); err == nil && cost >= bcrypt.MinCost && cost <= maxRestoredHashCost {
			return nil
		}
		locked, err := unknownSecretHash()
		if err != nil {
			return err
		}
		*hash = locked
		doc.lockedCredentials++
		return nil
	}
	if err := check(&doc.Account.PasswordHash); err != nil {
		return err
	}
	for i := range doc.Profiles {
		if err := check(&doc.Profiles[i].PINHash); err != nil {
			return err
		}
	}
	return nil
}

var unknownSecret struct {
	once sync.Once
	hash string
	err  error
}

// unknownSecretHash is a bcrypt hash of a random secret no one holds, made
// once per process.
func unknownSecretHash() (string, error) {
	unknownSecret.once.Do(func() {
		hash, err := passwordhash.Generate(context.Background(), []byte(rand.Text()), bcrypt.DefaultCost)
		unknownSecret.hash, unknownSecret.err = string(hash), err
	})
	return unknownSecret.hash, unknownSecret.err
}
