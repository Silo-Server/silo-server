// Package livetv is the contract of live TV channels: the types and
// interfaces the live core is built from (docs/architecture/tv-live-contract.md).
//
// Beside them it holds the rules the parts share: a playlist channel's
// identity (ChannelKeys), a guide channel's match and suggestions (MatchGuide,
// SuggestGuideChannels), which addresses the server may reach (AddressPolicy)
// and the Secret type that keeps addresses out of logs; and small services
// with no part of their own, such as the refresh jobs (MemoryJobs) and the
// requests for a guide refresh (GuideRequests). livetvfake has in-memory fakes
// of the interfaces.
//
// The boundaries, in the direction data flows:
//
//	source (SourceStore, Adapter)   where channels come from, and how to reach one
//	feed (Feeder)                   one upstream transport stream, validated, redialled
//	hub (Hub, Ring, Owners)         one feed shared by many viewers, under the limits
//	packager (Packager, Scratch)    transport stream in, rolling HLS out, in epochs
//	session (Sessions, SessionStore) one viewer's attachment to a channel
//	delivery (Grants, Delivery)     playlists and segments, checked on every fetch
//	guide (GuideStore, GuidePublisher) programs into tv_epg_programs
//
// internal/tv does not import this package; this package imports internal/tv
// for the lineup it adds channels to. GuardedClient is the one way to a source:
// the adapters read playlists and streams through it (internal/livetv/ingest),
// the guide part its documents (internal/livetv/epg) and the logo part images
// (internal/livetv/channellogo).
package livetv
