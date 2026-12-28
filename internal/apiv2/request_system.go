package apiv2

import (
	"context"
	"errors"
	"maps"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"time"

	"google.golang.org/protobuf/types/known/structpb"

	pluginv1 "github.com/Silo-Server/silo-plugin-sdk/pkg/pluginproto/silo/plugin/v1"

	mediarequests "github.com/Silo-Server/silo-server/internal/requests"
	"github.com/Silo-Server/silo-server/internal/requestsystem"
	"github.com/Silo-Server/silo-server/internal/requestsystem/portal"
)

// Requests run by a request_system.v1 plugin, in words every client can draw
// (docs/architecture/request-systems.md). The plugin's labels, forms and
// actions pass through as data, so a new plugin needs no new client.

const (
	opGetRequestSystemStatus   = "getRequestSystemStatus"
	opQueryRequestSystemTitles = "queryRequestSystemTitles"
	opSearchRequestSystem      = "searchRequestSystemTitles"
	opListRequestSystemRecords = "listRequestSystemRecords"
	opGetRequestSystemRecord   = "getRequestSystemRecord"
	opPerformRequestAction     = "performRequestAction"

	requestSystemVocabulary = 1

	requestSystemSort       = "created_at:desc"
	requestSystemTiebreaker = "id:desc"
	// The plugin orders what it finds.
	requestSystemSearchSort = "relevance"

	requestActionCreate = "create"
)

// RequestSystemService is the slice of *portal.Service the operations use.
type RequestSystemService interface {
	Status(ctx context.Context, viewer portal.Viewer) (*portal.Status, error)
	Titles(ctx context.Context, viewer portal.Viewer, titles []*pluginv1.RequestTitle) ([]portal.Title, error)
	Search(ctx context.Context, viewer portal.Viewer, mediaType, query, pageToken string) ([]portal.Match, string, error)
	List(ctx context.Context, viewer portal.Viewer, view portal.View, after *requestsystem.Cursor, limit int) ([]*portal.Record, *requestsystem.Cursor, error)
	Get(ctx context.Context, viewer portal.Viewer, id string) (*portal.Record, error)
	Act(ctx context.Context, viewer portal.Viewer, action portal.Action) (*pluginv1.RequestActionResponse, error)
}

type RequestSystemStatus struct {
	Capability
	Active         bool              `json:"active" doc:"Whether the server has an active request plugin, including Manual requests"`
	Name           string            `json:"name" doc:"The active request system's name" example:"Example Requests"`
	PluginID       string            `json:"plugin_id,omitempty" doc:"With capability_id, names the active request system to the request permission operations" example:"silo.requests.example"`
	CapabilityID   string            `json:"capability_id,omitempty" example:"requests"`
	Vocabulary     int               `json:"vocabulary" doc:"Newest form vocabulary this server speaks" example:"1"`
	MediaTypes     []string          `json:"media_types" doc:"Kinds of title that can be requested: movie, series, and any other the request system takes, such as audiobook. Find titles of the others with searchRequestSystemTitles"`
	MediaTypeNames map[string]string `json:"media_type_names" doc:"What the request system calls each media type but movie and series, as a heading. It can name one that is not requested any more. Prefer your own word for a type you know" example:"{\"audiobook\":\"Audiobooks\"}"`
	Ready          bool              `json:"ready" doc:"False while the plugin is not set up or not running. Requests can still be read"`
	Approves       []string          `json:"approves" doc:"Media types whose requests the viewer may approve or decline. Empty hides the queue"`
	Waiting        int               `json:"waiting" doc:"How many requests wait for the viewer to approve or decline them" example:"3"`
}

type RequestSystemStatusOutput struct {
	Status       int
	ETag         string `header:"ETag"`
	CacheControl string `header:"Cache-Control"`
	Body         RequestSystemStatus
}

type RequestSystemTitleRef struct {
	MediaType   string            `json:"media_type" pattern:"^[a-z0-9._-]{1,64}$" example:"movie"`
	TMDBID      int               `json:"tmdb_id,omitempty" minimum:"1" doc:"For a movie or series" example:"550"`
	ExternalIDs map[string]string `json:"external_ids,omitempty" doc:"For any other type, the IDs searchRequestSystemTitles gave, by provider"`
}

