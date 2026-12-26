package apiv2

import (
	"context"
	"errors"
	"net/http"

	"github.com/Silo-Server/silo-server/internal/tv"
)

// AdminTVNumberPlace is where channels go in the lineup.
type AdminTVNumberPlace struct {
	Number int64 `json:"number,omitempty" minimum:"1" maximum:"99999999" doc:"The number the first channel takes. The rest take the ones after it" example:"105"`
	Before ID    `json:"before,omitempty" doc:"The channel they go before"`
	After  ID    `json:"after,omitempty" doc:"The channel they go after"`
	Source bool  `json:"source,omitempty" doc:"true gives each live channel back the number its source gives it, and no other makes room. A source in list_order gives one at its next refresh, and one in ignore none. A scheduled channel stays as it is"`
}

// AdminTVNumberRestore gives one channel a number back.
type AdminTVNumberRestore struct {
	ChannelID     ID     `json:"channel_id"`
	Number        string `json:"number" maxLength:"16" doc:"The number to give it, one an administrator may write or the one its source gives it; empty for none"`
	From          string `json:"from" maxLength:"16" doc:"The number it has now, else nothing is written"`
	FollowsSource bool   `json:"follows_source,omitempty" doc:"true lets a refresh of its source write the number again"`
}

// AdminTVChannelNumbering places channels, or restores numbers.
type AdminTVChannelNumbering struct {
	ChannelIDs []ID                   `json:"channel_ids,omitempty" minItems:"1" maxItems:"10000" doc:"The channels to place, in the order they are to have, each once. Sent with place"`
	Place      *AdminTVNumberPlace    `json:"place,omitempty" doc:"Where they go: exactly one of its members"`
	Plan       string                 `json:"plan,omitempty" maxLength:"64" doc:"The plan of an answer that wrote nothing. With it the changes are written, when they are still exactly those (409 with errors[0].code numbers_changed otherwise). Without it nothing is written"`
	Restore    []AdminTVNumberRestore `json:"restore,omitempty" minItems:"1" maxItems:"200000" doc:"Numbers to write as they are, all or none: how the changes of an earlier answer are undone. Sent alone"`
}
type AdminTVChannelNumberingInput struct {
	Body AdminTVChannelNumbering
}

// AdminTVNumberChange is one channel's number before and after.
type AdminTVNumberChange struct {
	ChannelID      ID     `json:"channel_id"`
	Name           string `json:"name"`
	From           string `json:"from" doc:"The number before; empty for none"`
	To             string `json:"to" doc:"The number after; empty for none"`
	Placed         bool   `json:"placed" doc:"True for a channel of channel_ids, false for one that makes room"`
	FollowedSource bool   `json:"followed_source" doc:"Whether a refresh of its source wrote its number before"`
	FollowsSource  bool   `json:"follows_source" doc:"Whether one will after. A channel given another number than its source's no longer follows it"`
}

// AdminTVChannelNumberingResult is what a numbering changes, or changed.
type AdminTVChannelNumberingResult struct {
	Plan    string                `json:"plan,omitempty" doc:"Names these changes. Send it back with the same channel_ids and place to have them written"`
	Written bool                  `json:"written" doc:"Whether the changes were written"`
	Changes []AdminTVNumberChange `json:"changes" doc:"Every channel whose number changes, by its new number; empty, never null"`
}
type AdminTVChannelNumberingOutput struct {
	Body AdminTVChannelNumberingResult
}

// maxNumberingBody holds a restore of every channel a restore may name: each
// is some 110 bytes.
const maxNumberingBody = 24 << 20

