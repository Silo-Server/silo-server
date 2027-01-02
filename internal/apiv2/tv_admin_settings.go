package apiv2

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"net/http"
	"strconv"
	"strings"

	"github.com/Silo-Server/silo-server/internal/httpetag"
	"github.com/Silo-Server/silo-server/internal/tv"
)

// AdminTVSettingsService reads and writes the server's TV settings.
type AdminTVSettingsService interface {
	ReadAdminTVSettings(context.Context) (tv.AdminSettings, error)
	UpdateAdminTVSettings(context.Context, tv.SettingsPatch, func(tv.AdminSettings) error) (tv.AdminSettings, error)
}

// AdminTVSettings are the server-wide TV settings, defaults included.
type AdminTVSettings struct {
	Enabled                bool                   `json:"enabled" doc:"Whether TV channels are turned on. Off by default"`
	LiveEnabled            bool                   `json:"live_enabled" doc:"Whether live channels, ingested from a tuner or a playlist source, are turned on. Off by default, and without effect while enabled is false. While off, live channels stay out of lineups and sessions cannot start. Administrators may still refresh sources, and the server refreshes missing stream addresses"`
	TimeshiftWindowSeconds int                    `json:"timeshift_window_seconds" doc:"How far behind live a viewer may seek on a live channel; 0 turns timeshift off"`
	ScratchMaxBytes        int64                  `json:"scratch_max_bytes" doc:"Disk budget for live segments, in bytes"`
	LineupCacheMiB         int                    `json:"lineup_cache_mib,omitempty" minimum:"16" maximum:"4096" doc:"Memory each server may keep for viewers' lineups, in MiB: the channels every profile shares, read once, and each profile's own view of them. 256 by default, from 16 to 4096. Always present in this server's answers. Each server reads it within 30 seconds of a change" example:"256"`
	AccessMode             tv.AccessMode          `json:"access_mode,omitempty" enum:"everyone,restricted" doc:"Who reaches live TV channels. everyone (the default): every profile. restricted: a profile reaches a channel only through an allowance of its access group, its account or itself; an administrator's profiles reach every channel; with no allowance nobody else has Live. Ratings, advisory age and child profiles' grants apply in both. Always present in this server's answers"`
	ShowSourceGroups       *bool                  `json:"show_source_groups,omitempty" doc:"Whether viewers are offered the groups live sources put their channels in, beside the collections (listTVGroups). On by default. Off, listTVGroups is empty for every profile; a Home row or a collection made from a group keeps working. Always present in this server's answers"`
	LiveTieBreak           tv.LiveTieBreak        `json:"live_tie_break,omitempty" enum:"fewest_viewers,oldest" doc:"Which channel ends when a source is full, a higher-ranked stream needs a connection, and several channels rank lowest. fewest_viewers (the default): the one with the fewest viewers, then the one that started first. oldest: the one that started first. Always present in this server's answers"`
	ProgramImageStorage    tv.ProgramImageStorage `json:"program_image_storage,omitempty" enum:"server,bucket" doc:"Where the pictures guides name for programs are saved. server (the default): a folder on each server. bucket: the bucket artwork is kept in, one copy for all servers; offered only while getAdminTVProgramImages says bucket_available. It applies when a server restarts. Saved pictures are not moved: bucket copies are removed, and files in a folder an administrator chose are left. Always present in this server's answers"`
	ProgramImageDir        *string                `json:"program_image_dir,omitempty" doc:"The folder pictures are saved in on each server, as a full path; empty for the default, which getAdminTVProgramImages names. It applies when a server restarts. A write refuses a folder that holds or is inside a library or Silo's other data, or that the answering server cannot write to. Always present in this server's answers" example:"/var/lib/silo/cache/tv-program-images"`
	ProgramImageSaving     tv.ProgramImageSaving  `json:"program_image_saving,omitempty" enum:"viewed,ahead" doc:"When a picture is saved. viewed (the default): when someone first sees it. ahead: also those of programs in the next 24 hours, behind viewers' requests and up to three quarters of the limit; only with program_image_storage server. Always present in this server's answers"`
	ProgramImageMaxBytes   int64                  `json:"program_image_max_bytes,omitempty" doc:"How much the saved pictures may take, in bytes, on each server or in the bucket: 512 MiB by default, from 64 MiB to 1 TiB. The least recently used go first. Always present in this server's answers" example:"536870912"`
	// ImportDir and the two counts of live channels are read with the
	// settings, as RestrictedAccess is: facts of the server, which no write takes.
	ImportDir                  string `json:"import_dir,omitempty" doc:"The server's TV import directory (SILO_TV_IMPORT_DIR), where a source's file is looked for, as the server that answers sees it. Absent when the server has none: a source cannot then be a file" example:"/tv-import"`
	UnratedLiveChannelCount    *int   `json:"unrated_live_channel_count,omitempty" minimum:"0" doc:"How many live channels that are on have no content rating of their own. A profile with a rating limit is shown a live channel only while the channel's own rating, or the rating its guide gives a program, is within the limit, so it sees none of these unless their guide rates programs"`
	GuideRatedLiveChannelCount *int   `json:"guide_rated_live_channel_count,omitempty" minimum:"0" doc:"How many live channels that are on have a program on now or ahead with a rating the server can read. 0 means that no guide rates a program: a profile with a rating limit then sees none of the channels unrated_live_channel_count counts, unless it may watch unrated titles or a collection given to it holds them. Absent when the server cannot read the guide's ratings now"`
	// RestrictedAccess is read with the settings: the read's validator
	// covers it, a write's guard does not.
	RestrictedAccess *AdminTVRestrictedAccess `json:"restricted_access,omitempty" doc:"Counts of enabled administrators and accounts with configured allowances before channel and profile rules. Always present in this server's answers"`
}