// title is the title the reference names, or a problem at the location in.
func (ref RequestSystemTitleRef) title(in string) (*pluginv1.RequestTitle, *Problem) {
	out := &pluginv1.RequestTitle{MediaType: ref.MediaType, ExternalIds: ref.ExternalIDs}
	if requestsystem.LooksUp(ref.MediaType) {
		if ref.TMDBID <= 0 {
			return nil, validationProblem(in+".tmdb_id", "required", "A movie or series is named by its tmdb_id.")
		}
		out.ExternalIds = map[string]string{"tmdb": strconv.Itoa(ref.TMDBID)}
	}
	if len(requestsystem.TitleKeys(out)) == 0 {
		return nil, validationProblem(in+".external_ids", codeInvalid, "This media type is named by the external_ids it was found with.")
	}
	return out, nil
}

type RequestSystemTitlesInput struct {
	Body struct {
		Titles []RequestSystemTitleRef `json:"titles" minItems:"1" maxItems:"100"`
	}
}

// RequestSystemTitle is what a card or title page shows.
type RequestSystemTitle struct {
	RequestSystemTitleRef
	RequestSystemTitleState
}

// RequestSystemTitleState is what can be said about requests for a title.
type RequestSystemTitleState struct {
	Following   bool                  `json:"following,omitempty" doc:"True when the current profile follows this title for availability notifications, omitted otherwise."`
	Requestable bool                  `json:"requestable" doc:"Whether to offer a request, also for a title that has one: the form says what is left to ask for"`
	Records     []RequestSystemRecord `json:"records" doc:"The title's requests, open ones first. Someone else's has no id, requester, reason or actions"`
}

type RequestSystemTitlesOutput struct {
	Body Collection[RequestSystemTitle]
}

type RequestSystemSearchInput struct {
	Language  string `header:"Accept-Language" doc:"Language for the titles, where the request system has them in several"`
	MediaType string `query:"media_type" pattern:"^[a-z0-9._-]{1,64}$" required:"true" doc:"One of the status's media_types but movie and series, which searchRequestMedia finds" example:"audiobook"`
	Query     string `query:"query" required:"true" minLength:"1" maxLength:"200" example:"the hobbit"`
	Cursor    string `query:"cursor"`
}

// RequestSystemMatch is a title a search found.
type RequestSystemMatch struct {
	RequestSystemTitleRef
	Title       string `json:"title"`
	Creator     string `json:"creator,omitempty" doc:"The author or artist"`
	Year        int    `json:"year,omitempty"`
	Description string `json:"description,omitempty"`
	ImageURL    string `json:"image_url,omitempty" format:"uri" doc:"An https address outside this server"`
	RequestSystemTitleState
}

type RequestSystemSearchOutput struct {
	Body Collection[RequestSystemMatch]
}

type RequestSystemPart struct {
	Label  string `json:"label" example:"Season 2"`
	Phase  string `json:"phase"`
	Detail string `json:"detail,omitempty"`
	Done   int64  `json:"done,omitempty"`
	Total  int64  `json:"total,omitempty" doc:"0 or absent when unknown"`
}

type RequestSystemAction struct {
	ID          string `json:"id" example:"approve"`
	Kind        string `json:"kind" doc:"approve, decline, cancel, retry or other. Render an unknown kind as other"`
	Label       string `json:"label" doc:"Empty: use the client's own word for the kind. Never empty for other"`
	Style       string `json:"style,omitempty" doc:"primary or danger; ignore an unknown one"`
	ConfirmText string `json:"confirm_text,omitempty" doc:"Ask this before sending"`
	NeedsInput  bool   `json:"needs_input,omitempty" doc:"Ask for the form first, with preview"`
}

