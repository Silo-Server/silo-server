package apiv2

import (
	"context"
	"errors"
	"net/http"

	"github.com/danielgtaylor/huma/v2"

	"github.com/Silo-Server/silo-server/internal/api/handlers"
	catalogpkg "github.com/Silo-Server/silo-server/internal/catalog"
	"github.com/Silo-Server/silo-server/internal/downloads"
	"github.com/Silo-Server/silo-server/internal/httpetag"
)

type DownloadSubscriptionMutationService interface {
	CreateSubscriptionMonitor(context.Context, int, downloads.SubscriptionRequest, catalogpkg.AccessFilter) (*downloads.Subscription, error)
	UpdateSubscriptionMonitor(context.Context, int, string, string, string, downloads.SubscriptionPatch, catalogpkg.AccessFilter, func(*downloads.Subscription) error) (*downloads.Subscription, error)
	DeleteSubscriptionMonitor(context.Context, int, string, string, string, func(*downloads.Subscription) error) error
}
type DownloadSubscriptionCreateBody struct {
	SeriesID        string `json:"series_id" minLength:"1" maxLength:"128"`
	Mode            string `json:"mode" enum:"all,future,latest_season,specific_seasons"`
	SeasonNumbers   []int  `json:"season_numbers,omitempty" maxItems:"10000"`
	DeleteWatched   bool   `json:"delete_watched"`
	MaxStorageBytes int64  `json:"max_storage_bytes" minimum:"0"`
	Quality         string `json:"quality,omitempty" enum:"original,20mbps,10mbps,5mbps,2mbps,1mbps" doc:"Quality to register episodes in. Defaults to original. A new monitor needs the monitor_quality capability for any other preset; an existing monitor keeps its quality."`
}
type DownloadSubscriptionCreateInput struct {
	DeviceID       string `header:"X-Silo-Device-Id" required:"true" minLength:"1" maxLength:"128"`
	DeviceName     string `header:"X-Silo-Device-Name" maxLength:"256"`
	DevicePlatform string `header:"X-Silo-Device-Platform" maxLength:"128"`
	Body           DownloadSubscriptionCreateBody
}
type DownloadSubscriptionPatchBody struct {
	Mode            Patch[string] `json:"mode,omitzero"`
	SeasonNumbers   Patch[[]int]  `json:"season_numbers,omitzero"`
	DeleteWatched   Patch[bool]   `json:"delete_watched,omitzero"`
	MaxStorageBytes Patch[int64]  `json:"max_storage_bytes,omitzero"`
	Quality         Patch[string] `json:"quality,omitzero" enum:"original,20mbps,10mbps,5mbps,2mbps,1mbps" doc:"Quality preset for episodes registered from now on; already-registered downloads keep theirs."`
	Active          Patch[bool]   `json:"active,omitzero"`
}

// TransformSchema documents every member as non-nullable. Patch documents a
// member as nullable, but updateDownloadSubscription refuses null on each of
// them. Huma treats null on an optional member as absent, so that handler
// check, not the schema, is what refuses it.
func (DownloadSubscriptionPatchBody) TransformSchema(_ huma.Registry, s *huma.Schema) *huma.Schema {
	for _, property := range s.Properties {
		property.Nullable = false
	}
	return s
}

type DownloadSubscriptionPatchInput struct {
	ID          string `path:"id" minLength:"1"`
	DeviceID    string `header:"X-Silo-Device-Id" required:"true" minLength:"1" maxLength:"128"`
	IfMatch     string `header:"If-Match"`
	IfNoneMatch string `header:"If-None-Match"`
	Body        DownloadSubscriptionPatchBody
	// RawBody is the document as sent; see ProfileUpdateInput.
	RawBody []byte
}
type DownloadSubscriptionDeleteInput struct {
	ID          string `path:"id" minLength:"1"`
	DeviceID    string `header:"X-Silo-Device-Id" required:"true" minLength:"1" maxLength:"128"`
	IfMatch     string `header:"If-Match"`
	IfNoneMatch string `header:"If-None-Match"`
}

