package apiv2

import (
	"context"
	"net/http"

	"github.com/danielgtaylor/huma/v2"
	"github.com/danielgtaylor/huma/v2/adapters/humachi"

	"github.com/Silo-Server/silo-server/internal/access"
	"github.com/Silo-Server/silo-server/internal/tv"
)

// tvDomain names the capability in problem details.
const tvDomain = "TV channels"

// TVCapabilityService reports what TV channels can do on this server, and
// what that means for one profile.
type TVCapabilityService interface {
	TVCapability(context.Context) (tv.Capability, error)
	TVEnabled(context.Context) (bool, error)
	// TVProfileCapability is the part of capability that depends on the
	// scope's profile: whether it may use TV channels and how far behind
	// live it may seek.
	TVProfileCapability(ctx context.Context, scope access.Scope, capability tv.Capability) (tv.ProfileCapability, error)
}

// TVCapabilities is the TV channels capability document. state is disabled
// until an administrator turns TV channels on; the other fields describe the
// server either way.
type TVCapabilities struct {
	ChannelVisibility  bool  `json:"channel_visibility,omitempty" doc:"Whether the profile may manage visibility of server channels."`
	ShowServerChannels *bool `json:"show_server_channels,omitempty" doc:"Whether server channels appear in this profile's guide, subject to individual and collection choices."`
	Capability
	PersonalChannels       *PersonalChannelCapabilities `json:"personal_channels,omitempty" doc:"Personal channel capabilities for the acting profile. Absent when unavailable to the profile or API key."`
	SupportedModes         []string                     `json:"supported_modes" enum:"scheduled,live" doc:"The kinds of channel this server can play. scheduled: the server lays library files on a timeline and tuning starts ordinary playback partway through a file. live: a channel ingested from a source. Empty, never null"`
	TimeshiftWindowSeconds int                          `json:"timeshift_window_seconds" minimum:"0" doc:"How far behind live the acting profile may seek on a live channel; 0 means no timeshift, which is what a child profile and a profile with a maturity limit get whatever the server allows. It does not apply to scheduled channels"`
	HomeRows               bool                         `json:"home_rows" doc:"Whether the acting profile has On Now rows on Home: one of the administrator's it is shown, or one of its own it is shown and has not hidden. False means listTVHomeRows answers none, and a client need not read it. A row it is not shown counts for nothing. False while TV is off or the profile may not use it"`
	LiveStallReports       bool                         `json:"live_stall_reports" doc:"Whether heartbeatTVLiveSession takes stall_count and stalled_ms. A client sends neither when this is false, or absent as on a server older than it, which refuses them. False when live is not in supported_modes"`
	LiveBufferDefault      *int                         `json:"live_buffer_default_seconds,omitempty" minimum:"0" doc:"The administrator's default of the tv.live_buffer_seconds setting: the extra buffer of a profile that has not chosen its own. 0 is Automatic. A client offers the setting only when this is there. Absent when live is not in supported_modes"`
	LiveQuickStart         bool                         `json:"live_quick_start" required:"false" doc:"Whether startTVLiveSession accepts client_capabilities.quick_start and getTVLiveSession accepts wait_seconds. Send neither when this is false or absent: a server without this capability refuses them with 422 validation_failed. False when live is not in supported_modes"`
	LiveHEVC               bool                         `json:"live_hevc" doc:"Whether startTVLiveSession gives a live channel's HEVC video as it came to a player that declares hevc in client_capabilities.video_codecs, and takes client_capabilities.dynamic_ranges. A client declares neither when this is false, or absent as on a server older than it. It does not say that a channel is HEVC. False when live is not in supported_modes"`
	LiveDirect             bool                         `json:"live_direct,omitempty" doc:"Whether startTVLiveSession takes client_capabilities.direct and gives a live channel that fits it as it came (delivery direct). Absent where it does not, as on an older server, which refuses the member: leave it out then. After a 422 to a start that carried it, read this again. Absent too when live is not in supported_modes"`
}

// TVCapabilitiesOutput is the getTVCapabilities response.
type TVCapabilitiesOutput struct {
	Status       int
	ETag         string `header:"ETag"`
	CacheControl string `header:"Cache-Control"`
	Body         TVCapabilities
}