type RequestSystemRecord struct {
	ID       ID    `json:"id,omitempty"`
	Revision int64 `json:"revision,omitempty" doc:"Send it back with an action"`
	RequestSystemTitleRef
	Title      string                `json:"title"`
	Creator    string                `json:"creator,omitempty" doc:"The author or artist, for a type that has one"`
	Year       int                   `json:"year,omitempty"`
	Seasons    []int                 `json:"seasons,omitempty" doc:"Absent for a movie or a whole series"`
	Phase      string                `json:"phase" doc:"waiting, working, done, attention, ended or removed. Render an unknown one neutrally. removed was delivered earlier and has left the library since"`
	Label      string                `json:"label" doc:"The state in the request system's own words. Empty: use the client's own words for phase and approval" example:"Waiting for approval"`
	Detail     string                `json:"detail,omitempty"`
	Reason     string                `json:"reason,omitempty" doc:"Why it was declined or failed"`
	Approval   string                `json:"approval,omitempty" doc:"not_needed, pending, granted or declined"`
	Parts      []RequestSystemPart   `json:"parts,omitempty"`
	Actions    []RequestSystemAction `json:"actions,omitempty" doc:"What this viewer may do now"`
	Mine       bool                  `json:"mine" doc:"The viewer's own profile made it"`
	Requester  string                `json:"requester,omitempty"`
	PosterPath string                `json:"poster_path,omitempty" doc:"TMDB image path of a movie or series"`
	ImageURL   string                `json:"image_url,omitempty" format:"uri" doc:"For any other type, an https address outside this server"`
	CreatedAt  *Instant              `json:"created_at,omitempty"`
	UpdatedAt  *Instant              `json:"updated_at,omitempty"`
}

type RequestSystemRecordOutput struct{ Body RequestSystemRecord }

type RequestSystemRecordListOutput struct {
	Body Collection[RequestSystemRecord]
}

type RequestSystemRecordInput struct {
	ID ID `path:"id" maxLength:"64"`
}

type RequestSystemRecordListInput struct {
	View   string `query:"view" enum:"mine,queue,all" default:"mine" doc:"mine: the household's requests. queue: what waits for approval. all: every request. The last two need the approval permission"`
	Limit  int    `query:"limit" minimum:"1" maximum:"100" default:"50"`
	Cursor string `query:"cursor"`
}

type RequestSystemFieldOption struct {
	Value          string `json:"value"`
	Label          string `json:"label"`
	DisabledReason string `json:"disabled_reason,omitempty" doc:"Shown, not selectable"`
}

type RequestSystemField struct {
	ID       string                     `json:"id" example:"version"`
	Type     string                     `json:"type" doc:"select, multiselect, toggle, text or info. Skip an unknown type when the field is optional; when it is required, ask the person to finish on the web"`
	Label    string                     `json:"label"`
	Help     string                     `json:"help,omitempty"`
	Required bool                       `json:"required"`
	Default  any                        `json:"default,omitempty" doc:"A string for select and text, a list of strings for multiselect, true or false for toggle"`
	Options  []RequestSystemFieldOption `json:"options,omitempty"`
	Reloads  bool                       `json:"reloads,omitempty" doc:"Ask for the form again, with the current values, when this changes"`
}

type RequestSystemForm struct {
	Title       string               `json:"title"`
	SubmitLabel string               `json:"submit_label"`
	Fields      []RequestSystemField `json:"fields"`
}

type RequestSystemActionBody struct {
	CatalogSeasonID string            `json:"catalog_season_id,omitempty" doc:"Season item ID supplied by getCatalogItemRequestState. Send it unchanged with the offered title and season. A changed mapping returns 409. Omit for discovery requests."`
	SubmissionID    string            `json:"submission_id,omitempty" minLength:"8" maxLength:"64" doc:"A client-generated id, such as a UUID, for this attempt. Required unless preview is set. Repeating an attempt with the same id answers with its first result; use a new one after changing anything"`
	ActionID        string            `json:"action_id" minLength:"1" maxLength:"64" doc:"The id of an action the record offers, or create" example:"create"`
	Kind            string            `json:"kind" enum:"create,approve,decline,cancel,retry,other"`
	MediaType       string            `json:"media_type,omitempty" pattern:"^[a-z0-9._-]{1,64}$" doc:"For create"`
	TMDBID          int               `json:"tmdb_id,omitempty" minimum:"1" doc:"For create of a movie or series"`
	ExternalIDs     map[string]string `json:"external_ids,omitempty" doc:"For create of any other type, the IDs searchRequestSystemTitles gave"`
	Seasons         []int             `json:"seasons,omitempty" maxItems:"200" doc:"For create: only these seasons. Leave it out for the whole series, or when the form asks"`
	RecordID        ID                `json:"record_id,omitempty" doc:"For every other kind"`
	RecordRevision  int64             `json:"record_revision,omitempty" minimum:"0" doc:"The revision that was on screen"`
	Values          map[string]any    `json:"values,omitempty" doc:"Form values by field id"`
	Preview         bool              `json:"preview,omitempty" doc:"Only return the form. Nothing changes"`
	Interactive     *bool             `json:"interactive,omitempty" doc:"False when the client cannot show a form: the request system then uses its defaults or refuses. True when left out"`
	Vocabulary      int               `json:"vocabulary,omitempty" minimum:"1" doc:"Newest form vocabulary the client draws; 1 when left out"`
}

