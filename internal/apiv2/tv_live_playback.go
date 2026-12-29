package apiv2

import (
	"context"
	"math"
	"net/http"
	"slices"
	"strings"
	"time"

	"github.com/Silo-Server/silo-server/internal/api/handlers"
	"github.com/Silo-Server/silo-server/internal/livetv"
)

// What a live session's playback is: the stream as its source sends it, what
// the server does with it and why, and how it runs. The viewer's session
// read carries it for the player's playback information; the admin stream
// list carries it for each ingest. Nothing in it names a source or an
// address.

// TVLivePlanReason is one reason the server changes the stream.
type TVLivePlanReason struct {
	Code  string   `json:"code" enum:"hevc_not_given,video_codec_not_h264,interlaced,bit_depth,chroma,too_large,reduced,too_slow,hdr,copy_unsafe,audio_codec,audio_profile,audio_channels,audio_gaps" doc:"Why the server changes the stream rather than pass it through. hevc_not_given: the channel is HEVC, which the server passes through for players that take it, and this session's was not given it; it is only ever a session's (value says why: not_declared, the player did not say it takes HEVC; not_hdr, the channel is HDR of a kind it did not say it shows; too_large, it takes no picture that large; too_fast, it takes no stream that fast). video_codec_not_h264: the video is not H.264. interlaced: the video is interlaced and is deinterlaced. bit_depth, chroma: the video is not 8-bit 4:2:0 (or the stream did not say). too_large: the picture is larger than 1080p. reduced: the picture is 4K HEVC, and is converted to 720p at up to 30 pictures a second, because more takes more than most servers have. too_slow: the server could not convert the picture in full size as fast as it came, and makes it 720p for a while. hdr: the video is HDR and is tone mapped to SDR (value hdr10 or hlg). copy_unsafe: a copy of this stream, or one like it, proved unsafe within the last hour (value says what the server found: open_gop, field_coding, not_8bit_420, parameter_sets, keyframes_too_far). audio_codec: the audio is not AAC. audio_profile: AAC other than LC (value main, ssr, ltp, he and the like), AAC whose LC core runs at a rate HE-AAC uses (may_be_he), or a profile the stream did not say. audio_channels: more than two channels, or a count the stream did not say. audio_gaps: the audio is AAC that every player takes, and is made anew so that a hole the source leaves in it stops no player. Clients ignore codes they do not know"`
	Value string   `json:"value,omitempty" doc:"The fact behind it: the codec, the bit depth, the chroma format, the size, what a copy found; unknown when the stream did not say"`
	Since *Instant `json:"since,omitempty" doc:"For copy_unsafe, when the server remembered the verdict"`
}

// TVLiveReplan is a change of plan on a running channel.
type TVLiveReplan struct {
	From   string  `json:"from" enum:"copy,direct_stream,transcode" doc:"The method before the change"`
	Reason string  `json:"reason" enum:"copy_unsafe,too_slow,stream_changed" doc:"copy_unsafe: the copy met video it cannot pass through (value says what). too_slow: the server could not convert the channel as fast as it came, and makes a smaller picture. stream_changed: the stream came back or changed unlike its plan"`
	Value  string  `json:"value,omitempty"`
	At     Instant `json:"at"`
}

