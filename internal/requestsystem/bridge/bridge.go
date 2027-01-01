// Package bridge keeps the /requests operations working while a plugin runs
// requests. Clients that predate request systems see the plugin's requests in
// the states they know, next to those the built-in system still finishes.
// While no plugin is active it adds nothing.
package bridge

import (
	"cmp"
	"context"
	"errors"
	"log/slog"
	"slices"
	"strconv"

	"github.com/google/uuid"

	pluginv1 "github.com/Silo-Server/silo-plugin-sdk/pkg/pluginproto/silo/plugin/v1"
	contract "github.com/Silo-Server/silo-plugin-sdk/pkg/pluginsdk/requestsystem"

	"github.com/Silo-Server/silo-server/internal/logredact"
	mediarequests "github.com/Silo-Server/silo-server/internal/requests"
	"github.com/Silo-Server/silo-server/internal/requestsystem"
	"github.com/Silo-Server/silo-server/internal/requestsystem/portal"
)

const (
	kindCreate = pluginv1.RequestActionKind_REQUEST_ACTION_KIND_CREATE
	kindCancel = pluginv1.RequestActionKind_REQUEST_ACTION_KIND_CANCEL

	phaseDone    = pluginv1.RequestPhase_REQUEST_PHASE_DONE
	phaseEnded   = pluginv1.RequestPhase_REQUEST_PHASE_ENDED
	phaseRemoved = pluginv1.RequestPhase_REQUEST_PHASE_REMOVED
)

// needsChoices answers an older client for a title whose request cannot be
// made without a form.
const needsChoices = "This title needs a choice this app can't show. Request it on the web."

// System is the slice of *portal.Service the bridge uses.
type System interface {
	Active(ctx context.Context) (*portal.System, error)
	Titles(ctx context.Context, viewer portal.Viewer, titles []*pluginv1.RequestTitle) ([]portal.Title, error)
	List(ctx context.Context, viewer portal.Viewer, view portal.View, after *requestsystem.Cursor, limit int) ([]*portal.Record, *requestsystem.Cursor, error)
	Get(ctx context.Context, viewer portal.Viewer, id string) (*portal.Record, error)
	Act(ctx context.Context, viewer portal.Viewer, action portal.Action) (*pluginv1.RequestActionResponse, error)
	Delivered(ctx context.Context, person *requestsystem.Person, limit int) ([]*pluginv1.RequestRecord, error)
}

// Browsing is where the built-in system shows titles to ask for.
type Browsing interface {
	Search(ctx context.Context, viewer mediarequests.Viewer, query string, mediaType mediarequests.MediaType, page int) (*mediarequests.MediaPage, error)
	DiscoverRows(ctx context.Context, viewer mediarequests.Viewer) (*mediarequests.DiscoverLayoutPage, error)
	DiscoverRow(ctx context.Context, viewer mediarequests.Viewer, rowID string, page int) (*mediarequests.DiscoverySection, error)
	BrowseStudio(ctx context.Context, viewer mediarequests.Viewer, slug, sort string, page int) (*mediarequests.DiscoverBrowseResponse, error)
	BrowseNetwork(ctx context.Context, viewer mediarequests.Viewer, slug, sort string, page int) (*mediarequests.DiscoverBrowseResponse, error)
	BrowseGenre(ctx context.Context, viewer mediarequests.Viewer, slug string, mediaType mediarequests.MediaType, sort string, page int) (*mediarequests.DiscoverBrowseResponse, error)
	GetDetail(ctx context.Context, viewer mediarequests.Viewer, mediaType mediarequests.MediaType, tmdbID int) (*mediarequests.MediaDetail, error)
}