type RequestSystemActionInput struct {
	Language string `header:"Accept-Language" doc:"Language for the plugin's own texts"`
	Body     RequestSystemActionBody
}

type RequestSystemActionResult struct {
	Result      string             `json:"result" doc:"form: show it and send the values. done. invalid: field_errors says which values. refused: message says why. stale: read the record again"`
	Form        *RequestSystemForm `json:"form,omitempty"`
	RecordIDs   []ID               `json:"record_ids,omitempty"`
	RecordID    ID                 `json:"record_id,omitempty"`
	Code        string             `json:"code,omitempty"`
	Message     string             `json:"message,omitempty"`
	FieldErrors map[string]string  `json:"field_errors,omitempty"`
}

type RequestSystemActionOutput struct{ Body RequestSystemActionResult }

func (reg *Registry) requestSystemViewer(ctx context.Context) (RequestSystemService, portal.Viewer, *Problem) {
	if reg.deps.RequestSystem == nil {
		return nil, portal.Viewer{}, unavailable("request_system")
	}
	if _, _, p := viewerIdentity(ctx); p != nil {
		return nil, portal.Viewer{}, p
	}
	viewer, p := lifecycleViewer(ctx)
	if p != nil {
		return nil, portal.Viewer{}, p
	}
	return reg.deps.RequestSystem, portal.Viewer{Viewer: viewer, Vocabulary: requestSystemVocabulary}, nil
}

func requestSystemProblem(err error) error {
	if p, ok := errors.AsType[*Problem](err); ok {
		return p
	}
	if invalid, ok := errors.AsType[*portal.InvalidError](err); ok {
		p := NewProblem(TypeValidationFailed, "The request did not pass validation; see errors.")
		var errs []ProblemError
		for field, detail := range invalid.Fields {
			errs = append(errs, ProblemError{Location: "body.values." + field, Code: codeInvalid, Detail: detail})
		}
		slices.SortFunc(errs, func(a, b ProblemError) int { return strings.Compare(a.Location, b.Location) })
		return p.WithErrors(errs...)
	}
	switch {
	case errors.Is(err, portal.ErrInactive):
		return CapabilityProblem(StateDisabled, "request_system")
	case errors.Is(err, portal.ErrNotReady):
		return CapabilityProblem(StateNotConfigured, "request_system")
	case errors.Is(err, portal.ErrNotFound), errors.Is(err, requestsystem.ErrRecordNotFound):
		return NewProblem(TypeNotFound, "The request was not found.")
	case errors.Is(err, portal.ErrForbidden), errors.Is(err, requestsystem.ErrPersonNotFound):
		return NewProblem(TypePermissionDenied, "Request access denied.")
	case errors.Is(err, portal.ErrUnsupported):
		return validationProblem("body.media_type", codeInvalid, "This kind of title cannot be requested here.")
	case errors.Is(err, requestsystem.ErrKeyReused):
		return NewProblem(TypeConflict, "That submission_id was already used for a different action.")
	case errors.Is(err, requestsystem.ErrActionRunning):
		return NewProblem(TypeConflict, "The same action is still running.").WithRetryAfter(2)
	case errors.Is(err, requestsystem.ErrPluginFailed), errors.Is(err, portal.ErrUnavailable):
		return NewProblem(TypeDependencyUnavailable, "The request system did not answer. Try again.").WithRetryAfter(5)
	case errors.Is(err, mediarequests.ErrTitleUnavailable):
		return NewProblem(TypeDependencyUnavailable, "The title's details are unavailable. Try again.").WithRetryAfter(5)
	}
	return requestProblem(err)
}

func requestSystemOp(method, path, id, summary string) Operation {
	o := Operation{Operation: humaOp(method, Prefix+path, id, requestsTag, summary), Class: ClassProfileScoped, ServiceBacked: true, Origins: grantedRequests}
	o.Errors = []int{http.StatusConflict}
	return o
}

