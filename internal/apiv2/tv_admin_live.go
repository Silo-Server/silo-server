package apiv2

import (
	"context"
	"net/http"
	"slices"
	"strings"
	"time"

	"github.com/Silo-Server/silo-server/internal/livetv"
	"github.com/Silo-Server/silo-server/internal/tv"
)

// The admin side of live channels: sources, guide sources, guide mapping,
// refresh jobs and the stream list. Each group has its own service, so a
// build can have one without the others; a missing one answers 501. No
// answer carries an address: a source says whether it has one
// (config_present) and takes a replacement.

// AdminTVLocation is where a playlist or guide document is read from:
// exactly one of url and file.
type AdminTVLocation struct {
	URL  string `json:"url,omitempty" format:"uri" maxLength:"2048" doc:"An http or https address the server fetches. Write-only: answers return only its scheme, host and port, as address_origin"`
	File string `json:"file,omitempty" maxLength:"512" doc:"A file in the server's TV import directory, by its path relative to that directory"`
}

// AdminTVTunerConfig reaches a network tuner.
type AdminTVTunerConfig struct {
	DeviceID string `json:"device_id,omitempty" maxLength:"64" doc:"A device discoverAdminTVTuners found; the server looks its address up itself"`
	BaseURL  string `json:"base_url,omitempty" format:"uri" maxLength:"2048" doc:"Tuner base URL when discovery misses. Keeps a path prefix like /hdhr for discover.json and fallback lineup.json, and honors same-device LineupURL. Use an explicit port on this host. Write-only"`
}

// AdminTVPlaylistConfig is a playlist of channels, each the address of a
// transport stream or an HLS playlist.
type AdminTVPlaylistConfig struct {
	AdminTVLocation
	Headers      map[string]string `json:"headers,omitempty" maxProperties:"16" doc:"Request headers sent with every request of the source: to the playlist's own host and to the host of every channel it lists, whichever hosts those are, over the scheme of each address, so over plain http they travel unencrypted. A redirect to another host drops them. Write-only"`
	AllowPrivate bool              `json:"allow_private,omitempty" doc:"Allow private networks, including other private hosts reached via redirects or DNS. Without it, only public addresses are reached. For URL sources, not files, this also permits this server on the configured host and explicit port. Loopback, link-local and metadata stay refused"`
}

// AdminTVSource is a live source as an administrator edits it.
type AdminTVSource struct {
	ID                      ID                 `json:"id"`
	ETag                    string             `json:"etag" doc:"Validator of the source; send it as If-Match"`
	Kind                    string             `json:"kind" enum:"tuner,playlist" doc:"tuner: a network tuner with a lineup and a tuner count. playlist: a document that lists the address of each channel, a transport stream or an HLS playlist"`
	Name                    string             `json:"name"`
	Enabled                 bool               `json:"enabled" doc:"False keeps every channel of the source out of every lineup and ends its streams"`
	ConfigPresent           bool               `json:"config_present" doc:"Whether the source has an address stored. Of the address itself only address_origin is returned"`
	AddressOrigin           string             `json:"address_origin,omitempty" doc:"The scheme, host and port of the stored address, to tell which provider or device it is. The rest of the address, which can hold account details, is never returned. Absent for a file, and when no address is stored" example:"https://lists.example"`
	AddressFile             string             `json:"address_file,omitempty" doc:"The file the source is read from, by its path inside the server's TV import directory. Absent for a web address, and when no address is stored" example:"lists/home.m3u"`
	StreamLimit             int                `json:"stream_limit" minimum:"1" maximum:"64" doc:"How many channels of the source can be watched at once: every viewer of one channel shares one stream. For a tuner it is the device's tuner count, read at each refresh. For a playlist it is the number of connections the account behind it allows, 1 unless set. It is counted per source: two sources made from one account each count their own, so together they can open more connections than the account allows; the admin interface says so beside the field"`
	NumberMode              string             `json:"number_mode" enum:"source,ignore,list_order" doc:"source: a refresh gives each channel the source's number unless an administrator set one. ignore: imported channels get no number. list_order: the server numbers the channels by their place in the source's list, from number_start; a number once given stays with its channel through every refresh, a channel listed for the first time gets the next number after the highest the source gave, and numbers set by an administrator stay and are passed over. Turning list_order on, or changing number_start while it is on, numbers again, at once, every channel whose number no administrator set, in the order the channels were added. Two sources may give the same numbers: pick starts that do not overlap"`
	NumberStart             int                `json:"number_start" minimum:"1" maximum:"1000000" doc:"The first number list_order gives; 1 unless set. Kept, and unused, in the other modes"`
	NewChannels             string             `json:"new_channels" enum:"off,on,groups" doc:"off: a channel the source lists for the first time is added turned off, for an administrator to turn on. on: it is added turned on. groups: it is added turned on when its group is one of followed_groups, and off otherwise. Channels turned on this way count as any other. A channel no longer listed leaves every lineup at that refresh and comes back, with its switch as it was, when a refresh lists it again within remove_unlisted_after_days"`
	RemoveUnlistedAfterDays int                `json:"remove_unlisted_after_days" minimum:"0" maximum:"365" doc:"How many days a channel the source stopped listing is kept, counted from the first applied refresh that did not list it; once they are up, and two refreshes that count have not listed it, the next refresh that deletes deletes it with its favorites, places in collections, hand-set name and number, guide mapping and uploaded logo. 0 deletes it at the first refresh that counts and does not list it. Within the days, a channel listed again is as it was. Only time the source is on and refreshing successfully counts, on the database's clock, and one gap between two successful refreshes counts at most a day, or twice refresh_interval_seconds when that is less, by the interval in force when the gap began: time the server was down, or had live channels turned off, counts that much and no more. A refresh counts, and may delete, only when it follows a successful one while the source is on and the shrink gate judged it: not the first after the source is turned on, after a refresh that failed or was held, after its address, refresh interval, window or changes_heavily changed, or after a backup was restored, nor a forced one. A restore also starts each absent channel's days again"`
	ChangesHeavily          bool               `json:"changes_heavily" doc:"true: a refresh that marks most of the source's channels absent (status code shrank) is applied instead of held. A list that names none of its present channels is still held, however long (rekeyed, or shrank when it is also far shorter); one with no channels, and one that cannot be read, still fail"`
	InferProgramKinds       bool               `json:"infer_program_kinds" doc:"true, as every source starts: the server works out what a program on the source's channels is where its guide does not say (kind_inferred on a program). false: only a kind that a category of the guide states is answered, or one set on the channel (program_kind); every kind inferred before is gone at once"`
	FollowedGroups          []string           `json:"followed_groups" maxItems:"500" doc:"The groups whose new channels are added turned on while new_channels is groups, by name as the groups list gives it; empty for the channels in no group. Kept, and unused, in the other modes"`
	TurnedOn                int                `json:"turned_on,omitempty" doc:"In the answer of updateAdminTVSource only: how many channels the edit turned on by following groups, counted when it was written. Absent elsewhere"`
	RefreshIntervalSeconds  int                `json:"refresh_interval_seconds" doc:"Scheduled refresh interval. A value of 0 disables the schedule. An administrator can still refresh, and the server retrieves missing or obsolete channel addresses after a restore or configuration change."`
	DeviceID                string             `json:"device_id,omitempty" doc:"A tuner's own id"`
	Status                  string             `json:"status" enum:"never_refreshed,ok,failed,held" doc:"held: the last refresh would have marked most of the source's channels absent, and was not applied; held says what it read"`
	StatusCode              string             `json:"status_code,omitempty" enum:"unreachable,timed_out,download_timed_out,denied,blocked_address,unsupported_format,too_large,no_channels,file_not_found,store_failed,shrank,rekeyed" doc:"Why the last refresh failed; or, when it was held, shrank (it listed far fewer channels) or rekeyed (none of the present channels, and as many or more new ones: the list's channels changed identity)"`
	Held                    *AdminTVSourceHeld `json:"held,omitempty" doc:"Present while status is held"`
	LastRefreshAt           *Instant           `json:"last_refresh_at,omitempty" doc:"When the last refresh finished, whether it was applied, failed or was held"`
	LastSuccessAt           *Instant           `json:"last_success_at,omitempty" doc:"When a refresh was last read and applied: how old the channels the server has are. A refresh that failed or was held does not move it. Absent when none was applied since the server began to record it"`
	FailingSince            *Instant           `json:"failing_since,omitempty" doc:"When the first of the refreshes that have failed in a row did. Absent while status is not failed"`
	ConsecutiveFailures     int                `json:"consecutive_failures,omitempty" minimum:"1" doc:"How many refreshes in a row have failed, those an administrator started included. Absent while status is not failed"`
	NextRetryAt             *Instant           `json:"next_retry_at,omitempty" doc:"While status is failed: when the server tries again by itself, 5, 15, 30 and then 60 minutes after a failure and never later than refresh_interval_seconds after it. A time that has passed means a try is due or running. Absent when nothing is scheduled: the source is off, or refresh_interval_seconds is 0"`
	MissingFile             string             `json:"missing_file,omitempty" doc:"With status_code file_not_found: the file that is not there, by its path inside the server's TV import directory (import_dir in getAdminTVSettings). Never an address" example:"lists/channels.txt"`
	ChannelCount            int                `json:"channel_count" minimum:"0" doc:"Channels the source has, absent ones included"`
	PresentCount            int                `json:"present_count" minimum:"0" doc:"Channels the last refresh listed"`
	EnabledCount            int                `json:"enabled_count" minimum:"0" doc:"Channels turned on, absent ones included"`
	PresentEnabledCount     int                `json:"present_enabled_count" minimum:"0" doc:"Channels turned on that the last refresh listed"`
	MappedCount             int                `json:"mapped_count" minimum:"0" doc:"Channels a guide maps, by override, guide id or name, absent ones included"`
	UnmappedCount           int                `json:"unmapped_count" minimum:"0" doc:"Channels the last refresh listed that no guide maps yet and that are not set to no guide"`
	RemovalDueCount         int                `json:"removal_due_count" minimum:"0" doc:"Channels the source no longer lists whose days are up (AdminTVSourceChannel.removal_in_seconds 0) and that a refresh that counts has already not listed, or every one whose days are up at a window of 0: the source deletes them by its second successful refresh from now, unless it lists them"`
	RemovalStalled          bool               `json:"removal_stalled" doc:"true while the source is on, has channels it no longer lists, and removes none of them because its refreshes keep failing or being held: at least 3 refreshes since its removal count last moved failed or were held. The next refresh that counts ends it"`
	CreatedAt               Instant            `json:"created_at"`
	UpdatedAt               Instant            `json:"updated_at"`
}