// BuiltIn is what the bridge calls on the built-in system.
// *requests.Service implements it.
type BuiltIn interface {
	Browsing
	CreateRequest(ctx context.Context, viewer mediarequests.Viewer, input mediarequests.CreateRequestInput) (*mediarequests.Request, error)
	ListMine(ctx context.Context, viewer mediarequests.Viewer, filter mediarequests.ListFilter) ([]*mediarequests.Request, error)
	GetRequest(ctx context.Context, viewer mediarequests.Viewer, id string) (*mediarequests.Request, error)
	Cancel(ctx context.Context, viewer mediarequests.Viewer, id, reason string) (*mediarequests.Request, error)
	RemoveFailed(ctx context.Context, viewer mediarequests.Viewer, id string) error
	GetFeatureStatus(ctx context.Context, viewer mediarequests.Viewer) (mediarequests.FeatureStatus, error)
	Follow(ctx context.Context, viewer mediarequests.Viewer, target mediarequests.FollowTarget) (mediarequests.RequestState, error)
	SeasonRequestState(ctx context.Context, viewer mediarequests.Viewer, title mediarequests.SeasonRequestTitle) (mediarequests.SeasonRequestState, error)
	WatchlistRequestsEnabled(ctx context.Context, viewer mediarequests.Viewer) (bool, error)
	RequestFromWatchlist(ctx context.Context, viewer mediarequests.Viewer, title mediarequests.WatchlistTitle) (mediarequests.RequestState, error)
	RequestQueuedWatchlistTitles(ctx context.Context, viewer mediarequests.Viewer, titles []mediarequests.WatchlistTitle) error
	WithdrawWatchlistRequest(ctx context.Context, viewer mediarequests.Viewer, mediaType mediarequests.MediaType, tmdbID int) error
	WatchlistRequestStates(ctx context.Context, viewer mediarequests.Viewer, titles []mediarequests.WatchlistTitle) (map[mediarequests.WatchlistKey]mediarequests.RequestState, error)
	AvailableRequestedContentIDs(ctx context.Context, userID int, profileID string) ([]string, error)
	AttachLibrary(ctx context.Context, reqs ...*mediarequests.Request) error
	RequestsEnabled(ctx context.Context) (bool, error)
	RequestedBefore(ctx context.Context, viewer mediarequests.Viewer, titles []mediarequests.WatchlistTitle) (map[mediarequests.WatchlistKey]bool, error)
}

// Records is what Silo keeps about the requests of plugins.
type Records interface {
	// WatchlistRemoved tells every plugin with an open request of the person
	// that the title left their watchlist, once that plugin runs.
	WatchlistRemoved(ctx context.Context, person requestsystem.Person, title *pluginv1.RequestTitle) error
	// KeepWatchlisted takes that back, as far as plugins have not dealt with it,
	// and reports whether it had to wait for one that was at it.
	KeepWatchlisted(ctx context.Context, person requestsystem.Person, title *pluginv1.RequestTitle) (waited bool, err error)
	// RequestsUsed counts the requests an account made of the plugin in the
	// last days, as its limit does.
	RequestsUsed(ctx context.Context, owner requestsystem.Owner, accountID, days int) (int, error)
	// AskedFor returns which of these title keys the person ever requested
	// from any plugin.
	AskedFor(ctx context.Context, person requestsystem.Person, keys []string) (map[string]bool, error)
}

// Service is the built-in request service with the active plugin's requests
// in it. What it does not override goes to the built-in service.
type Service struct {
	*mediarequests.Service
	builtIn BuiltIn
	system  System
	records Records
}

// New wraps the built-in service, which then counts the requests of whichever
// system takes them, and leaves its limits to that system.
func New(builtIn *mediarequests.Service, system System, records Records) *Service {
	s := &Service{Service: builtIn, builtIn: builtIn, system: system, records: records}
	builtIn.SetUsageElsewhere(s.used)
	builtIn.SetSeasonsElsewhere(func(ctx context.Context) (bool, bool, error) {
		active, err := system.Active(ctx)
		if err != nil || active == nil {
			return false, false, err
		}
		return active.Ready && slices.Contains(active.MediaTypes, string(mediarequests.MediaTypeSeries)), true, nil
	})
	return s
}

func viewerOf(viewer mediarequests.Viewer) portal.Viewer {
	return portal.Viewer{Viewer: viewer, Vocabulary: 1}
}

func personOf(viewer mediarequests.Viewer) requestsystem.Person {
	return requestsystem.Person{AccountID: viewer.UserID, ProfileID: viewer.ProfileID}
}

func titleRef(mediaType mediarequests.MediaType, tmdbID int) *pluginv1.RequestTitle {
	return &pluginv1.RequestTitle{MediaType: string(mediaType), ExternalIds: map[string]string{"tmdb": strconv.Itoa(tmdbID)}}
}

// isRecord tells the plugin's requests from the built-in system's, whose IDs
// are numbers.
func isRecord(id string) bool { return uuid.Validate(id) == nil }

func isOpen(record *pluginv1.RequestRecord) bool {
	return record.GetPhase() != phaseDone && record.GetPhase() != phaseEnded && record.GetPhase() != phaseRemoved
}