func registerRequestSystem(reg *Registry) {
	Register(reg, requestSystemOp(http.MethodGet, "/request-system/status", opGetRequestSystemStatus,
		"Get whether a plugin runs requests here, and what the viewer may do with it."), reg.getRequestSystemStatus)

	titles := requestSystemOp(http.MethodPost, "/request-system/titles", opQueryRequestSystemTitles,
		"Get the requests of up to 100 titles, in the order given. Changes nothing; it reads the server's own data, never the plugin.")
	titles.RetrySafety = RetrySafetyNaturalIdempotent
	Register(reg, titles, reg.queryRequestSystemTitles)

	cursors := NewCursors(reg.deps.CursorSecret)
	search := requestSystemOp(http.MethodGet, "/request-system/search", opSearchRequestSystem,
		"Search for titles that are neither movies nor series.")
	search.Description = "The request system answers, from its own source. Titles above the viewer's rating limit, or without a rating when they have one, are left out, so a page can be short or empty and still have a next one."
	Register(reg, search, func(ctx context.Context, in *RequestSystemSearchInput) (*RequestSystemSearchOutput, error) {
		return reg.searchRequestSystem(ctx, cursors, in)
	})
	Register(reg, requestSystemOp(http.MethodGet, "/request-system/requests", opListRequestSystemRecords, "List requests, newest first."),
		func(ctx context.Context, in *RequestSystemRecordListInput) (*RequestSystemRecordListOutput, error) {
			return reg.listRequestSystemRecords(ctx, cursors, in)
		})

	get := requestSystemOp(http.MethodGet, "/request-system/requests/{id}", opGetRequestSystemRecord, "Get one request.")
	get.Errors = append(get.Errors, http.StatusNotFound)
	Register(reg, get, reg.getRequestSystemRecord)

	act := requestSystemOp(http.MethodPost, "/request-system/actions", opPerformRequestAction,
		"Request a title, or act on a request. Send preview first for an action that needs input, then the form's values. Retry-safe through submission_id.")
	act.Errors = append(act.Errors, http.StatusNotFound)
	act.RetrySafety = RetrySafetyUniqueConstraint
	act.DemoRestricted = true
	act.MaxBodyBytes = 65536
	Register(reg, act, reg.performRequestAction)
}

func (reg *Registry) getRequestSystemStatus(ctx context.Context, _ *CapabilityInput) (*RequestSystemStatusOutput, error) {
	out := RequestSystemStatus{Capability: Capability{State: StateNotConfigured}, Vocabulary: requestSystemVocabulary, MediaTypes: []string{}, MediaTypeNames: map[string]string{}, Approves: []string{}}
	if reg.deps.RequestSystem == nil {
		return &RequestSystemStatusOutput{Body: out}, nil
	}
	svc, viewer, p := reg.requestSystemViewer(ctx)
	if p != nil {
		return nil, p
	}
	status, err := svc.Status(ctx, viewer)
	if errors.Is(err, portal.ErrInactive) {
		return &RequestSystemStatusOutput{Body: out}, nil
	}
	if err != nil {
		return nil, requestSystemProblem(err)
	}
	out.Capability = Capability{State: enabledCapabilityState(true), Allowed: &status.Allowed}
	out.Active, out.Name, out.Ready = true, status.System.Name, status.System.Ready
	out.PluginID, out.CapabilityID, out.Waiting = status.System.Owner.PluginID, status.System.Owner.CapabilityID, status.Waiting
	maps.Copy(out.MediaTypeNames, status.System.MediaTypeNames)
	out.MediaTypes, out.Approves = NonNil(status.System.MediaTypes), NonNil(status.Approves)
	return &RequestSystemStatusOutput{Body: out}, nil
}

func (reg *Registry) queryRequestSystemTitles(ctx context.Context, in *RequestSystemTitlesInput) (*RequestSystemTitlesOutput, error) {
	svc, viewer, p := reg.requestSystemViewer(ctx)
	if p != nil {
		return nil, p
	}
	refs := make([]*pluginv1.RequestTitle, len(in.Body.Titles))
	for i, title := range in.Body.Titles {
		if refs[i], p = title.title("body.titles[" + strconv.Itoa(i) + "]"); p != nil {
			return nil, p
		}
	}
	found, err := svc.Titles(ctx, viewer, refs)
	if err != nil {
		return nil, requestSystemProblem(err)
	}
	items := make([]RequestSystemTitle, len(found))
	for i, title := range found {
		items[i] = RequestSystemTitle{in.Body.Titles[i], requestSystemStateOf(title)}
	}
	return &RequestSystemTitlesOutput{Body: NewCollection(items)}, nil
}

