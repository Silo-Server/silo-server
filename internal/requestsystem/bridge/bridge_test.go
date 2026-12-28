package bridge

import (
	"context"
	"errors"
	"slices"
	"strconv"
	"testing"
	"time"

	"google.golang.org/protobuf/types/known/timestamppb"

	pluginv1 "github.com/Silo-Server/silo-plugin-sdk/pkg/pluginproto/silo/plugin/v1"

	"github.com/Silo-Server/silo-server/internal/models"
	mediarequests "github.com/Silo-Server/silo-server/internal/requests"
	"github.com/Silo-Server/silo-server/internal/requestsystem"
	"github.com/Silo-Server/silo-server/internal/requestsystem/manual"
	"github.com/Silo-Server/silo-server/internal/requestsystem/portal"
)

const (
	waiting = pluginv1.RequestPhase_REQUEST_PHASE_WAITING
	working = pluginv1.RequestPhase_REQUEST_PHASE_WORKING

	pending  = pluginv1.RequestApproval_REQUEST_APPROVAL_PENDING
	granted  = pluginv1.RequestApproval_REQUEST_APPROVAL_GRANTED
	declined = pluginv1.RequestApproval_REQUEST_APPROVAL_DECLINED

	movie  = mediarequests.MediaTypeMovie
	series = mediarequests.MediaTypeSeries
)

var me = mediarequests.Viewer{UserID: 1, ProfileID: "one"}

// The catalog service reads its normal settings and library facts.
type fixture struct {
	mediarequests.Store
	activeCalls int
	system      portal.System
	library     map[int]string
	records     map[int][]*portal.Record
	response    *pluginv1.RequestActionResponse
	acted       []portal.Action
	left        []int
	watchlist   bool
	lookups     int
	room        int
	full        string
	ofPlugins   map[string]bool
}

func (b *fixture) service() *Service {
	catalog := mediarequests.NewService(b, nil, b)
	catalog.SetUserRepository(b)
	return New(catalog, b, b)
}

func (b *fixture) GetSettings(context.Context) (mediarequests.Settings, error) {
	return mediarequests.Settings{RequestsEnabled: true, WatchlistRequests: b.watchlist}, nil
}

func (*fixture) GetUserLimit(context.Context, int) (*mediarequests.UserLimit, error) {
	return nil, nil
}

func (*fixture) GetByID(_ context.Context, id int) (*models.User, error) {
	return &models.User{ID: id, Role: models.RoleAdmin}, nil
}

func (b *fixture) Lookup(_ context.Context, _ mediarequests.MediaType, candidates []mediarequests.PresenceCandidate) (map[int]mediarequests.PresenceMatch, error) {
	out := map[int]mediarequests.PresenceMatch{}
	for _, c := range candidates {
		if id := b.library[c.TMDBID]; id != "" {
			out[c.TMDBID] = mediarequests.PresenceMatch{Available: true, ContentID: id}
		}
	}
	return out, nil
}

func (b *fixture) WatchlistRemoved(_ context.Context, _ requestsystem.Person, title *pluginv1.RequestTitle) error {
	id, _ := strconv.Atoi(title.GetExternalIds()["tmdb"])
	b.left = append(b.left, id)
	return nil
}

func (b *fixture) RequestsUsed(_ context.Context, _ requestsystem.Owner, accountID, days int) (int, error) {
	return accountID * days, nil
}

func (b *fixture) AskedFor(context.Context, requestsystem.Person, []string) (map[string]bool, error) {
	return b.ofPlugins, nil
}

func (b *fixture) Active(context.Context) (*portal.System, error) {
	b.activeCalls++
	return &b.system, nil
}