// statusOf puts a record in the terms of the built-in system. ok is false for
// one those terms cannot tell: a title delivered and deleted since would read
// as still on its way.
func statusOf(record *pluginv1.RequestRecord) (status mediarequests.Status, outcome mediarequests.Outcome, ok bool) {
	pending := record.GetApproval() == pluginv1.RequestApproval_REQUEST_APPROVAL_PENDING
	switch record.GetPhase() {
	case phaseRemoved:
		return "", "", false
	case phaseDone:
		return mediarequests.StatusCompleted, mediarequests.OutcomeActive, true
	case phaseEnded:
		if record.GetApproval() == pluginv1.RequestApproval_REQUEST_APPROVAL_DECLINED {
			return mediarequests.StatusPending, mediarequests.OutcomeDeclined, true
		}
		return mediarequests.StatusApproved, mediarequests.OutcomeCancelled, true
	case pluginv1.RequestPhase_REQUEST_PHASE_WAITING:
		if pending {
			return mediarequests.StatusPending, mediarequests.OutcomeActive, true
		}
		return mediarequests.StatusApproved, mediarequests.OutcomeActive, true
	}
	if pending {
		return mediarequests.StatusPending, mediarequests.OutcomeActive, true
	}
	return mediarequests.StatusQueued, mediarequests.OutcomeActive, true
}

// requestOf returns the record as an older client reads it, or nil for one it
// has no words for.
func requestOf(record *portal.Record) *mediarequests.Request {
	status, outcome, ok := statusOf(record.RequestRecord)
	if !ok {
		return nil
	}
	ids := record.GetTitle().GetExternalIds()
	tmdb, _ := strconv.Atoi(ids["tmdb"])
	if tmdb <= 0 || !requestsystem.LooksUp(record.GetTitle().GetMediaType()) { // all such a client knows
		return nil
	}
	account, _ := strconv.Atoi(record.GetAccountId())
	out := &mediarequests.Request{
		ID: record.GetId(), Provider: "tmdb", MediaType: mediarequests.MediaType(record.GetTitle().GetMediaType()), TMDBID: tmdb, IMDbID: ids["imdb"],
		Title: record.GetTitle().GetName(), PosterPath: record.PosterPath, Status: status, Outcome: outcome, OutcomeReason: record.GetReason(),
		RequestedByUserID: account, RequestedByProfileID: record.GetProfileId(), Source: mediarequests.SourceDirect,
		CreatedAt: record.GetCreatedAt().AsTime(), UpdatedAt: record.GetUpdatedAt().AsTime(),
	}
	if tvdb, err := strconv.Atoi(ids["tvdb"]); err == nil {
		out.TVDBID = &tvdb
	}
	if year := int(record.GetTitle().GetYear()); year > 0 {
		out.Year = &year
	}
	for _, season := range record.GetSeasons() {
		out.Seasons = append(out.Seasons, int(season))
	}
	return out
}

// answer turns the portal's errors into the ones older clients are told about.
func answer(err error) error {
	switch {
	case errors.Is(err, portal.ErrForbidden), errors.Is(err, requestsystem.ErrPersonNotFound):
		return mediarequests.ErrForbidden
	case errors.Is(err, portal.ErrNotFound), errors.Is(err, requestsystem.ErrRecordNotFound), errors.Is(err, portal.ErrInactive):
		// A plugin's requests are out of reach while it is not active.
		return mediarequests.ErrNotFound
	case errors.Is(err, portal.ErrUnsupported):
		return &mediarequests.InvalidStateError{Detail: "This kind of title can't be requested on this server."}
	case errors.Is(err, portal.ErrNotReady), errors.Is(err, portal.ErrUnavailable), errors.Is(err, requestsystem.ErrPluginFailed),
		errors.Is(err, requestsystem.ErrActionRunning), errors.Is(err, mediarequests.ErrTitleUnavailable):
		return &mediarequests.IntegrationUnreachableError{Detail: "The request system isn't available right now. Try again later.", Err: err}
	}
	return err
}

// perform runs an action for a client that cannot show a form.
func (s *Service) perform(ctx context.Context, viewer mediarequests.Viewer, action portal.Action) (string, error) {
	action.SubmissionID, action.Interactive = uuid.NewString(), false
	response, err := s.system.Act(ctx, viewerOf(viewer), action)
	if err != nil {
		return "", answer(err)
	}
	if ids := response.GetDone().GetRecordIds(); len(ids) > 0 {
		return ids[0], nil
	}
	switch refused := response.GetRefused(); {
	case response.GetDone() != nil:
		return action.RecordID, nil
	case refused.GetCode() == contract.RefusedRequested:
		return "", mediarequests.ErrAlreadyRequested
	case refused.GetCode() == contract.RefusedAvailable:
		return "", mediarequests.ErrAlreadyAvailable
	case refused != nil:
		return "", &mediarequests.InvalidStateError{Detail: refused.GetMessage()}
	case response.GetStale() != nil:
		return "", mediarequests.ErrInvalidState
	}
	return "", &mediarequests.InvalidStateError{Detail: needsChoices}
}