// TVLiveSourceFacts is the stream as the source sends it.
type TVLiveSourceFacts struct {
	Input           string  `json:"input,omitempty" enum:"ts,hls" doc:"ts: a transport stream. hls: a playlist channel read from HLS segments. Absent when not known"`
	VideoCodec      string  `json:"video_codec,omitempty" doc:"As FFmpeg names it: h264, hevc, mpeg2video"`
	VideoProfile    string  `json:"video_profile,omitempty" doc:"high, main, main10, baseline and the like"`
	VideoLevel      int     `json:"video_level,omitempty" doc:"H.264 or HEVC level times ten: 40 for 4.0"`
	Width           int     `json:"width,omitempty"`
	Height          int     `json:"height,omitempty"`
	FrameRate       float64 `json:"frame_rate,omitempty"`
	Interlaced      bool    `json:"interlaced"`
	BitDepth        int     `json:"bit_depth,omitempty"`
	Chroma          string  `json:"chroma,omitempty" doc:"4:2:0, 4:2:2 or 4:4:4"`
	DynamicRange    string  `json:"dynamic_range,omitempty" enum:"hdr10,hlg" doc:"Absent for SDR, and when the stream did not say"`
	AudioCodec      string  `json:"audio_codec,omitempty" doc:"aac, ac3, eac3, mp2 and the like; absent for a stream without audio"`
	AudioProfile    string  `json:"audio_profile,omitempty" doc:"The AAC profile when the stream says it"`
	AudioChannels   int     `json:"audio_channels,omitempty"`
	AudioSampleRate int     `json:"audio_sample_rate,omitempty"`
	BitrateKbps     int     `json:"bitrate_kbps,omitempty" doc:"Measured coming in, over the last seconds; absent until measured"`
}

// TVLiveVideoPlan is what the server does with the video.
type TVLiveVideoPlan struct {
	Action       string  `json:"action" enum:"copy,transcode"`
	Codec        string  `json:"codec" doc:"What the player receives: h264, or hevc for a copy of an HEVC channel"`
	Width        int     `json:"width,omitempty"`
	Height       int     `json:"height,omitempty"`
	FrameRate    float64 `json:"frame_rate,omitempty"`
	Deinterlaced bool    `json:"deinterlaced"`
	Scaled       bool    `json:"scaled" doc:"True when the picture was made smaller: to 1080p, or to 720p for 4K HEVC and for what the server was too slow to convert (too_slow)"`
}

// TVLiveAudioPlan is what the server does with the audio.
type TVLiveAudioPlan struct {
	Action   string `json:"action" enum:"copy,transcode,none"`
	Codec    string `json:"codec,omitempty" doc:"What the player receives: aac"`
	Channels int    `json:"channels,omitempty"`
}

// TVLiveHealth is how the channel has run on the server.
type TVLiveHealth struct {
	Epochs            int     `json:"epochs" doc:"Continuous runs of the packager, the first included. A new one makes the player load the stream again"`
	Redials           int     `json:"redials" doc:"Times the source was dialed again after it dropped"`
	Replans           int     `json:"replans"`
	Segments          int     `json:"segments"`
	Speed             float64 `json:"speed,omitempty" doc:"Media made per second of real time over the newest segments: 1 keeps pace, below 1 falls behind. Absent until measured"`
	EncoderFPS        float64 `json:"encoder_fps,omitempty" doc:"Frames a second a transcode makes; absent for a copy"`
	OutputBitrateKbps int     `json:"output_bitrate_kbps,omitempty" doc:"What the player receives, over the newest segments"`
}

// TVLivePlayback is a live session's playback: what the server does with the
// stream and why.
type TVLivePlayback struct {
	Method     string             `json:"method" enum:"copy,direct_stream,transcode" doc:"copy: the stream as it came. direct_stream: its video as it came, its audio converted. transcode: its video made anew"`
	Source     TVLiveSourceFacts  `json:"source"`
	Video      TVLiveVideoPlan    `json:"video"`
	Audio      TVLiveAudioPlan    `json:"audio"`
	Reasons    []TVLivePlanReason `json:"reasons" doc:"Why the stream is changed, video first; empty, never null, for a copy"`
	Replanned  *TVLiveReplan      `json:"replanned,omitempty" doc:"Present when the channel was planned again while it ran"`
	Health     TVLiveHealth       `json:"health"`
	MeasuredAt Instant            `json:"measured_at"`
}

func tvLiveReasonsOf(reasons []livetv.PlanReason) []TVLivePlanReason {
	out := make([]TVLivePlanReason, 0, len(reasons))
	for _, r := range reasons {
		reason := TVLivePlanReason{Code: string(r.Code), Value: r.Value}
		if !r.Since.IsZero() {
			reason.Since = new(NewInstant(r.Since))
		}
		out = append(out, reason)
	}
	return out
}

