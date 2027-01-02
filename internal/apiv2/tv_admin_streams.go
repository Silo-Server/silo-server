package apiv2

import (
	"context"
	"net/http"
	"time"

	"github.com/Silo-Server/silo-server/internal/livetv"
)

// AdminTVIngest is one channel being ingested.
type AdminTVIngest struct {
	ID          ID              `json:"id"`
	ChannelID   ID              `json:"channel_id"`
	SourceID    ID              `json:"source_id"`
	State       string          `json:"state" enum:"starting,ready,reconnecting,grace,ended"`
	StartedAt   Instant         `json:"started_at"`
	VideoCodec  string          `json:"video_codec,omitempty" doc:"The stream's video as the source sends it"`
	AudioCodec  string          `json:"audio_codec,omitempty"`
	Height      int             `json:"height,omitempty"`
	Interlaced  bool            `json:"interlaced"`
	Transcoding bool            `json:"transcoding" doc:"True when the server converts the channel's video; false for a pass-through"`
	OwnerID     string          `json:"owner_id" doc:"The server process that runs it"`
	Playback    *TVLivePlayback `json:"playback,omitempty" doc:"What the server does with the stream and why, and how it runs; absent until the channel has a rendition. Of a channel with two outputs it is the one every client plays; outputs has both"`
	StopsFirst  bool            `json:"stops_first" doc:"True for the channel of its source that ends first if the source is full and a stream that ranks above it needs a connection (AdminTVStreams.first_to_stop)"`
	Outputs     []AdminTVOutput `json:"outputs" doc:"What the channel is packaged as now, each for its own viewers, from one stream of the source: an HEVC channel can be passed through for players that take it and converted for the others at once. Empty, never null, while the channel starts"`
}

// AdminTVOutput is one output of a channel being ingested.
type AdminTVOutput struct {
	Output   string         `json:"output" enum:"common,hevc" doc:"common: H.264, which every client plays. hevc: the source's HEVC as it came. Ignore a value the client does not know"`
	Playback TVLivePlayback `json:"playback"`
}

func adminTVOutputsOf(reports []livetv.PlaybackReport) []AdminTVOutput {
	out := make([]AdminTVOutput, 0, len(reports))
	for _, r := range reports {
		out = append(out, AdminTVOutput{Output: string(r.Decision.Plan.Output()), Playback: *tvLivePlaybackOf(&r)})
	}
	return out
}

