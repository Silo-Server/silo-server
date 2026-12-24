package apiv2

import (
	"context"
	"errors"
	"net/http"
	"reflect"
	"strings"

	"github.com/danielgtaylor/huma/v2"

	"github.com/Silo-Server/silo-server/internal/api/handlers"
	catalogpkg "github.com/Silo-Server/silo-server/internal/catalog"
	"github.com/Silo-Server/silo-server/internal/imagesize"
	"github.com/Silo-Server/silo-server/internal/metadata/translation"
)

// Section catalog-items, stage B: the viewer-facing item actions (trailer
// refresh, on-view description translation) with their capability documents,
// and people.

// --- inputs ---

// CatalogItemActionInput names the item an action applies to.
type CatalogItemActionInput struct {
	ID string `path:"id" doc:"Content id of a movie, series, season, or episode" example:"movie:heat-1995"`
}

// TranslateDescriptionInput is the translateCatalogItemDescription request.
type TranslateDescriptionInput struct {
	ID   string `path:"id" doc:"Content id of the item, season, or episode" example:"movie:heat-1995"`
	Body TranslateDescription
}

// TranslateDescription names the language the viewer wants.
type TranslateDescription struct {
	TargetLanguage string `json:"target_language" minLength:"1" maxLength:"16" pattern:"^[\\s\\v\\x85\\p{Z}]*(?:[A-Za-z]{2,3}(?:[-_][0-9A-Za-z]{1,8})*|[XxIi](?:[-_][0-9A-Za-z]{1,8})+)[\\s\\v\\x85\\p{Z}]*$" doc:"BCP 47 tag of the wanted language, exactly as this profile's detail document reported it in pending_translation_language. Any other language, or a target with nothing left to translate, is refused with 422 at body.target_language." example:"de"`
}

// PeopleSearchInput is the listPeople query.
type PeopleSearchInput struct {
	Q          string `query:"q" maxLength:"200" doc:"Name to match: each word must start a word of the name, case-insensitively, and only the first eight distinct words count; empty lists the first people"`
	Limit      int    `query:"limit" minimum:"1" maximum:"100" default:"20" doc:"Most people to answer"`
	MediaScope string `query:"media_scope" enum:"video,video_with_episodes,movie,series,episode,book,audiobook,ebook,manga" doc:"Restrict people to accessible credits in this media scope; omitted searches all media scopes. book covers audiobooks and ebooks (check getCatalogSearchCapabilities.books first). video covers movies and series; video_with_episodes adds episodes (check getCatalogSearchCapabilities.video_with_episodes_scope first)"`
}

// PersonInput names one person.
type PersonInput struct {
	ID ID `path:"id" doc:"Person identifier" example:"7"`
}

// PersonReadInput names one person to read.
type PersonReadInput struct {
	ID       ID   `path:"id" doc:"Person identifier" example:"7"`
	Prefetch bool `query:"prefetch" default:"false" doc:"Marks a speculative read, such as warming a cache for a cast list. The read does not queue a provider refresh."`
}

// --- outputs ---

// TrailersCapability reports whether this server offers the viewer-facing
// trailer fetch and what the action answers.
type TrailersCapability struct {
	Capability
	CooldownSeconds int      `json:"cooldown_seconds" doc:"Per-item window between viewer-triggered refreshes, in seconds; 0 when not configured" example:"86400"`
	Statuses        []string `json:"statuses" doc:"Every value refreshCatalogItemTrailers may answer in status; empty when not configured"`
	SupportedTypes  []string `json:"supported_types" doc:"Item types the action applies to; empty when not configured"`
}

// TrailersCapabilityOutput is the getTrailersCapability response.
type TrailersCapabilityOutput struct {
	Status       int
	ETag         string `header:"ETag"`
	CacheControl string `header:"Cache-Control"`
	Body         TrailersCapability
}

// TrailerRefresh is the answer of a trailer refresh request.
type TrailerRefresh struct {
	Status        string   `json:"status" enum:"queued,cooldown,disabled" doc:"queued: a fetch was scheduled (202); cooldown: the item was refreshed recently and nothing was queued (200); disabled: an administrator turned trailers off (200)"`
	NextAllowedAt *Instant `json:"next_allowed_at,omitempty" doc:"When the item may be refreshed again; cooldown only"`
}

// TrailerRefreshOutput is the refreshCatalogItemTrailers response: 202 when a
// fetch was queued, 200 when the cooldown or disabled state answered instead.
type TrailerRefreshOutput struct {
	Status int
	Body   TrailerRefresh
}

