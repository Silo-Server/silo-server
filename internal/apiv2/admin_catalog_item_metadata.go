package apiv2

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/Silo-Server/silo-server/internal/adminjob"
	"github.com/Silo-Server/silo-server/internal/api/handlers"
	apimw "github.com/Silo-Server/silo-server/internal/api/middleware"
	catalogsvc "github.com/Silo-Server/silo-server/internal/catalog"
	"github.com/Silo-Server/silo-server/internal/metadata"
	"github.com/Silo-Server/silo-server/internal/models"
	"github.com/Silo-Server/silo-server/internal/policy"
	"github.com/Silo-Server/silo-server/internal/providerid"
)

type AdminItemMetadataService interface {
	// ResolveItemMetadataRefresh resolves a refresh without queueing it;
	// QueueItemMetadataRefresh queues what it resolved.
	ResolveItemMetadataRefresh(context.Context, string, int, adminjob.ItemRefreshMode) (*adminjob.ItemRefreshRequest, error)
	QueueItemMetadataRefresh(context.Context, *adminjob.ItemRefreshRequest, int) (*models.AdminJob, error)
	UpdateCatalogItemMetadata(context.Context, string, handlers.UpdateItemMetadataRequest, []string) (*catalogsvc.ItemDetail, error)
	PatchAdminItemsCustomTags(context.Context, []string, []string, []string) (handlers.AdminCustomTagsBatchResult, error)
}
type AdminItemMetadataUpdate struct {
	Title            *string   `json:"title,omitempty" nullable:"true"`
	SortTitle        *string   `json:"sort_title,omitempty" nullable:"true"`
	OriginalTitle    *string   `json:"original_title,omitempty" nullable:"true"`
	Overview         *string   `json:"overview,omitempty" nullable:"true"`
	Tagline          *string   `json:"tagline,omitempty" nullable:"true"`
	ContentRating    *string   `json:"content_rating,omitempty" nullable:"true"`
	Year             *int      `json:"year,omitempty" nullable:"true"`
	Runtime          *int      `json:"runtime,omitempty" nullable:"true"`
	Genres           *[]string `json:"genres,omitempty" nullable:"true"`
	Studios          *[]string `json:"studios,omitempty" nullable:"true"`
	Networks         *[]string `json:"networks,omitempty" nullable:"true"`
	Countries        *[]string `json:"countries,omitempty" nullable:"true" doc:"Country codes, stored as ISO 3166-1 alpha-2 (usa saves as US) without blanks or repeats; a value that isn't a country code is stored in uppercase. An empty array clears them; null leaves them unchanged"`
	ReleaseDate      *string   `json:"release_date,omitempty" nullable:"true" doc:"Null clears the stored date"`
	FirstAirDate     *string   `json:"first_air_date,omitempty" nullable:"true" doc:"Null clears the stored date"`
	LastAirDate      *string   `json:"last_air_date,omitempty" nullable:"true" doc:"Null clears the stored date"`
	AirTime          *string   `json:"air_time,omitempty" nullable:"true" doc:"Null clears the stored time"`
	AirTimezone      *string   `json:"air_timezone,omitempty" nullable:"true" doc:"IANA time zone; null clears it"`
	AirDate          *string   `json:"air_date,omitempty" nullable:"true" doc:"Season or episode air date; null clears it"`
	Status           *string   `json:"status,omitempty" nullable:"true" enum:"pending,matched,unmatched" doc:"Match status; null leaves it unchanged"`
	RatingIMDB       *float64  `json:"rating_imdb,omitempty" nullable:"true" doc:"Null clears it, along with any IMDb score a metadata plugin stored"`
	RatingTMDB       *float64  `json:"rating_tmdb,omitempty" nullable:"true" doc:"Null clears it, along with any TMDB score a metadata plugin stored"`
	RatingRTCritic   *int      `json:"rating_rt_critic,omitempty" nullable:"true" doc:"Null clears it, along with any Rotten Tomatoes critic score a metadata plugin stored"`
	RatingRTAudience *int      `json:"rating_rt_audience,omitempty" nullable:"true" doc:"Null clears it, along with any Rotten Tomatoes audience score a metadata plugin stored"`
	ImdbID           *string   `json:"imdb_id,omitempty" nullable:"true" doc:"IMDb title ID, stored trimmed and in lowercase; an empty string clears it"`
	TmdbID           *string   `json:"tmdb_id,omitempty" nullable:"true" doc:"TMDB ID, stored trimmed and without a TMDB URL slug (550-fight-club saves as 550); an empty string clears it"`
	TvdbID           *string   `json:"tvdb_id,omitempty" nullable:"true" doc:"TheTVDB ID, stored trimmed; an empty string clears it"`
	SeasonNumber     *int      `json:"season_number,omitempty" nullable:"true"`
	EpisodeNumber    *int      `json:"episode_number,omitempty" nullable:"true"`
	LockedFields     *[]int    `json:"locked_fields,omitempty" nullable:"true" doc:"Replaces the whole lock list, including locks another editor set since it was read; lock_fields and unlock_fields change single locks"`
	LockFields       []int     `json:"lock_fields,omitempty" nullable:"true" maxItems:"50" doc:"Locks to add; every other stored lock stays. Null or an empty array adds none. The request returns 422 if a non-empty array is sent with locked_fields, names a lock also in unlock_fields, or contains an unknown lock number. A season or episode ignores valid lock numbers it cannot hold; the request still returns 200 and stores nothing for them. getAdminCatalogCapabilities reports lock_changes when lock_fields and unlock_fields are accepted"`
	UnlockFields     []int     `json:"unlock_fields,omitempty" nullable:"true" maxItems:"50" doc:"Locks to remove; every other stored lock stays. Null or an empty array removes none. A lock the item doesn't hold is ignored. A non-empty array answers 422 with locked_fields or for an unknown lock number"`
	CustomTags       *[]string `json:"custom_tags,omitempty" nullable:"true" maxItems:"50" doc:"Replaces a movie's or series' custom tags: free-text labels no metadata provider writes, so a refresh keeps them. A profile's excluded_tags hide every title carrying one of its tags. Each tag is stored trimmed, with inner whitespace collapsed, case-folded to lowercase, in NFC, and once. At most 50 tags of at most 64 characters; an empty array clears them. getAdminCatalogCapabilities reports custom_tags when this member is accepted" example:"[\"gore\"]"`
}
type AdminItemMetadataUpdateInput struct {
	ID   string `path:"id" minLength:"1" maxLength:"512"`
	Body AdminItemMetadataUpdate
	// RawBody tells an explicit null from an omitted member, which Body
	// cannot: Huma decodes both to nil.
	RawBody []byte
}
type AdminItemMetadataRefreshInput struct {
	ID   string `path:"id" minLength:"1" maxLength:"512"`
	Body struct {
		LibraryID ID     `json:"library_id,omitempty" doc:"Restrict the scan to a present file in this library. Omit for an item opened outside a library."`
		Mode      string `json:"mode,omitempty" enum:"quick,complete,reset" default:"quick" doc:"quick rescans the item's folder and refreshes its metadata; complete rebuilds the item from its files first; reset is a quick refresh that also clears the item's field locks and every field its providers have no value for, and fails without changing the item when a provider lookup, search or fallback-language lookup fails for any reason other than a not-found answer or an enrichment provider whose key is missing or rejected, or when the item is pinned unmatched. A reset of one season or episode of a series that uses its own episode order answers 422 with the field code reordered_series on body.mode, before any job is queued; reset the series instead. Through a library whose metadata language is not the item's own, it keeps the item's own-language title, overview and tagline. getAdminCatalogCapabilities reports item_metadata_reset when reset is accepted; a server without it rejects reset with 422"`
	}
}