func tvLiveSourceOf(info livetv.StreamInfo, bitrate int64) TVLiveSourceFacts {
	return TVLiveSourceFacts{Input: info.Input, VideoCodec: info.VideoCodec, VideoProfile: info.VideoProfile, VideoLevel: info.VideoLevel,
		Width: info.Width, Height: info.Height, FrameRate: roundRate(info.FrameRate), Interlaced: info.Interlaced, BitDepth: info.BitDepth,
		Chroma: string(info.Chroma), DynamicRange: info.DynamicRange, AudioCodec: info.AudioCodec, AudioProfile: info.AudioProfile, AudioChannels: info.AudioChannels,
		AudioSampleRate: info.AudioSampleRate, BitrateKbps: int(bitrate / 1000)}
}

func tvLiveReplanOf(r *livetv.Replan) *TVLiveReplan {
	if r == nil {
		return nil
	}
	return &TVLiveReplan{From: string(r.From), Reason: string(r.Reason), Value: r.Value, At: NewInstant(r.At)}
}

func roundRate(rate float64) float64 { return math.Round(rate*1000) / 1000 }

// tvLivePlaybackOf renders a playback report; nil for none.
func tvLivePlaybackOf(p *livetv.PlaybackReport) *TVLivePlayback {
	if p == nil {
		return nil
	}
	d, st := p.Decision, p.Stats
	out := &TVLivePlayback{Method: string(livetv.MethodOf(d.Plan)),
		Source: tvLiveSourceOf(d.Source, d.InputBitrate), Reasons: tvLiveReasonsOf(d.Reasons), Replanned: tvLiveReplanOf(d.Replanned),
		MeasuredAt: NewInstant(p.At)}
	out.Video = TVLiveVideoPlan{Action: "copy", Codec: d.Plan.VideoCodec, Width: d.Source.Width, Height: d.Source.Height, FrameRate: roundRate(d.Source.FrameRate)}
	if !d.Plan.VideoCopy {
		out.Video = TVLiveVideoPlan{Action: "transcode", Codec: d.Plan.VideoCodec, Width: d.Plan.Width, Height: d.Plan.Height,
			FrameRate: roundRate(d.Plan.FrameRate), Deinterlaced: d.Plan.Deinterlace, Scaled: d.Scaled}
	}
	if st.FrameRate > 0 {
		out.Video.FrameRate = roundRate(st.FrameRate)
	}
	switch {
	case d.Plan.AudioCodec == "":
		out.Audio = TVLiveAudioPlan{Action: "none"}
	case d.Plan.AudioCopy:
		out.Audio = TVLiveAudioPlan{Action: "copy", Codec: d.Source.AudioCodec, Channels: d.Source.AudioChannels}
	default:
		out.Audio = TVLiveAudioPlan{Action: "transcode", Codec: d.Plan.AudioCodec, Channels: max(d.Plan.AudioChannels, 2)}
	}
	out.Health = TVLiveHealth{Epochs: max(p.Health.Epochs, st.Epochs), Redials: p.Health.Redials, Replans: p.Health.Replans, Segments: st.Segments,
		Speed: math.Round(st.Speed*100) / 100, EncoderFPS: math.Round(st.EncoderFPS*10) / 10,
		OutputBitrateKbps: int(st.OutputBitrate / 1000)}
	return out
}

// The viewer's own playback: what the server does with the stream and why,
// and what this session saw. The channel's shared history (lifetime counts,
// replans before the session, when a copy was found unsafe) is the
// administrator's only (TVLivePlayback).

// TVLiveSessionReason is one reason the server changes the stream.
type TVLiveSessionReason struct {
	Code  string `json:"code" enum:"hevc_not_given,video_codec_not_h264,interlaced,bit_depth,chroma,too_large,reduced,too_slow,hdr,copy_unsafe,audio_codec,audio_profile,audio_channels,audio_gaps" doc:"As TVLivePlanReason's code. Clients ignore codes they do not know"`
	Value string `json:"value,omitempty" doc:"The fact behind it; unknown when the stream did not say"`
}