func (s *Service) read(ctx context.Context, viewer mediarequests.Viewer, id string) (*mediarequests.Request, error) {
	record, err := s.system.Get(ctx, viewerOf(viewer), id)
	if err != nil {
		return nil, answer(err)
	}
	request := requestOf(record)
	if request == nil {
		return nil, mediarequests.ErrNotFound
	}
	return request, s.builtIn.AttachLibrary(ctx, request)
}

// CreateRequest asks the active system for the title with its defaults.
func (s *Service) CreateRequest(ctx context.Context, viewer mediarequests.Viewer, input mediarequests.CreateRequestInput) (*mediarequests.Request, error) {
	active, err := s.system.Active(ctx)
	if err != nil {
		return nil, err
	}
	if active == nil {
		return s.builtIn.CreateRequest(ctx, viewer, input)
	}
	id, err := s.create(ctx, viewer, input.MediaType, input.TMDBID, input.Seasons, string(mediarequests.SourceDirect))
	if err != nil {
		return nil, err
	}
	return s.read(ctx, viewer, id)
}

func (s *Service) create(ctx context.Context, viewer mediarequests.Viewer, mediaType mediarequests.MediaType, tmdbID int, seasons []int, origin string) (string, error) {
	action := portal.Action{ID: "create", Kind: kindCreate, MediaType: string(mediaType), TMDBID: tmdbID, Origin: origin}
	for _, season := range seasons {
		action.Seasons = append(action.Seasons, int32(season)) //nolint:gosec // validated by the API
	}
	return s.perform(ctx, viewer, action)
}

// GetRequest reads a request of either system.
func (s *Service) GetRequest(ctx context.Context, viewer mediarequests.Viewer, id string) (*mediarequests.Request, error) {
	if !isRecord(id) {
		return s.builtIn.GetRequest(ctx, viewer, id)
	}
	return s.read(ctx, viewer, id)
}

// Cancel withdraws a request of either system.
func (s *Service) Cancel(ctx context.Context, viewer mediarequests.Viewer, id, reason string) (*mediarequests.Request, error) {
	if !isRecord(id) {
		return s.builtIn.Cancel(ctx, viewer, id, reason)
	}
	record, err := s.system.Get(ctx, viewerOf(viewer), id)
	if err != nil {
		return nil, answer(err)
	}
	at := slices.IndexFunc(record.GetActions(), func(action *pluginv1.RequestAction) bool { return action.GetKind() == kindCancel })
	if at < 0 {
		return nil, mediarequests.ErrInvalidState
	}
	if _, err := s.perform(ctx, viewer, portal.Action{
		ID: record.GetActions()[at].GetId(), Kind: kindCancel, RecordID: id, RecordRevision: record.GetRevision(),
	}); err != nil {
		return nil, err
	}
	return s.read(ctx, viewer, id)
}

// RemoveFailed deletes a failed request of the built-in system. A plugin's
// request never reads as failed here.
func (s *Service) RemoveFailed(ctx context.Context, viewer mediarequests.Viewer, id string) error {
	if isRecord(id) {
		return mediarequests.ErrInvalidState
	}
	return s.builtIn.RemoveFailed(ctx, viewer, id)
}

// ListMine merges both systems' requests, newest first, unless the filter asks
// for the built-in system's alone.
func (s *Service) ListMine(ctx context.Context, viewer mediarequests.Viewer, filter mediarequests.ListFilter) ([]*mediarequests.Request, error) {
	old, err := s.builtIn.ListMine(ctx, viewer, filter)
	if err != nil || filter.BuiltInOnly {
		return old, err
	}
	active, err := s.system.Active(ctx)
	if err != nil || active == nil {
		return old, err
	}
	limit := filter.Limit
	if limit < 1 || limit > requestsystem.MaxPage {
		limit = requestsystem.MaxPage
	}
	var after *requestsystem.Cursor
	if filter.Before != nil {
		after = &requestsystem.Cursor{CreatedAt: filter.Before.CreatedAt, ID: filter.Before.ID}
	}
	page := limit
	if filter.Status != "" || filter.Outcome != "" || filter.MediaType != "" && filter.MediaType != mediarequests.MediaTypeAll {
		page = requestsystem.MaxPage // most of it may be left out
	}
	var made []*mediarequests.Request
	for {
		records, next, err := s.system.List(ctx, viewerOf(viewer), portal.ViewMine, after, page)
		if err != nil {
			return nil, answer(err)
		}
		for _, record := range records {
			request := requestOf(record)
			if request == nil || filter.Status != "" && request.Status != filter.Status || filter.Outcome != "" && request.Outcome != filter.Outcome ||
				filter.MediaType != "" && filter.MediaType != mediarequests.MediaTypeAll && request.MediaType != filter.MediaType {
				continue
			}
			made = append(made, request)
			if len(made) == limit {
				break
			}
		}
		// Read past filtered records until this page is full. Once every
		// remaining record is older than a full built-in page, none can fit.
		if next == nil || len(made) == limit || len(old) >= limit && next.CreatedAt.Before(old[limit-1].CreatedAt) {
			break
		}
		after, page = next, requestsystem.MaxPage
	}
	if err := s.builtIn.AttachLibrary(ctx, made...); err != nil {
		return nil, err
	}
	all := append(old, made...)
	slices.SortStableFunc(all, func(a, b *mediarequests.Request) int {
		return cmp.Or(b.CreatedAt.Compare(a.CreatedAt), cmp.Compare(b.ID, a.ID))
	})
	return all[:min(len(all), limit)], nil
}