func (*fixture) SetFollowing(context.Context, portal.Viewer, mediarequests.FollowTarget, bool) (*portal.Record, error) {
	panic("unexpected follow")
}
func (b *fixture) Titles(_ context.Context, _ portal.Viewer, titles []*pluginv1.RequestTitle) ([]portal.Title, error) {
	b.lookups++
	if len(titles) > requestsystem.MaxTitles {
		return nil, requestsystem.ErrTooMany
	}
	out := make([]portal.Title, len(titles))
	for i, title := range titles {
		id, _ := strconv.Atoi(title.GetExternalIds()["tmdb"])
		out[i] = portal.Title{Owner: b.system.Owner, Records: b.records[id], Requestable: id != 666, LimitReached: title.GetMediaType() == b.full || b.room > 0 && len(b.acted) >= b.room}
	}
	return out, nil
}

func (b *fixture) List(_ context.Context, _ portal.Viewer, _ portal.View, after *requestsystem.Cursor, limit int) ([]*portal.Record, *requestsystem.Cursor, error) {
	if limit > requestsystem.MaxPage {
		return nil, nil, requestsystem.ErrTooMany
	}
	var out []*portal.Record
	for _, records := range b.records {
		out = append(out, records...)
	}
	slices.SortFunc(out, func(a, b *portal.Record) int { return b.GetCreatedAt().AsTime().Compare(a.GetCreatedAt().AsTime()) })
	if after != nil {
		out = out[1+slices.IndexFunc(out, func(record *portal.Record) bool { return record.GetId() == after.ID }):]
	}
	if len(out) <= limit {
		return out, nil, nil
	}
	return out[:limit], &requestsystem.Cursor{ID: out[limit-1].GetId()}, nil
}

func (b *fixture) Get(_ context.Context, _ portal.Viewer, id string) (*portal.Record, error) {
	for _, records := range b.records {
		for _, record := range records {
			if record.GetId() == id {
				return record, nil
			}
		}
	}
	return nil, portal.ErrNotFound
}

func (b *fixture) Act(_ context.Context, _ portal.Viewer, action portal.Action) (*pluginv1.RequestActionResponse, error) {
	b.acted = append(b.acted, action)
	return b.response, nil
}

func (b *fixture) Delivered(context.Context, *requestsystem.Person, int) ([]*pluginv1.RequestRecord, error) {
	return nil, nil
}

func done(ids ...string) *pluginv1.RequestActionResponse {
	return &pluginv1.RequestActionResponse{Result: &pluginv1.RequestActionResponse_Done{Done: &pluginv1.RequestDone{RecordIds: ids}}}
}

func refused(code, message string) *pluginv1.RequestActionResponse {
	return &pluginv1.RequestActionResponse{Result: &pluginv1.RequestActionResponse_Refused{Refused: &pluginv1.RequestRefused{Code: code, Message: message}}}
}

func recordID(n int) string { return "00000000-0000-7000-8000-" + strconv.Itoa(100000000000+n) }

func record(tmdb int, phase pluginv1.RequestPhase, approval pluginv1.RequestApproval) *portal.Record {
	return &portal.Record{Mine: true, RequestRecord: &pluginv1.RequestRecord{
		Id: recordID(tmdb), Revision: 1, AccountId: "1", ProfileId: "one", Phase: phase, Approval: approval, Label: "Label",
		Title:     &pluginv1.RequestTitle{MediaType: "movie", Name: "Film", ExternalIds: map[string]string{"tmdb": strconv.Itoa(tmdb)}},
		CreatedAt: timestamppb.New(time.Unix(int64(1000+tmdb), 0)), UpdatedAt: timestamppb.New(time.Unix(int64(1000+tmdb), 0)),
	}}
}

