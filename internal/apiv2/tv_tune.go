package apiv2

import (
	"context"
	"math"
	"net/http"
	"time"

	"github.com/Silo-Server/silo-server/internal/imagesize"
	"github.com/Silo-Server/silo-server/internal/tv"
)

const (
	tvTuneOnAir       = "on_air"
	tvTuneUnavailable = "unavailable"
	// tvTuneSessionRequired is the answer for a live channel: it plays
	// through a live session, not a library file.
	tvTuneSessionRequired = "session_required"

	// tvTuneMaxRetry bounds retry_after_seconds. The time a profile has
	// nothing to play on a channel can end early, when the schedule fills a
	// gap, so a client asks again at least this often.
	tvTuneMaxRetry = 5 * time.Minute
)

// TVTune is what the acting profile gets on a channel right now: the slot on
// air and where in its file the channel is, or nothing to play.
//
// Nothing of a slot the profile may not play is here. Such a slot, a gap in
// the schedule and a slot whose file is gone are the same unavailable answer,
// with no file, program or title, and a retry time no later than the end of
// the unavailable cell the guide shows the same profile.
type TVTune struct {
	Status               string     `json:"status" enum:"on_air,unavailable,session_required" doc:"session_required: the channel is a live channel (mode live) the profile may watch now. It plays through startTVLiveSession, not a file; program is the program on air when the guide has one the profile may see, and no other member is present. on_air: the profile may play what is on, and file_id, media_item_id, start_position_seconds, slot_end_at and program are present. unavailable: there is nothing it can play now, on a live channel too when the profile's rating limit allows nothing on it, and reason and retry_after_seconds are present"`
	Mode                 string     `json:"mode" enum:"scheduled,live" doc:"How the channel plays, as on the channel"`
	ServerTime           Instant    `json:"server_time" doc:"The instant the answer is for, on the server's clock. start_position_seconds is the channel's position at this instant: a client that starts playback later adds the time that passed"`
	LineupRevision       string     `json:"lineup_revision" doc:"Opaque revision of the acting profile's lineup, as on the channel list and the guide"`
	FileID               *ID        `json:"file_id,omitempty" doc:"The library file the channel is playing. Start it, or a single-file version of the same edition within 5 seconds of its length, with startPlayback, sending start_position_seconds plus its length minus this file's, or 0 when that is negative, as start_position, progress_persistence client and origin tv. Playback start checks the profile's access to the file again"`
	MediaItemID          *ID        `json:"media_item_id,omitempty" doc:"The catalog item file_id is a file of, an episode or a movie: the value getTVProgram answers as media_item_id for program, so a client needs no program read before it starts playback or reads the item from the catalog. Present with file_id, under the same rule: only for a slot the profile may play"`
	StartPositionSeconds *float64   `json:"start_position_seconds,omitempty" nullable:"false" minimum:"0" doc:"How far into the file the channel is at server_time, in seconds"`
	SlotEndAt            *Instant   `json:"slot_end_at,omitempty" doc:"When the slot ends. The slot after it starts at this instant: tune again then, and after a sleep or a reconnect"`
	Program              *TVProgram `json:"program,omitempty" doc:"The slot on air, compact, as a guide cell carries it"`
	Reason               string     `json:"reason,omitempty" enum:"no_program" doc:"Present exactly when status is unavailable. no_program: nothing is scheduled, the scheduled file is gone, or the profile may not play what is on; the three are not told apart"`
	RetryAfterSeconds    *int       `json:"retry_after_seconds,omitempty" nullable:"false" minimum:"1" maximum:"300" doc:"Tune again after this many seconds: at the end of the time with nothing to play, or after 300 seconds if that is sooner"`
}

// TVTuneOutput is the tuneTVChannel response.
type TVTuneOutput struct {
	Body TVTune
}

func registerTVTune(reg *Registry) {
	op := humaOp(http.MethodPost, Prefix+"/tv/channels/{channel_id}/tune", "tuneTVChannel", "tv",
		"Ask what the acting profile gets on a channel right now. For a scheduled channel it answers the slot on air with the library file to play and the position to start at, or that there is nothing the profile can play and when to ask again. For a live channel the profile may watch it answers session_required with the program on air: the client then calls startTVLiveSession. It starts nothing and changes nothing; for a scheduled channel the client then calls startPlayback. A channel outside the profile's projection answers 404, the same as one that does not exist.")
	op.Errors = []int{http.StatusNotFound}
	tune := withOrigins(reg.tvOperation(op), grantedCatalogRead)
	// A tune is a read: asking twice changes nothing.
	tune.RetrySafety = RetrySafetyNaturalIdempotent
	Register(reg, tune, func(ctx context.Context, in *TVChannelInput) (*TVTuneOutput, error) {
		service, scope, p := reg.tvViewer(ctx)
		if p != nil {
			return nil, p
		}
		now := NewInstant(reg.now()).Time
		answer, err := service.TVTune(ctx, scope, in.ChannelID, now)
		if err != nil {
			return nil, tvViewerProblem(err, "TV channel")
		}
		body := tvTuneOf(answer, now)
		if body.Program != nil && body.MediaItemID != nil {
			// The year a guide or On Now summary carries, read the same
			// way: what the catalog shows this profile of the item. A read
			// that fails, or an item it shows nothing of, leaves the year
			// out; the tune is answered all the same.
			item := string(*body.MediaItemID)
			if summaries, err := service.TVProgramSummaries(ctx, scope, []string{item}, imagesize.Request{}); err == nil {
				body.Program.Year = summaries[item].Year
			}
		}
		return &TVTuneOutput{Body: body}, nil
	})
}

// tvTuneOf renders a tune answered for now. A file is named only through
// tv.Tune.PlayableFile, which is the projection's decision that the profile
// may play the slot.
func tvTuneOf(answer tv.Tune, now time.Time) TVTune {
	out := TVTune{
		Status: tvTuneUnavailable, Mode: string(answer.Mode()),
		ServerTime: NewInstant(now), LineupRevision: answer.LineupRevision,
	}
	if answer.Mode() == tv.ModeLive && !answer.Refused {
		// A live channel is watched through a session. Tune stays a read:
		// it says so, and what is on.
		out.Status = tvTuneSessionRequired
		if answer.Program != nil {
			out.Program = new(tvProgramOf(*answer.Program, answer.Channel.Channel))
		}
		return out
	}
	fileID, ok := answer.PlayableFile()
	if !ok {
		out.Reason = string(tv.UnavailableNoProgram)
		wait := min(answer.Until.Sub(now), tvTuneMaxRetry)
		out.RetryAfterSeconds = new(max(1, int(math.Ceil(wait.Seconds()))))
		return out
	}
	out.Status = tvTuneOnAir
	out.FileID = new(IDFromInt(int64(fileID)))
	if answer.MediaItemID != "" {
		out.MediaItemID = new(ID(answer.MediaItemID))
	}
	out.StartPositionSeconds = new(max(0, answer.Position.Seconds()))
	out.SlotEndAt = new(NewInstant(answer.Program.EndAt))
	out.Program = new(tvProgramOf(*answer.Program, answer.Channel.Channel))
	return out
}