// GetFeatureStatus says what older clients may offer. A plugin has no
// followers and may not take single seasons of a series in the library; the
// title's own state says what can be asked for.
func (s *Service) GetFeatureStatus(ctx context.Context, viewer mediarequests.Viewer) (mediarequests.FeatureStatus, error) {
	status, err := s.builtIn.GetFeatureStatus(ctx, viewer)
	if err != nil {
		return status, err
	}
	active, err := s.system.Active(ctx)
	if err != nil {
		return status, err
	}
	status.FollowUnavailable = active != nil
	return status, nil
}

// used counts what an account used of its limit in the plugin that takes its
// requests now. Each system counts its own.
func (s *Service) used(ctx context.Context, userID, days int) (int, bool, error) {
	active, err := s.system.Active(ctx)
	if err != nil || active == nil {
		return 0, false, err
	}
	used, err := s.records.RequestsUsed(ctx, active.Owner, userID, days)
	return used, true, err
}

// Follow follows a request of the built-in system.
func (s *Service) Follow(ctx context.Context, viewer mediarequests.Viewer, target mediarequests.FollowTarget) (mediarequests.RequestState, error) {
	state, err := s.builtIn.Follow(ctx, viewer, target)
	if !errors.Is(err, mediarequests.ErrNotRequested) {
		return state, err
	}
	if active, activeErr := s.system.Active(ctx); activeErr != nil || active == nil {
		return state, err
	}
	return state, &mediarequests.InvalidStateError{Detail: "This server's request system has no followers."}
}

// title is one title whose state an answer carries.
type title struct {
	mediaType mediarequests.MediaType
	tmdbID    int
	state     *mediarequests.RequestState
	seasons   []mediarequests.RequestSeason // of a title page
}

// overlay fills in what the active system says about the titles the built-in
// system has no open request for.
func (s *Service) overlay(ctx context.Context, viewer mediarequests.Viewer, titles []title) error {
	active, err := s.system.Active(ctx)
	if err != nil || active == nil {
		return err
	}
	titles = slices.DeleteFunc(titles, func(t title) bool { return t.state.Status != "" || t.tmdbID <= 0 })
	for page := range slices.Chunk(titles, requestsystem.MaxTitles) {
		refs := make([]*pluginv1.RequestTitle, len(page))
		for i, t := range page {
			refs[i] = titleRef(t.mediaType, t.tmdbID)
		}
		found, err := s.system.Titles(ctx, viewerOf(viewer), refs)
		if errors.Is(err, portal.ErrInactive) {
			return nil // switched off meanwhile
		}
		if err != nil {
			return answer(err)
		}
		for i, t := range page {
			apply(t, found[i])
		}
	}
	return nil
}

func apply(t title, found portal.Title) {
	open := slices.DeleteFunc(slices.Clone(found.Records), func(record *portal.Record) bool { return !isOpen(record.RequestRecord) })
	if len(open) == 0 {
		switch {
		case !t.state.Requestable:
		case found.Closed:
			// Older clients know no better word for it, and have this one
			// translated. Nobody blocked the viewer.
			t.state.Requestable, t.state.Reason = false, "requests_disabled"
		case !found.Requestable:
			t.state.Requestable, t.state.Reason = false, "blocked"
		case found.LimitReached:
			t.state.Requestable, t.state.Reason = false, "quota_exceeded"
		}
		return
	}
	// One's own request is the one to show and to cancel.
	first := open[0]
	if mine := slices.IndexFunc(open, func(record *portal.Record) bool { return record.Mine }); mine >= 0 {
		first = open[mine]
	}
	status, _, _ := statusOf(first.RequestRecord)
	*t.state = mediarequests.RequestState{
		Status: status, State: (&mediarequests.Request{Status: status, Outcome: mediarequests.OutcomeActive}).State(),
		Reason: "already_requested", RequestID: first.GetId(), RequestedByViewer: first.Mine,
	}
	for i := range t.seasons {
		t.seasons[i].Requested = t.seasons[i].Requested || slices.ContainsFunc(open, func(record *portal.Record) bool {
			return covers(record.RequestRecord, t.seasons[i].Number)
		})
	}
}

