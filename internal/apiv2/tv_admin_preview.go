package apiv2

import (
	"context"
	"net/http"
	"time"

	"github.com/Silo-Server/silo-server/internal/tv"
)

// AdminTVSchedulePreviewSlot is one entry of the guide row a rule would
// give a channel.
type AdminTVSchedulePreviewSlot struct {
	Kind          string  `json:"kind" enum:"program,block" doc:"program: one slot. block: a run of slots each shorter than guide_min_duration_seconds, merged as the guide merges them; it carries the times and program_count only"`
	StartAt       Instant `json:"start_at"`
	EndAt         Instant `json:"end_at"`
	ProgramCount  int     `json:"program_count" minimum:"1" doc:"How many slots the entry stands for; 1 for a program"`
	MediaItemID   ID      `json:"media_item_id,omitempty" doc:"The movie the slot plays, or the series of the episode it plays"`
	MediaType     string  `json:"media_type,omitempty" enum:"movie,episode"`
	Title         string  `json:"title,omitempty" doc:"The movie's or the series' title, in the catalog's stored language"`
	Subtitle      string  `json:"subtitle,omitempty" doc:"An episode's own title, when it has one"`
	SeasonNumber  *int    `json:"season_number,omitempty"`
	EpisodeNumber *int    `json:"episode_number,omitempty"`
	Year          *int    `json:"year,omitempty" doc:"The movie's or the series' year, when the catalog has one"`
	ContentRating string  `json:"content_rating,omitempty" doc:"The movie's or the series' content rating, when the catalog has one"`
}

// What a previewed slot plays.
const (
	adminTVMediaMovie   = "movie"
	adminTVMediaEpisode = "episode"
)

// AdminTVSchedulePreview is what a schedule rule would put on a channel.
type AdminTVSchedulePreview struct {
	CountOnly           bool                         `json:"count_only" doc:"True for an answer to count_only: title_count, movie_count and series_count are set, counting every title the rule selects, one with no file to play included and versions not applied; every other count is 0 and slots is empty"`
	TitleCount          int                          `json:"title_count" minimum:"0" doc:"Movies and series the rule plays. 0 means the channel would have nothing on air"`
	MovieCount          int                          `json:"movie_count" minimum:"0"`
	SeriesCount         int                          `json:"series_count" minimum:"0"`
	EpisodeCount        int                          `json:"episode_count" minimum:"0" doc:"Episodes with a file to play"`
	CandidateCount      int                          `json:"candidate_count" minimum:"0" maximum:"50000" doc:"Files the rule plays, one per movie and episode, counted up to the 50,000 a channel schedules from"`
	Truncated           bool                         `json:"truncated" doc:"True when the rule matches more than 50,000 files; the rest would be left out, and the other counts are of the 50,000"`
	TotalTitleCount     *int                         `json:"total_title_count,omitempty" minimum:"0" doc:"The movies and series the rule selects in all, counted without the 50,000 bound and without applying versions; sent with a truncated preview, and absent from one whose count could not be made. Files past the bound are not counted"`
	Capped              bool                         `json:"capped" doc:"True when the files are so short that the timeline would stop 20,000 slots ahead, before the end of its 14-day window"`
	RuntimeSeconds      int64                        `json:"runtime_seconds" minimum:"0" doc:"The files' total length"`
	RepeatsAfterSeconds int64                        `json:"repeats_after_seconds" minimum:"0" doc:"How long the channel plays before its order starts over: every order plays each file once a pass, so this is runtime_seconds. A rule with a rotation has no such pass: read first_repeat_seconds"`
	FirstRepeatSeconds  *int64                       `json:"first_repeat_seconds,omitempty" minimum:"0" doc:"How long the channel plays before any file airs again. Absent when nothing repeats in the 14 days laid out"`
	FirstRepeatTitle    string                       `json:"first_repeat_title,omitempty" doc:"The movie or series that repeats first"`
	Airtime             []AdminTVAirtimeShare        `json:"airtime" maxItems:"5" doc:"What takes the most of the next 14 days, most first; empty, never null"`
	Above1080pCount     *int                         `json:"above_1080p_count,omitempty" minimum:"0" doc:"Programs from from to to, each one in a block included, scheduled from a file above 1080p. A profile whose playback quality is limited to 1080p sees no program there, also when the title has a smaller version. A program already on air that the rule no longer plays is not counted. Absent from a count_only answer, which schedules nothing"`
	From                Instant                      `json:"from" doc:"Where slots start: now"`
	To                  Instant                      `json:"to" doc:"Where slots end: 24 hours after from, or earlier when 1,500 entries did not reach that far"`
	Slots               []AdminTVSchedulePreviewSlot `json:"slots" maxItems:"1500" doc:"The channel's guide row from from to to; empty, never null. The first one may have started already"`
}

// AdminTVAirtimeShare is one title's part of a previewed timeline.
type AdminTVAirtimeShare struct {
	MediaItemID ID      `json:"media_item_id,omitempty" doc:"The series; absent for the movies, which are counted together"`
	Title       string  `json:"title,omitempty" doc:"The series' title; absent for the movies"`
	Share       float64 `json:"share" minimum:"0" maximum:"1"`
}

