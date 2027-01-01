package apiv2

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strconv"
	"strings"

	"github.com/danielgtaylor/huma/v2"

	"github.com/Silo-Server/silo-server/internal/tv"
)

// AdminTVService authors the server's TV lineup: scheduled channels and
// their rules, and collections (*handlers.TVAdminHandler). A write is conditional on the revision the
// caller read and answers tv.ErrStaleRevision when the row has moved on,
// tv.ErrNotFound when it is gone, and a *tv.FieldError naming the member it
// refuses.
type AdminTVService interface {
	// ListAdminTVChannels reads a page of every source's channels, filtered,
	// searched and ordered by the store; a first page carries the counts.
	ListAdminTVChannels(ctx context.Context, query tv.AdminChannelQuery) (tv.AdminChannelPage, error)
	// ListAdminTVChannelIDs returns the ids the filter keeps, in lineup
	// order, up to limit, and how many it keeps in all.
	ListAdminTVChannelIDs(ctx context.Context, filter tv.AdminChannelFilter, limit int) (ids []string, matching int, err error)
	// SwitchAdminTVChannels turns every channel a filter keeps on or off. It
	// is not one write: a failure comes back with what was done before it.
	// expected, when set, is how many channels the caller was shown the
	// filter keeps: it answers tv.ErrSwitchCountChanged when that is no
	// longer so. It answers tv.ErrSwitchRunning while another switch runs.
	SwitchAdminTVChannels(ctx context.Context, filter tv.AdminChannelFilter, enabled bool, expected *int) (tv.ChannelSwitchResult, error)
	// PlanAdminTVChannelNumbers says what placing channels changes;
	// PlaceAdminTVChannels writes it when it is still what revision names
	// (tv.ErrNumbersChanged), and RestoreAdminTVChannelNumbers writes numbers
	// back.
	PlanAdminTVChannelNumbers(ctx context.Context, ids []string, place tv.NumberPlacement) (tv.NumberPlan, error)
	PlaceAdminTVChannels(ctx context.Context, ids []string, place tv.NumberPlacement, revision string) (tv.NumberPlan, error)
	RestoreAdminTVChannelNumbers(ctx context.Context, changes []tv.NumberChange) ([]tv.NumberChange, error)
	// DeleteAdminTVChannels deletes every channel a filter keeps, when that is
	// expected channels; it refuses as SwitchAdminTVChannels does, and is not
	// one write.
	DeleteAdminTVChannels(ctx context.Context, filter tv.AdminChannelFilter, expected int) (tv.ChannelsDeleteResult, error)
	GetAdminTVChannel(ctx context.Context, id string) (tv.AdminChannel, error)
	AdminTVBuilderService
	// UpdateAdminTVChannels applies every edit or none; a failure is a
	// *tv.BatchError naming the edit. Each channel comes back with what the
	// write found about its timeline.
	UpdateAdminTVChannels(ctx context.Context, edits []tv.Channel) ([]tv.ChannelWrite, error)
	DeleteAdminTVChannel(ctx context.Context, id string, revision int64) error
	// SetAdminTVChannelLogo makes the image in data the channel's logo, and
	// DeleteAdminTVChannelLogo takes the logo away, each if the channel
	// still has revision. An upload that is not an image is a
	// *handlers.APIError with status 400.
	SetAdminTVChannelLogo(ctx context.Context, id string, revision int64, data []byte) (tv.AdminChannel, error)
	DeleteAdminTVChannelLogo(ctx context.Context, id string, revision int64) (tv.AdminChannel, error)
	// SetAdminTVChannelOnScreenLogo and DeleteAdminTVChannelOnScreenLogo do
	// the same for the image shown over the picture in place of the logo.
	SetAdminTVChannelOnScreenLogo(ctx context.Context, id string, revision int64, data []byte) (tv.AdminChannel, error)
	DeleteAdminTVChannelOnScreenLogo(ctx context.Context, id string, revision int64) (tv.AdminChannel, error)
	PutAdminTVScheduleRule(ctx context.Context, channelID string, revision int64, edit tv.RuleEdit) (tv.AdminChannel, []tv.ScheduleWarning, error)
	// AdminTVChannelOnAir is what a scheduled channel has on now and how
	// many are watching it.
	AdminTVChannelOnAir(ctx context.Context, channelID string) (tv.ChannelOnAir, error)
	// PreviewAdminTVScheduleRule writes nothing. It answers tv.ErrBusy when
	// the server has no room or time for it now.
	PreviewAdminTVScheduleRule(ctx context.Context, edit tv.RuleEdit, opts tv.PreviewOptions) (tv.RulePreview, error)

	ListAdminTVCollections(ctx context.Context, after *tv.CollectionPageKey, limit int, summary bool) (collections []tv.AdminCollection, more bool, err error)
	AdminTVCollectionOrder(ctx context.Context) ([]string, error)
	ReplaceAdminTVCollectionOrder(ctx context.Context, expected, ids []string) error
	GetAdminTVCollection(ctx context.Context, id string) (tv.AdminCollection, error)
	CreateAdminTVCollection(ctx context.Context, in tv.Collection) (tv.AdminCollection, error)
	UpdateAdminTVCollection(ctx context.Context, in tv.Collection) (tv.AdminCollection, error)
	DeleteAdminTVCollection(ctx context.Context, id string, revision int64) error
	// ReplaceAdminTVCollectionContents replaces everything a collection holds.
	ReplaceAdminTVCollectionContents(ctx context.Context, id string, revision int64, contents tv.CollectionContents) (tv.AdminCollection, error)
	ReplaceAdminTVCollectionChannels(ctx context.Context, id string, revision int64, channelIDs []string) (tv.AdminCollection, error)
	CreateAdminTVCollectionFromGroup(ctx context.Context, in tv.Collection, sourceID, group string) (tv.AdminCollection, error)
	UnfollowAdminTVCollection(ctx context.Context, id string, revision int64) (tv.AdminCollection, error)
}