func requestSystemStateOf(title portal.Title) RequestSystemTitleState {
	out := RequestSystemTitleState{Requestable: title.Requestable, Following: title.Following, Records: []RequestSystemRecord{}}
	for _, record := range title.Records {
		out.Records = append(out.Records, requestSystemRecordOf(record))
	}
	return out
}

// requestSystemRefOf is how a client names the title.
func requestSystemRefOf(title *pluginv1.RequestTitle) RequestSystemTitleRef {
	out := RequestSystemTitleRef{MediaType: title.GetMediaType()}
	if requestsystem.LooksUp(out.MediaType) {
		out.TMDBID, _ = strconv.Atoi(title.GetExternalIds()["tmdb"])
	} else {
		out.ExternalIDs = title.GetExternalIds()
	}
	return out
}

func (reg *Registry) searchRequestSystem(ctx context.Context, cursors *Cursors, in *RequestSystemSearchInput) (*RequestSystemSearchOutput, error) {
	svc, viewer, p := reg.requestSystemViewer(ctx)
	if p != nil {
		return nil, p
	}
	viewer.Locale = firstLanguage(in.Language)
	scope := CursorScope{
		OperationID: opSearchRequestSystem, Security: strconv.Itoa(viewer.UserID) + "/" + viewer.ProfileID, Filter: in.MediaType + "/" + in.Query,
		Sort: requestSystemSearchSort, Tiebreaker: requestSystemSearchSort,
	}
	var page string
	if in.Cursor != "" {
		if p := cursors.Decode(scope, in.Cursor, &page); p != nil {
			return nil, p
		}
	}
	found, next, err := svc.Search(ctx, viewer, in.MediaType, in.Query, page)
	if errors.Is(err, portal.ErrUnsupported) {
		return nil, validationProblem("query.media_type", codeInvalid, "This kind of title cannot be searched here.")
	}
	if err != nil {
		return nil, requestSystemProblem(err)
	}
	items := make([]RequestSystemMatch, len(found))
	for i, match := range found {
		title := match.GetTitle()
		items[i] = RequestSystemMatch{
			RequestSystemTitleRef: requestSystemRefOf(title), Title: title.GetName(), Creator: title.GetCreator(), Year: int(title.GetYear()),
			Description: match.GetDescription(), ImageURL: match.GetImageUrl(), RequestSystemTitleState: requestSystemStateOf(match.Title),
		}
	}
	out := NewCollection(items)
	out.Page = &PageInfo{}
	if next != "" {
		cursor, err := cursors.Encode(scope, next)
		if err != nil {
			return nil, serviceProblem(err)
		}
		out.Page = &PageInfo{NextCursor: cursor, HasMore: true}
	}
	return &RequestSystemSearchOutput{Body: out}, nil
}

type requestSystemCursor struct {
	CreatedAt time.Time `json:"c"`
	ID        string    `json:"i"`
}

func (reg *Registry) listRequestSystemRecords(ctx context.Context, cursors *Cursors, in *RequestSystemRecordListInput) (*RequestSystemRecordListOutput, error) {
	svc, viewer, p := reg.requestSystemViewer(ctx)
	if p != nil {
		return nil, p
	}
	scope := CursorScope{
		OperationID: opListRequestSystemRecords, Security: strconv.Itoa(viewer.UserID) + "/" + viewer.ProfileID, Filter: in.View,
		Sort: requestSystemSort, Tiebreaker: requestSystemTiebreaker,
	}
	var after *requestsystem.Cursor
	if in.Cursor != "" {
		var position requestSystemCursor
		if p := cursors.Decode(scope, in.Cursor, &position); p != nil {
			return nil, p
		}
		after = &requestsystem.Cursor{CreatedAt: position.CreatedAt, ID: position.ID}
	}
	records, next, err := svc.List(ctx, viewer, portal.View(in.View), after, in.Limit)
	if err != nil {
		return nil, requestSystemProblem(err)
	}
	items := make([]RequestSystemRecord, len(records))
	for i, record := range records {
		items[i] = requestSystemRecordOf(record)
	}
	out := NewCollection(items)
	out.Page = &PageInfo{}
	if next != nil {
		cursor, err := cursors.Encode(scope, requestSystemCursor{CreatedAt: next.CreatedAt, ID: next.ID})
		if err != nil {
			return nil, serviceProblem(err)
		}
		out.Page = &PageInfo{NextCursor: cursor, HasMore: true}
	}
	return &RequestSystemRecordListOutput{Body: out}, nil
}