// AdminItemsCustomTagsPatchInput applies an atomic custom-tag delta across up
// to 100 movies or series.
type AdminItemsCustomTagsPatchInput struct {
	Body struct {
		ItemIDs []ID     `json:"item_ids" minItems:"1" maxItems:"100" doc:"Unique movie or series content IDs to update (1..100)"`
		Add     []string `json:"add,omitempty" maxItems:"50" doc:"Custom tags to add (at most 50 tags, normalized via trim, whitespace collapse, lowercase, and NFC)"`
		Remove  []string `json:"remove,omitempty" maxItems:"50" doc:"Custom tags to remove (at most 50 tags, normalized via trim, whitespace collapse, lowercase, and NFC)"`
	}
}

// AdminItemsCustomTagsPatchResult reports how many items changed.
type AdminItemsCustomTagsPatchResult struct {
	Updated   int `json:"updated" doc:"Items whose stored custom_tags changed"`
	Unchanged int `json:"unchanged" doc:"Items that already held the resulting custom_tags"`
}

// AdminItemsCustomTagsPatchOutput is the patchAdminItemsCustomTags response.
type AdminItemsCustomTagsPatchOutput struct {
	Body AdminItemsCustomTagsPatchResult
}

func registerAdminCatalogItemMetadata(reg *Registry) {
	op := func(method, suffix, id, summary string) Operation {
		return Operation{Operation: humaOp(method, Prefix+"/admin/items/{id}"+suffix, id, "admin-catalog", summary), Class: ClassPermissionGated, Permission: policy.PermissionMetadataCuration, ServiceBacked: true, DemoRestricted: isMutatingMethod(method), RetrySafety: RetrySafetyNonRetryable}
	}
	refresh := op(http.MethodPost, "/refresh-metadata", "refreshAdminItemMetadata", "Persist an item metadata refresh job for an authorized item.")
	refresh.DefaultStatus = http.StatusAccepted
	Register(reg, withOrigins(refresh, grantedRefusedCatalogEdit), reg.refreshAdminItemMetadata)
	Register(reg, withOrigins(op(http.MethodPatch, "/metadata", "updateAdminItemMetadata", "Apply partial metadata edits and return refreshed catalog detail."), grantedRefusedCatalogEdit), reg.updateAdminItemMetadata)

	batchTags := Operation{
		Operation:      humaOp(http.MethodPatch, Prefix+"/admin/items/custom-tags", "patchAdminItemsCustomTags", "admin-catalog", "Atomically add and/or remove normalized custom tags across up to 100 authorized movies or series in one transaction."),
		Class:          ClassPermissionGated,
		Permission:     policy.PermissionMetadataCuration,
		LibraryScoped:  true,
		ServiceBacked:  true,
		DemoRestricted: true,
		RetrySafety:    RetrySafetyNaturalIdempotent,
	}
	Register(reg, withOrigins(batchTags, grantedRefusedCatalogEdit), reg.patchAdminItemsCustomTags)
}
func (reg *Registry) refreshAdminItemMetadata(ctx context.Context, in *AdminItemMetadataRefreshInput) (*AdminCatalogJobAcceptedOutput, error) {
	if reg.deps.AdminItemMetadata == nil {
		return nil, unavailable("item metadata")
	}
	claims := claimsFrom(ctx)
	var folderID int
	if in.Body.LibraryID != "" {
		id, p := in.Body.LibraryID.positive("body.library_id")
		if p != nil {
			return nil, p
		}
		folderID = id
	}
	payload, err := reg.deps.AdminItemMetadata.ResolveItemMetadataRefresh(ctx, in.ID, folderID, adminjob.ItemRefreshMode(in.Body.Mode))
	if err != nil {
		return nil, itemRefreshProblem(err)
	}
	job, err := reg.deps.AdminItemMetadata.QueueItemMetadataRefresh(ctx, payload, claims.UserID)
	if err != nil {
		return nil, collectionProblem(err)
	}
	// The job already exists; a failed acting-admin lookup only narrows what
	// the response shows.
	actingAdmin, _ := apimw.ActingAdmin(ctx)
	return &AdminCatalogJobAcceptedOutput{Location: Prefix + "/admin/jobs/" + job.ID, RetryAfter: "5", Body: reg.adminTaskJobOf(ctx, job, actingAdmin)}, nil
}

