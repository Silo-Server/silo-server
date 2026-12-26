package apiv2

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"strconv"

	"github.com/Silo-Server/silo-server/internal/access"
	"github.com/Silo-Server/silo-server/internal/tv"
)

type PersonalChannelInput struct {
	ID string `path:"id" maxLength:"64"`
}

type PersonalChannelOutput struct {
	ETag string `header:"ETag"`
	Body PersonalChannel
}

type PersonalChannelEditInput struct {
	PersonalChannelInput
	IfMatch     string `header:"If-Match"`
	IfNoneMatch string `header:"If-None-Match"`
	RawBody     []byte
	Body        PersonalChannelUpdate
}

type PersonalChannelDeleteInput struct {
	PersonalChannelInput
	IfMatch     string `header:"If-Match"`
	IfNoneMatch string `header:"If-None-Match"`
}

type PersonalChannelCreateInput struct {
	RawBody []byte
	Body    PersonalChannelCreate
}

type PersonalChannelCreatedOutput struct {
	Location string `header:"Location"`
	ETag     string `header:"ETag"`
	Body     PersonalChannel
}

func personalChannelTag(scope access.Scope, ch tv.PersonalChannel) EntityTag {
	return RenderETag("personal-channel/"+strconv.Itoa(scope.UserID)+"/"+scope.ProfileID, ch.ID, ch.Revision)
}

func personalChannelOutput(scope access.Scope, ch tv.PersonalChannel) (*PersonalChannelOutput, error) {
	body, err := personalChannelOf(ch)
	if err != nil {
		return nil, serviceProblem(err)
	}
	return &PersonalChannelOutput{ETag: personalChannelTag(scope, ch).String(), Body: body}, nil
}

// Reuse TV's conditional-write loop. Only a channel the profile owns
// supplies a validator. A concurrent edit rechecks the current tag, even
// for a wildcard overwrite paired with If-None-Match.
func personalChannelGuarded[T any](ctx context.Context, svc *tv.PersonalService, scope access.Scope, id, ifMatch, ifNoneMatch string, apply func(int64) (T, error)) (T, *Problem) {
	return adminTVGuarded(ifMatch, ifNoneMatch, adminTVChannelNoun, func() (tv.PersonalChannel, EntityTag, error) {
		ch, err := svc.Get(ctx, scope, id)
		if err != nil {
			return ch, EntityTag{}, personalChannelProblem(err)
		}
		return ch, personalChannelTag(scope, ch), nil
	}, func(ch tv.PersonalChannel) (T, error) {
		result, err := apply(ch.Revision)
		if err != nil && !errors.Is(err, tv.ErrStaleRevision) {
			return result, personalChannelProblem(err)
		}
		return result, err
	})
}

func registerPersonalChannelWrites(reg *Registry) {
	get := reg.personalChannelOperation(http.MethodGet, "/{id}", "getPersonalChannel",
		"Read a personal channel owned by the acting profile. The ETag covers the definition. Poll this endpoint for changes to build_state.")
	Register(reg, get, func(ctx context.Context, in *PersonalChannelInput) (*PersonalChannelOutput, error) {
		svc, scope, p := reg.personalChannels(ctx)
		if p != nil {
			return nil, p
		}
		ch, err := svc.Get(ctx, scope, in.ID)
		if err != nil {
			return nil, personalChannelProblem(err)
		}
		return personalChannelOutput(scope, ch)
	})

	create := reg.personalChannelOperation(http.MethodPost, "", "createPersonalChannel",
		"Create a personal channel for the acting profile. Retry the same request_id and definition to recover the original channel after a lost response. Reusing the ID for a different definition, or within 24 hours of deletion, returns 409.")
	create.DefaultStatus = http.StatusCreated
	Register(reg, create, func(ctx context.Context, in *PersonalChannelCreateInput) (*PersonalChannelCreatedOutput, error) {
		svc, scope, p := reg.personalChannels(ctx)
		if p != nil {
			return nil, p
		}
		draft, p := in.Body.draft(in.RawBody, locationBody, in.Body.RequestID)
		if p != nil {
			return nil, p
		}
		results, err := svc.Create(ctx, scope, []tv.PersonalDraft{draft}, false)
		if err != nil {
			return nil, personalChannelProblem(err)
		}
		out, err := personalChannelOutput(scope, results[0].Channel)
		if err != nil {
			return nil, err
		}
		return &PersonalChannelCreatedOutput{Location: personalChannelsPath + "/" + string(out.Body.ID), ETag: out.ETag, Body: out.Body}, nil
	})

	update := reg.personalChannelOperation(http.MethodPut, "/{id}", "updatePersonalChannel",
		"Replace a personal channel's name and schedule rule. Pass the definition ETag from getPersonalChannel in If-Match.")
	Register(reg, update, func(ctx context.Context, in *PersonalChannelEditInput) (*PersonalChannelOutput, error) {
		svc, scope, p := reg.personalChannels(ctx)
		if p != nil {
			return nil, p
		}
		draft, p := in.Body.draft(in.RawBody, locationBody, "")
		if p != nil {
			return nil, p
		}
		ch, p := personalChannelGuarded(ctx, svc, scope, in.ID, in.IfMatch, in.IfNoneMatch, func(revision int64) (tv.PersonalChannel, error) {
			return svc.Update(ctx, scope, in.ID, revision, draft)
		})
		if p != nil {
			return nil, p
		}
		return personalChannelOutput(scope, ch)
	})

	remove := reg.personalChannelOperation(http.MethodDelete, "/{id}", "deletePersonalChannel",
		"Delete one of the acting profile's personal channels and its schedule. Pass the definition ETag from getPersonalChannel in If-Match.")
	remove.DefaultStatus = http.StatusNoContent
	Register(reg, remove, func(ctx context.Context, in *PersonalChannelDeleteInput) (*struct{}, error) {
		svc, scope, p := reg.personalChannels(ctx)
		if p != nil {
			return nil, p
		}
		_, p = personalChannelGuarded(ctx, svc, scope, in.ID, in.IfMatch, in.IfNoneMatch, func(revision int64) (struct{}, error) {
			return struct{}{}, svc.Delete(ctx, scope, in.ID, revision)
		})
		if p != nil {
			return nil, p
		}
		return nil, nil
	})

	bulk := reg.personalChannelOperation(http.MethodPost, "/bulk-create", "bulkCreatePersonalChannels",
		"Review several channel drafts with dry_run true, or save all of them together with dry_run false. Keep each request_id when retrying. A review reserves no capacity.")
	Register(reg, bulk, reg.bulkCreatePersonalChannels)
}