// AdminTVRestrictedAccess counts configured allowances before profile rules.
type AdminTVRestrictedAccess struct {
	Accounts       int `json:"accounts" doc:"Enabled accounts that are not administrators and hold an allowance through their access group, themselves or one of their profiles. An allowance may still reach no channel"`
	Administrators int `json:"administrators" doc:"Enabled administrators. Their profiles bypass the allowance check but still follow child and rating rules"`
}

// adminTVSettingsOf is the settings as the API shows them, without the
// counts.
func adminTVSettingsOf(s tv.Settings) AdminTVSettings {
	return AdminTVSettings{Enabled: s.Enabled, LiveEnabled: s.LiveEnabled, TimeshiftWindowSeconds: s.TimeshiftWindowSeconds,
		ScratchMaxBytes: s.ScratchMaxBytes, LineupCacheMiB: s.LineupCacheMiB, AccessMode: s.AccessMode,
		ShowSourceGroups: new(s.ShowSourceGroups), LiveTieBreak: s.LiveTieBreak,
		ProgramImageStorage: s.ProgramImageStorage, ProgramImageDir: new(s.ProgramImageDir), ProgramImageSaving: s.ProgramImageSaving,
		ProgramImageMaxBytes: s.ProgramImageMaxBytes}
}

// adminTVSettingsRead is the settings with the counts, and the validator
// of that whole answer.
func adminTVSettingsRead(ctx context.Context, s tv.AdminSettings) (AdminTVSettings, EntityTag) {
	out := adminTVSettingsOf(s.Settings)
	out.RestrictedAccess = &AdminTVRestrictedAccess{Accounts: s.RestrictedAccess.Accounts, Administrators: s.RestrictedAccess.Administrators}
	out.ImportDir, out.UnratedLiveChannelCount, out.GuideRatedLiveChannelCount = s.ImportDir, new(s.UnratedLiveChannels), s.GuideRatedLiveChannels
	return out, adminTVSettingsReadTag(ctx, s)
}