// itemRefreshProblem answers a refresh that does not resolve. A reset of one
// season or episode of a series with its own episode order is refused on
// the mode: resetting the series works.
func itemRefreshProblem(err error) *Problem {
	if errors.Is(err, metadata.ErrResetReorderedChild) {
		return validationProblem(locationBody+".mode", codeReorderedSeries,
			"This series uses its own episode order. Reset the whole series instead of one season or episode.")
	}
	return collectionProblem(err)
}

func (reg *Registry) updateAdminItemMetadata(ctx context.Context, in *AdminItemMetadataUpdateInput) (*CatalogItemDetailOutput, error) {
	if reg.deps.AdminItemMetadata == nil {
		return nil, unavailable("item metadata")
	}
	if problem := rejectMalformedMetadata(&in.Body); problem != nil {
		return nil, problem
	}
	detail, err := reg.deps.AdminItemMetadata.UpdateCatalogItemMetadata(ctx, in.ID, handlers.UpdateItemMetadataRequest(in.Body), clearedItemMetadataFields(in.RawBody))
	if err != nil {
		return nil, collectionProblem(err)
	}
	// The operation is gated on metadata curation, so the editor gets every
	// stored rating back.
	detail.ViewerCurates = true
	return &CatalogItemDetailOutput{Body: catalogItemDetailOf(detail, reg.ratingSelection(ctx))}, nil
}