// TVLiveSessionHealth is how the channel has run for this session.
type TVLiveSessionHealth struct {
	Restarts          int     `json:"restarts" doc:"Times the stream was set up anew since this session joined; each makes the player load it again"`
	Reconnects        int     `json:"reconnects" doc:"Times the source was dialed again since this session joined"`
	Speed             float64 `json:"speed,omitempty" doc:"Media made per second of real time now: 1 keeps pace. Absent until measured"`
	EncoderFPS        float64 `json:"encoder_fps,omitempty" doc:"Frames a second a transcode makes now; absent for a copy"`
	OutputBitrateKbps int     `json:"output_bitrate_kbps,omitempty" doc:"What the player receives, over the newest segments"`
}

// TVLiveSessionPlayback is a viewer's playback information.
type TVLiveSessionPlayback struct {
	Method     string                `json:"method" enum:"copy,direct_stream,transcode" doc:"copy: the stream as it came. direct_stream: its video as it came, its audio converted. transcode: its video made anew"`
	Source     TVLiveSourceFacts     `json:"source"`
	Video      TVLiveVideoPlan       `json:"video"`
	Audio      TVLiveAudioPlan       `json:"audio"`
	Reasons    []TVLiveSessionReason `json:"reasons" doc:"Why the stream is changed, video first; empty, never null, for a copy"`
	Replanned  *TVLiveReplan         `json:"replanned,omitempty" doc:"Present when the server changed the plan while this session watched"`
	Health     TVLiveSessionHealth   `json:"health"`
	MeasuredAt Instant               `json:"measured_at"`
}

// tvLiveSessionPlaybackOf renders a session's playback for its viewer.
func tvLiveSessionPlaybackOf(s livetv.Session) *TVLiveSessionPlayback {
	full := tvLivePlaybackOf(s.Playback)
	if full == nil {
		return nil
	}
	out := &TVLiveSessionPlayback{Method: full.Method, Source: full.Source, Video: full.Video, Audio: full.Audio,
		Reasons: make([]TVLiveSessionReason, 0, len(full.Reasons)), MeasuredAt: full.MeasuredAt}
	for _, r := range s.Reasons() {
		out.Reasons = append(out.Reasons, TVLiveSessionReason{Code: string(r.Code), Value: r.Value})
	}
	if r := s.Playback.Decision.Replanned; r != nil && !r.At.Before(s.CreatedAt) {
		out.Replanned = full.Replanned
	}
	restarts, reconnects := s.SinceJoin()
	out.Health = TVLiveSessionHealth{Restarts: restarts, Reconnects: reconnects, Speed: full.Health.Speed,
		EncoderFPS: full.Health.EncoderFPS, OutputBitrateKbps: full.Health.OutputBitrateKbps}
	return out
}

// The live history, for the admin insights.

// AdminTVLiveHistoryProgram is a program a session watched.
type AdminTVLiveHistoryProgram struct {
	ProgramID ID      `json:"program_id" doc:"The guide's id when the session ended; the program may since have left the guide"`
	Title     string  `json:"title" doc:"The title the guide gave it when the session ended; empty when it had none"`
	From      Instant `json:"from"`
	Seconds   float64 `json:"seconds"`
}