// MetadataAICapability reports whether AI metadata translation is configured
// and how the viewer-facing on-view translation behaves.
type MetadataAICapability struct {
	Capability
	OnView string `json:"on_view" doc:"Viewer-triggered translation mode: off, button (the detail page offers the action), or auto (the client requests the translation itself when it shows an item whose pending_translation_language is set)" example:"button"`
}

// MetadataAICapabilityOutput is the getMetadataAICapability response.
type MetadataAICapabilityOutput struct {
	Status       int
	ETag         string `header:"ETag"`
	CacheControl string `header:"Cache-Control"`
	Body         MetadataAICapability
}

// MetadataTranslationJob is one queued or running translation.
type MetadataTranslationJob struct {
	ID              ID      `json:"id" example:"42"`
	TargetKind      string  `json:"target_kind" doc:"item, season, episode, or library (a prewarm, whose fields_done and fields_total count items)"`
	ContentID       string  `json:"content_id"`
	IncludeChildren bool    `json:"include_children"`
	SourceLanguage  string  `json:"source_language" pattern:"^(?:[a-z]{2,3}(?:-[0-9A-Za-z]{1,8})*|x(?:-[0-9A-Za-z]{1,8})+)?$" doc:"Language of the base metadata (ISO 639-1); empty until the job reads it"`
	TargetLanguage  string  `json:"target_language" pattern:"^(?:[a-z]{2,3}(?:-[0-9A-Za-z]{1,8})*|x(?:-[0-9A-Za-z]{1,8})+)$" doc:"BCP 47 tag of the language being filled in"`
	Engine          string  `json:"engine"`
	Model           string  `json:"model"`
	Status          string  `json:"status" doc:"pending, running, completed, failed, or canceled"`
	Progress        float64 `json:"progress" doc:"0 to 1"`
	ProgressMessage string  `json:"progress_message"`
	FieldsDone      int     `json:"fields_done"`
	FieldsTotal     int     `json:"fields_total"`
	Force           bool    `json:"force" doc:"The job also replaces earlier AI text; provider and manual text is never replaced"`
	ErrorMessage    string  `json:"error_message,omitempty"`
	CreatedAt       Instant `json:"created_at"`
	UpdatedAt       Instant `json:"updated_at"`
}

// MetadataTranslationJobOutput is the translateCatalogItemDescription response.
type MetadataTranslationJobOutput struct {
	Body MetadataTranslationJob
}

// Person is a cast or crew member, author, or narrator.
type Person struct {
	ID             ID      `json:"id" example:"7"`
	Name           string  `json:"name" example:"Al Pacino"`
	Bio            string  `json:"bio,omitempty"`
	BirthDate      *string `json:"birth_date,omitempty" format:"date" doc:"Calendar date, YYYY-MM-DD" example:"1940-04-25"`
	DeathDate      *string `json:"death_date,omitempty" format:"date" doc:"Calendar date, YYYY-MM-DD"`
	Birthplace     string  `json:"birthplace,omitempty"`
	Homepage       string  `json:"homepage,omitempty"`
	PhotoURL       string  `json:"photo_url,omitempty" format:"uri-reference" doc:"Presigned photo URL; absent when the person has no photo"`
	PhotoThumbhash string  `json:"photo_thumbhash,omitempty"`
	TmdbID         string  `json:"tmdb_id,omitempty"`
	ImdbID         string  `json:"imdb_id,omitempty"`
	TvdbID         string  `json:"tvdb_id,omitempty"`
	PlexGUID       string  `json:"plex_guid,omitempty"`
}

// PersonCollection is a bounded list of people.
type PersonCollection struct {
	Collection[Person]
}

// PersonCollectionOutput is the listPeople response.
type PersonCollectionOutput struct {
	Body PersonCollection
}

// PersonOutput is the getPerson response.
type PersonOutput struct {
	Body Person
}

// PersonRefresh acknowledges a queued provider refresh.
type PersonRefresh struct {
	Status   string `json:"status" enum:"queued"`
	PersonID ID     `json:"person_id" example:"7"`
}

// PersonRefreshOutput is the refreshPerson response.
type PersonRefreshOutput struct {
	Body PersonRefresh
}

// --- registration ---

const (
	cacheControlPrivateNoCache = "private, no-cache"
	trailersDomain             = "trailers"
	metadataAIDomain           = "metadata AI translation"
	trailerStatusQueued        = "queued"
	metadataAIOnViewOff        = "off"
)