// Older clients read the plugin's requests in the states they know. A title
// that was deleted after it arrived leaves their list: they would show it as
// on its way for good. So does one for a type they do not know, though the
// plugin names it by a TMDB ID.
func TestOlderClientsReadStates(t *testing.T) {
	collection := record(10, waiting, pending)
	collection.Title.MediaType = "collection"
	b := &fixture{library: map[int]string{5: "content"}, records: map[int][]*portal.Record{
		1: {record(1, waiting, pending)}, 2: {record(2, waiting, granted)}, 3: {record(3, working, granted)},
		5: {record(5, phaseDone, granted)}, 6: {record(6, phaseEnded, declined)}, 7: {record(7, phaseEnded, granted)}, 8: {record(8, phaseRemoved, granted)},
		9: {record(9, pluginv1.RequestPhase_REQUEST_PHASE_ATTENTION, granted)}, 10: {collection},
	}}
	got, err := b.service().ListMine(t.Context(), me, mediarequests.ListFilter{Limit: 50})
	if err != nil {
		t.Fatal(err)
	}
	want := []struct {
		tmdb  int
		state mediarequests.State
	}{
		{9, mediarequests.StateProcessing}, {7, mediarequests.StateCancelled}, {6, mediarequests.StateDeclined}, {5, mediarequests.StateAvailable},
		{3, mediarequests.StateProcessing}, {2, mediarequests.StateApproved}, {1, mediarequests.StatePending},
	}
	if len(got) != len(want) {
		t.Fatalf("%d requests, want %d", len(got), len(want))
	}
	for i, request := range got {
		if request.TMDBID != want[i].tmdb || request.State() != want[i].state {
			t.Errorf("request %d is %d %s, want %d %s", i, request.TMDBID, request.State(), want[i].tmdb, want[i].state)
		}
	}
	if got, err = b.service().ListMine(t.Context(), me, mediarequests.ListFilter{Limit: 2}); err != nil || len(got) != 2 || got[1].TMDBID != 7 {
		t.Errorf("a page of 2 = %v, %v", got, err)
	}
}

func TestManualHistoryFilterUsesActiveOwner(t *testing.T) {
	b := &fixture{records: map[int][]*portal.Record{1: {record(1, waiting, pending)}}}
	filter := mediarequests.ListFilter{BuiltInOnly: true}
	if got, err := b.service().ListMine(t.Context(), me, filter); err != nil || len(got) != 0 {
		t.Fatalf("manual-only filter exposed records of another plugin: %v, %v", got, err)
	}
	b.system.Owner = manual.Owner
	b.records[1][0].Id = "1834729"
	if got, err := b.service().ListMine(t.Context(), me, filter); err != nil || len(got) != 1 || got[0].ID != "1834729" {
		t.Fatalf("missing migrated record in manual history: %v, %v", got, err)
	}
	failed := record(2, phaseEnded, granted)
	failed.Failed, failed.Origin = true, "watchlist"
	b.records[2] = []*portal.Record{failed}
	got, err := b.service().ListMine(t.Context(), me, mediarequests.ListFilter{Outcome: mediarequests.OutcomeFailed})
	if err != nil || len(got) != 1 || got[0].State() != mediarequests.StateFailed || got[0].Source != mediarequests.SourceWatchlist {
		t.Fatalf("failed watchlist request lost in older clients: %v, %v", got, err)
	}
}

// A filter finds a request however many others are newer.
func TestFilteredListReadsFarBack(t *testing.T) {
	b := &fixture{records: map[int][]*portal.Record{1: {record(1, waiting, pending)}}}
	for id := range 4000 {
		b.records[id+2] = []*portal.Record{record(id+2, phaseDone, granted)}
	}
	// /requests/mine looks one record beyond a full page to decide whether
	// to emit a cursor. No one call to the portal may exceed MaxPage.
	got, err := b.service().ListMine(t.Context(), me, mediarequests.ListFilter{Limit: requestsystem.MaxPage + 1})
	if err != nil || len(got) != requestsystem.MaxPage+1 {
		t.Fatalf("full page with lookahead = %d records, %v", len(got), err)
	}
	got, err = b.service().ListMine(t.Context(), me, mediarequests.ListFilter{Limit: 20, Status: mediarequests.StatusPending})
	if err != nil || len(got) != 1 || got[0].TMDBID != 1 {
		t.Fatalf("the pending request = %v, %v", got, err)
	}
}