// AdminTVLiveHistoryEntry is one ended live session.
type AdminTVLiveHistoryEntry struct {
	SessionID      ID                          `json:"session_id"`
	UserID         ID                          `json:"user_id"`
	ProfileID      ID                          `json:"profile_id"`
	ProfileName    string                      `json:"profile_name"`
	ChannelID      ID                          `json:"channel_id" doc:"The channel's id. The channel may since have been removed; channel_name and channel_number are as they were when the session ended"`
	ChannelName    string                      `json:"channel_name"`
	ChannelNumber  string                      `json:"channel_number"`
	Programs       []AdminTVLiveHistoryProgram `json:"programs" doc:"Empty, never null"`
	StartedAt      Instant                     `json:"started_at"`
	EndedAt        Instant                     `json:"ended_at"`
	WatchedSeconds float64                     `json:"watched_seconds" doc:"Time on air less pauses, from when the channel was ready"`
	Outcome        string                      `json:"outcome" enum:"watched,failed" doc:"failed: the start was refused, or the session ended because the channel could not be played (unsupported_source, upstream_lost, ingest_ended, repeating_clip) or the server stopped it (server_stopping)"`
	EndReason      string                      `json:"end_reason" doc:"As the session's end_reason, or refused"`
	Refusal        string                      `json:"refusal,omitempty" doc:"Why a start was refused: limit_source, limit_server, limit_account, conversion_off, conversion_limit, policy_denied (the server's playback policy denied it), unsupported_source, too_large_to_convert (a 4K HEVC channel on a server too small to convert it), conversion_too_slow (the server could not convert the channel as fast as it comes), upstream_denied, blocked_address, upstream_unavailable and the like"`
	PlayMethod     string                      `json:"play_method,omitempty" enum:"copy,direct_stream,transcode" doc:"Absent when the session never played"`
	Reasons        []TVLivePlanReason          `json:"reasons" doc:"Empty, never null"`
	Replanned      *TVLiveReplan               `json:"replanned,omitempty"`
	Source         TVLiveSourceFacts           `json:"source"`
	ClientName     string                      `json:"client_name,omitempty"`
	ClientVersion  string                      `json:"client_version,omitempty"`
	DeviceID       string                      `json:"device_id,omitempty"`
	DevicePlatform string                      `json:"device_platform,omitempty"`
	Epochs         int                         `json:"epochs"`
	Redials        int                         `json:"redials"`
	BitrateKbps    int                         `json:"bitrate_kbps,omitempty"`
}

// AdminTVLiveChannelTotal is one channel's watch time in the period.
type AdminTVLiveChannelTotal struct {
	ChannelID      ID      `json:"channel_id"`
	ChannelName    string  `json:"channel_name" doc:"As of the channel's newest session in the period"`
	ChannelNumber  string  `json:"channel_number"`
	Sessions       int     `json:"sessions"`
	WatchedSeconds float64 `json:"watched_seconds"`
}

// AdminTVLiveCount is a count by code.
type AdminTVLiveCount struct {
	Code  string `json:"code"`
	Value string `json:"value,omitempty" doc:"For a reason: unknown when the stream did not tell, may_be_he when its audio may be HE-AAC; absent for a reason counted by its code alone"`
	Count int    `json:"count"`
}

// AdminTVLiveInsights is live TV in a period.
type AdminTVLiveInsights struct {
	From           Instant                   `json:"from"`
	To             Instant                   `json:"to"`
	Sessions       int                       `json:"sessions"`
	Failed         int                       `json:"failed"`
	WatchedSeconds float64                   `json:"watched_seconds"`
	Viewers        int                       `json:"viewers" doc:"Accounts with a session in the period"`
	TopChannels    []AdminTVLiveChannelTotal `json:"top_channels" doc:"By watch time, at most ten; empty, never null"`
	PlayMethods    []AdminTVLiveCount        `json:"play_methods" doc:"Sessions that played, by method: copy, direct_stream, transcode"`
	Reasons        []AdminTVLiveCount        `json:"transcode_reasons" doc:"Sessions that played, by each reason their stream was changed"`
	Failures       []AdminTVLiveCount        `json:"failures" doc:"Sessions that failed, by refusal or end reason"`
}

// AdminTVLiveWindow is the window the live history is read for: the one every
// Insights tab reads (AdminInsightsWindowInput), in its timezone.
type AdminTVLiveWindow struct {
	Range    string `query:"range" enum:"7d,30d,90d,1y,all,custom" default:"30d" doc:"Preset time window or custom"`
	FromDate string `query:"from_date" format:"date" doc:"Inclusive local start date (YYYY-MM-DD in tz), required when range=custom"`
	ToDate   string `query:"to_date" format:"date" doc:"Inclusive local end date (YYYY-MM-DD in tz), required when range=custom"`
	TZ       string `query:"tz" maxLength:"128" default:"UTC" doc:"IANA timezone the window's days are counted in"`
	UserID   ID     `query:"user_id" doc:"Only this account's sessions"`
}

