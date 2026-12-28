package tv

// Mode is a kind of channel the server can play.
type Mode string

const (
	// ModeScheduled is a channel the server lays out from library files;
	// tuning one starts ordinary library playback partway through a file.
	ModeScheduled Mode = "scheduled"
	// ModeLive is a channel ingested from a tuner or a playlist source; a
	// viewer watches it through a live session (internal/livetv).
	ModeLive Mode = "live"
)

// Capability is what TV channels can do on this server, for every profile.
// Whether a profile may use them is the access rules' answer, not part of it.
type Capability struct {
	// Enabled is the administrator's switch.
	Enabled bool
	// SupportedModes are the channel kinds this build can play.
	SupportedModes []Mode
	// TimeshiftWindowSeconds is how far behind live a viewer may seek on a
	// live channel. It says nothing about scheduled channels.
	TimeshiftWindowSeconds int
}

// CapabilityOf is the capability a server with these settings has.
// liveReady says that this build has the live core and that it started;
// live joins the supported modes only when it did and an administrator
// turned live channels on. A client offers live channels on that alone.
func CapabilityOf(s Settings, liveReady bool) Capability {
	out := Capability{
		Enabled:                s.Enabled,
		SupportedModes:         []Mode{ModeScheduled},
		TimeshiftWindowSeconds: s.TimeshiftWindowSeconds,
	}
	if liveReady && s.LiveEnabled {
		out.SupportedModes = append(out.SupportedModes, ModeLive)
	}
	return out
}
