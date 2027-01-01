package apiv2

import (
	"context"
	"math"
	"net/http"
	"time"

	"github.com/Silo-Server/silo-server/internal/livetv"
)

// AdminTVPerformanceService reads how live channels play and sets where their
// viewers start.
type AdminTVPerformanceService interface {
	ChannelPerformance(ctx context.Context, since time.Time, limit int) ([]livetv.ChannelPerformance, error)
	SetFixedDelay(ctx context.Context, channelID string, delay time.Duration) error
}

const (
	performanceDays  = 7
	performanceLimit = 500
)

// AdminTVChannelPerformance is how one live channel has arrived and played.
type AdminTVChannelPerformance struct {
	ChannelID             ID       `json:"channel_id"`
	ChannelName           string   `json:"channel_name"`
	ChannelNumber         string   `json:"channel_number,omitempty"`
	SourceName            string   `json:"source_name" doc:"What an administrator called the channel's source; empty for a scoped API key"`
	Sessions              int      `json:"sessions" minimum:"0" doc:"Sessions that played, in the period"`
	WatchedSeconds        float64  `json:"watched_seconds" minimum:"0"`
	CountedSessions       int      `json:"counted_sessions" minimum:"0" doc:"Of sessions, those whose app counts stalls. stall_count and stalled_ms are theirs alone: with 0 nothing is known of stalls"`
	CountedWatchedSeconds float64  `json:"counted_watched_seconds" minimum:"0" doc:"What the counted sessions watched"`
	StallCount            int      `json:"stall_count" minimum:"0" doc:"How often the picture stopped to wait for more video. A viewer's own connection can be the cause as well as the channel"`
	StalledMS             int64    `json:"stalled_ms" minimum:"0"`
	Redials               int      `json:"redials" minimum:"0" doc:"Times the source was dialed again while somebody watched"`
	GapSeconds            float64  `json:"gap_seconds,omitempty" doc:"The longest the server measured between two deliveries of the channel's stream, where that is long enough to matter. Absent for a channel that arrives evenly or was not measured lately"`
	GapTimes              int      `json:"gap_times,omitempty" doc:"How often the channel was found uneven, at most once an hour. It is remembered for 48 hours after the first and twice as long each time, 30 days at most. Absent for one long gap seen once, which is remembered for an hour"`
	GapRememberedUntil    *Instant `json:"gap_remembered_until,omitempty"`
	AutomaticDelaySeconds int      `json:"automatic_delay_seconds" doc:"About how far behind live the server starts viewers by itself, by what it knows of the channel. Some streams need a little more"`
	FixedDelaySeconds     *int     `json:"fixed_delay_seconds,omitempty" doc:"What an administrator set in its place. Absent while it is automatic. A viewer's own extra buffer comes on top of either"`
}

// AdminTVPerformance is how live channels have arrived and played lately.
type AdminTVPerformance struct {
	Since    Instant                     `json:"since" doc:"The period's start; it lasts until now"`
	Channels []AdminTVChannelPerformance `json:"channels" doc:"At most 500: channels watched in the period, known to arrive unevenly or given a fixed delay, those that stalled most for the time they were watched first. Empty, never null"`
}

type AdminTVPerformanceOutput struct{ Body AdminTVPerformance }

// AdminTVChannelDelay is the distance from live an administrator sets for a
// channel.
type AdminTVChannelDelay struct {
	FixedDelaySeconds *int `json:"fixed_delay_seconds" required:"true" nullable:"true" minimum:"6" maximum:"30" doc:"How far behind live the channel's viewers start, in place of what the server measured. null leaves it to the server again. It counts from the next start of the channel for each viewer; a stream with long segments starts no closer than three of them, and a profile without rewind is kept within about the newest 24 seconds"`
}

type AdminTVChannelDelayInput struct {
	RawBody   []byte
	ChannelID string `path:"channel_id" maxLength:"64" doc:"A live channel's id"`
	Body      AdminTVChannelDelay
}
type AdminTVChannelDelayOutput struct{ Body AdminTVChannelDelay }

func adminTVChannelPerformanceOf(c livetv.ChannelPerformance) AdminTVChannelPerformance {
	out := AdminTVChannelPerformance{ChannelID: ID(c.ChannelID), ChannelName: c.Name, ChannelNumber: c.Number, SourceName: c.SourceName,
		Sessions: c.Sessions, WatchedSeconds: math.Round(c.WatchedSeconds), CountedSessions: c.CountedSessions,
		CountedWatchedSeconds: math.Round(c.CountedSeconds), StallCount: c.Stalls.Count, StalledMS: c.Stalls.Time.Milliseconds(), Redials: c.Redials,
		GapSeconds: math.Round(c.Gap.Gap.Seconds()*10) / 10, GapTimes: c.Gap.Times,
		AutomaticDelaySeconds: int(livetv.AutomaticDelay(c.Gap.Gap) / time.Second)}
	if c.Gap.Gap > 0 {
		out.GapRememberedUntil = new(NewInstant(c.Gap.Until))
	}
	if c.Fixed > 0 {
		out.FixedDelaySeconds = new(int(c.Fixed / time.Second))
	}
	return out
}

func (reg *Registry) hasPerformance() bool { return reg.deps.AdminTVPerformance != nil }

func registerAdminTVPerformance(reg *Registry) {
	Register(reg, reg.adminTVLiveOperation(reg.hasPerformance, http.MethodGet, "/live/performance", "getAdminTVLivePerformance",
		"Read how live channels have arrived and played in the last 7 days: how unevenly each is sent, how often and how long its viewers' pictures stopped, and how far behind live its viewers start."),
		func(ctx context.Context, _ *struct{}) (*AdminTVPerformanceOutput, error) {
			since := time.Now().AddDate(0, 0, -performanceDays)
			channels, err := reg.deps.AdminTVPerformance.ChannelPerformance(ctx, since, performanceLimit)
			if err != nil {
				return nil, liveProblem(err, "Live history")
			}
			body := AdminTVPerformance{Since: NewInstant(since), Channels: make([]AdminTVChannelPerformance, 0, len(channels))}
			for _, c := range channels {
				if scopedAPIKey(ctx) {
					c.SourceName = ""
				}
				body.Channels = append(body.Channels, adminTVChannelPerformanceOf(c))
			}
			return &AdminTVPerformanceOutput{Body: body}, nil
		})

	put := reg.adminTVLiveOperation(reg.hasPerformance, http.MethodPut, "/channels/{channel_id}/delay", "putAdminTVChannelDelay",
		"Set how far behind live a live channel's viewers start, in place of what the server measured, or leave it to the server again. The last write stands. Viewers who are watching keep theirs until they start the channel again. A scheduled channel answers 404.")
	put.RetrySafety = RetrySafetyNaturalIdempotent
	put.Errors = append(put.Errors, http.StatusNotFound)
	Register(reg, put, func(ctx context.Context, in *AdminTVChannelDelayInput) (*AdminTVChannelDelayOutput, error) {
		if p := rejectNonNullableNulls(in.RawBody, map[string]bool{"fixed_delay_seconds": true}); p != nil {
			return nil, p
		}
		delay := time.Duration(intOr0(in.Body.FixedDelaySeconds)) * time.Second
		if err := reg.deps.AdminTVPerformance.SetFixedDelay(ctx, in.ChannelID, delay); err != nil {
			return nil, liveProblem(err, "TV channel")
		}
		return &AdminTVChannelDelayOutput{Body: in.Body}, nil
	})
}