// AdminTVSettingsPatch changes the members it carries. A value outside the
// server's range is a validation failure naming the member.
type AdminTVSettingsPatch struct {
	Enabled                *bool                   `json:"enabled,omitempty"`
	LiveEnabled            *bool                   `json:"live_enabled,omitempty"`
	TimeshiftWindowSeconds *int                    `json:"timeshift_window_seconds,omitempty"`
	ScratchMaxBytes        *int64                  `json:"scratch_max_bytes,omitempty"`
	LineupCacheMiB         *int                    `json:"lineup_cache_mib,omitempty"`
	AccessMode             *tv.AccessMode          `json:"access_mode,omitempty" enum:"everyone,restricted"`
	ShowSourceGroups       *bool                   `json:"show_source_groups,omitempty"`
	LiveTieBreak           *tv.LiveTieBreak        `json:"live_tie_break,omitempty" enum:"fewest_viewers,oldest"`
	ProgramImageStorage    *tv.ProgramImageStorage `json:"program_image_storage,omitempty" enum:"server,bucket"`
	ProgramImageDir        *string                 `json:"program_image_dir,omitempty" maxLength:"4096"`
	ProgramImageSaving     *tv.ProgramImageSaving  `json:"program_image_saving,omitempty" enum:"viewed,ahead"`
	ProgramImageMaxBytes   *int64                  `json:"program_image_max_bytes,omitempty"`
}

type AdminTVSettingsReadInput struct {
	IfMatch     string `header:"If-Match"`
	IfNoneMatch string `header:"If-None-Match"`
}
type AdminTVSettingsUpdateInput struct {
	RawBody     []byte
	IfMatch     string `header:"If-Match"`
	IfNoneMatch string `header:"If-None-Match"`
	Body        AdminTVSettingsPatch
}
type AdminTVSettingsOutput struct {
	Status int
	ETag   string `header:"ETag"`
	Body   AdminTVSettings
}
type AdminTVSettingsUpdateOutput struct {
	ETag string `header:"ETag"`
	Body AdminTVSettings
}

// adminTVSettingsTag is the validator of the settings as this administrator
// reads them, the mode included: what a write is guarded by.
func adminTVSettingsTag(ctx context.Context, settings tv.Settings) EntityTag {
	// A struct of booleans and integers always encodes.
	raw, _ := json.Marshal(adminTVSettingsOf(settings))
	return RenderETag("admin-tv-settings:"+strconv.Itoa(claimsFrom(ctx).UserID)+":"+profileFrom(ctx)+":"+viewerScopeDigest(ctx), fmt.Sprintf("%x", sha256.Sum256(raw)), 1)
}

// countsPart separates the settings' validator from the counts' in a read's
// tag. RenderETag never writes it.
const countsPart = "~"

// adminTVSettingsReadTag is the validator of the whole read: the settings'
// tag, then a digest of the counts and the import directory. A conditional
// read compares all of it, so a change of none of them is answered 304; a
// write compares the settings' part only (adminTVSettingsWriteTags), so a
// count that moved since the read never refuses one.
func adminTVSettingsReadTag(ctx context.Context, s tv.AdminSettings) EntityTag {
	// A struct of integers and a string always encodes.
	raw, _ := json.Marshal(struct {
		Counts     tv.AccessCounts
		ImportDir  string
		Unrated    int
		GuideRated *int
	}{s.RestrictedAccess, s.ImportDir, s.UnratedLiveChannels, s.GuideRatedLiveChannels})
	sum := sha256.Sum256(raw)
	return EntityTag{Opaque: adminTVSettingsTag(ctx, s.Settings).Opaque + countsPart + hex.EncodeToString(sum[:8])}
}

// adminTVSettingsWriteTags is a write's If-Match or If-None-Match with each
// read tag cut to its settings' part. A field that does not parse is passed
// on whole, for the evaluation to refuse.
func adminTVSettingsWriteTags(field string) string {
	tags, star, err := httpetag.ParseList(field)
	if err != nil || star || len(tags) == 0 {
		return field
	}
	out := make([]string, len(tags))
	for i, t := range tags {
		t.Opaque, _, _ = strings.Cut(t.Opaque, countsPart)
		out[i] = t.String()
	}
	return strings.Join(out, ", ")
}