// AdminTVSourceCreate creates a source. It is created turned off unless
// enabled says otherwise.
type AdminTVSourceCreate struct {
	Kind                    string                 `json:"kind" enum:"tuner,playlist"`
	Name                    string                 `json:"name" minLength:"1" maxLength:"200"`
	Enabled                 *bool                  `json:"enabled,omitempty" doc:"False when omitted"`
	Tuner                   *AdminTVTunerConfig    `json:"tuner,omitempty" doc:"Required for a tuner"`
	Playlist                *AdminTVPlaylistConfig `json:"playlist,omitempty" doc:"Required for a playlist"`
	StreamLimit             *int                   `json:"stream_limit,omitempty" minimum:"1" maximum:"16" doc:"For a playlist; 1 when omitted. A tuner's is read from the device"`
	NumberMode              *string                `json:"number_mode,omitempty" enum:"source,ignore,list_order" doc:"source when omitted"`
	NumberStart             *int                   `json:"number_start,omitempty" minimum:"1" maximum:"1000000" doc:"1 when omitted"`
	NewChannels             *string                `json:"new_channels,omitempty" enum:"off,on,groups" doc:"off when omitted"`
	RemoveUnlistedAfterDays *int                   `json:"remove_unlisted_after_days,omitempty" minimum:"0" maximum:"365" doc:"7 when omitted"`
	ChangesHeavily          *bool                  `json:"changes_heavily,omitempty" doc:"false when omitted"`
	InferProgramKinds       *bool                  `json:"infer_program_kinds,omitempty" doc:"true when omitted"`
	FollowedGroups          []string               `json:"followed_groups,omitempty" maxItems:"500" doc:"None when omitted"`
	RefreshIntervalSeconds  *int                   `json:"refresh_interval_seconds,omitempty" minimum:"0" maximum:"604800" doc:"0, or 900 to 604800; 21600 when omitted"`
}

// AdminTVSourcePatch changes the members it carries. tuner or playlist
// replaces the whole address, headers and allow_private included, and ends
// the source's streams: headers are never returned, so they are sent again
// with a new address. A body without tuner and playlist keeps the stored
// address untouched.
type AdminTVSourcePatch struct {
	Name                    *string                `json:"name,omitempty" minLength:"1" maxLength:"200"`
	Enabled                 *bool                  `json:"enabled,omitempty"`
	Tuner                   *AdminTVTunerConfig    `json:"tuner,omitempty"`
	Playlist                *AdminTVPlaylistConfig `json:"playlist,omitempty"`
	StreamLimit             *int                   `json:"stream_limit,omitempty" minimum:"1" maximum:"16"`
	NumberMode              *string                `json:"number_mode,omitempty" enum:"source,ignore,list_order"`
	NumberStart             *int                   `json:"number_start,omitempty" minimum:"1" maximum:"1000000" doc:"While number_mode is list_order, a new start numbers again every channel whose number no administrator set"`
	NewChannels             *string                `json:"new_channels,omitempty" enum:"off,on,groups" doc:"Changes what later refreshes do. Changing it turns no channel on or off, but for following groups: see followed_groups"`
	RemoveUnlistedAfterDays *int                   `json:"remove_unlisted_after_days,omitempty" minimum:"0" maximum:"365" doc:"Changes what later refreshes do: a channel already absent is deleted by a later refresh that deletes once its count reaches this. Saving a different value stops the count, so the next refresh deletes nothing; getAdminTVSourceRemovalDue says what a lower value would make due"`
	ChangesHeavily          *bool                  `json:"changes_heavily,omitempty"`
	InferProgramKinds       *bool                  `json:"infer_program_kinds,omitempty"`
	FollowedGroups          *[]string              `json:"followed_groups,omitempty" maxItems:"500" doc:"Replaces the list. While new_channels is groups after the edit, a group it now follows that it did not (every group listed, when the edit turns groups on) has its channels turned on at once, absent ones included; a group no longer followed turns nothing off"`
	RefreshIntervalSeconds  *int                   `json:"refresh_interval_seconds,omitempty" minimum:"0" maximum:"604800"`
}

// AdminTVSourceTest tests a source address before it is stored.
type AdminTVSourceTest struct {
	Kind     string                 `json:"kind" enum:"tuner,playlist"`
	Tuner    *AdminTVTunerConfig    `json:"tuner,omitempty"`
	Playlist *AdminTVPlaylistConfig `json:"playlist,omitempty"`
}

// AdminTVReasonCount counts entries left out for one reason.
type AdminTVReasonCount struct {
	Reason string `json:"reason" enum:"no_address,unsupported_scheme,not_a_transport_stream,stored_file,duplicate,other_host,no_name" doc:"other_host: an entry of a tuner's lineup whose address is not on the tuner itself"`
	Count  int    `json:"count" minimum:"1"`
}

// AdminTVSourceTestResult is what a source answered to a test. A test reads
// the lineup and opens no stream.
type AdminTVSourceTestResult struct {
	OK           bool                 `json:"ok"`
	Failure      string               `json:"failure,omitempty" enum:"unreachable,timed_out,download_timed_out,denied,blocked_address,unsupported_format,too_large,no_channels,file_not_found,store_failed" doc:"Present when ok is false"`
	ChannelCount int                  `json:"channel_count" minimum:"0"`
	Capacity     int                  `json:"capacity" minimum:"0" doc:"Streams the source says it serves at once; 0 when it does not say"`
	Rejected     []AdminTVReasonCount `json:"rejected" doc:"Entries that are not channels, by reason; empty, never null"`
	DeviceID     string               `json:"device_id,omitempty"`
	Model        string               `json:"model,omitempty"`
}

// AdminTVDiscoveredTuner is a tuner found on the server's network.
type AdminTVDiscoveredTuner struct {
	DeviceID   string `json:"device_id"`
	Model      string `json:"model,omitempty"`
	TunerCount int    `json:"tuner_count" minimum:"0"`
	SourceID   *ID    `json:"source_id,omitempty" doc:"The source that already has this device"`
}