func TestCreateUsesPluginDefaults(t *testing.T) {
	b := &fixture{response: done(recordID(1)), records: map[int][]*portal.Record{1: {record(1, waiting, pending)}}}
	got, err := b.service().CreateRequest(t.Context(), me, mediarequests.CreateRequestInput{MediaType: movie, TMDBID: 1})
	if err != nil || got.ID != recordID(1) || len(b.acted) != 1 {
		t.Fatalf("CreateRequest = %v, %v", got, err)
	}
	sent := b.acted[0]
	if sent.Interactive || sent.SubmissionID == "" || sent.TMDBID != 1 || sent.Origin != "direct" {
		t.Errorf("sent %+v", sent)
	}
}

// A refusal reaches an older client as an error it knows, with the plugin's
// own sentence where it has one.
func TestRefusalsForOlderClients(t *testing.T) {
	for name, tc := range map[string]struct {
		response *pluginv1.RequestActionResponse
		want     error
		says     string
	}{
		"duplicate":    {refused("already_requested", "x"), mediarequests.ErrAlreadyRequested, ""},
		"available":    {refused("already_available", "x"), mediarequests.ErrAlreadyAvailable, ""},
		"limit":        {refused("limit", "x"), mediarequests.ErrQuotaExceeded, ""},
		"own rule":     {refused("too-long", "Films over three hours are not taken."), mediarequests.ErrInvalidState, "Films over three hours are not taken."},
		"needs a form": {&pluginv1.RequestActionResponse{Result: &pluginv1.RequestActionResponse_Form{Form: &pluginv1.RequestForm{}}}, mediarequests.ErrInvalidState, needsChoices},
	} {
		b := &fixture{response: tc.response}
		_, err := b.service().CreateRequest(t.Context(), me, mediarequests.CreateRequestInput{MediaType: movie, TMDBID: 1})
		if !errors.Is(err, tc.want) || tc.says != "" && err.Error() != tc.says {
			t.Errorf("%s = %v, want %v %q", name, err, tc.want, tc.says)
		}
	}
}

func TestCancelUsesOfferedActionForNewAndMigratedIDs(t *testing.T) {
	mine := record(1, waiting, pending)
	mine.Actions = []*pluginv1.RequestAction{{Id: "withdraw", Kind: kindCancel}}
	b := &fixture{response: done(recordID(1)), records: map[int][]*portal.Record{1: {mine}, 2: {record(2, working, granted)}}}
	if _, err := b.service().Cancel(t.Context(), me, recordID(1), ""); err != nil || len(b.acted) != 1 || b.acted[0].ID != "withdraw" || b.acted[0].RecordRevision != 1 {
		t.Errorf("cancel = %v, sent %+v", err, b.acted)
	}
	if _, err := b.service().Cancel(t.Context(), me, recordID(2), ""); !errors.Is(err, mediarequests.ErrInvalidState) {
		t.Errorf("cancel of one that offers none = %v", err)
	}
	// The upgrade preserves the IDs used by older clients and links.
	migrated := record(3, waiting, pending)
	migrated.Id, migrated.Actions = "1834729", mine.Actions
	b.records[3] = []*portal.Record{migrated}
	if got, err := b.service().Cancel(t.Context(), me, migrated.Id, ""); err != nil || got.ID != migrated.Id || len(b.acted) != 2 || b.acted[1].RecordID != migrated.Id {
		t.Errorf("cancel of a migrated request = %v, %v, sent %+v", got, err, b.acted)
	}
	b.records = nil // A different system owns the active records.
	if _, err := b.service().GetRequest(t.Context(), me, recordID(1)); !errors.Is(err, mediarequests.ErrNotFound) {
		t.Errorf("a request of a plugin that is not active = %v, want not found", err)
	}
}

