package tv

import (
	"context"
	"fmt"
	"maps"
	"slices"
	"strconv"
	"strings"

	"github.com/jackc/pgx/v5"
)

// The server settings of TV channels, rows of server_settings. They are read
// and written only through the admin TV settings operations; the general
// settings operations refuse the SettingPrefix keys.
const (
	SettingPrefix = "tv."

	SettingEnabled                 = "tv.enabled"
	SettingLiveEnabled             = "tv.live_enabled"
	SettingPersonalChannelsEnabled = "tv.personal_channels_enabled"
	SettingTimeshiftWindowSeconds  = "tv.timeshift_window_seconds"
	SettingScratchMaxBytes         = "tv.scratch_max_bytes"
	SettingLineupCacheMiB          = "tv.lineup_cache_mib"
	SettingAccessMode              = "tv.access_mode"
	SettingShowSourceGroups        = "tv.show_source_groups"
	SettingLiveTieBreak            = "tv.live_tie_break"
)

// LiveTieBreak is which of several channels ends when a source is full, a stream
// that ranks above them needs a connection, and they rank the same.
type LiveTieBreak string

const (
	// TieFewestViewers ends the channel with the fewest viewers, and of those
	// the one that started first. It is the default.
	TieFewestViewers LiveTieBreak = "fewest_viewers"
	// TieOldest ends the channel that started first.
	TieOldest LiveTieBreak = "oldest"
)

// AccessMode is who may reach live TV channels (access rule 3).
type AccessMode string

const (
	// AccessEveryone lets every profile reach every channel. It is the
	// default.
	AccessEveryone AccessMode = "everyone"
	// AccessRestricted lets a profile reach a channel only through an
	// allowance; an administrator's profiles reach every channel.
	AccessRestricted AccessMode = "restricted"
)

// accessModeOf reads a stored mode. No row is AccessEveryone; any text but
// "everyone" is AccessRestricted, so a value that cannot be read denies.
// restrictedSQL is the same reading in SQL.
func accessModeOf(stored string, present bool) AccessMode {
	if !present || stored == string(AccessEveryone) {
		return AccessEveryone
	}
	return AccessRestricted
}

const restrictedSQL = `COALESCE((SELECT s.value <> 'everyone' FROM server_settings s WHERE s.key = '` + SettingAccessMode + `'), false)`

// Bounds of the numeric settings, inclusive.
const (
	MaxTimeshiftWindowSeconds       = 3600
	MinScratchBytes           int64 = 1 << 30
	MaxScratchBytes           int64 = 1 << 40
	MinLineupCacheMiB               = 16
	MaxLineupCacheMiB               = 4096
	// DefaultLineupCacheMiB is the lineup cache's budget a server that set
	// none has: the shared base of 200,000 channels whose names fill what
	// the search index keeps, with its indexes and kept search rankings,
	// and the views of 100 profiles with a rating ceiling and of 300
	// without (TestTheDefaultBudgetHoldsALargeBaseWithItsIndexes, which
	// logs what the base takes); or of 100,000 channels with the views of a
	// few thousand.
	DefaultLineupCacheMiB = 256
)

// Settings control TV access, live ingest and the lineup cache.
type Settings struct {
	// Enabled turns TV channels on for the server. Off is the default.
	Enabled bool
	// LiveEnabled turns live channels on: channels ingested from a tuner or
	// a playlist source. Off is the default, and it has no effect while
	// Enabled is off. While off, no live channel appears in a lineup and
	// no live session starts. Manual refresh and recovery of missing
	// stream addresses still run.
	LiveEnabled bool
	// PersonalChannelsEnabled lets eligible profiles create and watch their
	// own channels while TV is enabled. It defaults to off.
	PersonalChannelsEnabled bool
	// TimeshiftWindowSeconds is how far behind live a viewer may seek; 0
	// turns timeshift off.
	TimeshiftWindowSeconds int
	// ScratchMaxBytes is the disk budget of live segments.
	ScratchMaxBytes int64
	// LineupCacheMiB is the memory budget of each server's cache of
	// lineups, in MiB: the shared base and every profile's view counted
	// together (Projector.EnableLineupCache).
	LineupCacheMiB int
	// AccessMode is who may reach channels (access rule 3).
	AccessMode AccessMode
	// ShowSourceGroups lists the groups live sources put their channels in
	// to viewers, beside the collections. It is on by default. Off, a viewer
	// is offered the collections alone; a group is still kept by for who
	// names it (a Home row, a collection that follows it).
	ShowSourceGroups bool
	// LiveTieBreak decides between channels that rank the same.
	LiveTieBreak LiveTieBreak
}