func registerCatalogActions(reg *Registry) {
	Register(reg, withOrigins(viewerOperation(humaOp(http.MethodGet, Prefix+"/capabilities/trailers", "getTrailersCapability", "catalog",
		"Whether this server offers the viewer-facing trailer fetch, its cooldown, and the statuses the action answers.")), grantedCapability), reg.getTrailersCapability)
	refresh := humaOp(http.MethodPost, Prefix+"/catalog/items/{id}/trailers/refresh", "refreshCatalogItemTrailers", "catalog",
		"Ask the server to fetch a movie's or series' remote trailers; answers 202 when queued, 200 with the cooldown or disabled state otherwise.")
	refresh.DefaultStatus = http.StatusAccepted
	refresh.Responses = map[string]*huma.Response{
		"200": {Description: "The item is inside its cooldown window or trailers are disabled; nothing was queued.",
			Content: map[string]*huma.MediaType{mediaTypeJSON: {Schema: reg.api.OpenAPI().Components.Schemas.Schema(reflect.TypeOf(TrailerRefresh{}), true, "")}}},
	}
	refresh.Errors = []int{http.StatusConflict, http.StatusTooManyRequests}
	refreshOperation := viewerOperation(refresh)
	refreshOperation.RetrySafety = RetrySafetyNonRetryable
	Register(reg, withOrigins(refreshOperation, grantedViewerRefresh), reg.refreshCatalogItemTrailers)

	Register(reg, withOrigins(viewerOperation(humaOp(http.MethodGet, Prefix+"/capabilities/metadata-ai", "getMetadataAICapability", "catalog",
		"Whether AI metadata translation is configured and how the viewer-facing on-view translation behaves.")), grantedCapability), reg.getMetadataAICapability)
	translate := humaOp(http.MethodPost, Prefix+"/catalog/items/{id}/translate-description", "translateCatalogItemDescription", "catalog",
		"Queue a translation of the descriptions a page shows into the language its detail document reported missing: a movie's or series' own overview and tagline, a season's overview and its episodes' overviews, or one episode. Answers 202 with the job.")
	translate.DefaultStatus = http.StatusAccepted
	translate.Errors = []int{http.StatusConflict, http.StatusTooManyRequests}
	translateOperation := viewerOperation(translate)
	translateOperation.RetrySafety = RetrySafetyCoalescing
	Register(reg, withOrigins(translateOperation, grantedRefusedSharedWrite), reg.translateCatalogItemDescription)

	Register(reg, withOrigins(viewerOperation(humaOp(http.MethodGet, Prefix+"/catalog/people", "listPeople", "catalog",
		"Search people by name, with exact matches first, then the most credited for a specific query, and optional media scope.")), grantedCatalogRead), reg.listPeople)
	Register(reg, withOrigins(viewerOperation(humaOp(http.MethodGet, Prefix+"/catalog/people/{id}", "getPerson", "catalog",
		"One person; viewing queues a provider refresh when one is due, unless the read is a prefetch.")), grantedPersonRead), reg.getPerson)
	refreshPerson := humaOp(http.MethodPost, Prefix+"/catalog/people/{id}/refresh", "refreshPerson", "catalog",
		"Queue a provider refresh of the person; answers 202 once queued.")
	refreshPerson.DefaultStatus = http.StatusAccepted
	refreshPerson.Errors = []int{http.StatusTooManyRequests}
	refreshPersonOperation := viewerOperation(refreshPerson)
	refreshPersonOperation.RetrySafety = RetrySafetyNonRetryable
	Register(reg, withOrigins(refreshPersonOperation, grantedViewerRefresh), reg.refreshPerson)

}

// --- helpers ---

// catalogActionProblem maps an action seam failure: the per-user limiter's
// hint becomes Retry-After, an unsupported target is 422 at path.id, an
// unconfigured feature is the capability problem, the rest follow the status.
func catalogActionProblem(err error) *Problem {
	var apiErr *handlers.APIError
	if errors.As(err, &apiErr) {
		switch {
		case apiErr.Status == http.StatusBadRequest && apiErr.Code == "unsupported_type":
			return NewProblem(TypeValidationFailed, "The request did not pass validation; see errors.").
				WithErrors(ProblemError{Location: locationPathID, Code: codeInvalid, Detail: apiErr.Message})
		case apiErr.Status == http.StatusBadRequest && apiErr.Field != "":
			return NewProblem(TypeValidationFailed, "The request did not pass validation; see errors.").
				WithErrors(ProblemError{Location: "body." + apiErr.Field, Code: codeInvalid, Detail: apiErr.Message})
		case apiErr.Status == http.StatusBadRequest:
			return NewProblem(TypeValidationFailed, "The request did not pass validation; see errors.").
				WithErrors(ProblemError{Location: locationBody, Code: codeInvalid, Detail: apiErr.Message})
		case apiErr.Status == http.StatusServiceUnavailable && (apiErr.Code == "not_configured" || apiErr.Message == "Trailer refresh is not configured"):
			return NewProblem(TypeCapabilityNotConfigured, apiErr.Message)
		}
	}
	return serviceProblem(err)
}