func registerTVCapabilities(reg *Registry) {
	Register(reg, withOrigins(viewerOperation(humaOp(http.MethodGet, Prefix+"/tv/capabilities", "getTVCapabilities", "tv",
		"Read whether TV channels are turned on and what this server supports. Clients show no TV entry unless state is available and allowed is true.")), grantedCapability),
		func(ctx context.Context, _ *CapabilityInput) (*TVCapabilitiesOutput, error) {
			if reg.deps.TV == nil {
				return &TVCapabilitiesOutput{Body: TVCapabilities{Capability: Capability{State: StateNotConfigured}, SupportedModes: []string{}}}, nil
			}
			capability, err := reg.deps.TV.TVCapability(ctx)
			if err != nil {
				return nil, serviceProblem(err)
			}
			// A request without a resolved scope names no profile, which is
			// allowed nothing.
			ctx = tvViewerContext(ctx)
			scope, _ := scopeFrom(ctx)
			profile, err := reg.deps.TV.TVProfileCapability(ctx, scope, capability)
			if err != nil {
				return nil, serviceProblem(err)
			}
			homeRows := false
			if capability.Enabled && profile.Allowed && reg.deps.TVHomeRows != nil {
				if homeRows, err = reg.deps.TVHomeRows.HasHomeRows(ctx, scope.UserID, scope.ProfileID); err != nil {
					return nil, serviceProblem(err)
				}
			}
			doc := TVCapabilities{
				HomeRows:               homeRows,
				Capability:             Capability{State: enabledCapabilityState(capability.Enabled), Allowed: &profile.Allowed},
				SupportedModes:         make([]string, 0, len(capability.SupportedModes)),
				TimeshiftWindowSeconds: profile.TimeshiftWindowSeconds,
			}
			if capability.Enabled && profile.Allowed && reg.memberPermitted(ctx, "getTVCapabilities channel_visibility") && !scopedAPIKey(ctx) {
				doc.ChannelVisibility = true
				doc.ShowServerChannels = new(!profile.ServerHidden)
			}
			if capability.Enabled && profile.Allowed && profile.CanCreate {
				doc.PersonalChannels, err = reg.personalChannelCapabilities(ctx, scope)
				if err != nil {
					return nil, serviceProblem(err)
				}
			}
			liveAllowed := reg.memberPermitted(ctx, "getTVCapabilities supported_modes")
			if !liveAllowed {
				doc.TimeshiftWindowSeconds = 0
			}
			live := false
			for _, mode := range capability.SupportedModes {
				if mode == tv.ModeLive && !liveAllowed {
					continue
				}
				live = live || mode == tv.ModeLive
				doc.LiveHEVC, doc.LiveStallReports, doc.LiveDirect, doc.LiveQuickStart = live, live, live, live
				if live && reg.deps.TVLiveBufferDefault != nil {
					doc.LiveBufferDefault = new(reg.deps.TVLiveBufferDefault(ctx))
				}
				doc.SupportedModes = append(doc.SupportedModes, string(mode))
			}
			return &TVCapabilitiesOutput{Body: doc}, nil
		})
}

// tvOperation declares a profile-scoped /api/v2/tv operation that needs TV
// channels turned on. While they are off it answers the capability problem
// before the request's parameters and body are validated, so a disabled
// server reveals nothing about a channel, a collection or the request's
// validity. Every operation under /api/v2/tv but the capability document is
// declared through it; TestTVOperationsRefuseWhileDisabled fails on one that
// is not.
func (reg *Registry) tvOperation(op huma.Operation) Operation {
	op.Middlewares = append(op.Middlewares, func(ctx huma.Context, next func(huma.Context)) {
		if p := reg.tvCapabilityProblem(ctx.Context()); p != nil {
			r, w := humachi.Unwrap(ctx)
			writeProblem(w, r, p)
			return
		}
		next(huma.WithContext(ctx, tvViewerContext(ctx.Context())))
	})
	op.Errors = append(op.Errors, http.StatusConflict)
	return viewerOperation(op)
}

// Capability checks and viewer operations use the same lineup.
func tvViewerContext(ctx context.Context) context.Context {
	if grantedAppSession(claimsFrom(ctx)) {
		return tv.WithoutPersonalChannels(ctx)
	}
	return ctx
}

// tvCapabilityProblem is the problem a TV operation answers while the
// capability is not available, or nil when it is.
func (reg *Registry) tvCapabilityProblem(ctx context.Context) *Problem {
	if reg.deps.TV == nil {
		return CapabilityProblem(StateNotConfigured, tvDomain)
	}
	enabled, err := reg.deps.TV.TVEnabled(ctx)
	if err != nil {
		return serviceProblem(err)
	}
	if !enabled {
		return CapabilityProblem(StateDisabled, tvDomain)
	}
	return nil
}