// AdminTVGuideMapping is a live channel's place in guide data.
type AdminTVGuideMapping struct {
	Match              string `json:"match" enum:"override,guide_id,name,none,shared_guide_id,off" doc:"override: an administrator chose the guide channel. guide_id: the channel's guide id is the guide channel's key. name: exactly one guide channel has the channel's name. none: nothing matched. shared_guide_id: unmatched, because its guide id is used for unrelated channels: other channels of the source share it and its name does not resemble the guide channel's, or the guide channel's own names are those of unrelated channels; guide_source_id and channel_key name the guide channel the id named, and an administrator maps it by hand. off: an administrator said the channel has no guide. A client that meets a value it does not know treats it as unmatched"`
	GuideSourceID      *ID    `json:"guide_source_id,omitempty"`
	ChannelKey         string `json:"channel_key,omitempty" doc:"The guide document's id for the channel"`
	PlaceholderSeconds int    `json:"placeholder_seconds" minimum:"0" maximum:"86400" doc:"0 shows the channel's time without a guide listing as unavailable. Any other value shows it as one entry with listing none, however long; the length has no effect"`
}

// AdminTVSourceChannel is a channel of a live source: what viewers get, and
// what the source said last.
type AdminTVSourceChannel struct {
	ChannelID        ID                  `json:"channel_id" doc:"The lineup channel; getAdminTVChannel and updateAdminTVChannel take it"`
	ETag             string              `json:"etag" doc:"The channel's validator, as on getAdminTVChannel"`
	Name             string              `json:"name"`
	Number           string              `json:"number,omitempty"`
	Enabled          bool                `json:"enabled"`
	Present          bool                `json:"present" doc:"False once the source stops listing the channel. It is kept, with its favorites and collection places, until a refresh deletes it after the source's remove_unlisted_after_days (removal_in_seconds)"`
	LogoURL          string              `json:"logo_url,omitempty" format:"uri-reference" doc:"The channel's logo: the one an administrator uploaded, else the one its source names. A signed address that expires. Absent on an answer to a write"`
	SourceName       string              `json:"source_name,omitempty"`
	SourceNumber     string              `json:"source_number,omitempty"`
	SourceGroup      string              `json:"source_group,omitempty"`
	ProgramKind      string              `json:"program_kind,omitempty" enum:"movie,series,sports,news,kids,music,documentary,shopping,none" doc:"As AdminTVChannel.program_kind; updateAdminTVChannel sets it"`
	NameOverridden   bool                `json:"name_overridden" doc:"True when an administrator named the channel; a refresh then leaves the name"`
	NumberOverridden bool                `json:"number_overridden"`
	GuideID          string              `json:"guide_id,omitempty" doc:"The id a guide document knows the channel by, as the source gives it"`
	LastSeenAt       *Instant            `json:"last_seen_at,omitempty"`
	RemovalInSeconds *int64              `json:"removal_in_seconds,omitempty" minimum:"0" doc:"For a channel the source no longer lists: how long the source must still be on and refreshing successfully before a refresh deletes it (remove_unlisted_after_days); 0 when its days are up. It does not run down while the source is off or its refreshes fail or are held. Absent while the channel is listed"`
	VideoCodec       string              `json:"video_codec,omitempty"`
	AudioCodec       string              `json:"audio_codec,omitempty"`
	Unsupported      string              `json:"unsupported_reason,omitempty" enum:"unsupported_source" doc:"Present for a channel the server cannot play: its source's lineup says so, or the server found out when it opened the stream. video_codec and audio_codec say what the stream carries. The channel stays in the lineup, and starting it answers 422 tv_unsupported_source without connecting to the source"`
	UnsupportedSince *Instant            `json:"unsupported_since,omitempty" doc:"When the server found the stream unplayable by opening it. Such a finding is forgotten after 24 hours or when a refresh finds the channel's entry changed, and the next start tries again. Absent when the source's own lineup marks the channel"`
	Guide            AdminTVGuideMapping `json:"guide"`
}

// AdminTVGuideSource is a guide document an operator supplies.
type AdminTVGuideSource struct {
	ID                     ID                      `json:"id"`
	ETag                   string                  `json:"etag"`
	Name                   string                  `json:"name"`
	Enabled                bool                    `json:"enabled"`
	Scope                  string                  `json:"scope" required:"false" enum:"all,sources" doc:"all: the guide is matched to the channels of every live source. sources: to those of source_ids alone, and for them it goes before a guide whose scope is all. Servers that predate it omit this and source_ids; read an absent value as all"`
	SourceIDs              []ID                    `json:"source_ids" required:"false" doc:"The live sources the guide is limited to, in id order; empty, never null. Empty with scope all, and with scope sources once every one of them was deleted: the guide then matches no channel"`
	ConfigPresent          bool                    `json:"config_present"`
	AddressOrigin          string                  `json:"address_origin,omitempty" doc:"The scheme, host and port of the stored address, to tell which provider or device it is. The rest of the address, which can hold account details, is never returned. Absent for a file, and when no address is stored" example:"https://lists.example"`
	AddressFile            string                  `json:"address_file,omitempty" doc:"The file the source is read from, by its path inside the server's TV import directory. Absent for a web address, and when no address is stored" example:"lists/home.m3u"`
	RefreshIntervalSeconds int                     `json:"refresh_interval_seconds"`
	Status                 string                  `json:"status" enum:"never_refreshed,ok,failed,held" doc:"A held refresh would remove most channels or programs, or replace future shows with an expired schedule. The held field gives the counts."`
	StatusCode             string                  `json:"status_code,omitempty" enum:"unreachable,denied,blocked_address,unsupported_format,too_large,no_channels,file_not_found,store_failed,shrank,expired"`
	Held                   *AdminTVGuideSourceHeld `json:"held,omitempty" doc:"Present while status is held"`
	LastRefreshAt          *Instant                `json:"last_refresh_at,omitempty" doc:"When the last refresh finished, whether it was applied, failed or was held"`
	LastSuccessAt          *Instant                `json:"last_success_at,omitempty" doc:"When a refresh was last read and applied: how old the listings the server has are. A refresh that failed or was held does not move it. Absent when none was applied since the server began to record it"`
	FailingSince           *Instant                `json:"failing_since,omitempty" doc:"When the first of the refreshes that have failed in a row did. Absent while status is not failed"`
	ConsecutiveFailures    int                     `json:"consecutive_failures,omitempty" minimum:"1" doc:"How many refreshes in a row have failed, those an administrator started included. Absent while status is not failed"`
	NextRetryAt            *Instant                `json:"next_retry_at,omitempty" doc:"While status is failed: when the server tries again by itself, 5, 15, 30 and then 60 minutes after a failure and never later than refresh_interval_seconds after it. A time that has passed means a try is due or running. Absent when nothing is scheduled: the source is off, or refresh_interval_seconds is 0"`
	MissingFile            string                  `json:"missing_file,omitempty" doc:"With status_code file_not_found: the file that is not there, by its path inside the server's TV import directory (import_dir in getAdminTVSettings). Never an address" example:"lists/channels.txt"`
	ChannelsLost           *int                    `json:"channels_lost,omitempty" minimum:"0" doc:"Of the last applied refresh: live channels that had listings from this guide before it and are not in what it read. Each keeps the listings it had until they run out, or until several refreshes in a row leave it out. Absent when no refresh was applied since the server began to count"`
	ChannelsGained         *int                    `json:"channels_gained,omitempty" minimum:"0" doc:"Of the last applied refresh: live channels that got listings from this guide and had none from it before. Absent as channels_lost is"`
	ChannelCount           int                     `json:"channel_count" minimum:"0" doc:"Channels the document listed at its last refresh"`
	ProgramCount           int                     `json:"program_count" minimum:"0"`
	CreatedAt              Instant                 `json:"created_at"`
	UpdatedAt              Instant                 `json:"updated_at"`
}

// AdminTVGuideSourceBody creates a guide source, or changes the members it
// carries. The address is one thing: url or file, with headers and
// allow_private. Sending url or file replaces all of it, and since headers
// are never returned they must be sent again with a new address. headers or
// allow_private without url or file is refused, because the stored address
// cannot be read back to keep it.
type AdminTVGuideSourceBody struct {
	Name *string `json:"name,omitempty" minLength:"1" maxLength:"200" doc:"Required to create"`
	// Created turned off unless this says otherwise.
	Enabled *bool `json:"enabled,omitempty"`
	AdminTVLocation
	Headers                map[string]string `json:"headers,omitempty" maxProperties:"16" doc:"Write-only"`
	AllowPrivate           *bool             `json:"allow_private,omitempty"`
	RefreshIntervalSeconds *int              `json:"refresh_interval_seconds,omitempty" minimum:"0" maximum:"604800" doc:"0, or 900 to 604800; 43200 when a new source omits it"`
	// Scope and SourceIDs are one thing too: sent together, they replace it.
	Scope     *string `json:"scope,omitempty" enum:"all,sources" doc:"The live sources whose channels the guide is matched to: every one (all, what a new guide source without it gets) or those of source_ids alone (sources)"`
	SourceIDs *[]ID   `json:"source_ids,omitempty" maxItems:"1000" doc:"Sent with scope sources, and required there: at least one live source, each once. Replaces the list"`
}