// AdminTVLiveViewer is one live session.
type AdminTVLiveViewer struct {
	SessionID              ID              `json:"session_id"`
	ChannelID              ID              `json:"channel_id"`
	IngestID               ID              `json:"ingest_id,omitempty"`
	UserID                 ID              `json:"user_id"`
	ProfileID              ID              `json:"profile_id"`
	State                  string          `json:"state" enum:"starting,ready,reconnecting,ended"`
	Paused                 bool            `json:"paused"`
	TimeshiftWindowSeconds int             `json:"timeshift_window_seconds"`
	StartedAt              Instant         `json:"started_at"`
	ProfileName            string          `json:"profile_name,omitempty"`
	ChannelName            string          `json:"channel_name,omitempty" doc:"The channel's name now; absent when the channel is gone"`
	ChannelNumber          string          `json:"channel_number,omitempty"`
	ChannelColor           string          `json:"channel_color,omitempty" enum:"red,orange,amber,green,teal,cyan,blue,indigo,purple,pink,slate" doc:"The channel's color, as TVChannel.color; absent when it has none. Treat a name the client does not know as absent"`
	ChannelLogoURL         string          `json:"channel_logo_url,omitempty" format:"uri-reference" doc:"The channel's logo: the one an administrator uploaded, else the one a live source names. Always a path on this server, never an object store's or a provider's URL. Signed, short-lived: read the list again rather than storing it. Absent when the channel has none; draw its number or the first letters of its name on its color instead"`
	ProgramID              *ID             `json:"program_id,omitempty" doc:"The program on air for the viewer, when the guide has one the profile may see"`
	ProgramTitle           string          `json:"program_title,omitempty"`
	ClientName             string          `json:"client_name,omitempty" doc:"What the player said it is when the session started (X-Silo-Client)"`
	ClientVersion          string          `json:"client_version,omitempty"`
	DevicePlatform         string          `json:"device_platform,omitempty"`
	WatchedSeconds         float64         `json:"watched_seconds" doc:"Time on air so far, less pauses"`
	BufferSeconds          int             `json:"buffer_seconds" minimum:"0" doc:"Extra buffer this session was started with (the tv.live_buffer_seconds setting); 0 for none"`
	StallCount             int             `json:"stall_count" minimum:"0" doc:"How often the player said its picture stopped to wait for more video. 0 too for an app that does not count"`
	StalledMS              int64           `json:"stalled_ms" minimum:"0" doc:"How long it stood still for that, in all, in milliseconds"`
	Delivery               string          `json:"delivery,omitempty" enum:"hls,direct" doc:"What the player is given, once the session is ready. hls: the channel packaged as playlists. direct: the source's own transport stream, as it came"`
	StartupMS              *int64          `json:"startup_ms,omitempty" minimum:"0" doc:"How long the server took to have the channel ready for this session, in milliseconds. The player's own time to its first picture comes on top. Absent until it is ready"`
	StartBufferMS          int64           `json:"start_buffer_ms,omitempty" minimum:"0" doc:"For direct: how much of the channel the player was given ahead of playing when it opened the stream, in milliseconds. Absent until measured, and for hls, whose players choose their own"`
	Playback               *TVLivePlayback `json:"playback,omitempty" doc:"What the server does with the stream for this viewer and why, and how it runs. Two viewers of a channel can be given it in different forms, so read this rather than the ingest's. Absent until the session has one"`
	StreamKind             string          `json:"stream_kind,omitempty" enum:"reserved,conditional" doc:"Whether this is one of the account's reserved or conditional live streams now. It can change as the account's other streams end. Absent when the account's settings could not be read"`
	StreamPriority         *int            `json:"stream_priority,omitempty" minimum:"0" maximum:"100" doc:"The account's live stream priority; present with stream_kind"`
}

// adminTVLiveViewerOf is one live session as the stream list shows it.
func adminTVLiveViewerOf(s livetv.Session, now time.Time) AdminTVLiveViewer {
	var stalls livetv.Stalls
	if s.Stalls != nil {
		stalls = *s.Stalls
	}
	out := AdminTVLiveViewer{SessionID: ID(s.ID), ChannelID: ID(s.ChannelID), IngestID: ID(s.IngestID),
		UserID: IDFromInt(int64(s.Viewer.Scope.UserID)), ProfileID: ID(s.Viewer.Scope.ProfileID), State: string(s.State), Paused: s.Paused,
		TimeshiftWindowSeconds: int(s.Timeshift / time.Second), StartedAt: NewInstant(s.CreatedAt), ProfileName: s.ProfileName,
		ChannelName: s.ChannelName, ChannelNumber: s.ChannelNumber, ChannelColor: s.ChannelColor, ChannelLogoURL: s.ChannelLogoURL,
		ProgramID: optionalID(s.ProgramID), ProgramTitle: s.ProgramTitle, ClientName: s.Viewer.Client.Name,
		ClientVersion: s.Viewer.Client.Version, DevicePlatform: s.Viewer.Client.DevicePlatform,
		WatchedSeconds: liveWatchedSoFar(s, now),
		BufferSeconds:  int(s.Delay.Extra / time.Second), StallCount: stalls.Count, StalledMS: stalls.Time.Milliseconds(),
		Playback: tvLivePlaybackOf(s.Playback)}
	if out.Playback != nil {
		out.Playback.Reasons = tvLiveReasonsOf(s.Reasons())
	}
	if !s.ReadyAt.IsZero() {
		out.Delivery, out.StartupMS = "hls", new(max(s.ReadyAt.Sub(s.CreatedAt).Milliseconds(), 0))
		if s.Direct {
			out.Delivery = "direct"
		}
	}
	if s.Direct && s.Playback != nil {
		out.StartBufferMS = s.Playback.Lead.Milliseconds()
	}
	return out
}