func (reg *Registry) patchAdminItemsCustomTags(ctx context.Context, in *AdminItemsCustomTagsPatchInput) (*AdminItemsCustomTagsPatchOutput, error) {
	if reg.deps.AdminItemMetadata == nil {
		return nil, unavailable("item metadata")
	}
	itemIDs, valErr := validateUniqueAdminItemIDs(in.Body.ItemIDs)
	if valErr != nil {
		return nil, valErr
	}
	if len(in.Body.Add) == 0 && len(in.Body.Remove) == 0 {
		return nil, NewProblem(TypeValidationFailed, "The request did not pass validation; see errors.").
			WithErrors(ProblemError{Location: locationBody, Code: codeInvalid, Detail: "Provide at least one tag in add or remove."})
	}
	result, err := reg.deps.AdminItemMetadata.PatchAdminItemsCustomTags(ctx, itemIDs, in.Body.Add, in.Body.Remove)
	if err != nil {
		return nil, collectionProblem(err)
	}
	return &AdminItemsCustomTagsPatchOutput{Body: AdminItemsCustomTagsPatchResult{
		Updated:   result.Updated,
		Unchanged: result.Unchanged,
	}}, nil
}

const customTagsBatchErrEmptyID = "Item ID must not be empty."

func validateUniqueAdminItemIDs(rawIDs []ID) ([]string, *Problem) {
	if len(rawIDs) == 0 || len(rawIDs) > handlers.MaxAdminCustomTagsBatchItems {
		return nil, NewProblem(TypeValidationFailed, "The request did not pass validation; see errors.").
			WithErrors(ProblemError{Location: "body.item_ids", Code: codeInvalid, Detail: "Provide between 1 and 100 item_ids."})
	}
	var errs []ProblemError
	seen := make(map[string]struct{}, len(rawIDs))
	out := make([]string, 0, len(rawIDs))
	for i, raw := range rawIDs {
		id := strings.TrimSpace(string(raw))
		loc := "body.item_ids[" + strconv.Itoa(i) + "]"
		if id == "" {
			errs = append(errs, ProblemError{Location: loc, Code: codeInvalid, Detail: customTagsBatchErrEmptyID})
			continue
		}
		if _, dup := seen[id]; dup {
			errs = append(errs, ProblemError{Location: loc, Code: codeInvalid, Detail: "Duplicate item ID."})
			continue
		}
		seen[id] = struct{}{}
		out = append(out, id)
	}
	if len(errs) > 0 {
		return nil, NewProblem(TypeValidationFailed, "The request did not pass validation; see errors.").WithErrors(errs...)
	}
	return out, nil
}

// The item metadata members that hold a calendar date.
const (
	memberReleaseDate  = "release_date"
	memberFirstAirDate = "first_air_date"
	memberLastAirDate  = "last_air_date"
	memberAirDate      = "air_date"
)