type PersonalChannelBulkCreate struct {
	DryRun bool                    `json:"dry_run"`
	Items  []PersonalChannelCreate `json:"items" minItems:"1" maxItems:"50"`
}

type PersonalChannelBulkInput struct {
	RawBody []byte
	Body    PersonalChannelBulkCreate
}

type PersonalChannelBulkItem struct {
	RequestID         string           `json:"request_id" format:"uuid"`
	TitleCount        *int             `json:"title_count,omitempty" minimum:"0" doc:"A review reports all three counts, including zeros."`
	MovieCount        *int             `json:"movie_count,omitempty" minimum:"0"`
	SeriesCount       *int             `json:"series_count,omitempty" minimum:"0"`
	ExistingChannelID ID               `json:"existing_channel_id,omitempty" doc:"On review, a channel of this profile with the same name."`
	Channel           *PersonalChannel `json:"channel,omitempty" doc:"Present when saved."`
}

type PersonalChannelBulkResult struct {
	DryRun    bool                      `json:"dry_run"`
	Remaining *int                      `json:"remaining,omitempty" minimum:"0" doc:"On review, the number of channels the profile can still add."`
	Items     []PersonalChannelBulkItem `json:"items"`
}

type PersonalChannelBulkOutput struct {
	Body PersonalChannelBulkResult
}

func (reg *Registry) bulkCreatePersonalChannels(ctx context.Context, in *PersonalChannelBulkInput) (*PersonalChannelBulkOutput, error) {
	svc, scope, p := reg.personalChannels(ctx)
	if p != nil {
		return nil, p
	}
	var raw struct {
		Items []json.RawMessage `json:"items"`
	}
	_ = json.Unmarshal(in.RawBody, &raw) // Huma already checked the shape.
	drafts := make([]tv.PersonalDraft, len(in.Body.Items))
	for i, item := range in.Body.Items {
		drafts[i], p = item.draft(raw.Items[i], "body.items["+strconv.Itoa(i)+"]", item.RequestID)
		if p != nil {
			return nil, p
		}
	}
	rows, err := svc.Create(ctx, scope, drafts, in.Body.DryRun)
	if err != nil {
		if field, ok := errors.AsType[*tv.FieldError](err); ok {
			return nil, validationProblem("body."+field.Field, codeInvalid, field.Detail)
		}
		return nil, personalChannelProblem(err)
	}
	out := PersonalChannelBulkResult{DryRun: in.Body.DryRun, Items: make([]PersonalChannelBulkItem, 0, len(rows))}
	if out.DryRun {
		remaining, err := svc.Remaining(ctx, scope)
		if err != nil {
			return nil, personalChannelProblem(err)
		}
		out.Remaining = new(remaining)
	}
	for _, row := range rows {
		item := PersonalChannelBulkItem{RequestID: row.RequestID}
		if out.DryRun {
			item.MovieCount, item.SeriesCount, item.TitleCount = &row.Movies, &row.Series, new(row.Movies+row.Series)
			item.ExistingChannelID = ID(row.ExistingChannelID)
		} else {
			ch, err := personalChannelOf(row.Channel)
			if err != nil {
				return nil, serviceProblem(err)
			}
			item.Channel = &ch
		}
		out.Items = append(out.Items, item)
	}
	return &PersonalChannelBulkOutput{Body: out}, nil
}