// DefaultSettings are the settings of a server that has stored none.
func DefaultSettings() Settings {
	return Settings{
		TimeshiftWindowSeconds: 1800,
		ScratchMaxBytes:        16 << 30,
		LineupCacheMiB:         DefaultLineupCacheMiB,
		AccessMode:             AccessEveryone,
		ShowSourceGroups:       true,
		LiveTieBreak:           TieFewestViewers,
	}
}

// SettingsPatch changes the fields it sets and leaves the others.
type SettingsPatch struct {
	Enabled                 *bool
	LiveEnabled             *bool
	PersonalChannelsEnabled *bool
	TimeshiftWindowSeconds  *int
	ScratchMaxBytes         *int64
	LineupCacheMiB          *int
	AccessMode              *AccessMode
	ShowSourceGroups        *bool
	LiveTieBreak            *LiveTieBreak
}

// SettingsFieldError says a setting is outside its bounds, or, with Allowed,
// not one of the values it takes. Setting is the setting's key without
// SettingPrefix.
type SettingsFieldError struct {
	Setting  string
	Min, Max int64
	Allowed  []string
}

func (e *SettingsFieldError) Error() string {
	return fmt.Sprintf("tv: %s %s", e.Setting, e.Detail())
}

// Detail says what the setting accepts, without naming it.
func (e *SettingsFieldError) Detail() string {
	if len(e.Allowed) > 0 {
		return "must be one of " + strings.Join(e.Allowed, ", ")
	}
	return fmt.Sprintf("must be between %d and %d", e.Min, e.Max)
}

func (e *SettingsFieldError) Is(target error) bool { return target == ErrInvalidInput }

// Apply returns s with patch's fields set, or a *SettingsFieldError for the
// first one outside its bounds.
func (s Settings) Apply(patch SettingsPatch) (Settings, error) {
	if patch.Enabled != nil {
		s.Enabled = *patch.Enabled
	}
	if patch.LiveEnabled != nil {
		s.LiveEnabled = *patch.LiveEnabled
	}
	if patch.PersonalChannelsEnabled != nil {
		s.PersonalChannelsEnabled = *patch.PersonalChannelsEnabled
	}
	if patch.ShowSourceGroups != nil {
		s.ShowSourceGroups = *patch.ShowSourceGroups
	}
	if patch.TimeshiftWindowSeconds != nil {
		s.TimeshiftWindowSeconds = *patch.TimeshiftWindowSeconds
	}
	if patch.ScratchMaxBytes != nil {
		s.ScratchMaxBytes = *patch.ScratchMaxBytes
	}
	if patch.LineupCacheMiB != nil {
		s.LineupCacheMiB = *patch.LineupCacheMiB
	}
	if patch.AccessMode != nil {
		if *patch.AccessMode != AccessEveryone && *patch.AccessMode != AccessRestricted {
			return Settings{}, &SettingsFieldError{Setting: SettingAccessMode[len(SettingPrefix):],
				Allowed: []string{string(AccessEveryone), string(AccessRestricted)}}
		}
		s.AccessMode = *patch.AccessMode
	}
	if patch.LiveTieBreak != nil {
		if *patch.LiveTieBreak != TieFewestViewers && *patch.LiveTieBreak != TieOldest {
			return Settings{}, &SettingsFieldError{Setting: SettingLiveTieBreak[len(SettingPrefix):],
				Allowed: []string{string(TieFewestViewers), string(TieOldest)}}
		}
		s.LiveTieBreak = *patch.LiveTieBreak
	}
	for _, v := range s.numbers() {
		if r := settingRanges[v.key]; v.value < r.min || v.value > r.max {
			return Settings{}, &SettingsFieldError{Setting: v.key[len(SettingPrefix):], Min: r.min, Max: r.max}
		}
	}
	return s, nil
}