// AdminTVBuilderService is the part of AdminTVService that creates channels
// with what they play and where they are listed, and grants a collection
// from the collection's side.
type AdminTVBuilderService interface {
	// CreateAdminTVChannels creates every draft or none, or with dryRun
	// writes nothing and says what creating them would do; a failure is a
	// *tv.BatchError naming the draft.
	CreateAdminTVChannels(ctx context.Context, drafts []tv.ChannelDraft, dryRun bool) ([]tv.ChannelDraftResult, error)
	// DuplicateAdminTVChannel creates a copy of a channel, turned off. An
	// empty name or number is chosen for it.
	DuplicateAdminTVChannel(ctx context.Context, id, name, number string) (tv.ChannelDraftResult, error)
	ReplaceAdminTVChannelCollections(ctx context.Context, channelID string, collectionIDs []string) (tv.AdminChannel, error)
	AdminTVChannelNumbers(ctx context.Context, number string) (tv.ChannelNumbers, error)
	AdminTVCollectionProfiles(ctx context.Context, collectionID string) ([]tv.GrantedProfile, error)
	ReplaceAdminTVCollectionProfiles(ctx context.Context, collectionID string, profiles []tv.ProfileRef, grantedByUserID int) ([]tv.GrantedProfile, error)
}

// adminTVWriteAttempts is how often an `If-Match: *` write is tried against
// the latest revision before it gives up on a row that keeps changing.
const adminTVWriteAttempts = 3

// adminTVBusyRetrySeconds is the Retry-After of a preview refused for want
// of room.
const adminTVBusyRetrySeconds = 5

// AdminTVID is the id of a channel or a collection in a request body. Ids
// are short; the bound keeps a list of them small.
type AdminTVID string

// Schema describes AdminTVID as a bounded opaque string.
func (AdminTVID) Schema(_ huma.Registry) *huma.Schema {
	return &huma.Schema{Type: huma.TypeString, MinLength: ptr(1), MaxLength: ptr(adminTVIDMaxLen), Description: "Opaque identifier", Examples: []any{"1"}}
}

const adminTVIDMaxLen = 64

// adminTVWarnings renders warnings; the result is never null.
func adminTVWarnings(warnings []tv.ScheduleWarning) []string {
	out := make([]string, 0, len(warnings))
	for _, warning := range warnings {
		out = append(out, string(warning))
	}
	return out
}

func (reg *Registry) adminTV() (AdminTVService, *Problem) {
	if reg.deps.AdminTV == nil {
		return nil, unavailable(tvDomain)
	}
	return reg.deps.AdminTV, nil
}

// adminTVOperation declares an operation under /api/v2/admin/tv. These do not
// go through the TV capability gate: an administrator authors the lineup
// while TV channels are turned off and turns them on after.
func adminTVOperation(method, path, id, summary string) Operation {
	op := Operation{Operation: humaOp(method, Prefix+"/admin/tv"+path, id, "tv", summary),
		Class: ClassActingAdmin, DemoRestricted: isMutatingMethod(method), ServiceBacked: true, ReviewsLiveAccess: liveAccessReviewed[id]}
	switch method {
	case http.MethodGet:
	case http.MethodPost:
		op.RetrySafety = RetrySafetyNonRetryable
	default:
		// A write names the revision it changes, so sending it again after
		// it was applied changes nothing: it answers 412.
		op.RetrySafety = RetrySafetyNaturalIdempotent
	}
	return op
}

// adminTVGuardedOperation is adminTVOperation for a PUT, PATCH or DELETE
// that takes If-Match.
func adminTVGuardedOperation(method, path, id, summary string, errs ...int) Operation {
	op := adminTVOperation(method, path, id, summary)
	op.Guarded = true
	op.Errors = append(op.Errors, errs...)
	return op
}