type AdminTVLiveInsightsInput struct {
	AdminTVLiveWindow
}

type AdminTVLiveHistoryInput struct {
	AdminTVLiveWindow
	CursorListInput
}

type AdminTVLiveInsightsOutput struct{ Body AdminTVLiveInsights }
type AdminTVLiveHistoryOutput struct {
	Body Collection[AdminTVLiveHistoryEntry]
}

// period resolves the window, sessions that started in [from, to).
func (w AdminTVLiveWindow) period() (from, to time.Time, user int, p *Problem) {
	from, to, err := handlers.ResolveInsightsPeriod(time.Now(), w.Range, w.FromDate, w.ToDate, w.TZ)
	if err != nil {
		return time.Time{}, time.Time{}, 0, insightsWindowProblem(w.TZ)
	}
	if w.UserID != "" {
		user, p = adminTVAccessUserID(w.UserID, "query.user_id")
	}
	return from, to, user, p
}

// filter is the window as a cursor is bound to it: as it was asked for, since
// a preset's bounds move with the clock.
func (w AdminTVLiveWindow) filter() string {
	var f cursorFilter
	f.add("range", w.Range)
	f.add("from_date", w.FromDate)
	f.add("to_date", w.ToDate)
	f.add("tz", w.TZ)
	f.add("user_id", string(w.UserID))
	return f.String()
}

// liveReasonCounts is liveCounts for reasons, keyed by livetv.ReasonKey:
// each with its code and, for a key that carries one, its value.
func liveReasonCounts(m map[string]int) []AdminTVLiveCount {
	out := liveCounts(m)
	for i := range out {
		out[i].Code, out[i].Value = livetv.SplitReasonKey(out[i].Code)
	}
	return out
}

func liveCounts(m map[string]int) []AdminTVLiveCount {
	out := make([]AdminTVLiveCount, 0, len(m))
	for code, n := range m {
		out = append(out, AdminTVLiveCount{Code: code, Count: n})
	}
	slices.SortFunc(out, func(a, b AdminTVLiveCount) int {
		if a.Count != b.Count {
			return b.Count - a.Count
		}
		return strings.Compare(a.Code, b.Code)
	})
	return out
}

func adminTVLiveHistoryEntryOf(row livetv.LiveHistoryRow) AdminTVLiveHistoryEntry {
	programs := make([]AdminTVLiveHistoryProgram, 0, len(row.Programs))
	for _, p := range row.Programs {
		programs = append(programs, AdminTVLiveHistoryProgram{ProgramID: ID(p.ProgramID), Title: p.Title, From: NewInstant(p.From), Seconds: p.Seconds})
	}
	return AdminTVLiveHistoryEntry{SessionID: ID(row.SessionID), UserID: IDFromInt(int64(row.UserID)), ProfileID: ID(row.ProfileID),
		ProfileName: row.ProfileName, ChannelID: ID(row.ChannelID), ChannelName: row.ChannelName, ChannelNumber: row.ChannelNumber,
		Programs: programs, StartedAt: NewInstant(row.StartedAt), EndedAt: NewInstant(row.EndedAt),
		WatchedSeconds: math.Round(row.WatchedSeconds), Outcome: row.Outcome, EndReason: row.EndReason, Refusal: row.Refusal,
		PlayMethod: row.PlayMethod, Reasons: tvLiveReasonsOf(row.Reasons), Replanned: tvLiveReplanOf(row.Replanned),
		Source: tvLiveSourceOf(row.Source, 0), ClientName: row.Client.Name, ClientVersion: row.Client.Version,
		DeviceID: row.Client.DeviceID, DevicePlatform: row.Client.DevicePlatform, Epochs: row.Epochs, Redials: row.Redials,
		BitrateKbps: row.BitrateKbps}
}

func (reg *Registry) hasLiveHistory() bool { return reg.deps.AdminTVLiveHistory != nil }