// RequeuePersonalChannels invalidates suspended schedules in the settings
// transaction, before a profile can see them again. Changing refresh_at
// also revokes a worker's outstanding claim. The server-wide channel cap
// bounds this update, and workers rebuild the schedules at their own pace.
func RequeuePersonalChannels(ctx context.Context, tx pgx.Tx, before, after Settings) error {
	if !after.Enabled || !after.PersonalChannelsEnabled {
		return nil
	}
	const reset = `UPDATE tv_personal_channels c SET build_state = 'pending', failures = 0,
		built_revision = 0, built_policy = '', built_at = NULL, refresh_at = now()`
	if !before.Enabled || !before.PersonalChannelsEnabled {
		return exec(ctx, tx, reset)
	}
	if before.AccessMode == after.AccessMode {
		return nil
	}
	// An access mode change alone leaves administrators and holders of an
	// all-channel allowance eligible in both modes.
	return exec(ctx, tx, reset+`
		FROM users u WHERE u.id = c.user_id AND u.role IS DISTINCT FROM 'admin'
		AND NOT EXISTS (
			SELECT FROM tv_access_allowances a WHERE a.target = 'all'
			AND (a.access_group_id = u.access_group_id OR
				(a.user_id = c.user_id AND (a.profile_id IS NULL OR a.profile_id = c.profile_id)))
		)`)
}

var settingRanges = map[string]struct{ min, max int64 }{
	SettingTimeshiftWindowSeconds: {0, MaxTimeshiftWindowSeconds},
	SettingScratchMaxBytes:        {MinScratchBytes, MaxScratchBytes},
	SettingLineupCacheMiB:         {MinLineupCacheMiB, MaxLineupCacheMiB},
}

type settingNumber struct {
	key   string
	value int64
}

// numbers lists the numeric settings in the order Apply reports them.
func (s Settings) numbers() []settingNumber {
	return []settingNumber{
		{SettingTimeshiftWindowSeconds, int64(s.TimeshiftWindowSeconds)},
		{SettingScratchMaxBytes, s.ScratchMaxBytes},
		{SettingLineupCacheMiB, int64(s.LineupCacheMiB)},
	}
}

// Stored renders s as its server_settings rows.
func (s Settings) Stored() map[string]string {
	return map[string]string{
		SettingEnabled:                 strconv.FormatBool(s.Enabled),
		SettingLiveEnabled:             strconv.FormatBool(s.LiveEnabled),
		SettingPersonalChannelsEnabled: strconv.FormatBool(s.PersonalChannelsEnabled),
		SettingTimeshiftWindowSeconds:  strconv.Itoa(s.TimeshiftWindowSeconds),
		SettingScratchMaxBytes:         strconv.FormatInt(s.ScratchMaxBytes, 10),
		SettingLineupCacheMiB:          strconv.Itoa(s.LineupCacheMiB),
		SettingAccessMode:              string(s.AccessMode),
		SettingShowSourceGroups:        strconv.FormatBool(s.ShowSourceGroups),
		SettingLiveTieBreak:            string(s.LiveTieBreak),
	}
}