// AdminTVRestingChannel is a channel whose starts are refused for a while
// after it failed.
type AdminTVRestingChannel struct {
	ChannelID ID      `json:"channel_id"`
	SourceID  ID      `json:"source_id"`
	Output    string  `json:"output,omitempty" enum:"common,hevc" doc:"Which output of the channel rests (AdminTVOutput.output): players on the other can start it. Absent when nobody can: the channel has one output, or its source sent nothing that can be played"`
	Reason    string  `json:"reason" enum:"packager_failed,repeating_clip,too_slow" doc:"packager_failed: its packager failed, restarted too often, its stream kept changing, or its source sent nothing that can be played. repeating_clip: it failed while its source looked to be sending a short clip in a loop instead of the channel, which usually means the account behind the source has expired or is at its connection limit. too_slow: this server could not convert it as fast as it comes"`
	Failures  int     `json:"failures" doc:"Failures in a row; each doubles the rest, up to ten minutes"`
	Since     Instant `json:"since" doc:"When it last failed"`
	Until     Instant `json:"until" doc:"When a start is tried again; a refresh, an edit or the removal of its source ends the rest at once"`
}

// AdminTVFirstToStop is what ends first on a source, by the same code that decides
// when one is full.
type AdminTVFirstToStop struct {
	SourceID              ID     `json:"source_id"`
	StreamKind            string `json:"stream_kind" enum:"reserved,conditional" doc:"The lowest rank on the source. A channel ranks as its highest viewer does"`
	StreamPriority        int    `json:"stream_priority" minimum:"0" maximum:"100"`
	TiedIngestIDs         []ID   `json:"tied_ingest_ids" doc:"The streams that have that rank; one when none is tied with it. Never empty"`
	FewestViewersIngestID ID     `json:"fewest_viewers_ingest_id" doc:"The stream that ends first with live_tie_break set to fewest_viewers"`
	OldestIngestID        ID     `json:"oldest_ingest_id" doc:"The stream that ends first with live_tie_break set to oldest"`
}

func streamKind(s livetv.Standing) string {
	if s.Reserved {
		return "reserved"
	}
	return "conditional"
}

func adminTVFirstToStopOf(first []livetv.FirstToStop) []AdminTVFirstToStop {
	out := make([]AdminTVFirstToStop, 0, len(first))
	for _, f := range first {
		tied := make([]ID, 0, len(f.Tied))
		for _, id := range f.Tied {
			tied = append(tied, ID(id))
		}
		out = append(out, AdminTVFirstToStop{SourceID: ID(f.SourceID), StreamKind: streamKind(f.Standing), StreamPriority: f.Standing.Priority,
			TiedIngestIDs: tied, FewestViewersIngestID: ID(f.FewestViewers), OldestIngestID: ID(f.Oldest)})
	}
	return out
}

// AdminTVStreams is what the server is ingesting and who is watching.
type AdminTVStreams struct {
	Ingests            []AdminTVIngest         `json:"ingests" doc:"Empty, never null"`
	Viewers            []AdminTVLiveViewer     `json:"viewers" doc:"Empty, never null"`
	Resting            []AdminTVRestingChannel `json:"resting" doc:"Channels resting after they failed, which a start is refused for until their rest ends. A resting channel counts against no stream limit. Empty, never null"`
	FirstToStop        []AdminTVFirstToStop    `json:"first_to_stop" doc:"For each source that is being watched, what ends first if it is full and a stream above it needs a connection, under either tie rule. Empty, never null"`
	ScratchBytes       int64                   `json:"scratch_bytes" doc:"Disk the live segments hold now"`
	ScratchBudgetBytes int64                   `json:"scratch_budget_bytes" doc:"Maximum disk space live segments may hold (the scratch_max_bytes setting); 0 when unknown or for a scoped API key"`
}

// AdminTVStreamInput names a stream by its ingest id.
type AdminTVStreamInput struct {
	IngestID string `path:"ingest_id" maxLength:"64" doc:"The stream's id, as listAdminTVStreams gives it"`
}