// rejectMalformedMetadata refuses a date member that is not a YYYY-MM-DD
// calendar date, and a provider ID member that is not an ID of its provider.
// The repositories write these members as text, so PostgreSQL would otherwise
// fail the write (release_date and air_date, a 500) or store the value as
// given. Null decodes to nil and clears the date.
//
// It also refuses lock changes lockChangeErrors finds fault with.
//
// It first normalizes each provider ID in the body: trimmed, an IMDb ID in
// lowercase, and a TMDB ID without the slug a TMDB URL carries. Lookups
// compare these IDs exactly, so a padded or slugged value would miss the item,
// and a refresh drops a value that fails these checks and restores the
// item's previous ID. An empty ID stays an edit that clears it.
func rejectMalformedMetadata(body *AdminItemMetadataUpdate) *Problem {
	var errs []ProblemError
	for _, date := range []struct {
		member string
		value  *string
	}{
		{memberReleaseDate, body.ReleaseDate},
		{memberFirstAirDate, body.FirstAirDate},
		{memberLastAirDate, body.LastAirDate},
		{memberAirDate, body.AirDate},
	} {
		if date.value == nil {
			continue
		}
		// PostgreSQL's date type has no year 0.
		if parsed, err := time.Parse(time.DateOnly, *date.value); err != nil || parsed.Year() < 1 {
			errs = append(errs, ProblemError{Location: locationBody + "." + date.member, Code: codeInvalid, Detail: "expected a calendar date, YYYY-MM-DD"})
		}
	}
	for _, id := range []struct {
		member    string
		value     **string
		normalize func(string) string
		valid     func(string) bool
		detail    string
	}{
		{"imdb_id", &body.ImdbID, strings.ToLower, providerid.IsIMDbID, "expected an IMDb ID, such as tt0137523"},
		{"tmdb_id", &body.TmdbID, catalogsvc.NormalizeTMDBID, providerid.IsPositiveDecimal, "expected a TMDB ID, such as 550"},
		{"tvdb_id", &body.TvdbID, nil, providerid.IsPositiveDecimal, "expected a TheTVDB ID, such as 81189"},
	} {
		if *id.value == nil {
			continue
		}
		value := strings.TrimSpace(**id.value)
		if id.normalize != nil {
			value = id.normalize(value)
		}
		*id.value = &value
		if value != "" && !id.valid(value) {
			errs = append(errs, ProblemError{Location: locationBody + "." + id.member, Code: codeInvalid, Detail: id.detail})
		}
	}
	errs = append(errs, lockChangeErrors(body)...)
	if len(errs) == 0 {
		return nil
	}
	return NewProblem(TypeValidationFailed, "The request did not pass validation; see errors.").WithErrors(errs...)
}

// lockChangeErrors refuses lock changes that contradict each other or name no
// field.
func lockChangeErrors(body *AdminItemMetadataUpdate) []ProblemError {
	var errs []ProblemError
	for _, change := range []struct {
		member string
		fields []int
	}{{"lock_fields", body.LockFields}, {"unlock_fields", body.UnlockFields}} {
		location := locationBody + "." + change.member
		if len(change.fields) > 0 && body.LockedFields != nil {
			errs = append(errs, ProblemError{Location: location, Code: codeInvalid, Detail: "cannot be combined with locked_fields"})
		}
		if slices.ContainsFunc(change.fields, func(f int) bool { return !metadata.MetadataField(f).Valid() }) {
			errs = append(errs, ProblemError{Location: location, Code: codeInvalid, Detail: "expected metadata field numbers"})
		}
	}
	if slices.ContainsFunc(body.UnlockFields, func(f int) bool { return slices.Contains(body.LockFields, f) }) {
		errs = append(errs, ProblemError{Location: locationBody + ".unlock_fields", Code: codeInvalid, Detail: "names a lock lock_fields adds"})
	}
	return errs
}

// clearedItemMetadataFields lists the clearable members the body sets to
// null. A null on any other member leaves it unchanged, like omission.
func clearedItemMetadataFields(raw []byte) []string {
	// Huma already validated the body; one that does not decode here has no
	// members to clear.
	var members map[string]json.RawMessage
	_ = json.Unmarshal(raw, &members)
	var cleared []string
	for _, field := range catalogsvc.ClearableMetadataFields {
		if value, ok := members[field]; ok && bytes.Equal(bytes.TrimSpace(value), jsonNull) {
			cleared = append(cleared, field)
		}
	}
	return cleared
}