func covers(record *pluginv1.RequestRecord, season int) bool {
	return len(record.GetSeasons()) == 0 || slices.Contains(record.GetSeasons(), int32(season)) //nolint:gosec // a season number
}

func titlesOf(results []mediarequests.MediaResult) []title {
	out := make([]title, len(results))
	for i := range results {
		out[i] = title{mediaType: results[i].MediaType, tmdbID: results[i].TMDBID, state: &results[i].Request}
	}
	return out
}

// Search, the Discover rows, browsing and title pages show both systems.

func (s *Service) Search(ctx context.Context, viewer mediarequests.Viewer, query string, mediaType mediarequests.MediaType, page int) (*mediarequests.MediaPage, error) {
	out, err := s.builtIn.Search(ctx, viewer, query, mediaType, page)
	if err != nil || out == nil {
		return out, err
	}
	return out, s.overlay(ctx, viewer, titlesOf(out.Results))
}

func (s *Service) DiscoverRows(ctx context.Context, viewer mediarequests.Viewer) (*mediarequests.DiscoverLayoutPage, error) {
	out, err := s.builtIn.DiscoverRows(ctx, viewer)
	if err != nil || out == nil {
		return out, err
	}
	var titles []title
	for i := range out.Sections {
		titles = append(titles, titlesOf(out.Sections[i].Results)...)
	}
	return out, s.overlay(ctx, viewer, titles)
}

func (s *Service) DiscoverRow(ctx context.Context, viewer mediarequests.Viewer, rowID string, page int) (*mediarequests.DiscoverySection, error) {
	out, err := s.builtIn.DiscoverRow(ctx, viewer, rowID, page)
	if err != nil || out == nil {
		return out, err
	}
	return out, s.overlay(ctx, viewer, titlesOf(out.Results))
}

func (s *Service) browsed(ctx context.Context, viewer mediarequests.Viewer, out *mediarequests.DiscoverBrowseResponse, err error) (*mediarequests.DiscoverBrowseResponse, error) {
	if err != nil || out == nil {
		return out, err
	}
	return out, s.overlay(ctx, viewer, titlesOf(out.Results))
}

func (s *Service) BrowseStudio(ctx context.Context, viewer mediarequests.Viewer, slug, sort string, page int) (*mediarequests.DiscoverBrowseResponse, error) {
	out, err := s.builtIn.BrowseStudio(ctx, viewer, slug, sort, page)
	return s.browsed(ctx, viewer, out, err)
}

func (s *Service) BrowseNetwork(ctx context.Context, viewer mediarequests.Viewer, slug, sort string, page int) (*mediarequests.DiscoverBrowseResponse, error) {
	out, err := s.builtIn.BrowseNetwork(ctx, viewer, slug, sort, page)
	return s.browsed(ctx, viewer, out, err)
}

func (s *Service) BrowseGenre(ctx context.Context, viewer mediarequests.Viewer, slug string, mediaType mediarequests.MediaType, sort string, page int) (*mediarequests.DiscoverBrowseResponse, error) {
	out, err := s.builtIn.BrowseGenre(ctx, viewer, slug, mediaType, sort, page)
	return s.browsed(ctx, viewer, out, err)
}

func (s *Service) GetDetail(ctx context.Context, viewer mediarequests.Viewer, mediaType mediarequests.MediaType, tmdbID int) (*mediarequests.MediaDetail, error) {
	out, err := s.builtIn.GetDetail(ctx, viewer, mediaType, tmdbID)
	if err != nil || out == nil {
		return out, err
	}
	page := title{mediaType: out.MediaType, tmdbID: out.TMDBID, state: &out.Request, seasons: out.Seasons}
	return out, s.overlay(ctx, viewer, append(titlesOf(out.Recommendations), page))
}