type AdminTVStreamsOutput struct{ Body AdminTVStreams }

// registerAdminTVStreams registers what the server is streaming and the
// stop of a stream.
func registerAdminTVStreams(reg *Registry) {
	Register(reg, reg.adminTVLiveOperation(reg.hasStreams, http.MethodGet, "/streams", "listAdminTVStreams",
		"List what the server is ingesting now and who is watching: one entry per channel being ingested, whatever its viewer count, and one per live session."),
		func(ctx context.Context, _ *struct{}) (*AdminTVStreamsOutput, error) {
			ingests, sessions, scratch, err := reg.deps.AdminTVStreams.Streams(ctx)
			if err != nil {
				return nil, liveProblem(err, adminTVSourceNoun)
			}
			body := AdminTVStreams{Ingests: make([]AdminTVIngest, 0, len(ingests)), Viewers: make([]AdminTVLiveViewer, 0, len(sessions)),
				ScratchBytes: scratch.Bytes, ScratchBudgetBytes: scratch.BudgetBytes}
			if scopedAPIKey(ctx) {
				// A setting's value, which no scope reads.
				body.ScratchBudgetBytes = 0
			}
			standings := reg.deps.AdminTVStreams.Standings(ctx)
			body.FirstToStop = adminTVFirstToStopOf(standings.First)
			stopsFirst := map[string]bool{}
			for _, f := range standings.First {
				stopsFirst[f.Now] = true
			}
			resting := reg.deps.AdminTVStreams.Resting(ctx)
			body.Resting = make([]AdminTVRestingChannel, 0, len(resting))
			for _, r := range resting {
				body.Resting = append(body.Resting, AdminTVRestingChannel{ChannelID: ID(r.ChannelID), SourceID: ID(r.SourceID), Output: string(r.Output),
					Reason: string(r.Reason), Failures: r.Failures, Since: NewInstant(r.Since), Until: NewInstant(r.Until)})
			}
			for _, i := range ingests {
				body.Ingests = append(body.Ingests, AdminTVIngest{ID: ID(i.IngestID), ChannelID: ID(i.ChannelID), SourceID: ID(i.SourceID),
					State: string(i.State), StartedAt: NewInstant(i.StartedAt), VideoCodec: i.Info.VideoCodec,
					AudioCodec: i.Info.AudioCodec, Height: i.Info.Height, Interlaced: i.Info.Interlaced, Transcoding: i.Transcoding, OwnerID: i.OwnerID, StopsFirst: stopsFirst[i.IngestID],
					Playback: tvLivePlaybackOf(i.Report), Outputs: adminTVOutputsOf(i.Outputs)})
			}
			now := time.Now()
			for _, s := range sessions {
				viewer := adminTVLiveViewerOf(s, now)
				if standing, known := standings.Sessions[s.ID]; known {
					viewer.StreamKind, viewer.StreamPriority = streamKind(standing), new(standing.Priority)
				}
				body.Viewers = append(body.Viewers, viewer)
			}
			return &AdminTVStreamsOutput{Body: body}, nil
		})

	Register(reg, reg.adminTVLiveOperation(reg.hasStreams, http.MethodPost, "/streams/{ingest_id}/stop", "stopAdminTVStream",
		"Stop a stream now: the channel's ingest ends, whether it is starting or running, and so does every viewer's session on it. Each viewer's player is told an administrator stopped it (end_reason stopped_by_admin; a start that was still waiting answers 409 tv_stream_stopped) and does not start it again on its own; a viewer may tune again by hand. It answers once the stream's place against the stream limits is free. The channel does not rest: nothing failed. Recorded in the audit log as tv_stream.stopped. A stream not running on this server answers 404.",
		http.StatusNotFound),
		func(ctx context.Context, in *AdminTVStreamInput) (*struct{}, error) {
			if _, err := reg.deps.AdminTVStreams.StopStream(ctx, in.IngestID); err != nil {
				return nil, liveProblem(err, "Live stream")
			}
			return nil, nil
		})
}