func registerDownloadSubscriptionMutations(reg *Registry) {
	create := Operation{Operation: humaOp(http.MethodPost, Prefix+"/downloads/subscriptions", "createDownloadSubscription", "downloads", "Create a monitor or return the device's existing monitor for the series."), Class: ClassProfileScoped, ServiceBacked: true, DemoRestricted: true, RetrySafety: RetrySafetyNonRetryable}
	create.Description = "An existing monitor keeps its options and forgets the episodes deleted under it, so the next sync can register them again. Sync explicitly after receipt; do not automatically resend an uncertain create."
	create.MaxBodyBytes = 128 << 10
	Register(reg, withOrigins(create, grantedOwnDownload), reg.createDownloadSubscription)
	update := Operation{Operation: humaOp(http.MethodPatch, Prefix+"/downloads/subscriptions/{id}", "updateDownloadSubscription", "downloads", "Edit monitor options under the current validator. Sync explicitly after changing scope; null fields are rejected."), Class: ClassProfileScoped, ServiceBacked: true, Guarded: true, RetrySafety: RetrySafetyNaturalIdempotent}
	update.MaxBodyBytes = 128 << 10
	Register(reg, withOrigins(update, grantedOwnDownload), reg.updateDownloadSubscription)
	remove := Operation{Operation: humaOp(http.MethodDelete, Prefix+"/downloads/subscriptions/{id}", "deleteDownloadSubscription", "downloads", "Stop monitoring under the current validator, retaining already-registered downloads."), Class: ClassProfileScoped, ServiceBacked: true, Guarded: true, DemoRestricted: true, RetrySafety: RetrySafetyNaturalIdempotent}
	remove.DefaultStatus = http.StatusNoContent
	Register(reg, withOrigins(remove, grantedOwnDownload), reg.deleteDownloadSubscription)
}
func subscriptionMutationProblem(err error) *Problem {
	if p, ok := errors.AsType[*Problem](err); ok {
		return p
	}
	switch {
	// An invalid monitor option is a validation failure at the member it
	// names. Only the patch body reaches the mode check; create's schema
	// enum rejects an unknown mode first, with the same code and detail.
	case errors.Is(err, downloads.ErrInvalidSubscriptionMode):
		return validationProblem(locationBody+".mode", codeInvalidEnum, `expected value to be one of "all, future, latest_season, specific_seasons"`)
	case errors.Is(err, downloads.ErrSeasonsRequired):
		return validationProblem(locationBody+".season_numbers", codeRequired, err.Error())
	case errors.Is(err, downloads.ErrInvalidSeasonNumbers):
		return validationProblem(locationBody+".season_numbers", codeOutOfRange, err.Error())
	case errors.Is(err, downloads.ErrNotSeries):
		return validationProblem(locationBody+".series_id", codeInvalid, "series_id is not a series")
	case errors.Is(err, downloads.ErrInvalidQuality), errors.Is(err, downloads.ErrTranscodeDisabled), errors.Is(err, downloads.ErrQualityUnavailable), errors.Is(err, downloads.ErrCapacityUnavailable), errors.Is(err, downloads.ErrCapabilityUnavailable):
		return downloadCreationProblem(err)
	default:
		return downloadProblem(err)
	}
}
func subscriptionOutput(row *downloads.Subscription) *DownloadSubscriptionOutput {
	out := downloadSubscriptionOf(row)
	return &DownloadSubscriptionOutput{ETag: out.ETag, CacheControl: "private, no-cache", Body: out}
}
func (reg *Registry) createDownloadSubscription(ctx context.Context, in *DownloadSubscriptionCreateInput) (*DownloadSubscriptionOutput, error) {
	if reg.deps.DownloadSubscriptionMutations == nil {
		return nil, unavailable("download subscription mutations")
	}
	user, profile, p := viewerIdentity(ctx)
	if p != nil {
		return nil, p
	}
	row, err := reg.deps.DownloadSubscriptionMutations.CreateSubscriptionMonitor(ctx, user, downloads.SubscriptionRequest{SeriesID: in.Body.SeriesID, Mode: in.Body.Mode, SeasonNumbers: in.Body.SeasonNumbers, DeleteWatched: in.Body.DeleteWatched, MaxStorageBytes: in.Body.MaxStorageBytes, Quality: in.Body.Quality, ProfileID: profile, DeviceID: in.DeviceID, DeviceName: downloadDeviceName(ctx, in.DeviceName), DevicePlatform: in.DevicePlatform}, handlers.AccessFilterFromContext(ctx, ""))
	if err != nil {
		return nil, subscriptionMutationProblem(err)
	}
	return subscriptionOutput(row), nil
}
func subscriptionPatchPointer[T any](value Patch[T]) *T {
	if !value.Present {
		return nil
	}
	return new(value.Value)
}
func (reg *Registry) updateDownloadSubscription(ctx context.Context, in *DownloadSubscriptionPatchInput) (*DownloadSubscriptionOutput, error) {
	if reg.deps.DownloadSubscriptionMutations == nil {
		return nil, unavailable("download subscription mutations")
	}
	user, profile, p := viewerIdentity(ctx)
	if p != nil {
		return nil, p
	}
	// No monitor field can be cleared, so null on any of them is a 422
	// naming the member.
	if p := rejectNonNullableNulls(in.RawBody, nil); p != nil {
		return nil, p
	}
	b := in.Body
	if p := subscriptionPatchBoundsProblem(b); p != nil {
		return nil, p
	}
	patch := downloads.SubscriptionPatch{Mode: subscriptionPatchPointer(b.Mode), SeasonNumbers: subscriptionPatchPointer(b.SeasonNumbers), DeleteWatched: subscriptionPatchPointer(b.DeleteWatched), MaxStorageBytes: subscriptionPatchPointer(b.MaxStorageBytes), Quality: subscriptionPatchPointer(b.Quality), Active: subscriptionPatchPointer(b.Active)}
	row, err := reg.deps.DownloadSubscriptionMutations.UpdateSubscriptionMonitor(ctx, user, profile, in.DeviceID, in.ID, patch, handlers.AccessFilterFromContext(ctx, ""), subscriptionGuard(in.IfMatch, in.IfNoneMatch))
	if err != nil {
		return nil, subscriptionMutationProblem(err)
	}
	return subscriptionOutput(row), nil
}