func TestTitlesShowOpenRequests(t *testing.T) {
	theirs := record(2, working, granted)
	theirs.Mine, theirs.Id = false, ""
	partial := record(4, working, granted)
	partial.Title.MediaType, partial.Seasons = "series", []int32{2}
	b := &fixture{records: map[int][]*portal.Record{
		1: {record(1, waiting, pending)}, 2: {theirs}, 3: {record(3, phaseRemoved, granted), record(3, phaseEnded, declined)}, 4: {partial},
	}}
	open := mediarequests.RequestState{Requestable: true}
	results := []mediarequests.MediaResult{
		{MediaType: movie, TMDBID: 1, Request: open}, {MediaType: movie, TMDBID: 2, Request: open}, {MediaType: movie, TMDBID: 3, Request: open},
		{MediaType: movie, TMDBID: 666, Request: open},
	}
	if err := b.service().fillStates(t.Context(), me, titlesOf(results)); err != nil {
		t.Fatal(err)
	}
	if got := results[0].Request; got.Requestable || got.State != mediarequests.StatePending || got.RequestID != recordID(1) || !got.RequestedByViewer {
		t.Errorf("one's own pending request = %+v", got)
	}
	if got := results[1].Request; got.Requestable || got.State != mediarequests.StateProcessing || got.RequestID != "" || got.RequestedByViewer {
		t.Errorf("someone else's request = %+v", got)
	}
	if got := results[2].Request; !got.Requestable || got.Status != "" {
		t.Errorf("a deleted title = %+v, want requestable", got)
	}
	if got := results[3].Request; got.Requestable || got.Reason != "blocked" {
		t.Errorf("a title the viewer may not ask for = %+v", got)
	}

	// The plugin's limit decides, for the title's own media type.
	b.full = "series"
	mixed := []mediarequests.MediaResult{{MediaType: series, TMDBID: 5, Request: open}, {MediaType: movie, TMDBID: 5, Request: open}}
	if err := b.service().fillStates(t.Context(), me, titlesOf(mixed)); err != nil || mixed[0].Request.Requestable || mixed[0].Request.Reason != "quota_exceeded" || !mixed[1].Request.Requestable {
		t.Errorf("with no series left: %+v and %+v, %v", mixed[0].Request, mixed[1].Request, err)
	}
	b.full = ""

	page := title{mediaType: series, tmdbID: 4, state: &mediarequests.RequestState{Requestable: true}, seasons: []mediarequests.RequestSeason{{Number: 1}, {Number: 2}}}
	if err := b.service().fillStates(t.Context(), me, []title{page}); err != nil || page.seasons[0].Requested || !page.seasons[1].Requested {
		t.Errorf("seasons = %+v, %v", page.seasons, err)
	}

	// A newer request for another version must not hide the existing
	// subscription or make a season look like somebody else's request.
	newer := record(4, waiting, pending)
	newer.Title.MediaType, newer.Seasons, newer.Mine = "series", []int32{2}, false
	b.records[4] = []*portal.Record{newer, partial}
	b.system = portal.System{Ready: true, MediaTypes: []string{"series"}}
	card := mediarequests.SeasonRequestTitle{SeriesContentID: "s", TMDBID: 4, Season: 2}
	got, err := b.service().SeasonRequestState(t.Context(), me, card)
	if err != nil || !got.RequestedByViewer || !got.Following {
		t.Errorf("viewer season was hidden: %+v, %v", got, err)
	}
	partial.Mine, partial.Following = false, true
	got, err = b.service().SeasonRequestState(t.Context(), me, card)
	if err != nil || got.RequestedByViewer || !got.Following {
		t.Errorf("followed season was hidden: %+v, %v", got, err)
	}

	// Manual requests reserve the entire title. A plugin that allows
	// separate orders per season can still offer the missing season.
	card.Season = 3
	for _, tc := range []struct {
		owner requestsystem.Owner
		state mediarequests.SeasonRequestStateKind
	}{
		{manual.Owner, mediarequests.SeasonRequestNone},
		{requestsystem.Owner{PluginID: "other", CapabilityID: "requests"}, mediarequests.SeasonRequestRequestable},
	} {
		b.system.Owner = tc.owner
		got, err = b.service().SeasonRequestState(t.Context(), me, card)
		if err != nil || got.State != tc.state {
			t.Errorf("another season on %v = %v, %v; want %v", tc.owner, got, err, tc.state)
		}
	}

	many := make([]mediarequests.MediaResult, 250)
	for i := range many {
		many[i] = mediarequests.MediaResult{MediaType: movie, TMDBID: i + 1, Request: open}
	}
	if err := b.service().fillStates(t.Context(), me, titlesOf(many)); err != nil || many[0].Request.Status == "" {
		t.Errorf("a page of 250 titles = %+v, %v", many[0].Request, err)
	}
}