// AdminTVGuideChannel is a channel as a guide document lists it.
type AdminTVGuideChannel struct {
	Key          string   `json:"key"`
	DisplayNames []string `json:"display_names" doc:"Empty, never null"`
}

// AdminTVChannelGuideBody sets one channel's guide mapping.
type AdminTVChannelGuideBody struct {
	Match              string `json:"match" enum:"override,off,auto" doc:"override: use guide_source_id and channel_key, whatever a refresh would match. off: the channel has no guide. auto: forget the choice and match at once by guide id, then by name, as every refresh does"`
	GuideSourceID      ID     `json:"guide_source_id,omitempty" doc:"Required with override"`
	ChannelKey         string `json:"channel_key,omitempty" maxLength:"512" doc:"Required with override"`
	PlaceholderSeconds *int   `json:"placeholder_seconds,omitempty" minimum:"0" maximum:"86400" doc:"0, or 60 to 86400; the channel keeps its value when omitted"`
}

// AdminTVRefreshOutcome is what a source refresh did.
type AdminTVRefreshOutcome struct {
	Added     int                  `json:"added"`
	Updated   int                  `json:"updated"`
	Absent    int                  `json:"absent" doc:"Channels the source no longer lists, now marked absent"`
	Removed   int                  `json:"removed" doc:"Channels deleted: absent for longer than the source keeps them (remove_unlisted_after_days)"`
	Unchanged int                  `json:"unchanged"`
	Rejected  []AdminTVReasonCount `json:"rejected" doc:"Empty, never null"`
}

// AdminTVPublishOutcome is what a guide refresh published.
type AdminTVPublishOutcome struct {
	Channels int `json:"channels"`
	Programs int `json:"programs"`
	Capped   int `json:"capped" doc:"Programs left out because a channel had more than 500 in 24 hours"`
}

// AdminTVJob is one refresh, running in the background. It cannot be
// canceled, and has no cancelable member to say so.
type AdminTVJob struct {
	ID         ID                     `json:"id"`
	Kind       string                 `json:"kind" enum:"source_refresh,guide_refresh"`
	TargetID   ID                     `json:"target_id" doc:"The source or guide source"`
	State      string                 `json:"state" enum:"queued,running,succeeded,failed"`
	Terminal   bool                   `json:"terminal" doc:"True once the job has ended, in whatever state: stop polling by this, not by a list of states"`
	Failure    string                 `json:"failure,omitempty" enum:"unreachable,timed_out,download_timed_out,denied,blocked_address,unsupported_format,too_large,no_channels,file_not_found,store_failed"`
	CreatedAt  Instant                `json:"created_at"`
	FinishedAt *Instant               `json:"finished_at,omitempty"`
	Refresh    *AdminTVRefreshOutcome `json:"refresh,omitempty" doc:"Present for a source refresh that succeeded"`
	Publish    *AdminTVPublishOutcome `json:"publish,omitempty" doc:"Present for a guide refresh that succeeded"`
	Held       *AdminTVHeldOutcome    `json:"held,omitempty" doc:"Present for a refresh the shrink gate held: it succeeded, and nothing it read was applied"`
	Forced     bool                   `json:"forced" doc:"A refresh sent with force: what it reads is applied past the shrink gate. Failed, it applied nothing, and no later refresh is forced"`
}

// AdminTVSourceHeld is what a source's held refresh read.
type AdminTVSourceHeld struct {
	Listed int     `json:"listed" minimum:"0" doc:"Channels the held lineup lists; the source keeps present_count"`
	Absent int     `json:"absent" minimum:"0" doc:"Present channels the held lineup would mark absent"`
	New    int     `json:"new" minimum:"0" doc:"Channels the held lineup lists that are not present: applied, a new one is added turned on or off as the source's new_channels says"`
	Since  Instant `json:"since" doc:"When the source was first held, of the refreshes held since one was last applied"`
}

// AdminTVGuideSourceHeld is what a guide source's held refresh read.
type AdminTVGuideSourceHeld struct {
	Channels int     `json:"channels" minimum:"0" doc:"Channels the held document holds; the guide keeps channel_count"`
	Programs int     `json:"programs" minimum:"0" doc:"Programs the held document holds; the guide keeps program_count"`
	Since    Instant `json:"since" doc:"When the source was first held, of the refreshes held since one was last published"`
}

// AdminTVHeldOutcome is a held refresh: what the source has, and what the
// refresh read.
type AdminTVHeldOutcome struct {
	Code         string  `json:"code" enum:"shrank,rekeyed,expired" doc:"The source's status_code. A short document gives shrank, a lineup whose channels all changed identity gives rekeyed and a guide with no current or upcoming shows gives expired."`
	From         int     `json:"from" minimum:"0" doc:"A source's present channels, or a guide's channels"`
	To           int     `json:"to" minimum:"0" doc:"What the refresh read of them"`
	Absent       *int    `json:"absent,omitempty" minimum:"0" doc:"A source refresh's: present channels it would mark absent"`
	New          *int    `json:"new,omitempty" minimum:"0" doc:"A source refresh's: channels it lists that are not present"`
	FromPrograms *int    `json:"from_programs,omitempty" minimum:"0" doc:"A guide refresh's: the guide's programs"`
	ToPrograms   *int    `json:"to_programs,omitempty" minimum:"0" doc:"A guide refresh's: the programs it read, 0 included"`
	Since        Instant `json:"since" doc:"When the source was first held"`
}

type AdminTVSourceIDInput struct {
	SourceID    string `path:"source_id" maxLength:"64"`
	IfMatch     string `header:"If-Match"`
	IfNoneMatch string `header:"If-None-Match"`
}
type AdminTVSourceGetInput struct {
	SourceID string `path:"source_id" maxLength:"64"`
}

// AdminTVSourceRefreshInput names a source to read again.
type AdminTVSourceRefreshInput struct {
	SourceID string `path:"source_id" maxLength:"64"`
	Force    bool   `query:"force" doc:"Apply what this refresh reads even when it would mark most of the source's channels absent (status held). Recorded in the audit log. This refresh only: it does not join one running without force, and if it fails nothing is applied and no later refresh is forced. Refused to a scoped API key"`
}
type AdminTVSourceCreateInput struct {
	RawBody []byte
	Body    AdminTVSourceCreate
}
type AdminTVSourcePatchInput struct {
	RawBody     []byte
	SourceID    string `path:"source_id" maxLength:"64"`
	IfMatch     string `header:"If-Match"`
	IfNoneMatch string `header:"If-None-Match"`
	Body        AdminTVSourcePatch
}

// AdminTVAddressLookup is an address about to be stored.
type AdminTVAddressLookup struct {
	URL string `json:"url" format:"uri" minLength:"1" maxLength:"2048" doc:"An http or https address. It is compared and not stored, logged or fetched"`
}

// AdminTVAddressMatch says what is read from an address already.
type AdminTVAddressMatch struct {
	ID *ID `json:"id,omitempty" doc:"The source, or guide source, read from the very address: scheme and host in any case, and the query's members in any order, as one address. Absent when none is"`
}
type AdminTVAddressLookupInput struct {
	Body AdminTVAddressLookup
}
type AdminTVAddressLookupOutput struct {
	Body AdminTVAddressMatch
}

type AdminTVSourceTestInput struct {
	RawBody []byte
	Body    AdminTVSourceTest
}
type AdminTVSourceOutput struct {
	ETag string `header:"ETag"`
	Body AdminTVSource
}
type AdminTVSourceCreatedOutput struct {
	Location string `header:"Location"`
	ETag     string `header:"ETag"`
	Body     AdminTVSource
}
type AdminTVSourceListOutput struct{ Body Collection[AdminTVSource] }
type AdminTVSourceTestOutput struct{ Body AdminTVSourceTestResult }
type AdminTVTunerListOutput struct {
	Body Collection[AdminTVDiscoveredTuner]
}
type AdminTVSourceChannelListOutput struct {
	Body AdminTVSourceChannelList
}

type AdminTVSourceChannelOutput struct {
	ETag string `header:"ETag"`
	Body AdminTVSourceChannel
}
type AdminTVJobInput struct {
	JobID       string `path:"job_id" maxLength:"64"`
	IfMatch     string `header:"If-Match"`
	IfNoneMatch string `header:"If-None-Match"`
}
type AdminTVJobOutput struct {
	Status     int
	ETag       string `header:"ETag"`
	Location   string `header:"Location"`
	RetryAfter string `header:"Retry-After"`
	Body       AdminTVJob
}