// subscriptionPatchBoundsProblem answers an out-of-range bound the way create
// does, where the schema carries it: 422 at the member, code out_of_range.
// The patch body checks them here because adding them to its schema would
// change the documented request contract.
func subscriptionPatchBoundsProblem(b DownloadSubscriptionPatchBody) *Problem {
	var errs []ProblemError
	if b.MaxStorageBytes.Present && b.MaxStorageBytes.Value < 0 {
		errs = append(errs, ProblemError{Location: locationBody + ".max_storage_bytes", Code: codeOutOfRange, Detail: "expected number >= 0"})
	}
	if len(b.SeasonNumbers.Value) > 10000 {
		errs = append(errs, ProblemError{Location: locationBody + ".season_numbers", Code: codeOutOfRange, Detail: "expected array length <= 10000"})
	}
	if len(errs) == 0 {
		return nil
	}
	return NewProblem(TypeValidationFailed, "The request did not pass validation; see errors.").WithErrors(errs...)
}

func subscriptionGuard(match, none string) func(*downloads.Subscription) error {
	return func(row *downloads.Subscription) error {
		tag, _ := httpetag.Parse(downloadSubscriptionOf(row).ETag)
		if p := EvaluateGuardedPreconditions(match, none, tag); p != nil {
			return p
		}
		return nil
	}
}
func (reg *Registry) deleteDownloadSubscription(ctx context.Context, in *DownloadSubscriptionDeleteInput) (*struct{}, error) {
	if reg.deps.DownloadSubscriptionMutations == nil {
		return nil, unavailable("download subscription mutations")
	}
	user, profile, p := viewerIdentity(ctx)
	if p != nil {
		return nil, p
	}
	err := reg.deps.DownloadSubscriptionMutations.DeleteSubscriptionMonitor(ctx, user, profile, in.DeviceID, in.ID, subscriptionGuard(in.IfMatch, in.IfNoneMatch))
	if err != nil {
		return nil, subscriptionMutationProblem(err)
	}
	return &struct{}{}, nil
}