// Names lists the server_settings rows the patch sets.
func (p SettingsPatch) Names() []string {
	var names []string
	for name, set := range map[string]bool{
		SettingEnabled:                 p.Enabled != nil,
		SettingLiveEnabled:             p.LiveEnabled != nil,
		SettingPersonalChannelsEnabled: p.PersonalChannelsEnabled != nil,
		SettingTimeshiftWindowSeconds:  p.TimeshiftWindowSeconds != nil,
		SettingScratchMaxBytes:         p.ScratchMaxBytes != nil,
		SettingLineupCacheMiB:          p.LineupCacheMiB != nil,
		SettingAccessMode:              p.AccessMode != nil,
		SettingShowSourceGroups:        p.ShowSourceGroups != nil,
		SettingLiveTieBreak:            p.LiveTieBreak != nil,
	} {
		if set {
			names = append(names, name)
		}
	}
	return names
}

// SettingsFromStored reads Settings from server_settings rows. A row that is
// missing, unreadable or outside its bounds reads as its default, so a value
// written around the admin operations can neither turn TV on nor lift a limit.
func SettingsFromStored(stored map[string]string) Settings {
	defaults := DefaultSettings()
	mode, present := stored[SettingAccessMode]
	tie := defaults.LiveTieBreak
	if stored[SettingLiveTieBreak] == string(TieOldest) {
		tie = TieOldest
	}
	return Settings{
		Enabled:                 stored[SettingEnabled] == "true",
		LiveEnabled:             stored[SettingLiveEnabled] == "true",
		PersonalChannelsEnabled: stored[SettingPersonalChannelsEnabled] == "true",
		TimeshiftWindowSeconds:  int(storedNumber(stored, SettingTimeshiftWindowSeconds, int64(defaults.TimeshiftWindowSeconds))),
		ScratchMaxBytes:         storedNumber(stored, SettingScratchMaxBytes, defaults.ScratchMaxBytes),
		LineupCacheMiB:          int(storedNumber(stored, SettingLineupCacheMiB, int64(defaults.LineupCacheMiB))),
		AccessMode:              accessModeOf(mode, present),
		ShowSourceGroups:        stored[SettingShowSourceGroups] != "false",
		LiveTieBreak:            tie,
	}
}

func storedNumber(stored map[string]string, key string, fallback int64) int64 {
	value, err := strconv.ParseInt(stored[key], 10, 64)
	if r := settingRanges[key]; err != nil || value < r.min || value > r.max {
		return fallback
	}
	return value
}

// SettingsStore reads the server_settings rows.
type SettingsStore interface {
	GetAll(ctx context.Context) (map[string]string, error)
}

// settingsByKey is a settings store that reads rows by key: the TV
// settings then read their own rows and no other, so a read decrypts no
// other setting's secret and cannot fail on one.
type settingsByKey interface {
	GetMany(ctx context.Context, keys ...string) (map[string]string, error)
}

// settingKeys are the TV settings' rows: those Stored writes.
var settingKeys = slices.Collect(maps.Keys(DefaultSettings().Stored()))

// SettingsReader reads the TV settings from the settings store. It keeps no
// copy: every replica sees a change on its next read.
type SettingsReader struct {
	store SettingsStore
}

func NewSettingsReader(store SettingsStore) *SettingsReader {
	return &SettingsReader{store: store}
}

// Settings reads the TV settings: their own rows only, when the store reads
// rows by key.
func (r *SettingsReader) Settings(ctx context.Context) (Settings, error) {
	var stored map[string]string
	var err error
	if byKey, ok := r.store.(settingsByKey); ok {
		stored, err = byKey.GetMany(ctx, settingKeys...)
	} else {
		stored, err = r.store.GetAll(ctx)
	}
	if err != nil {
		return Settings{}, fmt.Errorf("tv: read settings: %w", err)
	}
	return SettingsFromStored(stored), nil
}

// Enabled reports whether TV channels are turned on for the server.
func (r *SettingsReader) Enabled(ctx context.Context) (bool, error) {
	settings, err := r.Settings(ctx)
	return settings.Enabled, err
}