// adminTVJobPoll is the Retry-After of a job that has not ended.
const adminTVJobPoll = "2"

// adminTVJobOutput answers a job, and when to read it again while it runs.
func adminTVJobOutput(ctx context.Context, job livetv.Job) (*AdminTVJobOutput, EntityTag) {
	out := &AdminTVJobOutput{Body: adminTVJobOf(job)}
	if !out.Body.Terminal {
		out.RetryAfter = adminTVJobPoll
	}
	// Nothing a job answers changes but with its state.
	tag := RenderETag(adminTVScope(ctx, "admin-tv-jobs"), job.ID+"/"+string(job.State), 1)
	out.ETag = tag.String()
	return out, tag
}

// adminTVJobAccepted answers a refresh that was asked for with its job.
func adminTVJobAccepted(ctx context.Context, job livetv.Job) *AdminTVJobOutput {
	out, _ := adminTVJobOutput(ctx, job)
	out.Status, out.Location = http.StatusAccepted, Prefix+"/admin/tv/jobs/"+job.ID
	return out
}

type AdminTVGuideSourceGetInput struct {
	GuideSourceID string `path:"guide_source_id" maxLength:"64"`
}

// AdminTVGuideSourceRefreshInput names a guide source to read again.
type AdminTVGuideSourceRefreshInput struct {
	GuideSourceID string `path:"guide_source_id" maxLength:"64"`
	Force         bool   `query:"force" doc:"Publish what this refresh reads even when it would drop most of the guide's channels or programs (status held). Recorded in the audit log. This refresh only: it does not join one running without force, and if it fails nothing is published and no later refresh is forced. Refused to a scoped API key"`
}
type AdminTVGuideSourceIDInput struct {
	GuideSourceID string `path:"guide_source_id" maxLength:"64"`
	IfMatch       string `header:"If-Match"`
	IfNoneMatch   string `header:"If-None-Match"`
}
type AdminTVGuideChannelsInput struct {
	GuideSourceID string `path:"guide_source_id" maxLength:"64"`
	Search        string `query:"q" maxLength:"200" doc:"Keep channels whose key or a display name holds this"`
	Limit         int    `query:"limit" minimum:"1" maximum:"200" default:"100" doc:"Page size; default 100, maximum 200"`
	Cursor        string `query:"cursor" doc:"Opaque cursor from page.next_cursor"`
}

// adminTVGuideChannelKey is where a page of guide channels continues.
type adminTVGuideChannelKey struct {
	Key string `json:"k"`
}

type AdminTVGuideSourceCreateInput struct {
	RawBody []byte
	Body    AdminTVGuideSourceBody
}
type AdminTVGuideSourcePatchInput struct {
	RawBody       []byte
	GuideSourceID string `path:"guide_source_id" maxLength:"64"`
	IfMatch       string `header:"If-Match"`
	IfNoneMatch   string `header:"If-None-Match"`
	Body          AdminTVGuideSourceBody
}
type AdminTVGuideSourceOutput struct {
	ETag string `header:"ETag"`
	Body AdminTVGuideSource
}
type AdminTVGuideSourceCreatedOutput struct {
	Location string `header:"Location"`
	ETag     string `header:"ETag"`
	Body     AdminTVGuideSource
}
type AdminTVGuideSourceListOutput struct {
	Body Collection[AdminTVGuideSource]
}
type AdminTVGuideChannelListOutput struct {
	Body Collection[AdminTVGuideChannel]
}
type AdminTVChannelGuideInput struct {
	RawBody     []byte
	ChannelID   string `path:"channel_id" maxLength:"64"`
	IfMatch     string `header:"If-Match"`
	IfNoneMatch string `header:"If-None-Match"`
	Body        AdminTVChannelGuideBody
}

const (
	adminTVSourceNoun      = "TV source"
	adminTVGuideSourceNoun = "TV guide source"
	adminTVJobNoun         = "TV job"

	// adminTVMatchSharedID is livetv.GuideMatchSharedID on the wire.
	adminTVMatchSharedID = "shared_guide_id"
)

func adminTVSourceTag(ctx context.Context, s livetv.Source) EntityTag {
	return RenderETag(adminTVScope(ctx, "admin-tv-sources"), s.ID, s.Revision)
}

func adminTVGuideSourceTag(ctx context.Context, s livetv.GuideSource) EntityTag {
	return RenderETag(adminTVScope(ctx, "admin-tv-guide-sources"), s.ID, s.Revision)
}

func adminTVSourceOf(ctx context.Context, s livetv.Source) AdminTVSource {
	var held *AdminTVSourceHeld
	if h := s.Held; h != nil {
		held = &AdminTVSourceHeld{Listed: h.Listed, Absent: h.Absent, New: h.New, Since: NewInstant(h.Since)}
	}
	return AdminTVSource{
		Held: held,
		ID:   ID(s.ID), ETag: adminTVSourceTag(ctx, s).String(), Kind: string(s.Kind), Name: s.Name, Enabled: s.Enabled,
		ConfigPresent: s.ConfigPresent, AddressOrigin: s.AddressOrigin, AddressFile: s.AddressFile, StreamLimit: s.StreamLimit, NumberMode: string(s.NumberMode), NumberStart: s.NumberStart,
		NewChannels: string(s.NewChannels), FollowedGroups: NonNil(s.FollowedGroups), TurnedOn: s.TurnedOn,
		RemoveUnlistedAfterDays: s.RemoveUnlistedAfterDays, ChangesHeavily: s.ChangesHeavily, InferProgramKinds: s.InferProgramKinds,
		RefreshIntervalSeconds: int(s.RefreshInterval / time.Second), DeviceID: s.DeviceID,
		Status: string(s.Status), StatusCode: s.StatusCode, LastRefreshAt: instantPtr(s.LastRefreshAt),
		LastSuccessAt: instantPtr(s.LastSuccessAt), FailingSince: instantPtr(s.FailingSince), ConsecutiveFailures: s.Failures,
		NextRetryAt: instantPtr(s.NextRetryAt(s.Status, s.Enabled && s.ConfigPresent, s.LastRefreshAt, s.RefreshInterval)), MissingFile: s.MissingFile,
		ChannelCount: s.ChannelCount, PresentCount: s.PresentCount, EnabledCount: s.EnabledCount, PresentEnabledCount: s.PresentEnabledCount,
		MappedCount: s.MappedCount, UnmappedCount: s.UnmappedCount, RemovalDueCount: s.RemovalDue,
		RemovalStalled: s.RemovalStalled,
		CreatedAt:      NewInstant(s.CreatedAt), UpdatedAt: NewInstant(s.UpdatedAt),
	}
}

// The values of a guide source's scope member.
const (
	adminTVGuideScopeAll     = "all"
	adminTVGuideScopeSources = "sources"
)

func adminTVGuideSourceOf(ctx context.Context, s livetv.GuideSource) AdminTVGuideSource {
	var held *AdminTVGuideSourceHeld
	if h := s.Held; h != nil {
		held = &AdminTVGuideSourceHeld{Channels: h.Channels, Programs: h.Programs, Since: NewInstant(h.Since)}
	}
	scope, sourceIDs := adminTVGuideScopeAll, make([]ID, 0, len(s.Scope.SourceIDs))
	if s.Scope.Limited {
		scope = adminTVGuideScopeSources
	}
	for _, id := range s.Scope.SourceIDs {
		sourceIDs = append(sourceIDs, ID(id))
	}
	return AdminTVGuideSource{
		Held: held,
		ID:   ID(s.ID), ETag: adminTVGuideSourceTag(ctx, s).String(), Name: s.Name, Enabled: s.Enabled, ConfigPresent: s.ConfigPresent, AddressOrigin: s.AddressOrigin, AddressFile: s.AddressFile,
		RefreshIntervalSeconds: int(s.RefreshInterval / time.Second), Status: string(s.Status), StatusCode: s.StatusCode,
		LastRefreshAt: instantPtr(s.LastRefreshAt), ChannelCount: s.ChannelCount, ProgramCount: s.ProgramCount,
		LastSuccessAt: instantPtr(s.LastSuccessAt), FailingSince: instantPtr(s.FailingSince), ConsecutiveFailures: s.Failures,
		NextRetryAt: instantPtr(s.NextRetryAt(s.Status, s.Enabled && s.ConfigPresent, s.LastRefreshAt, s.RefreshInterval)), MissingFile: s.MissingFile,
		ChannelsLost: s.ChannelsLost, ChannelsGained: s.ChannelsGained, Scope: scope, SourceIDs: sourceIDs,
		CreatedAt: NewInstant(s.CreatedAt), UpdatedAt: NewInstant(s.UpdatedAt),
	}
}