func (reg *Registry) getTrailersCapability(_ context.Context, _ *CapabilityInput) (*TrailersCapabilityOutput, error) {
	view := handlers.TrailerRefreshCapabilityView{Statuses: []string{}, SupportedTypes: []string{}}
	if reg.deps.CatalogTrailers != nil {
		view = reg.deps.CatalogTrailers.TrailerRefreshCapability()
	}
	state := StateNotConfigured
	if view.Enabled {
		state = StateAvailable
	}
	doc := TrailersCapability{Capability: Capability{State: state}, CooldownSeconds: view.CooldownSeconds, Statuses: view.Statuses, SupportedTypes: view.SupportedTypes}
	return &TrailersCapabilityOutput{CacheControl: cacheControlPrivateNoCache, Body: doc}, nil
}

func (reg *Registry) refreshCatalogItemTrailers(ctx context.Context, in *CatalogItemActionInput) (*TrailerRefreshOutput, error) {
	if reg.deps.CatalogTrailers == nil || reg.deps.CatalogAccess == nil {
		return nil, CapabilityProblem(StateNotConfigured, trailersDomain)
	}
	userID, p := actingUserID(ctx)
	if p != nil {
		return nil, p
	}
	view, err := reg.deps.CatalogTrailers.RequestTrailersRefresh(ctx, userID, strings.TrimSpace(in.ID), func() (catalogpkg.AccessFilter, error) {
		return reg.deps.CatalogAccess.ContextAccessFilter(ctx, handlers.AccessFilterOptions{})
	})
	if err != nil {
		return nil, catalogActionProblem(err)
	}
	out := &TrailerRefreshOutput{Status: http.StatusOK, Body: TrailerRefresh{Status: view.Status, NextAllowedAt: instantPtr(view.NextAllowedAt)}}
	if view.Status == trailerStatusQueued {
		out.Status = http.StatusAccepted
	}
	return out, nil
}

func (reg *Registry) getMetadataAICapability(ctx context.Context, _ *CapabilityInput) (*MetadataAICapabilityOutput, error) {
	view := handlers.MetadataAIStatusView{OnView: metadataAIOnViewOff}
	if reg.deps.MetadataAI != nil {
		view = reg.deps.MetadataAI.Status(ctx)
	}
	state := StateNotConfigured
	if view.Enabled {
		state = StateAvailable
	}
	doc := MetadataAICapability{Capability: Capability{State: state}, OnView: view.OnView}
	return &MetadataAICapabilityOutput{CacheControl: cacheControlPrivateNoCache, Body: doc}, nil
}

func (reg *Registry) translateCatalogItemDescription(ctx context.Context, in *TranslateDescriptionInput) (*MetadataTranslationJobOutput, error) {
	if reg.deps.MetadataAI == nil {
		return nil, CapabilityProblem(StateNotConfigured, metadataAIDomain)
	}
	userID, _, p := viewerIdentity(ctx)
	if p != nil {
		return nil, p
	}
	var requestedBy *int
	if userID != 0 {
		requestedBy = &userID
	}
	viewer, p := reg.itemViewer(ctx, imagesize.Request{}, "", "")
	if p != nil {
		return nil, p
	}
	// The request names no library, but the native episode pages it translates
	// for open under a library that holds only the series.
	viewer.Access.SeriesLibraryCoversEpisodes = true
	job, err := reg.deps.MetadataAI.TranslateOnView(ctx, viewer.Access, in.ID, in.Body.TargetLanguage, requestedBy)
	if err != nil {
		return nil, catalogActionProblem(err)
	}
	return &MetadataTranslationJobOutput{Body: translationJobOf(job)}, nil
}

