package apiv2

import (
	"cmp"
	"context"
	"errors"
	"net/http"

	"github.com/google/uuid"

	"github.com/Silo-Server/silo-server/internal/access"
	"github.com/Silo-Server/silo-server/internal/api/handlers"
	"github.com/Silo-Server/silo-server/internal/httpetag"
	"github.com/Silo-Server/silo-server/internal/tv"
)

// tvVisibilityService extends TVViewerService for writes to the profile's
// server channel preferences. Each write compares and sets one preference.
type tvVisibilityService interface {
	TVSetChannelHidden(ctx context.Context, scope access.Scope, channelID string, hidden bool, expected *bool, mark string) (string, error)
	TVSetServerChannelsShown(ctx context.Context, scope access.Scope, show bool, expected *bool) error
}

var _ tvVisibilityService = (*handlers.TVViewerHandler)(nil)

type TVHiddenChannelInput struct {
	ChannelID   string `path:"channel_id" doc:"A server channel id from listTVChannels."`
	IfMatch     string `header:"If-Match" doc:"Send the ETag from hideTVChannel by itself to undo that specific hide. For a change based only on the current individual choice, send \"hidden\" or \"shown\". A mismatch returns 412."`
	IfNoneMatch string `header:"If-None-Match" doc:"Skip the change and return 412 if this matches the individual choice."`
}

type TVHiddenChannelOutput struct {
	ETag string `header:"ETag" doc:"Identifies this hide. Send it unchanged in If-Match on showTVChannel to undo only this choice."`
}

type TVServerChannelsBody struct {
	Show bool `json:"show" doc:"Show server channels subject to the profile's individual choices and collection settings."`
}

type TVServerChannelsInput struct {
	IfMatch     string `header:"If-Match" doc:"The current server channel switch, quoted as \"shown\" when on or \"hidden\" when off. A mismatch returns 412."`
	IfNoneMatch string `header:"If-None-Match" doc:"Skip the change and return 412 if this matches the server channel switch."`
	Body        TVServerChannelsBody
}

func registerTVVisibility(reg *Registry) {
	write := func(method, path, id, summary string) Operation {
		op := reg.tvWriteOperation(grantedRefusedOtherDevicesShow, method, path, id, summary)
		op.Errors = append(op.Errors, http.StatusBadRequest, http.StatusPreconditionFailed)
		return op
	}
	const channel = "/tv/hidden-channels/{channel_id}"
	Register(reg, write(http.MethodPut, channel, "hideTVChannel",
		"Hide a server channel from the acting profile's lists, including favorites. The profile keeps its favorite mark and can still tune the channel by id while it has access."),
		func(ctx context.Context, in *TVHiddenChannelInput) (*TVHiddenChannelOutput, error) {
			mark, err := reg.setTVChannelHidden(ctx, in, true)
			if err != nil {
				return nil, err
			}
			return &TVHiddenChannelOutput{ETag: EntityTag{Opaque: mark}.String()}, nil
		})
	Register(reg, write(http.MethodDelete, channel, "showTVChannel",
		"Remove the acting profile's individual hide choice. The server channel switch and hidden collections still apply."),
		func(ctx context.Context, in *TVHiddenChannelInput) (*struct{}, error) {
			_, err := reg.setTVChannelHidden(ctx, in, false)
			return nil, err
		})
	Register(reg, write(http.MethodPut, "/tv/server-channels", "setTVServerChannels",
		"Show or hide all current and future server channels for the acting profile. Individual choices and personal channels stay unchanged."),
		func(ctx context.Context, in *TVServerChannelsInput) (*struct{}, error) {
			service, scope, p := reg.tvVisibility(ctx)
			if p != nil {
				return nil, p
			}
			expectedHidden, p := tvExpectedHidden(in.IfMatch, in.IfNoneMatch)
			if p != nil {
				return nil, p
			}
			return nil, tvVisibilityResult(service.TVSetServerChannelsShown(ctx, scope, in.Body.Show, negate(expectedHidden)))
		})
}

func (reg *Registry) tvVisibility(ctx context.Context) (tvVisibilityService, access.Scope, *Problem) {
	service, ok := reg.deps.TVViewer.(tvVisibilityService)
	if !ok {
		return nil, access.Scope{}, unavailable(tvDomain)
	}
	scope, _ := scopeFrom(ctx)
	return service, scope, nil
}

func (reg *Registry) setTVChannelHidden(ctx context.Context, in *TVHiddenChannelInput, hidden bool) (string, error) {
	service, scope, p := reg.tvVisibility(ctx)
	if p != nil {
		return "", p
	}
	expected, mark, p := in.precondition()
	if p != nil {
		return "", p
	}
	saved, err := service.TVSetChannelHidden(ctx, scope, in.ChannelID, hidden, expected, mark)
	return saved, tvVisibilityResult(err)
}

// Undo compares one specific mark in the write transaction. Never reduce a
// mark in a compound condition to a check that the channel is merely hidden.
func (in *TVHiddenChannelInput) precondition() (*bool, string, *Problem) {
	for _, field := range []struct{ name, value string }{{ifMatchField, in.IfMatch}, {ifNoneMatchField, in.IfNoneMatch}} {
		tags, _, err := httpetag.ParseList(field.value)
		if err != nil {
			return nil, "", malformedETagList(field.name)
		}
		for _, tag := range tags {
			if uuid.Validate(tag.Opaque) != nil {
				continue
			}
			if field.name != ifMatchField || len(tags) != 1 || in.IfNoneMatch != "" {
				return nil, "", NewProblem(TypeMalformedRequest, "Send a hide ETag alone in If-Match.")
			}
			if tag.Weak {
				return nil, "", tvVisibilityConflict()
			}
			return nil, tag.Opaque, nil
		}
	}
	expected, p := tvExpectedHidden(in.IfMatch, in.IfNoneMatch)
	return expected, "", p
}

// The two possible states let us reduce the HTTP preconditions to one
// expected value for the transaction. If both pass, the write is unconditional.
func tvExpectedHidden(match, none string) (*bool, *Problem) {
	if match == "" && none == "" {
		return nil, nil
	}
	var expected *bool
	for _, state := range []string{"shown", "hidden"} {
		if p := EvaluateGuardedPreconditions(cmp.Or(match, "*"), none, EntityTag{Opaque: state}); p != nil {
			if p.Status != http.StatusPreconditionFailed {
				return nil, p
			}
			continue
		}
		if expected != nil {
			return nil, nil
		}
		expected = new(state == "hidden")
	}
	if expected == nil {
		return nil, tvVisibilityConflict()
	}
	return expected, nil
}

func tvVisibilityConflict() *Problem {
	return NewProblem(TypePreconditionFailed, "The visibility setting does not match the request. Read the current setting before retrying.")
}

func tvVisibilityResult(err error) error {
	if errors.Is(err, tv.ErrStaleRevision) {
		return tvVisibilityConflict()
	}
	if err != nil {
		return tvViewerProblem(err, "TV channel")
	}
	return nil
}