func adminTVReasonCounts(rejected map[livetv.RejectReason]int) []AdminTVReasonCount {
	out := make([]AdminTVReasonCount, 0, len(rejected))
	for reason, count := range rejected {
		if count > 0 {
			out = append(out, AdminTVReasonCount{Reason: string(reason), Count: count})
		}
	}
	slices.SortFunc(out, func(a, b AdminTVReasonCount) int { return strings.Compare(a.Reason, b.Reason) })
	return out
}

func adminTVGuideMappingOf(m livetv.GuideMapping) AdminTVGuideMapping {
	out := AdminTVGuideMapping{Match: string(m.Match), ChannelKey: m.ChannelKey, PlaceholderSeconds: int(m.Placeholder / time.Second)}
	switch m.Match {
	case livetv.GuideMatchOverride, livetv.GuideMatchID, livetv.GuideMatchName, livetv.GuideMatchOff, livetv.GuideMatchNone:
	case livetv.GuideMatchSharedID:
		out.Match = adminTVMatchSharedID
	default:
		// Unmatched, as the contract says of any other value.
		out.Match, out.ChannelKey = string(livetv.GuideMatchNone), ""
		m.GuideSourceID = ""
	}
	if m.GuideSourceID != "" {
		out.GuideSourceID = new(ID(m.GuideSourceID))
	}
	return out
}

func adminTVSourceChannelOf(ctx context.Context, c livetv.SourceChannel) AdminTVSourceChannel {
	return AdminTVSourceChannel{
		ChannelID: ID(c.ID), ETag: adminTVChannelTag(ctx, c.Channel).String(), Name: c.Name, Number: c.Number, Enabled: c.Enabled,
		Present: c.Present, LogoURL: c.LogoURL, SourceName: c.SourceName, SourceNumber: c.SourceNumber,
		SourceGroup: c.SourceGroup, ProgramKind: string(c.ProgramKind), NameOverridden: c.NameOverridden, NumberOverridden: c.NumberOverridden, GuideID: c.GuideID,
		LastSeenAt: instantPtr(c.LastSeenAt), RemovalInSeconds: removalSeconds(c.RemovalIn), VideoCodec: c.VideoCodec, AudioCodec: c.AudioCodec, Unsupported: c.Unsupported,
		UnsupportedSince: instantPtr(c.UnsupportedAt),
		Guide:            adminTVGuideMappingOf(c.Guide),
	}
}

// adminTVForceAllowed refuses force to a scoped API key: applying a
// refresh past the shrink gate can take a source's whole lineup away, which
// needs what an edit of the source needs, an unscoped caller. The
// admin:tv:refresh scope, for a scheduler, refreshes without it.
func adminTVForceAllowed(ctx context.Context) error {
	if claims := claimsFrom(ctx); claims == nil || len(claims.APIKeyScopes) > 0 {
		return NewProblem(TypePermissionDenied, "Force needs an unscoped caller, as an edit of the source does; a scoped API key may refresh without it.")
	}
	return nil
}

func adminTVJobOf(j livetv.Job) AdminTVJob {
	out := AdminTVJob{ID: ID(j.ID), Kind: string(j.Kind), TargetID: ID(j.TargetID), State: string(j.State), Terminal: j.FinishedAt != nil, Failure: j.FailureCode,
		CreatedAt: NewInstant(j.CreatedAt), FinishedAt: instantPtr(j.FinishedAt), Forced: j.Forced}
	if r := j.Refresh; r != nil {
		out.Refresh = &AdminTVRefreshOutcome{Added: r.Added, Updated: r.Updated, Absent: r.Absent, Removed: r.Removed, Unchanged: r.Unchanged,
			Rejected: adminTVReasonCounts(r.Rejected)}
	}
	if p := j.Publish; p != nil {
		out.Publish = &AdminTVPublishOutcome{Channels: p.Channels, Programs: p.Programs, Capped: p.Capped}
	}
	if h := j.Held; h != nil {
		out.Held = &AdminTVHeldOutcome{Code: h.Code, From: h.From, To: h.To, Since: NewInstant(h.Since)}
		if j.Kind == livetv.JobGuideRefresh {
			out.Held.FromPrograms, out.Held.ToPrograms = new(h.FromPrograms), new(h.ToPrograms)
		} else {
			out.Held.Absent, out.Held.New = new(h.Absent), new(h.New)
		}
	}
	return out
}

func adminTVHeaders(headers map[string]string) map[string]livetv.Secret {
	if len(headers) == 0 {
		return nil
	}
	out := make(map[string]livetv.Secret, len(headers))
	for name, value := range headers {
		out[name] = livetv.NewSecret(value)
	}
	return out
}

func (l AdminTVLocation) location() livetv.Location {
	return livetv.Location{URL: livetv.NewSecret(l.URL), File: l.File}
}

// adminTVSourceConfig is the config a body's tuner or playlist member gives,
// nil when it gives neither. Which one a kind needs, and what a valid one
// is, the service decides.
func adminTVSourceConfig(tuner *AdminTVTunerConfig, playlist *AdminTVPlaylistConfig) *livetv.SourceConfig {
	if tuner == nil && playlist == nil {
		return nil
	}
	config := &livetv.SourceConfig{}
	if tuner != nil {
		config.Tuner = &livetv.TunerConfig{BaseURL: livetv.NewSecret(tuner.BaseURL), DeviceID: tuner.DeviceID}
	}
	if playlist != nil {
		config.Playlist = &livetv.PlaylistConfig{Location: playlist.location(), Headers: adminTVHeaders(playlist.Headers), AllowPrivate: playlist.AllowPrivate}
	}
	return config
}

func adminTVSeconds(seconds *int) *time.Duration {
	if seconds == nil {
		return nil
	}
	return new(time.Duration(*seconds) * time.Second)
}

func (b AdminTVSourcePatch) edit() livetv.SourceEdit {
	edit := livetv.SourceEdit{Name: b.Name, Enabled: b.Enabled, Config: adminTVSourceConfig(b.Tuner, b.Playlist),
		StreamLimit: b.StreamLimit, NumberStart: b.NumberStart, RefreshInterval: adminTVSeconds(b.RefreshIntervalSeconds)}
	if b.NumberMode != nil {
		edit.NumberMode = new(livetv.NumberMode(*b.NumberMode))
	}
	if b.NewChannels != nil {
		edit.NewChannels = new(livetv.NewChannels(*b.NewChannels))
	}
	edit.FollowedGroups = b.FollowedGroups
	edit.RemoveUnlistedAfterDays, edit.ChangesHeavily, edit.InferProgramKinds = b.RemoveUnlistedAfterDays, b.ChangesHeavily, b.InferProgramKinds
	return edit
}

// edit is the body as the service takes it. An address is replaced only
// whole: a body that names a url or a file gives a new config, and one that
// names neither keeps the stored one untouched.
func (b AdminTVGuideSourceBody) edit() (livetv.GuideSourceEdit, *Problem) {
	edit := livetv.GuideSourceEdit{Name: b.Name, Enabled: b.Enabled, RefreshInterval: adminTVSeconds(b.RefreshIntervalSeconds)}
	if p := b.problem(locationBody); p != nil {
		return livetv.GuideSourceEdit{}, p
	}
	if b.URL != "" || b.File != "" {
		edit.Config = &livetv.GuideSourceConfig{Location: b.location(), Headers: adminTVHeaders(b.Headers), AllowPrivate: b.AllowPrivate != nil && *b.AllowPrivate}
	}
	if b.Scope != nil {
		edit.Scope = &livetv.GuideScope{Limited: *b.Scope == adminTVGuideScopeSources}
		if b.SourceIDs != nil {
			for _, id := range *b.SourceIDs {
				edit.Scope.SourceIDs = append(edit.Scope.SourceIDs, string(id))
			}
		}
	}
	return edit, nil
}