func registerAdminTVChannelNumbering(reg *Registry) {
	op := adminTVOperation(http.MethodPost, "/channels/numbers", "numberAdminTVChannels",
		"Number many channels of any source at once: put them at a number, or before or after a channel, in one order of scheduled and live channels. Channels in the way that are turned on make room, each going to the next number until one is free, so numbers past that stay. Channels moved within a run of numbers close the gap they leave instead. A channel takes its whole number: 5.1 and 5.2 move together. Without plan the answer says what would change and nothing is written; with it exactly that is written, all or nothing. A live channel numbered here keeps its number through refreshes until place.source gives it back.")
	op.DefaultStatus = http.StatusOK
	op.MaxBodyBytes = maxNumberingBody
	op.Errors = append(op.Errors, http.StatusConflict, http.StatusNotFound)
	Register(reg, op, func(ctx context.Context, in *AdminTVChannelNumberingInput) (*AdminTVChannelNumberingOutput, error) {
		svc, p := reg.adminTV()
		if p != nil {
			return nil, p
		}
		body := in.Body
		if len(body.Restore) > 0 {
			if body.Place != nil || len(body.ChannelIDs) > 0 || body.Plan != "" {
				return nil, validationProblem(locationBody+".restore", codeInvalid, "is sent alone")
			}
			changes, p := adminTVRestoredNumbers(body.Restore)
			if p != nil {
				return nil, p
			}
			written, err := svc.RestoreAdminTVChannelNumbers(ctx, changes)
			if err != nil {
				return nil, adminTVNumberingProblem(err)
			}
			return adminTVNumberingOf(tv.NumberPlan{Changes: written}, true), nil
		}
		if body.Place == nil || len(body.ChannelIDs) == 0 {
			return nil, validationProblem(locationBody+".place", codeRequired, "channel_ids and place are sent together")
		}
		ids := make([]string, len(body.ChannelIDs))
		for i, id := range body.ChannelIDs {
			ids[i] = string(id)
		}
		place := tv.NumberPlacement{Number: body.Place.Number, Before: string(body.Place.Before), After: string(body.Place.After), Source: body.Place.Source}
		if body.Plan == "" {
			plan, err := svc.PlanAdminTVChannelNumbers(ctx, ids, place)
			if err != nil {
				return nil, adminTVNumberingProblem(err)
			}
			return adminTVNumberingOf(plan, false), nil
		}
		plan, err := svc.PlaceAdminTVChannels(ctx, ids, place, body.Plan)
		if err != nil {
			return nil, adminTVNumberingProblem(err)
		}
		return adminTVNumberingOf(plan, true), nil
	})
}

func adminTVRestoredNumbers(restore []AdminTVNumberRestore) ([]tv.NumberChange, *Problem) {
	changes, seen := make([]tv.NumberChange, len(restore)), make(map[ID]struct{}, len(restore))
	for i, r := range restore {
		if _, twice := seen[r.ChannelID]; twice {
			return nil, validationProblem(locationBody+".restore", codeInvalid, "names a channel twice")
		}
		seen[r.ChannelID] = struct{}{}
		changes[i] = tv.NumberChange{ID: string(r.ChannelID), Before: r.From, After: r.Number, Moved: true, Follows: r.FollowsSource}
	}
	return changes, nil
}

func adminTVNumberingProblem(err error) *Problem {
	if errors.Is(err, tv.ErrNumbersChanged) {
		detail := "Channel numbers changed since they were shown. Nothing was changed. Look at the changes again."
		return NewProblem(TypeConflict, detail).WithErrors(ProblemError{Location: locationBody + ".plan", Code: "numbers_changed", Detail: detail})
	}
	return adminTVProblem(err, adminTVChannelNoun, locationBody)
}

func adminTVNumberingOf(plan tv.NumberPlan, written bool) *AdminTVChannelNumberingOutput {
	out := AdminTVChannelNumberingResult{Written: written, Changes: make([]AdminTVNumberChange, len(plan.Changes))}
	if !written {
		out.Plan = plan.Revision
	}
	for i, c := range plan.Changes {
		out.Changes[i] = AdminTVNumberChange{ChannelID: ID(c.ID), Name: c.Name, From: c.Before, To: c.After, Placed: c.Moved, FollowedSource: c.Followed, FollowsSource: c.Follows}
	}
	return &AdminTVChannelNumberingOutput{Body: out}
}
