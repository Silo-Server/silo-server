package apiv2

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"net/http"
	"strconv"

	"github.com/Silo-Server/silo-server/internal/tv"
)

// AdminTVSettingsService reads and writes the server's TV settings.
type AdminTVSettingsService interface {
	ReadAdminTVSettings(context.Context) (tv.AdminSettings, error)
	UpdateAdminTVSettings(context.Context, tv.SettingsPatch, func(tv.AdminSettings) error) (tv.AdminSettings, error)
}

// AdminTVSettings are the server-wide TV settings, defaults included.
type AdminTVSettings struct {
	Enabled                bool            `json:"enabled" doc:"Whether TV channels are turned on. Off by default"`
	LiveEnabled            bool            `json:"live_enabled" doc:"Whether live channels, ingested from a tuner or a playlist source, are turned on. Off by default, and without effect while enabled is false. While off, live channels stay out of lineups and sessions cannot start. Administrators may still refresh sources, and the server refreshes missing stream addresses"`
	TimeshiftWindowSeconds int             `json:"timeshift_window_seconds" doc:"How far behind live a viewer may seek on a live channel; 0 turns timeshift off"`
	ScratchMaxBytes        int64           `json:"scratch_max_bytes" doc:"Disk budget for live segments, in bytes"`
	LineupCacheMiB         int             `json:"lineup_cache_mib,omitempty" minimum:"16" maximum:"4096" doc:"Memory each server may keep for viewers' lineups, in MiB: the channels every profile shares, read once, and each profile's own view of them. 256 by default, from 16 to 4096. Always present in this server's answers. Each server reads it within 30 seconds of a change" example:"256"`
	ShowSourceGroups       *bool           `json:"show_source_groups,omitempty" doc:"Whether viewers are offered the groups live sources put their channels in, beside the collections (listTVGroups). On by default. Off, listTVGroups is empty for every profile; a Home row or a collection made from a group keeps working. Always present in this server's answers"`
	LiveTieBreak           tv.LiveTieBreak `json:"live_tie_break,omitempty" enum:"fewest_viewers,oldest" doc:"Which channel ends when a source is full, a higher-ranked stream needs a connection, and several channels rank lowest. fewest_viewers (the default): the one with the fewest viewers, then the one that started first. oldest: the one that started first. Always present in this server's answers"`
	// ImportDir is a fact of the server, which no write takes.
	ImportDir string `json:"import_dir,omitempty" doc:"The server's TV import directory (SILO_TV_IMPORT_DIR), where a source's file is looked for, as the server that answers sees it. Absent when the server has none: a source cannot then be a file" example:"/tv-import"`
}

// adminTVSettingsOf is the settings as the API shows them.
func adminTVSettingsOf(s tv.Settings) AdminTVSettings {
	return AdminTVSettings{Enabled: s.Enabled, LiveEnabled: s.LiveEnabled, TimeshiftWindowSeconds: s.TimeshiftWindowSeconds,
		ScratchMaxBytes: s.ScratchMaxBytes, LineupCacheMiB: s.LineupCacheMiB,
		ShowSourceGroups: new(s.ShowSourceGroups), LiveTieBreak: s.LiveTieBreak}
}

// adminTVSettingsRead is the settings with what is read beside them, and the
// validator of that whole answer.
func adminTVSettingsRead(ctx context.Context, s tv.AdminSettings) (AdminTVSettings, EntityTag) {
	out := adminTVSettingsOf(s.Settings)
	out.ImportDir = s.ImportDir
	return out, adminTVSettingsTag(ctx, s)
}

// AdminTVSettingsPatch changes the members it carries. A value outside the
// server's range is a validation failure naming the member.
type AdminTVSettingsPatch struct {
	Enabled                *bool            `json:"enabled,omitempty"`
	LiveEnabled            *bool            `json:"live_enabled,omitempty"`
	TimeshiftWindowSeconds *int             `json:"timeshift_window_seconds,omitempty"`
	ScratchMaxBytes        *int64           `json:"scratch_max_bytes,omitempty"`
	LineupCacheMiB         *int             `json:"lineup_cache_mib,omitempty"`
	ShowSourceGroups       *bool            `json:"show_source_groups,omitempty"`
	LiveTieBreak           *tv.LiveTieBreak `json:"live_tie_break,omitempty" enum:"fewest_viewers,oldest"`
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
// reads them: what a write is guarded by.
func adminTVSettingsTag(ctx context.Context, settings tv.AdminSettings) EntityTag {
	out := adminTVSettingsOf(settings.Settings)
	out.ImportDir = settings.ImportDir
	// A struct of booleans, integers and strings always encodes.
	raw, _ := json.Marshal(out)
	return RenderETag("admin-tv-settings:"+strconv.Itoa(claimsFrom(ctx).UserID)+":"+profileFrom(ctx)+":"+viewerScopeDigest(ctx), fmt.Sprintf("%x", sha256.Sum256(raw)), 1)
}

// The settings operations do not go through the capability gate: an
// administrator turns TV channels on here.
func registerAdminTVSettings(reg *Registry) {
	get := Operation{Operation: humaOp(http.MethodGet, Prefix+"/admin/tv/settings", "getAdminTVSettings", "tv", "Read the server's TV settings. Readable while TV channels are turned off."),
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
			tag := adminTVSettingsTag(ctx, current)
			if p := EvaluateGuardedPreconditions(in.IfMatch, in.IfNoneMatch, tag); p != nil {
				if p.Status == http.StatusPreconditionFailed {
					return StaleVersionProblem(tag)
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
		ScratchMaxBytes: p.ScratchMaxBytes, LineupCacheMiB: p.LineupCacheMiB,
		ShowSourceGroups: p.ShowSourceGroups, LiveTieBreak: p.LiveTieBreak}
}
