// Package bridge serves the /requests API for clients that predate plugin
// forms. Every action goes through the active request system.
package bridge

import (
	"context"
	"errors"
	"log/slog"
	"slices"
	"strconv"

	"github.com/google/uuid"

	pluginv1 "github.com/Silo-Server/silo-plugin-sdk/pkg/pluginproto/silo/plugin/v1"
	contract "github.com/Silo-Server/silo-plugin-sdk/pkg/pluginsdk/requestsystem"

	mediarequests "github.com/Silo-Server/silo-server/internal/requests"
	"github.com/Silo-Server/silo-server/internal/requestsystem"
	"github.com/Silo-Server/silo-server/internal/requestsystem/manual"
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
	SetFollowing(ctx context.Context, viewer portal.Viewer, target mediarequests.FollowTarget, on bool) (*portal.Record, error)
	Active(ctx context.Context) (*portal.System, error)
	Titles(ctx context.Context, viewer portal.Viewer, titles []*pluginv1.RequestTitle) ([]portal.Title, error)
	List(ctx context.Context, viewer portal.Viewer, view portal.View, after *requestsystem.Cursor, limit int) ([]*portal.Record, *requestsystem.Cursor, error)
	Get(ctx context.Context, viewer portal.Viewer, id string) (*portal.Record, error)
	Act(ctx context.Context, viewer portal.Viewer, action portal.Action) (*pluginv1.RequestActionResponse, error)
	Delivered(ctx context.Context, person *requestsystem.Person, limit int) ([]*pluginv1.RequestRecord, error)
}

// Records is what Silo keeps about the requests of plugins.
type Records interface {
	// WatchlistRemoved tells every plugin with an open request of the person
	// that the title left their watchlist, once that plugin runs.
	WatchlistRemoved(ctx context.Context, person requestsystem.Person, title *pluginv1.RequestTitle) error
	// RequestsUsed counts the requests an account made of the plugin in the
	// last days, as its limit does.
	RequestsUsed(ctx context.Context, owner requestsystem.Owner, accountID, days int) (int, error)
	// AskedFor returns which of these title keys the person ever requested
	// from any plugin.
	AskedFor(ctx context.Context, person requestsystem.Person, keys []string) (map[string]bool, error)
}

// Service adds request state and actions to discovery and library reads.
type Service struct {
	*mediarequests.Service
	system  System
	records Records
}