// AdminTVSchedulePreviewBody is a draft rule and how to preview it.
type AdminTVSchedulePreviewBody struct {
	AdminTVScheduleRuleBody
	GuideMinDurationSeconds int  `json:"guide_min_duration_seconds,omitempty" minimum:"0" maximum:"3600" doc:"Merge runs of slots shorter than this into blocks, as the guide does for a channel with this minimum. 0, the default, merges nothing"`
	ChannelID               ID   `json:"channel_id,omitempty" doc:"The channel the rule is for. Its program on air stays and its series go on from their last episode aired, as after putAdminTVScheduleRule. Omitted, the rule is laid out for a channel that has aired nothing"`
	CountOnly               bool `json:"count_only,omitempty" doc:"Count the titles the rule selects, without applying versions, and lay nothing out: one catalog statement, for a count that follows a form as it is edited. Send one at a time"`
}

type AdminTVSchedulePreviewInput struct {
	RawBody []byte
	Body    AdminTVSchedulePreviewBody
}
type AdminTVSchedulePreviewOutput struct {
	Body AdminTVSchedulePreview
}

func registerAdminTVSchedulePreview(reg *Registry) {
	preview := adminTVOperation(http.MethodPost, "/schedule-rule-preview", "previewAdminTVScheduleRule",
		"Show what a schedule rule would play, without storing anything: how many titles and files it matches, how long they run before the order repeats, and the guide row it would give a channel from now for 24 hours: the one channel_id names, or one that has aired nothing yet. The rule is checked as putAdminTVScheduleRule checks it. An omitted seed is 0 and an omitted anchor_at is now: send a rule's own to see that rule's order. With count_only it counts titles in one statement, apart from the full previews: it has a few places and five seconds of its own. The server computes few previews at a time; with no room, or when one takes longer than about 20 seconds, it answers 503 with Retry-After. Works while TV channels are turned off.")
	// It reads the catalog and writes nothing, so the same request can be
	// sent again and a demo server's visitors may send it.
	preview.RetrySafety = RetrySafetyNaturalIdempotent
	preview.DemoRestricted = false
	Register(reg, preview, func(ctx context.Context, in *AdminTVSchedulePreviewInput) (*AdminTVSchedulePreviewOutput, error) {
		svc, p := reg.adminTV()
		if p != nil {
			return nil, p
		}
		if p := rejectNonNullableNulls(in.RawBody, nil); p != nil {
			return nil, p
		}
		if p := adminTVRuleNulls(in.RawBody, locationBody); p != nil {
			return nil, p
		}
		edit, p := in.Body.edit(locationBody)
		if p != nil {
			return nil, p
		}
		preview, err := svc.PreviewAdminTVScheduleRule(ctx, edit, tv.PreviewOptions{
			GuideMinimum: time.Duration(in.Body.GuideMinDurationSeconds) * time.Second, CountOnly: in.Body.CountOnly, ChannelID: string(in.Body.ChannelID)})
		if err != nil {
			return nil, adminTVProblem(err, adminTVChannelNoun, locationBody)
		}
		return &AdminTVSchedulePreviewOutput{Body: adminTVSchedulePreviewOf(preview)}, nil
	})
}

func adminTVSchedulePreviewOf(preview tv.RulePreview) AdminTVSchedulePreview {
	out := AdminTVSchedulePreview{
		CountOnly: preview.CountOnly, TitleCount: preview.Titles, MovieCount: preview.Movies, SeriesCount: preview.Series,
		EpisodeCount: preview.Episodes, CandidateCount: preview.Candidates, Truncated: preview.Truncated, Capped: preview.Capped,
		RuntimeSeconds: int64(preview.Runtime / time.Second), RepeatsAfterSeconds: int64(preview.Runtime / time.Second),
		From: NewInstant(preview.From), To: NewInstant(preview.To),
		Slots: make([]AdminTVSchedulePreviewSlot, 0, len(preview.Entries)),
	}
	out.Airtime = make([]AdminTVAirtimeShare, 0, len(preview.Airtime))
	for _, share := range preview.Airtime {
		out.Airtime = append(out.Airtime, AdminTVAirtimeShare{MediaItemID: ID(share.ItemID), Title: share.Title, Share: share.Share})
	}
	if preview.FirstRepeat > 0 {
		out.FirstRepeatSeconds, out.FirstRepeatTitle = new(int64(preview.FirstRepeat/time.Second)), preview.FirstRepeatTitle
	}
	if !preview.CountOnly {
		out.Above1080pCount = new(preview.Above1080p)
	}
	if preview.TotalCounted {
		out.TotalTitleCount = new(preview.TotalMovies + preview.TotalSeries)
	}
	for _, entry := range preview.Entries {
		slot := AdminTVSchedulePreviewSlot{Kind: "block", StartAt: NewInstant(entry.StartAt), EndAt: NewInstant(entry.EndAt), ProgramCount: entry.Programs}
		if entry.Programs == 0 {
			slot.Kind, slot.ProgramCount, slot.MediaType = "program", 1, adminTVMediaMovie
			slot.MediaItemID, slot.Title, slot.Subtitle, slot.ContentRating = ID(entry.ItemID), entry.Title, entry.Subtitle, entry.Rating
			slot.SeasonNumber, slot.EpisodeNumber = entry.SeasonNumber, entry.EpisodeNumber
			if entry.Episode {
				slot.MediaType = adminTVMediaEpisode
			}
			if entry.Year > 0 {
				slot.Year = &entry.Year
			}
		}
		out.Slots = append(out.Slots, slot)
	}
	return out
}
