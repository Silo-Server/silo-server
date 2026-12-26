package livetv

import (
	"context"
	"slices"
)

// Parts are the live core's parts, assembled: one implementation of each
// boundary. The server builds one at start, each part filling its own
// members (internal/api/tv_live.go), and a part reads the members it
// depends on from the same value. A nil member is a part that is not in
// this build.
//
// A part reads its neighbors through the *Parts it was given, when it needs
// them and not when it is built: the parts are built in no particular order
// and two of them need each other (sessions issue grants; delivery reads
// sessions). A neighbor that is nil at the time of a call means that part is
// not in the build, and the caller answers ErrNotAvailable.
type Parts struct {
	// Sources.
	Sources    SourceStore
	Adapters   Adapters
	Discoverer Discoverer
	Feeder     Feeder
	// Playability is the record of channels the server found it cannot
	// play. The source part sets it; nil records nothing.
	Playability Playability

	// Hub and sessions.
	Hub           Hub
	NewRing       func() Ring
	Owners        Owners
	Sessions      Sessions
	SessionStore  SessionStore
	Access        Access
	AccountLimits AccountLimits

	// Packaging.
	Planner  Planner
	Packager Packager
	Scratch  Scratch

	// Delivery.
	Grants     Grants
	FetchGuard FetchGuard
	Delivery   Delivery

	// Guide.
	GuideStore     GuideStore
	GuidePublisher GuidePublisher

	// History keeps a row for each live session once it ends, and
	// HistoryReader reads them for the admin insights. The insights part
	// sets both; nil records nothing.
	History       LiveHistory
	HistoryReader LiveHistoryReader

	// Admin services.
	SourceAdmin SourceAdmin
	GuideAdmin  GuideAdmin
	StreamAdmin StreamAdmin
	// Credentials checks the API key a session was started with. The
	// server sets it.
	Credentials Credentials
	// ChannelsTurnedOn tells the guide part, apart from the request, of
	// live channels an administrator turned on, so they get their guide
	// rows (GuideAdmin.ChannelsTurnedOn). The server sets it: it returns at
	// once, runs one batch at a time under the started core, and folds the
	// batches that wait into one, at most MaxTurnedOnKept channels, past
	// which it keeps their source or every channel instead. While live
	// channels are off it keeps them, and hands them on when live channels
	// are turned on, within a minute when another API server took that
	// write; a failed read of that setting is tried again. It stops at
	// shutdown.
	ChannelsTurnedOn func(ctx context.Context, turned TurnedOn)
	// GuideRequests asks for a guide source to be refreshed soon, after a
	// change only a refresh shows. The server sets it; it does nothing
	// without a guide part.
	GuideRequests *GuideRequests
	// Jobs runs and keeps the refresh jobs of every part. The server sets
	// it before any part is built.
	Jobs Jobs

	// LiveEnabled reads tv.live_enabled and tv.enabled together: whether an
	// administrator has live channels turned on. The server sets it. Every
	// part reads it where the switch must stop something
	// (docs/architecture/tv-live-contract.md, "Settings and the capability").
	LiveEnabled func(context.Context) (bool, error)
}

// ViewerReady reports that a viewer can watch a live channel: every part a
// session needs from the source to the player is there. Guide data and the
// admin services are not among them: a channel plays without a guide, and a
// source can be listed before anything plays.
func (p *Parts) ViewerReady() bool {
	return p != nil && p.Sources != nil && p.Adapters != nil && p.Feeder != nil && p.Hub != nil && p.Planner != nil &&
		p.Packager != nil && p.Sessions != nil && p.Access != nil && p.Grants != nil && p.FetchGuard != nil && p.Delivery != nil
}

// Missing names the members ViewerReady waits for, for the log line that
// says why live channels are not offered.
func (p *Parts) Missing() []string {
	var out []string
	for name, present := range map[string]bool{
		"Sources": p.Sources != nil, "Adapters": p.Adapters != nil, "Feeder": p.Feeder != nil, "Hub": p.Hub != nil,
		"Planner": p.Planner != nil, "Packager": p.Packager != nil, "Sessions": p.Sessions != nil, "Access": p.Access != nil,
		"Grants": p.Grants != nil, "FetchGuard": p.FetchGuard != nil, "Delivery": p.Delivery != nil,
	} {
		if !present {
			out = append(out, name)
		}
	}
	slices.Sort(out)
	return out
}
