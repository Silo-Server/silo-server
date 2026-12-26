package apiv2

import (
	"context"
	"net/http"

	"github.com/Silo-Server/silo-server/internal/tv"
)

type PersonalChannelPreviewBody struct {
	RequestID string `json:"request_id,omitempty" format:"uuid" minLength:"36" maxLength:"36" doc:"For a new channel, use the UUID you plan to send on creation."`
	ChannelID ID     `json:"channel_id,omitempty" doc:"For an edit, send the channel ID and If-Match instead of request_id."`
	PersonalChannelUpdate
}

type PersonalChannelPreviewInput struct {
	RawBody     []byte
	IfMatch     string `header:"If-Match" doc:"Required for an edit preview."`
	IfNoneMatch string `header:"If-None-Match"`
	Body        PersonalChannelPreviewBody
}

type PersonalChannelPreviewSlot struct {
	StartAt  Instant `json:"start_at"`
	EndAt    Instant `json:"end_at"`
	Title    string  `json:"title"`
	Subtitle string  `json:"subtitle,omitempty"`
	Retained bool    `json:"retained" doc:"The current program can finish after the edit."`
}

type PersonalChannelPreview struct {
	TitleCount  int                          `json:"title_count" minimum:"0"`
	MovieCount  int                          `json:"movie_count" minimum:"0"`
	SeriesCount int                          `json:"series_count" minimum:"0"`
	Seed        int64                        `json:"seed" minimum:"0" maximum:"9007199254740991"`
	Slots       []PersonalChannelPreviewSlot `json:"slots" maxItems:"3"`
}

type PersonalChannelPreviewOutput struct {
	Body PersonalChannelPreview
}

func registerPersonalChannelPreview(reg *Registry) {
	op := reg.personalChannelOperation(http.MethodPost, "/preview", "previewPersonalChannel",
		"Preview up to three programs without saving anything. Send request_id for a new channel, or channel_id and the definition's If-Match for an edit.")
	op.RetrySafety = RetrySafetyNaturalIdempotent
	op.Errors = append(op.Errors, http.StatusPreconditionRequired, http.StatusPreconditionFailed)
	Register(reg, op, func(ctx context.Context, in *PersonalChannelPreviewInput) (*PersonalChannelPreviewOutput, error) {
		body := in.Body
		if (body.RequestID == "") == (body.ChannelID == "") {
			return nil, validationProblem("body.request_id", codeInvalid, "Supply exactly one of request_id or channel_id.")
		}
		svc, scope, p := reg.personalChannels(ctx)
		if p != nil {
			return nil, p
		}
		draft, p := body.draft(in.RawBody, locationBody, body.RequestID)
		if p != nil {
			return nil, p
		}
		preview := func(revision int64) (tv.PersonalPreview, error) {
			return svc.Preview(ctx, scope, draft, string(body.ChannelID), revision)
		}
		var sample tv.PersonalPreview
		if body.ChannelID != "" {
			sample, p = personalChannelGuarded(ctx, svc, scope, string(body.ChannelID), in.IfMatch, in.IfNoneMatch, preview)
			if p != nil {
				return nil, p
			}
		} else {
			var err error
			sample, err = preview(0)
			if err != nil {
				return nil, personalChannelProblem(err)
			}
		}
		out := PersonalChannelPreview{TitleCount: sample.Movies + sample.Series, MovieCount: sample.Movies, SeriesCount: sample.Series, Seed: sample.Seed,
			Slots: make([]PersonalChannelPreviewSlot, 0, len(sample.Slots))}
		for _, slot := range sample.Slots {
			out.Slots = append(out.Slots, PersonalChannelPreviewSlot{StartAt: NewInstant(slot.StartAt), EndAt: NewInstant(slot.EndAt),
				Title: slot.Title, Subtitle: slot.Subtitle, Retained: sample.RetainedID != "" && slot.ID == sample.RetainedID})
		}
		return &PersonalChannelPreviewOutput{Body: out}, nil
	})
}