// adminTVScope keeps one administrator's validators and cursors apart from
// another's.
func adminTVScope(ctx context.Context, resource string) string {
	return resource + "/" + strconv.Itoa(claimsFrom(ctx).UserID) + "/" + profileFrom(ctx)
}

// adminTVProblem renders an authoring failure. what names the thing asked
// for by id; body is the location of the member a *tv.FieldError names.
func adminTVProblem(err error, what, body string) *Problem {
	if p, ok := errors.AsType[*Problem](err); ok {
		return p
	}
	if field, ok := errors.AsType[*tv.FieldError](err); ok {
		return NewProblem(TypeValidationFailed, validationSummary).
			WithErrors(ProblemError{Location: body + "." + field.Field, Code: codeInvalid, Detail: field.Detail})
	}
	switch {
	case errors.Is(err, tv.ErrNotFound):
		return NewProblem(TypeNotFound, what+" not found.")
	case errors.Is(err, tv.ErrStaleRevision):
		return StaleVersionProblem(EntityTag{})
	case errors.Is(err, tv.ErrBusy):
		return NewProblem(TypeDependencyUnavailable, "The server is building as many TV schedules as it does at once; try again shortly.").WithRetryAfter(adminTVBusyRetrySeconds)
	case errors.Is(err, tv.ErrLimitReached):
		return NewProblem(TypeConflict, "The server already holds as many of these as it allows; delete one first.")
	case errors.Is(err, tv.ErrCollectionNotLinked):
		return NewProblem(TypeValidationFailed, "The collection follows no source group, so there is nothing to unlink.")
	case errors.Is(err, tv.ErrLinkedGroupTooLarge):
		return NewProblem(TypeValidationFailed, fmt.Sprintf(
			"The group has more than %d switched-on channels, more than a collection of its own holds, so the collection stays linked.", tv.MaxCollectionChannels))
	case errors.Is(err, tv.ErrInvalidInput):
		return NewProblem(TypeValidationFailed, "The request names something that does not exist or cannot be stored.")
	case errors.Is(err, tv.ErrLiveTVNotAllowed):
		return NewProblem(TypeNotPermitted, "Live is not available to this profile.")
	}
	// A live source's or guide's own failures.
	return liveProblem(err, what)
}

// adminTVGuarded runs a guarded write: it loads the row, judges If-Match and
// If-None-Match against the row's validator, and writes at the revision it
// loaded. A write that loses a race to another writer answers 412 with the
// validator the row has now; under `If-Match: *`, which asks for an
// overwrite, it is tried again against the latest row first.
func adminTVGuarded[R, O any](ifMatch, ifNoneMatch, what string, load func() (R, EntityTag, error), write func(R) (O, error)) (O, *Problem) {
	var zero O
	for attempt := 1; ; attempt++ {
		current, tag, err := load()
		if err != nil {
			return zero, adminTVProblem(err, what, locationBody)
		}
		if p := EvaluateGuardedPreconditions(ifMatch, ifNoneMatch, tag); p != nil {
			return zero, p
		}
		out, err := write(current)
		switch {
		case err == nil:
			return out, nil
		case !errors.Is(err, tv.ErrStaleRevision):
			return zero, adminTVProblem(err, what, locationBody)
		case strings.TrimSpace(ifMatch) == "*" && attempt < adminTVWriteAttempts:
			continue
		}
		// The row moved on, or went, after it was loaded.
		if _, tag, err = load(); err != nil {
			return zero, StaleVersionProblem(EntityTag{})
		}
		return zero, StaleVersionProblem(tag)
	}
}

// adminTVNulls reads which members of a JSON object are an explicit null.
// One of clearable is reported so the caller clears it; any other is refused
// at prefix: null is not a way to leave a member unchanged.
func adminTVNulls(raw []byte, prefix string, clearable ...string) (map[string]bool, *Problem) {
	nullable := make(map[string]bool, len(clearable))
	for _, name := range clearable {
		nullable[name] = true
	}
	if p := rejectNullsAt(raw, prefix, nullable); p != nil {
		return nil, p
	}
	var members map[string]json.RawMessage
	_ = json.Unmarshal(raw, &members) // the framework already judged the shape
	nulls := map[string]bool{}
	for _, name := range clearable {
		if bytes.Equal(bytes.TrimSpace(members[name]), jsonNull) {
			nulls[name] = true
		}
	}
	return nulls, nil
}

// adminTVIDs renders ids as plain strings for the service, which refuses one
// that names nothing.
func adminTVIDs(ids []AdminTVID) []string {
	out := make([]string, len(ids))
	for i, id := range ids {
		out[i] = string(id)
	}
	return out
}

// adminTVIDList renders the service's ids; the result is never null.
func adminTVIDList(ids []string) []ID {
	out := make([]ID, len(ids))
	for i, id := range ids {
		out[i] = ID(id)
	}
	return out
}