func registerAdminTVLiveHistory(reg *Registry) {
	Register(reg, reg.adminTVLiveOperation(reg.hasLiveHistory, http.MethodGet, "/live/insights", "getAdminTVLiveInsights",
		"Sum live TV sessions that started in a period: sessions, failures, watch time, accounts, the channels watched most, how the server played them (copy, direct_stream, transcode), why it changed their streams, and why sessions failed. Library playback is in the playback insights; this is live channels only."),
		func(ctx context.Context, in *AdminTVLiveInsightsInput) (*AdminTVLiveInsightsOutput, error) {
			from, to, user, p := in.period()
			if p != nil {
				return nil, p
			}
			sum, err := reg.deps.AdminTVLiveHistory.LiveInsights(ctx, livetv.LiveInsightsQuery{From: from, To: to, UserID: user})
			if err != nil {
				return nil, liveProblem(err, "Live history")
			}
			body := AdminTVLiveInsights{From: NewInstant(from), To: NewInstant(to), Sessions: sum.Sessions, Failed: sum.Failed,
				WatchedSeconds: math.Round(sum.WatchedSeconds), Viewers: sum.Viewers, TopChannels: make([]AdminTVLiveChannelTotal, 0, len(sum.TopChannels)),
				PlayMethods: liveCounts(sum.Methods), Reasons: liveReasonCounts(sum.Reasons), Failures: liveCounts(sum.Failures)}
			for _, c := range sum.TopChannels {
				body.TopChannels = append(body.TopChannels, AdminTVLiveChannelTotal{ChannelID: ID(c.ChannelID), ChannelName: c.ChannelName,
					ChannelNumber: c.ChannelNumber, Sessions: c.Sessions, WatchedSeconds: math.Round(c.WatchedSeconds)})
			}
			return &AdminTVLiveInsightsOutput{Body: body}, nil
		})

	cursors := NewCursors(reg.deps.CursorSecret)
	Register(reg, reg.adminTVLiveOperation(reg.hasLiveHistory, http.MethodGet, "/live/history", "listAdminTVLiveHistory",
		"List ended live TV sessions, newest first: who watched which channel and programs for how long, how the server played the stream and why, and why a session failed. Rows outlive the channel and the guide rows they name. No row holds a source address or a client address."),
		func(ctx context.Context, in *AdminTVLiveHistoryInput) (*AdminTVLiveHistoryOutput, error) {
			from, to, user, p := in.period()
			if p != nil {
				return nil, p
			}
			query := livetv.LiveHistoryQuery{From: from, To: to, UserID: user, Limit: in.Limit}
			scope := CursorScope{OperationID: "listAdminTVLiveHistory", Security: adminTVScope(ctx, "live-history"),
				Filter: in.filter(), Sort: "-started_at", Tiebreaker: "session_id"}
			if in.Cursor != "" {
				query.After = new(livetv.LiveHistoryKey)
				if p := cursors.Decode(scope, in.Cursor, query.After); p != nil {
					return nil, p
				}
			}
			rows, last, err := reg.deps.AdminTVLiveHistory.LiveHistoryPage(ctx, query)
			if err != nil {
				return nil, liveProblem(err, "Live history")
			}
			next := ""
			if last != nil {
				if next, err = cursors.Encode(scope, *last); err != nil {
					return nil, serviceProblem(err)
				}
			}
			items := make([]AdminTVLiveHistoryEntry, 0, len(rows))
			for _, row := range rows {
				items = append(items, adminTVLiveHistoryEntryOf(row))
			}
			return &AdminTVLiveHistoryOutput{Body: Paginated(items, next)}, nil
		})
}

// liveWatchedSoFar is a running session's time on air less its pauses.
func liveWatchedSoFar(s livetv.Session, now time.Time) float64 {
	paused := s.Watch.Paused
	if s.Paused && !s.Watch.LastBeat.IsZero() && now.After(s.Watch.LastBeat) {
		paused += now.Sub(s.Watch.LastBeat)
	}
	if s.ReadyAt.IsZero() {
		return 0
	}
	return math.Round(max(now.Sub(s.ReadyAt)-paused, 0).Seconds())
}