func (b AdminTVGuideSourceBody) problem(at string) *Problem {
	switch {
	case b.URL != "" && b.File != "":
		return validationProblem(at+".file", codeInvalid, "send url or file, not both")
	case b.URL == "" && b.File == "" && (len(b.Headers) > 0 || b.AllowPrivate != nil):
		return validationProblem(at+".url", codeRequired, "headers and allow_private belong to an address: send them with url or file, which replaces the address whole")
	case b.Scope == nil && b.SourceIDs != nil:
		return validationProblem(at+".scope", codeRequired, "source_ids is sent with scope sources")
	case b.Scope != nil && *b.Scope == adminTVGuideScopeSources && (b.SourceIDs == nil || len(*b.SourceIDs) == 0):
		return validationProblem(at+".source_ids", codeRequired, "scope sources names at least one live source")
	case b.Scope != nil && *b.Scope == adminTVGuideScopeAll && b.SourceIDs != nil && len(*b.SourceIDs) > 0:
		return validationProblem(at+".source_ids", codeInvalid, "scope all takes no source_ids")
	}
	return nil
}

// adminTVPlaylistProblem refuses a playlist member that names no address or
// two.
func adminTVPlaylistProblem(playlist *AdminTVPlaylistConfig, tuner *AdminTVTunerConfig, at string) *Problem {
	switch {
	case playlist != nil && playlist.URL != "" && playlist.File != "":
		return validationProblem(at+".playlist.file", codeInvalid, "send url or file, not both")
	case playlist != nil && playlist.URL == "" && playlist.File == "":
		return validationProblem(at+".playlist.url", codeRequired, "a playlist is read from a url or a file")
	case tuner != nil && tuner.DeviceID == "" && tuner.BaseURL == "":
		return validationProblem(at+".tuner.device_id", codeRequired, "a tuner is named by device_id or base_url")
	case tuner != nil && playlist != nil:
		return validationProblem(at+".playlist", codeInvalid, "a source is a tuner or a playlist, not both")
	}
	return nil
}

func adminTVAddressMatch(id string, err error) (*AdminTVAddressLookupOutput, error) {
	if err != nil {
		return nil, liveProblem(err, adminTVSourceNoun)
	}
	out := &AdminTVAddressLookupOutput{}
	if id != "" {
		out.Body.ID = new(ID(id))
	}
	return out, nil
}

// The three groups of admin live operations, by the service each needs.
func (reg *Registry) hasSources() bool { return reg.deps.AdminTVSources != nil }
func (reg *Registry) hasGuide() bool   { return reg.deps.AdminTVGuide != nil }
func (reg *Registry) hasStreams() bool { return reg.deps.AdminTVStreams != nil }
func (reg *Registry) hasJobs() bool    { return reg.deps.AdminTVJobs != nil }

func (reg *Registry) adminTVLiveOperation(present func() bool, method, path, id, summary string, errs ...int) Operation {
	op := adminTVOperation(method, path, id, summary)
	op.Errors = append(op.Errors, errs...)
	return reg.requireLive(op, present)
}

func (reg *Registry) adminTVLiveGuarded(present func() bool, method, path, id, summary string, errs ...int) Operation {
	return reg.requireLive(adminTVGuardedOperation(method, path, id, summary, errs...), present)
}

func registerAdminTVLive(reg *Registry) {
	registerAdminTVSources(reg)
	registerAdminTVSourceActions(reg)
	registerAdminTVSourceReads(reg)
	registerAdminTVGuideSources(reg)
	registerAdminTVGuideActions(reg)
	registerAdminTVLiveHistory(reg)
	registerAdminTVPerformance(reg)
	registerAdminTVStreams(reg)
}

func registerAdminTVSources(reg *Registry) {
	Register(reg, reg.adminTVLiveOperation(reg.hasSources, http.MethodGet, "/sources", "listAdminTVSources",
		"List the server's live sources: tuners and playlists. The built-in source of scheduled channels is not one of them. A server holds at most 20."),
		func(ctx context.Context, _ *struct{}) (*AdminTVSourceListOutput, error) {
			svc := reg.deps.AdminTVSources
			sources, err := svc.ListSources(ctx)
			if err != nil {
				return nil, liveProblem(err, adminTVSourceNoun)
			}
			items := make([]AdminTVSource, 0, len(sources))
			for _, source := range sources {
				items = append(items, adminTVSourceOf(ctx, source))
			}
			return &AdminTVSourceListOutput{Body: NewCollection(items)}, nil
		})

	create := reg.adminTVLiveOperation(reg.hasSources, http.MethodPost, "/sources", "createAdminTVSource",
		"Add a network tuner or a playlist of transport stream or HLS channels. It starts off with no channels. Test it, refresh it, then turn it on. Addresses are encrypted and never returned. Tuners use private addresses on their device. Playlists need allow_private for private networks. A manual tuner, or a URL playlist with allow_private, may reach this server only on its configured host and explicit port, excluding blocked local ports. Loopback, link-local and metadata stay refused. Duplicate tuners or a twenty-first source answer 409.", http.StatusConflict)
	create.DefaultStatus = http.StatusCreated
	Register(reg, create, func(ctx context.Context, in *AdminTVSourceCreateInput) (*AdminTVSourceCreatedOutput, error) {
		svc := reg.deps.AdminTVSources
		if p := rejectNonNullableNulls(in.RawBody, nil); p != nil {
			return nil, p
		}
		if p := adminTVPlaylistProblem(in.Body.Playlist, in.Body.Tuner, locationBody); p != nil {
			return nil, p
		}
		edit := AdminTVSourcePatch{Name: &in.Body.Name, Enabled: in.Body.Enabled, Tuner: in.Body.Tuner, Playlist: in.Body.Playlist,
			StreamLimit: in.Body.StreamLimit, NumberMode: in.Body.NumberMode, NumberStart: in.Body.NumberStart,
			NewChannels: in.Body.NewChannels, RefreshIntervalSeconds: in.Body.RefreshIntervalSeconds,
			RemoveUnlistedAfterDays: in.Body.RemoveUnlistedAfterDays, ChangesHeavily: in.Body.ChangesHeavily, InferProgramKinds: in.Body.InferProgramKinds}.edit()
		if in.Body.FollowedGroups != nil {
			edit.FollowedGroups = &in.Body.FollowedGroups
		}
		source, err := svc.CreateSource(ctx, tv.SourceKind(in.Body.Kind), edit)
		if err != nil {
			return nil, liveProblem(err, adminTVSourceNoun)
		}
		body := adminTVSourceOf(ctx, source)
		return &AdminTVSourceCreatedOutput{Location: Prefix + "/admin/tv/sources/" + source.ID, ETag: body.ETag, Body: body}, nil
	})

	Register(reg, reg.adminTVLiveOperation(reg.hasSources, http.MethodGet, "/sources/{source_id}", "getAdminTVSource",
		"Read one live source and the validator its writes take.", http.StatusNotFound),
		func(ctx context.Context, in *AdminTVSourceGetInput) (*AdminTVSourceOutput, error) {
			svc := reg.deps.AdminTVSources
			source, err := svc.GetSource(ctx, in.SourceID)
			if err != nil {
				return nil, liveProblem(err, adminTVSourceNoun)
			}
			body := adminTVSourceOf(ctx, source)
			return &AdminTVSourceOutput{ETag: body.ETag, Body: body}, nil
		})

	load := func(ctx context.Context, svc livetv.SourceAdmin, id string) func() (livetv.Source, EntityTag, error) {
		return func() (livetv.Source, EntityTag, error) {
			source, err := svc.GetSource(ctx, id)
			return source, adminTVSourceTag(ctx, source), err
		}
	}
	Register(reg, reg.adminTVLiveGuarded(reg.hasSources, http.MethodPatch, "/sources/{source_id}", "updateAdminTVSource",
		"Change a live source; omitted members keep their values. tuner or playlist replaces the whole address, its headers and allow_private with it. Turning the source off, or replacing its address, ends the streams of its channels at once. Replacing the configuration of an enabled source queues a refresh, even on a manual schedule. Status is never_refreshed until the new configuration has been tried. A source edited while off retrieves stale channel addresses when turned on. A tuner device another source already has answers 409.", http.StatusNotFound, http.StatusConflict),
		func(ctx context.Context, in *AdminTVSourcePatchInput) (*AdminTVSourceOutput, error) {
			svc := reg.deps.AdminTVSources
			if p := rejectNonNullableNulls(in.RawBody, nil); p != nil {
				return nil, p
			}
			if p := adminTVPlaylistProblem(in.Body.Playlist, in.Body.Tuner, locationBody); p != nil {
				return nil, p
			}
			updated, p := adminTVGuarded(in.IfMatch, in.IfNoneMatch, adminTVSourceNoun, load(ctx, svc, in.SourceID),
				func(current livetv.Source) (livetv.Source, error) {
					return svc.UpdateSource(ctx, current.ID, current.Revision, in.Body.edit())
				})
			if p != nil {
				return nil, p
			}
			body := adminTVSourceOf(ctx, updated)
			return &AdminTVSourceOutput{ETag: body.ETag, Body: body}, nil
		})

	Register(reg, reg.adminTVLiveGuarded(reg.hasSources, http.MethodDelete, "/sources/{source_id}", "deleteAdminTVSource",
		"Delete a live source with its channels, their guide rows, and every profile's favorites and collection places of them. Its streams end at once; logos uploaded for its channels are deleted from storage two days later. To keep the channels and stop them playing, turn the source off instead.", http.StatusNotFound),
		func(ctx context.Context, in *AdminTVSourceIDInput) (*struct{}, error) {
			svc := reg.deps.AdminTVSources
			_, p := adminTVGuarded(in.IfMatch, in.IfNoneMatch, adminTVSourceNoun, load(ctx, svc, in.SourceID),
				func(current livetv.Source) (struct{}, error) {
					return struct{}{}, svc.DeleteSource(ctx, current.ID, current.Revision)
				})
			return nil, problemOrNil(p)
		})
}