// The settings operations do not go through the capability gate: an
// administrator turns TV channels on here.
func registerAdminTVSettings(reg *Registry) {
	get := Operation{Operation: humaOp(http.MethodGet, Prefix+"/admin/tv/settings", "getAdminTVSettings", "tv", "Read the server's TV settings. Readable while TV channels are turned off. The ETag covers the whole answer, access_mode and restricted_access included, so a conditional read after either changed is answered in full; a change of the settings is guarded by it without regard to restricted_access, which moves without one."),
		Class: ClassActingAdmin, ServiceBacked: true, Conditional: true}
	Register(reg, get, func(ctx context.Context, in *AdminTVSettingsReadInput) (*AdminTVSettingsOutput, error) {
		if reg.deps.AdminTVSettings == nil {
			return nil, unavailable(tvDomain)
		}
		settings, err := reg.deps.AdminTVSettings.ReadAdminTVSettings(ctx)
		if err != nil {
			return nil, serviceProblem(err)
		}
		body, tag := adminTVSettingsRead(ctx, settings)
		out := &AdminTVSettingsOutput{ETag: tag.String(), Body: body}
		if unchanged, p := EvaluateReadPreconditions(in.IfMatch, in.IfNoneMatch, tag); p != nil {
			return nil, p
		} else if unchanged {
			return NotModified(out, tag), nil
		}
		return out, nil
	})

	patch := Operation{Operation: humaOp(http.MethodPatch, Prefix+"/admin/tv/settings", "updateAdminTVSettings", "tv", "Change the server's TV settings under the settings write lock; omitted members keep their values. This is where TV channels are turned on."),
		Class: ClassActingAdmin, DemoRestricted: true, ServiceBacked: true, Guarded: true, RetrySafety: RetrySafetyNaturalIdempotent}
	Register(reg, patch, func(ctx context.Context, in *AdminTVSettingsUpdateInput) (*AdminTVSettingsUpdateOutput, error) {
		if reg.deps.AdminTVSettings == nil {
			return nil, unavailable(tvDomain)
		}
		if p := rejectNonNullableNulls(in.RawBody, nil); p != nil {
			return nil, p
		}
		settings, err := reg.deps.AdminTVSettings.UpdateAdminTVSettings(ctx, tvSettingsPatchOf(in.Body), func(current tv.AdminSettings) error {
			tag := adminTVSettingsTag(ctx, current.Settings)
			if p := EvaluateGuardedPreconditions(adminTVSettingsWriteTags(in.IfMatch), adminTVSettingsWriteTags(in.IfNoneMatch), tag); p != nil {
				if p.Status == http.StatusPreconditionFailed {
					// The tag to retry with is a read's, counts and all.
					_, whole := adminTVSettingsRead(ctx, current)
					return StaleVersionProblem(whole)
				}
				return p
			}
			return nil
		})
		if err != nil {
			return nil, adminSettingsWriteProblem(err)
		}
		body, tag := adminTVSettingsRead(ctx, settings)
		return &AdminTVSettingsUpdateOutput{ETag: tag.String(), Body: body}, nil
	})
}

func tvSettingsPatchOf(p AdminTVSettingsPatch) tv.SettingsPatch {
	return tv.SettingsPatch{Enabled: p.Enabled, LiveEnabled: p.LiveEnabled, TimeshiftWindowSeconds: p.TimeshiftWindowSeconds,
		ScratchMaxBytes: p.ScratchMaxBytes, LineupCacheMiB: p.LineupCacheMiB, AccessMode: p.AccessMode,
		ShowSourceGroups: p.ShowSourceGroups, LiveTieBreak: p.LiveTieBreak,
		ProgramImageStorage: p.ProgramImageStorage, ProgramImageDir: p.ProgramImageDir, ProgramImageSaving: p.ProgramImageSaving,
		ProgramImageMaxBytes: p.ProgramImageMaxBytes}
}