// SeasonRequestState answers a season page.
func (s *Service) SeasonRequestState(ctx context.Context, viewer mediarequests.Viewer, season mediarequests.SeasonRequestTitle) (mediarequests.SeasonRequestState, error) {
	state, err := s.builtIn.SeasonRequestState(ctx, viewer, season)
	if err != nil || state.State != mediarequests.SeasonRequestRequestable {
		return state, err
	}
	active, err := s.system.Active(ctx)
	if err != nil || active == nil {
		return state, err
	}
	found, err := s.system.Titles(ctx, viewerOf(viewer), []*pluginv1.RequestTitle{titleRef(mediarequests.MediaTypeSeries, season.TMDBID)})
	if err != nil {
		return mediarequests.SeasonRequestState{State: mediarequests.SeasonRequestNone}, answer(err)
	}
	for _, record := range found[0].Records {
		if isOpen(record.RequestRecord) && covers(record.RequestRecord, season.Season) {
			return mediarequests.SeasonRequestState{State: mediarequests.SeasonRequestRequested, RequestedByViewer: record.Mine, Following: record.Mine, TMDBID: season.TMDBID}, nil
		}
	}
	if !found[0].Requestable || found[0].LimitReached {
		return mediarequests.SeasonRequestState{State: mediarequests.SeasonRequestNone}, nil
	}
	return state, nil
}

// WatchlistRequestStates returns the state of watchlist titles.
func (s *Service) WatchlistRequestStates(ctx context.Context, viewer mediarequests.Viewer, list []mediarequests.WatchlistTitle) (map[mediarequests.WatchlistKey]mediarequests.RequestState, error) {
	out, err := s.builtIn.WatchlistRequestStates(ctx, viewer, list)
	if err != nil {
		return nil, err
	}
	keys := make([]mediarequests.WatchlistKey, 0, len(out))
	titles := make([]title, 0, len(out))
	for key, state := range out {
		keys = append(keys, key)
		titles = append(titles, title{mediaType: key.MediaType, tmdbID: key.TMDBID, state: &state})
	}
	all := slices.Clone(titles)
	if err := s.overlay(ctx, viewer, titles); err != nil {
		return nil, err
	}
	for i, key := range keys {
		out[key] = *all[i].state
	}
	return out, nil
}

// RequestFromWatchlist asks for a title added to a watchlist. A refusal keeps
// the entry and only shows in the state.
func (s *Service) RequestFromWatchlist(ctx context.Context, viewer mediarequests.Viewer, added mediarequests.WatchlistTitle) (mediarequests.RequestState, error) {
	waited, err := s.records.KeepWatchlisted(ctx, personOf(viewer), titleRef(added.MediaType, added.TMDBID))
	if err != nil {
		return mediarequests.RequestState{}, err
	}
	if waited {
		// The plugin may have ended the request. Someone who did not wait for
		// this still has the title on their watchlist, and wants it.
		ctx = context.WithoutCancel(ctx)
	}
	if added.Synced {
		fresh, err := s.neverAsked(ctx, viewer, []mediarequests.WatchlistTitle{added})
		if err != nil {
			return mediarequests.RequestState{}, err
		}
		// Built-in requests can still follow someone else's open request.
		added.FollowOnly = len(fresh) == 0
	}
	active, err := s.system.Active(ctx)
	if err != nil {
		return mediarequests.RequestState{}, err
	}
	if active == nil {
		return s.builtIn.RequestFromWatchlist(ctx, viewer, added)
	}
	enabled, err := s.builtIn.WatchlistRequestsEnabled(ctx, viewer)
	if err != nil {
		return mediarequests.RequestState{}, err
	}
	key := mediarequests.WatchlistKey{MediaType: added.MediaType, TMDBID: added.TMDBID}
	before, err := s.WatchlistRequestStates(ctx, viewer, []mediarequests.WatchlistTitle{added})
	if err != nil {
		return mediarequests.RequestState{}, err
	}
	if !enabled || added.FollowOnly || !before[key].Requestable {
		return before[key], nil
	}
	if _, err := s.create(ctx, viewer, added.MediaType, added.TMDBID, nil, string(mediarequests.SourceWatchlist)); err != nil {
		slog.InfoContext(ctx, "watchlist title was not requested", "component", "requests", "tmdb_id", added.TMDBID, "media_type", added.MediaType, "err", logredact.ErrorText(err))
		return before[key], nil
	}
	after, err := s.WatchlistRequestStates(ctx, viewer, []mediarequests.WatchlistTitle{added})
	return after[key], err
}