func (reg *Registry) getRequestSystemRecord(ctx context.Context, in *RequestSystemRecordInput) (*RequestSystemRecordOutput, error) {
	svc, viewer, p := reg.requestSystemViewer(ctx)
	if p != nil {
		return nil, p
	}
	record, err := svc.Get(ctx, viewer, string(in.ID))
	if err != nil {
		return nil, requestSystemProblem(err)
	}
	return &RequestSystemRecordOutput{Body: requestSystemRecordOf(record)}, nil
}

var requestActionKinds = map[string]pluginv1.RequestActionKind{
	requestActionCreate: pluginv1.RequestActionKind_REQUEST_ACTION_KIND_CREATE,
	"approve":           pluginv1.RequestActionKind_REQUEST_ACTION_KIND_APPROVE,
	"decline":           pluginv1.RequestActionKind_REQUEST_ACTION_KIND_DECLINE,
	"cancel":            pluginv1.RequestActionKind_REQUEST_ACTION_KIND_CANCEL,
	"retry":             pluginv1.RequestActionKind_REQUEST_ACTION_KIND_RETRY,
	"other":             pluginv1.RequestActionKind_REQUEST_ACTION_KIND_OTHER,
}

func (reg *Registry) performRequestAction(ctx context.Context, in *RequestSystemActionInput) (*RequestSystemActionOutput, error) {
	svc, viewer, p := reg.requestSystemViewer(ctx)
	if p != nil {
		return nil, p
	}
	body := in.Body
	switch {
	case body.SubmissionID == "" && !body.Preview:
		return nil, validationProblem("body.submission_id", "required", "Send a submission_id unless preview is set.")
	case body.Kind == requestActionCreate && body.MediaType == "":
		return nil, validationProblem("body.media_type", "required", "A create names a title.")
	case body.Kind != requestActionCreate && body.RecordID == "":
		return nil, validationProblem("body.record_id", "required", "Name the request.")
	}
	action := portal.Action{
		SubmissionID: body.SubmissionID, ID: body.ActionID, Kind: requestActionKinds[body.Kind], MediaType: body.MediaType, TMDBID: body.TMDBID, ExternalIDs: body.ExternalIDs,
		RecordID: string(body.RecordID), RecordRevision: body.RecordRevision, Preview: body.Preview,
		Interactive: body.Interactive == nil || *body.Interactive, Origin: "direct",
	}
	if body.Kind == requestActionCreate {
		ref := RequestSystemTitleRef{MediaType: body.MediaType, TMDBID: body.TMDBID, ExternalIDs: body.ExternalIDs}
		if _, p := ref.title("body"); p != nil {
			return nil, p
		}
		if body.CatalogSeasonID != "" {
			action.CheckSeason = func(ctx context.Context) error {
				return reg.checkRequestedSeason(ctx, body.CatalogSeasonID, body.MediaType, body.TMDBID, body.Seasons)
			}
		}
	}
	for _, season := range body.Seasons {
		if season < 0 || season > 100_000 {
			return nil, validationProblem("body.seasons", codeInvalid, "Not a season number.")
		}
		action.Seasons = append(action.Seasons, int32(season))
	}
	if len(body.Values) > 0 {
		values, err := structpb.NewStruct(body.Values)
		if err != nil {
			return nil, validationProblem("body.values", codeInvalid, "A value is not one a form field can have.")
		}
		action.Values = values
	}
	viewer.Locale = firstLanguage(in.Language)
	if body.Vocabulary > 0 {
		viewer.Vocabulary = uint32(min(body.Vocabulary, requestSystemVocabulary))
	}
	response, err := svc.Act(ctx, viewer, action)
	if err != nil {
		return nil, requestSystemProblem(err)
	}
	return &RequestSystemActionOutput{Body: requestActionResultOf(response)}, nil
}