func New(catalog *mediarequests.Service, system System, records Records) *Service {
	s := &Service{Service: catalog, system: system, records: records}
	catalog.SetUsage(s.used)
	catalog.SetPluginSupport(func(ctx context.Context) (bool, bool, error) {
		active, err := system.Active(ctx)
		if err != nil || !active.Ready {
			return false, false, err
		}
		seasons := !active.WholeSeriesOnly && slices.Contains(active.MediaTypes, string(mediarequests.MediaTypeSeries))
		return seasons, slices.ContainsFunc(active.MediaTypes, requestsystem.LooksUp), nil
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

// Older clients would show a removed title as still on its way, so omit it.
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
		if record.GetFailed() {
			return mediarequests.StatusApproved, mediarequests.OutcomeFailed, true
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
	if record.GetOrigin() == string(mediarequests.SourceWatchlist) {
		out.Source = mediarequests.SourceWatchlist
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
	case errors.Is(err, portal.ErrNotFound), errors.Is(err, requestsystem.ErrRecordNotFound):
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
	case refused.GetCode() == "limit":
		return "", mediarequests.ErrQuotaExceeded
	case refused != nil:
		return "", &mediarequests.InvalidStateError{Detail: refused.GetMessage()}
	case response.GetStale() != nil:
		return "", mediarequests.ErrInvalidState
	}
	return "", &mediarequests.InvalidStateError{Detail: needsChoices}
}

// GetRequest looks up both migrated and new IDs in the active plugin.
func (s *Service) GetRequest(ctx context.Context, viewer mediarequests.Viewer, id string) (*mediarequests.Request, error) {
	record, err := s.system.Get(ctx, viewerOf(viewer), id)
	if err != nil {
		return nil, answer(err)
	}
	request := requestOf(record)
	if request == nil {
		return nil, mediarequests.ErrNotFound
	}
	return request, s.AttachLibrary(ctx, request)
}

// CreateRequest asks the active system for the title with its defaults.
func (s *Service) CreateRequest(ctx context.Context, viewer mediarequests.Viewer, input mediarequests.CreateRequestInput) (*mediarequests.Request, error) {
	id, err := s.create(ctx, viewer, input.MediaType, input.TMDBID, input.Seasons, string(mediarequests.SourceDirect))
	if err != nil {
		return nil, err
	}
	return s.GetRequest(ctx, viewer, id)
}

func (s *Service) create(ctx context.Context, viewer mediarequests.Viewer, mediaType mediarequests.MediaType, tmdbID int, seasons []int, origin string) (string, error) {
	action := portal.Action{ID: "create", Kind: kindCreate, MediaType: string(mediaType), TMDBID: tmdbID, Origin: origin}
	for _, season := range seasons {
		action.Seasons = append(action.Seasons, int32(season)) //nolint:gosec // validated by the API
	}
	return s.perform(ctx, viewer, action)
}

// Cancel uses the action offered to this viewer and the displayed revision.
func (s *Service) Cancel(ctx context.Context, viewer mediarequests.Viewer, id, _ string) (*mediarequests.Request, error) {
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
	return s.GetRequest(ctx, viewer, id)
}

// ListMine translates the active plugin's records in their original page order.
func (s *Service) ListMine(ctx context.Context, viewer mediarequests.Viewer, filter mediarequests.ListFilter) ([]*mediarequests.Request, error) {
	if filter.BuiltInOnly {
		active, err := s.system.Active(ctx)
		if err != nil || active.Owner != manual.Owner {
			return nil, err
		}
	}
	// The API asks for one extra record to decide whether to issue a cursor.
	limit := min(filter.Limit, requestsystem.MaxPage+1)
	if limit < 1 {
		limit = requestsystem.MaxPage
	}
	var after *requestsystem.Cursor
	if filter.Before != nil {
		after = &requestsystem.Cursor{CreatedAt: filter.Before.CreatedAt, ID: filter.Before.ID}
	}
	page := min(limit, requestsystem.MaxPage)
	if filter.Status != "" || filter.Outcome != "" {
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
			if request == nil || filter.Status != "" && request.Status != filter.Status || filter.Outcome != "" && request.Outcome != filter.Outcome {
				continue
			}
			made = append(made, request)
			if len(made) == limit {
				break
			}
		}
		// Read past filtered records until this page is full.
		if next == nil || len(made) == limit {
			break
		}
		after = next
	}
	return made, s.AttachLibrary(ctx, made...)
}

func (s *Service) used(ctx context.Context, userID, days int) (int, error) {
	active, err := s.system.Active(ctx)
	if err != nil {
		return 0, err
	}
	return s.records.RequestsUsed(ctx, active.Owner, userID, days)
}

func (s *Service) Follow(ctx context.Context, viewer mediarequests.Viewer, target mediarequests.FollowTarget) (mediarequests.RequestState, error) {
	r, err := s.system.SetFollowing(ctx, viewerOf(viewer), target, true)
	if err != nil {
		return mediarequests.RequestState{}, answer(err)
	}
	state := requestedState(r)
	state.Following = true
	return state, nil
}

func (s *Service) Unfollow(ctx context.Context, viewer mediarequests.Viewer, target mediarequests.FollowTarget) error {
	_, err := s.system.SetFollowing(ctx, viewerOf(viewer), target, false)
	return answer(err)
}

func requestedState(r *portal.Record) mediarequests.RequestState {
	status, _, _ := statusOf(r.RequestRecord)
	return mediarequests.RequestState{
		Status: status, State: (&mediarequests.Request{Status: status, Outcome: mediarequests.OutcomeActive}).State(),
		Reason: "already_requested", RequestID: r.GetId(), RequestedByViewer: r.Mine, Following: r.Mine || r.Following,
	}
}

// title is one title whose state an answer carries.
type title struct {
	mediaType mediarequests.MediaType
	tmdbID    int
	former    []int // previous TMDB IDs of a repaired watchlist title
	state     *mediarequests.RequestState
	seasons   []mediarequests.RequestSeason // of a title page
}

// fillStates looks up the active plugin's records for each page of titles.
func (s *Service) fillStates(ctx context.Context, viewer mediarequests.Viewer, titles []title) error {
	for page := range slices.Chunk(titles, requestsystem.MaxTitles) {
		refs := make([]*pluginv1.RequestTitle, 0, len(page))
		for _, t := range page {
			refs = append(refs, titleRef(t.mediaType, t.tmdbID))
			for _, id := range t.former {
				refs = append(refs, titleRef(t.mediaType, id))
			}
		}
		var found []portal.Title
		for batch := range slices.Chunk(refs, requestsystem.MaxTitles) {
			results, err := s.system.Titles(ctx, viewerOf(viewer), batch)
			if err != nil {
				return answer(err)
			}
			found = append(found, results...)
		}
		for _, t := range page {
			// Only the current ID decides eligibility. Let OpenRecord choose
			// across all records the same system showed this viewer.
			current := found[0]
			for _, old := range found[1 : 1+len(t.former)] {
				if old.Owner == current.Owner {
					current.Records = append(current.Records, old.Records...)
				}
			}
			apply(t, current)
			found = found[1+len(t.former):]
		}
	}
	return nil
}

func apply(t title, found portal.Title) {
	first := found.OpenRecord(nil)
	if first == nil {
		switch {
		case !t.state.Requestable:
		case !found.Requestable:
			t.state.Requestable, t.state.Reason = false, "blocked"
		case found.LimitReached:
			t.state.Requestable, t.state.Reason = false, "quota_exceeded"
		}
		return
	}
	*t.state = requestedState(first)
	for i := range t.seasons {
		t.seasons[i].Requested = found.OpenRecord(&t.seasons[i].Number) != nil
	}
}

func titlesOf(results []mediarequests.MediaResult) []title {
	out := make([]title, 0, len(results))
	for i := range results {
		if results[i].TMDBID > 0 {
			out = append(out, title{mediaType: results[i].MediaType, tmdbID: results[i].TMDBID, state: &results[i].Request})
		}
	}
	return out
}

func (s *Service) Search(ctx context.Context, viewer mediarequests.Viewer, query string, mediaType mediarequests.MediaType, page int) (*mediarequests.MediaPage, error) {
	out, err := s.Service.Search(ctx, viewer, query, mediaType, page)
	if err != nil || out == nil {
		return out, err
	}
	return out, s.fillStates(ctx, viewer, titlesOf(out.Results))
}

func (s *Service) DiscoverRows(ctx context.Context, viewer mediarequests.Viewer) (*mediarequests.DiscoverLayoutPage, error) {
	out, err := s.Service.DiscoverRows(ctx, viewer)
	if err != nil || out == nil {
		return out, err
	}
	var titles []title
	for i := range out.Sections {
		titles = append(titles, titlesOf(out.Sections[i].Results)...)
	}
	return out, s.fillStates(ctx, viewer, titles)
}

func (s *Service) DiscoverRow(ctx context.Context, viewer mediarequests.Viewer, rowID string, page int) (*mediarequests.DiscoverySection, error) {
	out, err := s.Service.DiscoverRow(ctx, viewer, rowID, page)
	if err != nil || out == nil {
		return out, err
	}
	return out, s.fillStates(ctx, viewer, titlesOf(out.Results))
}

func (s *Service) browsed(ctx context.Context, viewer mediarequests.Viewer, out *mediarequests.DiscoverBrowseResponse, err error) (*mediarequests.DiscoverBrowseResponse, error) {
	if err != nil || out == nil {
		return out, err
	}
	return out, s.fillStates(ctx, viewer, titlesOf(out.Results))
}

func (s *Service) BrowseStudio(ctx context.Context, viewer mediarequests.Viewer, slug, sort string, page int) (*mediarequests.DiscoverBrowseResponse, error) {
	out, err := s.Service.BrowseStudio(ctx, viewer, slug, sort, page)
	return s.browsed(ctx, viewer, out, err)
}

func (s *Service) BrowseNetwork(ctx context.Context, viewer mediarequests.Viewer, slug, sort string, page int) (*mediarequests.DiscoverBrowseResponse, error) {
	out, err := s.Service.BrowseNetwork(ctx, viewer, slug, sort, page)
	return s.browsed(ctx, viewer, out, err)
}

func (s *Service) BrowseGenre(ctx context.Context, viewer mediarequests.Viewer, slug string, mediaType mediarequests.MediaType, sort string, page int) (*mediarequests.DiscoverBrowseResponse, error) {
	out, err := s.Service.BrowseGenre(ctx, viewer, slug, mediaType, sort, page)
	return s.browsed(ctx, viewer, out, err)
}

func (s *Service) GetDetail(ctx context.Context, viewer mediarequests.Viewer, mediaType mediarequests.MediaType, tmdbID int) (*mediarequests.MediaDetail, error) {
	out, err := s.Service.GetDetail(ctx, viewer, mediaType, tmdbID)
	if err != nil || out == nil {
		return out, err
	}
	page := title{mediaType: out.MediaType, tmdbID: out.TMDBID, state: &out.Request, seasons: out.Seasons}
	return out, s.fillStates(ctx, viewer, append(titlesOf(out.Recommendations), page))
}

// SeasonRequestState answers a season page.
func (s *Service) SeasonRequestState(ctx context.Context, viewer mediarequests.Viewer, season mediarequests.SeasonRequestTitle) (mediarequests.SeasonRequestState, error) {
	state, err := s.Service.SeasonRequestState(ctx, viewer, season)
	if err != nil || state.State != mediarequests.SeasonRequestRequestable {
		return state, err
	}
	found, err := s.system.Titles(ctx, viewerOf(viewer), []*pluginv1.RequestTitle{titleRef(mediarequests.MediaTypeSeries, season.TMDBID)})
	if err != nil {
		return mediarequests.SeasonRequestState{State: mediarequests.SeasonRequestNone}, answer(err)
	}
	if record := found[0].OpenRecord(&season.Season); record != nil {
		return mediarequests.SeasonRequestState{State: mediarequests.SeasonRequestRequested, RequestedByViewer: record.Mine, Following: record.Mine || record.Following, TMDBID: season.TMDBID}, nil
	}
	// Manual requests use one open record per title, even when only a
	// single season was requested. Other plugins may split the order.
	if !found[0].Requestable || found[0].LimitReached || found[0].Owner == manual.Owner && found[0].OpenRecord(nil) != nil {
		return mediarequests.SeasonRequestState{State: mediarequests.SeasonRequestNone}, nil
	}
	return state, nil
}

// WatchlistRequestStates returns the state of watchlist titles.
func (s *Service) WatchlistRequestStates(ctx context.Context, viewer mediarequests.Viewer, list []mediarequests.WatchlistTitle) (map[mediarequests.WatchlistKey]mediarequests.RequestState, error) {
	out, err := s.Service.WatchlistRequestStates(ctx, viewer, list)
	if err != nil {
		return nil, err
	}
	former := make(map[mediarequests.WatchlistKey][]int)
	for _, t := range list {
		if len(t.FormerTMDBIDs) > 0 {
			former[mediarequests.WatchlistKey{MediaType: t.MediaType, TMDBID: t.TMDBID}] = t.FormerTMDBIDs
		}
	}
	titles := make([]title, 0, len(out))
	for key, state := range out {
		titles = append(titles, title{mediaType: key.MediaType, tmdbID: key.TMDBID, former: former[key], state: &state})
	}
	if err := s.fillStates(ctx, viewer, titles); err != nil {
		return nil, err
	}
	for _, t := range titles {
		out[mediarequests.WatchlistKey{MediaType: t.mediaType, TMDBID: t.tmdbID}] = *t.state
	}
	return out, nil
}

// RequestFromWatchlist asks for a title added to a watchlist. A refusal keeps
// the entry and only shows in the state.
func (s *Service) RequestFromWatchlist(ctx context.Context, viewer mediarequests.Viewer, added mediarequests.WatchlistTitle) (mediarequests.RequestState, error) {
	enabled, err := s.WatchlistRequestsEnabled(ctx, viewer)
	if err != nil {
		return mediarequests.RequestState{}, err
	}
	key := mediarequests.WatchlistKey{MediaType: added.MediaType, TMDBID: added.TMDBID}
	before, err := s.WatchlistRequestStates(ctx, viewer, []mediarequests.WatchlistTitle{added})
	if err != nil {
		return mediarequests.RequestState{}, err
	}
	if !enabled || !before[key].Requestable {
		return before[key], nil
	}
	if added.Synced {
		fresh, err := s.neverAsked(ctx, viewer, []mediarequests.WatchlistTitle{added})
		if err != nil || len(fresh) == 0 {
			return before[key], err
		}
	}
	if _, err := s.create(ctx, viewer, added.MediaType, added.TMDBID, nil, string(mediarequests.SourceWatchlist)); err != nil {
		slog.InfoContext(ctx, "watchlist title was not requested", "component", "requests", "tmdb_id", added.TMDBID, "media_type", added.MediaType, "err", err)
		return before[key], nil
	}
	after, err := s.WatchlistRequestStates(ctx, viewer, []mediarequests.WatchlistTitle{added})
	return after[key], err
}

// RequestQueuedWatchlistTitles asks for titles a watch provider keeps on the
// watchlist. A title the profile asked any plugin for before is never
// asked for again, whatever became of it: a decline, a withdrawal or a
// deletion stays, also after another system took over. An exhausted limit
// only stops the titles of that type.
func (s *Service) RequestQueuedWatchlistTitles(ctx context.Context, viewer mediarequests.Viewer, queued []mediarequests.WatchlistTitle) error {
	enabled, err := s.WatchlistRequestsEnabled(ctx, viewer)
	if err != nil || !enabled {
		return err
	}
	if queued, err = s.neverAsked(ctx, viewer, queued); err != nil {
		return err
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
	var all []string
	for _, title := range queued {
		all = append(all, keysOf(title)...)
	}
	asked, err := s.records.AskedFor(ctx, personOf(viewer), all)
	if err != nil {
		return nil, err
	}
	return slices.DeleteFunc(slices.Clone(queued), func(title mediarequests.WatchlistTitle) bool {
		return slices.ContainsFunc(keysOf(title), func(key string) bool { return asked[key] })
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
	return s.records.WatchlistRemoved(ctx, personOf(viewer), titleRef(mediaType, tmdbID))
}

// AvailableRequestedContentIDs lists the requested titles that arrived, for
// the Home rows. A profile is only unique within its account.
func (s *Service) AvailableRequestedContentIDs(ctx context.Context, userID int, profileID string) ([]string, error) {
	if (userID > 0) != (profileID != "") {
		return nil, nil
	}
	if enabled, err := s.RequestsEnabled(ctx); err != nil || !enabled {
		return nil, err
	}
	var person *requestsystem.Person
	if userID > 0 {
		person = &requestsystem.Person{AccountID: userID, ProfileID: profileID}
	}
	records, err := s.system.Delivered(ctx, person, requestsystem.MaxPage)
	if err != nil {
		return nil, err
	}
	made := make([]*mediarequests.Request, 0, len(records))
	for _, record := range records {
		if request := requestOf(&portal.Record{RequestRecord: record}); request != nil {
			made = append(made, request)
		}
	}
	if err := s.AttachLibrary(ctx, made...); err != nil {
		return nil, err
	}
	out := make([]string, 0, len(made))
	for _, request := range made {
		if request.LibraryContentID != "" && !slices.Contains(out, request.LibraryContentID) {
			out = append(out, request.LibraryContentID)
		}
	}
	return out, nil
}