func TestWatchlistRepairedTitles(t *testing.T) {
	theirs := record(3, working, granted)
	theirs.Mine, theirs.Id = false, "" // The portal withholds private fields.
	b := &fixture{records: map[int][]*portal.Record{
		1: {record(1, waiting, pending)}, 3: {theirs}, 5: {record(5, phaseEnded, declined)},
	}}
	list := []mediarequests.WatchlistTitle{
		{MediaType: movie, TMDBID: 2, FormerTMDBIDs: []int{1}},
		{MediaType: movie, TMDBID: 4, FormerTMDBIDs: []int{3}},
		{MediaType: movie, TMDBID: 6, FormerTMDBIDs: []int{5, 666}},
	}
	// The repaired titles and their aliases span two batches.
	for id := range requestsystem.MaxTitles - len(list) {
		list = append(list, mediarequests.WatchlistTitle{MediaType: movie, TMDBID: 10 + id})
	}
	states, err := b.service().WatchlistRequestStates(t.Context(), me, list)
	if err != nil {
		t.Fatal(err)
	}
	state := func(id int) mediarequests.RequestState {
		return states[mediarequests.WatchlistKey{MediaType: movie, TMDBID: id}]
	}
	if got := state(2); got.Requestable || got.State != mediarequests.StatePending || got.RequestID != recordID(1) || !got.RequestedByViewer {
		t.Errorf("own request before repair = %+v", got)
	}
	if got := state(4); got.Requestable || got.State != mediarequests.StateProcessing || got.RequestID != "" || got.RequestedByViewer {
		t.Errorf("someone else's request before repair = %+v", got)
	}
	if got := state(6); !got.Requestable {
		t.Errorf("closed and blocked aliases changed current eligibility: %+v", got)
	}
	if len(states) != len(list) || b.lookups != 2 {
		t.Errorf("got %d titles in %d lookups, want %d titles in two batches", len(states), b.lookups, len(list))
	}
}