// firstLanguage is the client's preferred language tag, for a plugin that has
// texts in several.
func firstLanguage(header string) string {
	tag, _, _ := strings.Cut(header, ",")
	tag, _, _ = strings.Cut(tag, ";")
	if tag = strings.TrimSpace(tag); len(tag) > 35 || tag == "*" {
		return ""
	}
	return tag
}

func requestSystemFormOf(form *pluginv1.RequestForm) RequestSystemForm {
	out := RequestSystemForm{Title: form.GetTitle(), SubmitLabel: form.GetSubmitLabel(), Fields: []RequestSystemField{}}
	for _, field := range form.GetFields() {
		f := RequestSystemField{
			ID: field.GetId(), Type: field.GetType(), Label: field.GetLabel(), Help: field.GetHelp(), Required: field.GetRequired(), Reloads: field.GetReloads(),
		}
		if field.GetDefaultValue() != nil {
			f.Default = field.GetDefaultValue().AsInterface()
		}
		for _, option := range field.GetOptions() {
			f.Options = append(f.Options, RequestSystemFieldOption{Value: option.GetValue(), Label: option.GetLabel(), DisabledReason: option.GetDisabledReason()})
		}
		out.Fields = append(out.Fields, f)
	}
	return out
}

func requestActionResultOf(response *pluginv1.RequestActionResponse) RequestSystemActionResult {
	switch {
	case response.GetForm() != nil:
		form := requestSystemFormOf(response.GetForm())
		return RequestSystemActionResult{Result: "form", Form: &form}
	case response.GetInvalid() != nil:
		return RequestSystemActionResult{Result: "invalid", FieldErrors: response.GetInvalid().GetFieldErrors()}
	case response.GetRefused() != nil:
		return RequestSystemActionResult{Result: "refused", Code: response.GetRefused().GetCode(), Message: response.GetRefused().GetMessage()}
	case response.GetStale() != nil:
		return RequestSystemActionResult{Result: "stale", RecordID: ID(response.GetStale().GetRecordId())}
	}
	out := RequestSystemActionResult{Result: "done", Message: response.GetDone().GetMessage()}
	for _, id := range response.GetDone().GetRecordIds() {
		out.RecordIDs = append(out.RecordIDs, ID(id))
	}
	return out
}

// requestWord turns a contract enum into the word clients see.
func requestWord(value, prefix string) string {
	word := strings.ToLower(strings.TrimPrefix(value, prefix))
	if word == "unspecified" {
		return ""
	}
	return word
}

func requestSystemRecordOf(record *portal.Record) RequestSystemRecord {
	const phases = "REQUEST_PHASE_"
	out := RequestSystemRecord{
		ID: ID(record.GetId()), Revision: record.GetRevision(), RequestSystemTitleRef: requestSystemRefOf(record.GetTitle()),
		Title: record.GetTitle().GetName(), Creator: record.GetTitle().GetCreator(), Year: int(record.GetTitle().GetYear()), Phase: requestWord(record.GetPhase().String(), phases),
		Label: record.GetLabel(), Detail: record.GetDetail(), Reason: record.GetReason(),
		Approval: requestWord(record.GetApproval().String(), "REQUEST_APPROVAL_"), Mine: record.Mine, Requester: record.Requester, PosterPath: record.PosterPath, ImageURL: record.ImageURL,
	}
	for _, season := range record.GetSeasons() {
		out.Seasons = append(out.Seasons, int(season))
	}
	for _, part := range record.GetParts() {
		out.Parts = append(out.Parts, RequestSystemPart{
			Label: part.GetLabel(), Phase: requestWord(part.GetPhase().String(), phases), Detail: part.GetDetail(), Done: part.GetDone(), Total: part.GetTotal(),
		})
	}
	for _, action := range record.GetActions() {
		out.Actions = append(out.Actions, RequestSystemAction{
			ID: action.GetId(), Kind: requestWord(action.GetKind().String(), "REQUEST_ACTION_KIND_"), Label: action.GetLabel(),
			Style: action.GetStyle(), ConfirmText: action.GetConfirmText(), NeedsInput: action.GetNeedsInput(),
		})
	}
	if record.GetCreatedAt() != nil {
		created, updated := NewInstant(record.GetCreatedAt().AsTime()), NewInstant(record.GetUpdatedAt().AsTime())
		out.CreatedAt, out.UpdatedAt = &created, &updated
	}
	return out
}