// problemOrNil keeps a nil *Problem from becoming a non-nil error.
func problemOrNil(p *Problem) error {
	if p == nil {
		return nil
	}
	return p
}

func adminTVTestResultOf(result livetv.TestResult) AdminTVSourceTestResult {
	return AdminTVSourceTestResult{OK: result.OK, Failure: result.Failure, ChannelCount: result.Channels, Capacity: result.Capacity,
		Rejected: adminTVReasonCounts(result.Rejected), DeviceID: result.DeviceID, Model: result.Model}
}

func registerAdminTVSourceActions(reg *Registry) {
	at := reg.adminTVLiveOperation(reg.hasSources, http.MethodPost, "/sources/lookup", "lookupAdminTVSourceAddress",
		"Say which source is read from an address already, before it is added a second time. The stored addresses are compared on the server and never returned.")
	at.DefaultStatus = http.StatusOK
	Register(reg, at, func(ctx context.Context, in *AdminTVAddressLookupInput) (*AdminTVAddressLookupOutput, error) {
		svc := reg.deps.AdminTVSources
		return adminTVAddressMatch(svc.SourceAt(ctx, livetv.NewSecret(in.Body.URL)))
	})

	draft := reg.adminTVLiveOperation(reg.hasSources, http.MethodPost, "/sources/test", "testAdminTVSourceDraft",
		"Test a source address before storing it: the server reaches it, reads its lineup and says what it found. It opens no stream and stores nothing. A source that cannot be read answers 200 with ok false and a failure code, never the source's own words.")
	draft.DefaultStatus = http.StatusOK
	Register(reg, draft, func(ctx context.Context, in *AdminTVSourceTestInput) (*AdminTVSourceTestOutput, error) {
		svc := reg.deps.AdminTVSources
		if p := rejectNonNullableNulls(in.RawBody, nil); p != nil {
			return nil, p
		}
		if p := adminTVPlaylistProblem(in.Body.Playlist, in.Body.Tuner, locationBody); p != nil {
			return nil, p
		}
		result, err := svc.TestSource(ctx, livetv.SourceTest{Kind: tv.SourceKind(in.Body.Kind), Config: adminTVSourceConfig(in.Body.Tuner, in.Body.Playlist)})
		if err != nil {
			return nil, liveProblem(err, adminTVSourceNoun)
		}
		return &AdminTVSourceTestOutput{Body: adminTVTestResultOf(result)}, nil
	})

	stored := reg.adminTVLiveOperation(reg.hasSources, http.MethodPost, "/sources/{source_id}/test", "testAdminTVSource",
		"Test a stored source with the address it has, as testAdminTVSourceDraft tests a draft.", http.StatusNotFound)
	stored.DefaultStatus = http.StatusOK
	Register(reg, stored, func(ctx context.Context, in *AdminTVSourceGetInput) (*AdminTVSourceTestOutput, error) {
		svc := reg.deps.AdminTVSources
		result, err := svc.TestSource(ctx, livetv.SourceTest{SourceID: in.SourceID})
		if err != nil {
			return nil, liveProblem(err, adminTVSourceNoun)
		}
		return &AdminTVSourceTestOutput{Body: adminTVTestResultOf(result)}, nil
	})

	refresh := reg.adminTVLiveOperation(reg.hasSources, http.MethodPost, "/sources/{source_id}/refresh", "refreshAdminTVSource",
		"Read a source's lineup again, in the background: new channels are added turned on or off as the source's new_channels says (off, on, or on in a followed group); known ones are updated and keep their ids and whether they are on, also when they come back after being absent; ones no longer listed are marked absent, and those whose remove_unlisted_after_days are up are deleted, by a refresh that follows a successful one while the source is on (remove_unlisted_after_days says which delete). The next start of a channel the server found it cannot play tries it again. It answers the job at once; getAdminTVJob reads its progress. A refresh already queued or running for the current source configuration answers that job. A refresh that would mark most of a source's channels absent (more than half of them, and at least 50) is held, unless the source has changes_heavily and the list still names one of its present channels: nothing is applied, the job succeeds with held, and the source's status is held until a refresh is back within bounds, the source's address is changed, or one is sent with force. A held refresh is never applied on its own. Force is refused (403) to a scoped API key.", http.StatusNotFound, http.StatusForbidden)
	refresh.DefaultStatus, refresh.RetrySafety = http.StatusAccepted, RetrySafetyCoalescing
	Register(reg, refresh, func(ctx context.Context, in *AdminTVSourceRefreshInput) (*AdminTVJobOutput, error) {
		svc := reg.deps.AdminTVSources
		refresh := svc.RefreshSource
		if in.Force {
			if p := adminTVForceAllowed(ctx); p != nil {
				return nil, p
			}
			refresh = svc.ForceRefreshSource
		}
		job, err := refresh(ctx, in.SourceID)
		if err != nil {
			return nil, liveProblem(err, adminTVSourceNoun)
		}
		return adminTVJobAccepted(ctx, job), nil
	})

	discover := reg.adminTVLiveOperation(reg.hasSources, http.MethodPost, "/sources/tuner/discover", "discoverAdminTVTuners",
		"Look for network tuners on the server's own network. It stores nothing; create a source with a found device's device_id. No address is returned.")
	discover.DefaultStatus = http.StatusOK
	// It changes nothing, so the same request can be sent again.
	discover.RetrySafety = RetrySafetyNaturalIdempotent
	Register(reg, discover, func(ctx context.Context, _ *struct{}) (*AdminTVTunerListOutput, error) {
		svc := reg.deps.AdminTVSources
		found, err := svc.DiscoverTuners(ctx)
		if err != nil {
			return nil, liveProblem(err, adminTVSourceNoun)
		}
		items := make([]AdminTVDiscoveredTuner, 0, len(found))
		for _, tuner := range found {
			item := AdminTVDiscoveredTuner{DeviceID: tuner.DeviceID, Model: tuner.Model, TunerCount: tuner.TunerCount}
			if tuner.AlreadyAdded != "" {
				item.SourceID = new(ID(tuner.AlreadyAdded))
			}
			items = append(items, item)
		}
		return &AdminTVTunerListOutput{Body: NewCollection(items)}, nil
	})

}

func registerAdminTVSourceReads(reg *Registry) {
	registerAdminTVSourceChannels(reg)

	poll := reg.adminTVLiveOperation(reg.hasJobs, http.MethodGet, "/jobs/{job_id}", "getAdminTVJob",
		"Read a source refresh or a guide refresh that runs in the background, whichever started it. Retry-After says when to read it again until terminal is true. The server that runs a job keeps it in memory, for an hour after it ends: a job that is gone, or whose server restarted, answers 404, and the source's own status and last_refresh_at say how its last refresh went.", http.StatusNotFound)
	poll.Conditional = true
	Register(reg, poll, func(ctx context.Context, in *AdminTVJobInput) (*AdminTVJobOutput, error) {
		job, err := reg.deps.AdminTVJobs.Get(in.JobID)
		if err != nil {
			return nil, liveProblem(err, adminTVJobNoun)
		}
		out, tag := adminTVJobOutput(ctx, job)
		if unchanged, p := EvaluateReadPreconditions(in.IfMatch, in.IfNoneMatch, tag); p != nil {
			return nil, p
		} else if unchanged {
			return NotModified(out, tag), nil
		}
		return out, nil
	})
}

// removalSeconds is a channel's removal_in_seconds: nil while it is listed.
func removalSeconds(in *time.Duration) *int64 {
	if in == nil {
		return nil
	}
	seconds := int64(*in / time.Second)
	return &seconds
}