func (reg *Registry) people() (PeopleService, *Problem) {
	if reg.deps.People == nil {
		return nil, unavailable("people")
	}
	return reg.deps.People, nil
}

func (reg *Registry) listPeople(ctx context.Context, in *PeopleSearchInput) (*PersonCollectionOutput, error) {
	svc, p := reg.people()
	if p != nil {
		return nil, p
	}
	if _, _, p := viewerIdentity(ctx); p != nil {
		return nil, p
	}
	filter, p := reg.peopleAccessFilter(ctx)
	if p != nil {
		return nil, p
	}
	people, err := svc.SearchPeopleScoped(ctx, in.Q, in.Limit, in.MediaScope, filter)
	if err != nil {
		return nil, serviceProblem(err)
	}
	items := make([]Person, 0, len(people))
	for _, v := range people {
		items = append(items, personOf(v))
	}
	return &PersonCollectionOutput{Body: PersonCollection{Collection: NewCollection(items)}}, nil
}

func (reg *Registry) getPerson(ctx context.Context, in *PersonReadInput) (*PersonOutput, error) {
	svc, p := reg.people()
	if p != nil {
		return nil, p
	}
	if _, _, p := viewerIdentity(ctx); p != nil {
		return nil, p
	}
	id, p := in.ID.positive(locationPathID)
	if p != nil {
		return nil, p
	}
	filter, p := reg.peopleAccessFilter(ctx)
	if p != nil {
		return nil, p
	}
	person, err := svc.Person(ctx, int64(id), !in.Prefetch, filter)
	if err != nil {
		return nil, serviceProblem(err)
	}
	return &PersonOutput{Body: personOf(person)}, nil
}

func (reg *Registry) refreshPerson(ctx context.Context, in *PersonInput) (*PersonRefreshOutput, error) {
	svc, p := reg.people()
	if p != nil {
		return nil, p
	}
	userID, p := actingUserID(ctx)
	if p != nil {
		return nil, p
	}
	id, p := in.ID.positive(locationPathID)
	if p != nil {
		return nil, p
	}
	filter, p := reg.peopleAccessFilter(ctx)
	if p != nil {
		return nil, p
	}
	if err := svc.RefreshPerson(ctx, userID, int64(id), filter); err != nil {
		return nil, catalogActionProblem(err)
	}
	return &PersonRefreshOutput{Body: PersonRefresh{Status: trailerStatusQueued, PersonID: in.ID}}, nil
}

// peopleAccessFilter resolves the viewer's catalog access for the people
// operations: search lists, and detail and refresh admit, only people with a
// credit the viewer can see.
func (reg *Registry) peopleAccessFilter(ctx context.Context) (catalogpkg.AccessFilter, *Problem) {
	if reg.deps.CatalogAccess == nil {
		return catalogpkg.AccessFilter{}, unavailable("catalog access")
	}
	filter, err := reg.deps.CatalogAccess.ContextAccessFilter(ctx, handlers.AccessFilterOptions{})
	if err != nil {
		return catalogpkg.AccessFilter{}, NewProblem(TypeInternalError, "An unexpected error occurred.")
	}
	return filter, nil
}

// --- renderers ---

func translationJobOf(j *translation.Job) MetadataTranslationJob {
	if j == nil {
		return MetadataTranslationJob{}
	}
	return MetadataTranslationJob{ID: IDFromInt(j.ID), TargetKind: string(j.TargetKind), ContentID: j.ContentID, IncludeChildren: j.IncludeChildren,
		SourceLanguage: j.SourceLanguage, TargetLanguage: j.TargetLanguage, Engine: j.Engine, Model: j.Model, Status: string(j.Status),
		Progress: j.Progress, ProgressMessage: j.ProgressMessage, FieldsDone: j.FieldsDone, FieldsTotal: j.FieldsTotal, Force: j.Force,
		ErrorMessage: j.ErrorMessage, CreatedAt: NewInstant(j.CreatedAt), UpdatedAt: NewInstant(j.UpdatedAt)}
}

func personOf(v handlers.PersonView) Person {
	return Person{ID: IDFromInt(v.ID), Name: v.Name, Bio: v.Bio, BirthDate: v.BirthDate, DeathDate: v.DeathDate, Birthplace: v.Birthplace, Homepage: v.Homepage,
		PhotoURL: v.PhotoURL, PhotoThumbhash: v.PhotoThumbhash, TmdbID: v.TmdbID, ImdbID: v.ImdbID, TvdbID: v.TvdbID, PlexGUID: v.PlexGUID}
}