// A watchlist asks once. What was declined, withdrawn or deleted since is not
// asked for again unless someone does it by hand.
func TestWatchlistNeverUndoesADecision(t *testing.T) {
	queue := []mediarequests.WatchlistTitle{}
	for id := range 9 {
		queue = append(queue, mediarequests.WatchlistTitle{MediaType: movie, TMDBID: id + 1})
	}
	queue[7].FormerTMDBIDs = []int{80}
	theirs := record(5, phaseEnded, declined)
	theirs.Mine = false
	open := record(3, working, granted)
	open.Mine = false
	b := &fixture{watchlist: true, room: 9, response: done(recordID(6)), library: map[int]string{4: "content"}, records: map[int][]*portal.Record{3: {open}, 5: {theirs}},
		ofPlugins: map[string]bool{"movie:tmdb:1": true, "movie:tmdb:2": true, "movie:tmdb:80": true},
	}
	if err := b.service().RequestQueuedWatchlistTitles(t.Context(), me, queue); err != nil {
		t.Fatal(err)
	}
	var asked []int
	for _, action := range b.acted {
		asked = append(asked, action.TMDBID)
		if action.Origin != "watchlist" {
			t.Errorf("origin = %q", action.Origin)
		}
	}
	if !slices.Equal(asked, []int{5, 6, 7, 9}) {
		t.Fatalf("asked for %v, want 5, 6, 7 and 9", asked)
	}
	b.room, b.acted = 2, nil
	if err := b.service().RequestQueuedWatchlistTitles(t.Context(), me, queue); err != nil || len(b.acted) != 2 {
		t.Fatalf("with 2 requests left: asked %d times, %v", len(b.acted), err)
	}

	// Movies with no room left of their own do not hold back a series.
	b.room, b.full, b.acted, b.lookups = 9, "movie", nil, 0
	mixed := append(slices.Clone(queue), mediarequests.WatchlistTitle{MediaType: mediarequests.MediaTypeSeries, TMDBID: 20})
	if err := b.service().RequestQueuedWatchlistTitles(t.Context(), me, mixed); err != nil || len(b.acted) != 1 || b.acted[0].TMDBID != 20 {
		t.Fatalf("with no movies left: asked for %v, %v; want the series", b.acted, err)
	}
	if b.lookups > 3 {
		t.Errorf("exhausted movies caused extra reads: %d, want at most the page and two reads for the series", b.lookups)
	}
	b.full = ""

	b.watchlist, b.acted = false, nil
	if state, err := b.service().RequestFromWatchlist(t.Context(), me, queue[5]); err != nil || len(b.acted) != 0 || !state.Requestable {
		t.Errorf("a profile that opted out = %+v, %v; sent %v", state, err, b.acted)
	}
	b.watchlist, b.response = true, refused("own-rule", "No.")
	if state, err := b.service().RequestFromWatchlist(t.Context(), me, queue[5]); err != nil || !state.Requestable {
		t.Errorf("a refusal = %+v, %v; want the entry kept", state, err)
	}
	if err := b.service().WithdrawWatchlistRequest(t.Context(), me, movie, 3); err != nil || !slices.Equal(b.left, []int{3}) {
		t.Errorf("removal = %v; plugin told %v", err, b.left)
	}
}

// The provider can import a title again after its library copy was removed.
// Only someone adding the title themselves may ask for it again.
func TestWatchlistImportRespectsRequestHistory(t *testing.T) {
	b := &fixture{watchlist: true, room: 1, response: done(recordID(1)), ofPlugins: map[string]bool{"movie:tmdb:1": true}}
	title := mediarequests.WatchlistTitle{MediaType: movie, TMDBID: 1, Synced: true}
	if _, err := b.service().RequestFromWatchlist(t.Context(), me, title); err != nil || len(b.acted) != 0 {
		t.Fatalf("automatic import made %d requests, error %v", len(b.acted), err)
	}
	title.Synced = false
	if _, err := b.service().RequestFromWatchlist(t.Context(), me, title); err != nil || len(b.acted) != 1 {
		t.Errorf("manual add made %d requests, error %v", len(b.acted), err)
	}
}

func TestSeasonSupportFollowsTheSystemThatTakesRequests(t *testing.T) {
	b := &fixture{system: portal.System{Ready: true, MediaTypes: []string{"movie"}}}
	service := b.service()
	check := func(want bool) {
		t.Helper()
		b.activeCalls = 0
		status, err := service.GetFeatureStatus(t.Context(), me)
		if b.activeCalls != 1 || status.FollowSupported != b.system.Ready {
			t.Errorf("season and follow flags read %d plugin selections, follow=%t", b.activeCalls, status.FollowSupported)
		}
		if err != nil || status.MissingSeasonsRequestable != want {
			t.Fatalf("can request missing seasons = %t, %v, want %t", status.MissingSeasonsRequestable, err, want)
		}
	}
	check(false)
	b.system.MediaTypes = []string{"series"}
	check(true)
	b.system.WholeSeriesOnly = true
	check(false)
	b.system.WholeSeriesOnly = false
	b.system.Ready = false
	check(false)
}
