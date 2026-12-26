package apiv2

import (
	"context"
	"errors"
	"net/http"
	"slices"
	"strings"

	"github.com/Silo-Server/silo-server/internal/access"
	"github.com/Silo-Server/silo-server/internal/auth"
	"github.com/Silo-Server/silo-server/internal/tv"
)

const personalChannelsPath = Prefix + "/tv/personal-channels"

type PersonalChannelCapabilities struct {
	CanRead       bool                         `json:"can_read"`
	CanPreview    bool                         `json:"can_preview"`
	CanCreate     bool                         `json:"can_create"`
	CanBulkCreate bool                         `json:"can_bulk_create"`
	Remaining     int                          `json:"remaining" minimum:"0" doc:"How many more channels this profile can store. The server checks capacity again on save."`
	MaxBatchSize  int                          `json:"max_batch_size" minimum:"0" maximum:"50"`
	Templates     []string                     `json:"templates" enum:"series,genre,decade,person,studio,library,collection,list,bulk,blank"`
	Orderings     []string                     `json:"orderings" enum:"shuffle,shuffle_shows,oldest_first,newest_first,added,collection_order"`
	OptionKinds   []string                     `json:"option_kinds" enum:"series,season,genre,decade,actor,director,writer,studio,library,library_collection,personal_collection"`
	FilterFields  []PersonalChannelFilterField `json:"filter_fields" doc:"Catalog fields and operators for the starting templates."`
}

type PersonalChannelFilterField struct {
	Field     string   `json:"field"`
	Operators []string `json:"operators"`
}

func (reg *Registry) personalChannelCapabilities(ctx context.Context, scope access.Scope) (*PersonalChannelCapabilities, error) {
	svc := reg.deps.TVPersonal
	if svc == nil || !reg.memberPermitted(ctx, "getTVCapabilities personal_channels.can_read") {
		return nil, nil
	}
	writable := true
	if scopedAPIKey(ctx) {
		scopes := claimsFrom(ctx).APIKeyScopes
		if !slices.Contains(scopes, auth.ScopeTVChannelsRead) {
			return nil, nil
		}
		writable = slices.Contains(scopes, auth.ScopeTVChannelsWrite)
	}
	remaining, err := svc.Remaining(ctx, scope)
	if errors.Is(err, tv.ErrPersonalForbidden) {
		// Policy changed since TVProfileCapability. Leave the offer out.
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	out := &PersonalChannelCapabilities{
		CanRead:       true,
		CanPreview:    writable && reg.memberPermitted(ctx, "getTVCapabilities personal_channels.can_preview"),
		CanCreate:     writable && reg.memberPermitted(ctx, "getTVCapabilities personal_channels.can_create"),
		CanBulkCreate: writable && reg.memberPermitted(ctx, "getTVCapabilities personal_channels.can_bulk_create"),
		Remaining:     remaining,
		MaxBatchSize:  tv.MaxPersonalBatch,
		Templates:     []string{"series", "genre", "decade", "person", "studio", "library", "collection", "list", "bulk", "blank"},
		Orderings:     []string{"shuffle", "shuffle_shows", "oldest_first", "newest_first", "added", "collection_order"},
		OptionKinds:   []string{"series", "season", "genre", "decade", "actor", "director", "writer", "studio", "library", "library_collection", "personal_collection"},
	}
	for _, name := range []string{"genre", "decade", "actor", "director", "writer", "studio"} {
		out.FilterFields = append(out.FilterFields, PersonalChannelFilterField{Field: name, Operators: []string{"is", "is_not"}})
	}
	return out, nil
}

// The viewer gate resolves the profile. PersonalService rechecks eligibility
// and ownership for every read and write, including previews.
func (reg *Registry) personalChannels(ctx context.Context) (*tv.PersonalService, access.Scope, *Problem) {
	if reg.deps.TVPersonal == nil {
		return nil, access.Scope{}, unavailable(tvDomain)
	}
	scope, ok := scopeFrom(ctx)
	if !ok || scope.ProfileID == "" {
		return nil, access.Scope{}, personalChannelProblem(tv.ErrPersonalForbidden)
	}
	return reg.deps.TVPersonal, scope, nil
}

func (reg *Registry) personalChannelOperation(method, path, id, summary string) Operation {
	op := reg.tvOperation(humaOp(method, personalChannelsPath+path, id, "tv", summary))
	op.Errors = append(op.Errors, http.StatusNotFound)
	op.Origins = grantedApp(decideRefused("Personal channel definitions and source choices stay private to the profile's own apps."))
	switch method {
	case http.MethodPut, http.MethodDelete:
		op.Guarded = true
		op.RetrySafety = RetrySafetyNaturalIdempotent
	case http.MethodPost:
		op.RetrySafety = RetrySafetyDomainIdentity
	}
	return op
}

func registerPersonalChannels(reg *Registry) {
	registerPersonalChannelLists(reg)
	registerPersonalChannelWrites(reg)
	registerPersonalChannelPreview(reg)
}

func personalChannelProblem(err error) *Problem {
	switch {
	case errors.Is(err, tv.ErrPersonalForbidden):
		return NewProblem(TypeNotPermitted, "Personal channels are unavailable to this profile.")
	case errors.Is(err, tv.ErrPersonalCapacity):
		return NewProblem(TypeConflict, "There is no room for more personal channels.")
	case errors.Is(err, tv.ErrPersonalConflict):
		return NewProblem(TypeConflict, "This request ID has already been used.")
	case errors.Is(err, tv.ErrPersonalBusy), errors.Is(err, tv.ErrBusy):
		return NewProblem(TypeDependencyUnavailable, "The server is busy building schedules. Try again shortly.").WithRetryAfter(adminTVBusyRetrySeconds)
	case errors.Is(err, tv.ErrStaleRevision):
		return StaleVersionProblem(EntityTag{})
	case errors.Is(err, tv.ErrNotFound):
		return NewProblem(TypeNotFound, "Channel or source not found.")
	}
	if field, ok := errors.AsType[*tv.FieldError](err); ok {
		return validationProblem("body."+strings.TrimPrefix(field.Field, "items[0]."), codeInvalid, field.Detail)
	}
	if errors.Is(err, tv.ErrInvalidInput) {
		return NewProblem(TypeValidationFailed, validationSummary)
	}
	return serviceProblem(err)
}