// RequestQueuedWatchlistTitles asks for titles a watch provider keeps on the
// watchlist. A title the profile asked for before, of either system, is never
// asked for again, whatever became of it: a decline, a withdrawal or a
// deletion stays, also after another system took over. An exhausted limit
// only stops the titles of that type.
func (s *Service) RequestQueuedWatchlistTitles(ctx context.Context, viewer mediarequests.Viewer, queued []mediarequests.WatchlistTitle) error {
	enabled, err := s.builtIn.WatchlistRequestsEnabled(ctx, viewer)
	if err != nil || !enabled {
		return err
	}
	if queued, err = s.neverAsked(ctx, viewer, queued); err != nil {
		return err
	}
	active, err := s.system.Active(ctx)
	if err != nil {
		return err
	}
	if active == nil {
		return s.builtIn.RequestQueuedWatchlistTitles(ctx, viewer, queued)
	}
	full := map[mediarequests.MediaType]bool{}
	for page := range slices.Chunk(queued, requestsystem.MaxTitles) {
		states, err := s.WatchlistRequestStates(ctx, viewer, page)
		if err != nil {
			return err
		}
		for _, title := range page {
			key := mediarequests.WatchlistKey{MediaType: title.MediaType, TMDBID: title.TMDBID}
			if full[title.MediaType] || !states[key].Requestable {
				continue
			}
			// An earlier title on this page can have taken the last slot.
			state, err := s.RequestFromWatchlist(ctx, viewer, title)
			if err != nil {
				return err
			}
			if state.Reason == "quota_exceeded" {
				full[title.MediaType] = true
			}
		}
	}
	return nil
}

// neverAsked leaves out the titles the profile requested before.
func (s *Service) neverAsked(ctx context.Context, viewer mediarequests.Viewer, queued []mediarequests.WatchlistTitle) ([]mediarequests.WatchlistTitle, error) {
	builtIn, err := s.builtIn.RequestedBefore(ctx, viewer, queued)
	if err != nil {
		return nil, err
	}
	var all []string
	for _, title := range queued {
		all = append(all, keysOf(title)...)
	}
	ofPlugins, err := s.records.AskedFor(ctx, personOf(viewer), all)
	if err != nil {
		return nil, err
	}
	return slices.DeleteFunc(slices.Clone(queued), func(title mediarequests.WatchlistTitle) bool {
		return builtIn[mediarequests.WatchlistKey{MediaType: title.MediaType, TMDBID: title.TMDBID}] ||
			slices.ContainsFunc(keysOf(title), func(key string) bool { return ofPlugins[key] })
	}), nil
}

// keysOf returns the keys a request for the title may have: TMDB can have
// given the title another ID since.
func keysOf(title mediarequests.WatchlistTitle) []string {
	keys := requestsystem.TitleKeys(titleRef(title.MediaType, title.TMDBID))
	for _, id := range title.FormerTMDBIDs {
		keys = append(keys, requestsystem.TitleKeys(titleRef(title.MediaType, id))...)
	}
	return keys
}

// WithdrawWatchlistRequest tells every system a title left the watchlist,
// whichever runs. A plugin decides about its own request: only it knows whether
// anything was ordered yet.
func (s *Service) WithdrawWatchlistRequest(ctx context.Context, viewer mediarequests.Viewer, mediaType mediarequests.MediaType, tmdbID int) error {
	if err := s.builtIn.WithdrawWatchlistRequest(ctx, viewer, mediaType, tmdbID); err != nil {
		return err
	}
	return s.records.WatchlistRemoved(ctx, personOf(viewer), titleRef(mediaType, tmdbID))
}

// deliveredWindow is how many delivered requests a Home row reads, as the
// built-in system does.
const deliveredWindow = 200

// AvailableRequestedContentIDs lists the requested titles that arrived, for
// the Home rows. The plugin's come first: they are the newer ones.
func (s *Service) AvailableRequestedContentIDs(ctx context.Context, userID int, profileID string) ([]string, error) {
	old, err := s.builtIn.AvailableRequestedContentIDs(ctx, userID, profileID)
	if err != nil || (userID > 0) != (profileID != "") {
		return old, err
	}
	active, err := s.system.Active(ctx)
	if err != nil || active == nil {
		return old, err
	}
	if enabled, err := s.builtIn.RequestsEnabled(ctx); err != nil || !enabled {
		return old, err
	}
	var person *requestsystem.Person
	if userID > 0 {
		person = &requestsystem.Person{AccountID: userID, ProfileID: profileID}
	}
	records, err := s.system.Delivered(ctx, person, deliveredWindow)
	if err != nil {
		return nil, err
	}
	made := make([]*mediarequests.Request, 0, len(records))
	for _, record := range records {
		if request := requestOf(&portal.Record{RequestRecord: record}); request != nil {
			made = append(made, request)
		}
	}
	if err := s.builtIn.AttachLibrary(ctx, made...); err != nil {
		return nil, err
	}
	out := make([]string, 0, len(made)+len(old))
	for _, request := range made {
		if request.LibraryContentID != "" && !slices.Contains(out, request.LibraryContentID) {
			out = append(out, request.LibraryContentID)
		}
	}
	for _, id := range old {
		if !slices.Contains(out, id) {
			out = append(out, id)
		}
	}
	return out, nil
}
