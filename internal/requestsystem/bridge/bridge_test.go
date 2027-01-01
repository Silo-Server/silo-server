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

	mediarequests "github.com/Silo-Server/silo-server/internal/requests"
	"github.com/Silo-Server/silo-server/internal/requestsystem"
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

// both fakes the built-in system and the active plugin. A call neither fakes
// panics.
type both struct {
	BuiltIn
	inactive  bool
	system    portal.System
	old       map[int]mediarequests.RequestState // open built-in requests by TMDB ID
	oldList   []*mediarequests.Request
	library   map[int]string // content IDs by TMDB ID
	records   map[int][]*portal.Record
	response  *pluginv1.RequestActionResponse
	acted     []portal.Action
	asked     []string // calls that reached the built-in system
	left      []int    // titles reported as off the watchlist
	watchlist bool
	lookups   int             // reads of the active system for a page or a single title
	room      int             // requests the profile has left
	full      string          // a media type with no room of its own
	before    map[int]bool    // titles the profile asked the built-in system for
	ofPlugins map[string]bool // keys of titles it asked any plugin for
}

func (b *both) service() *Service { return &Service{builtIn: b, system: b, records: b} }

func (b *both) WatchlistRemoved(_ context.Context, _ requestsystem.Person, title *pluginv1.RequestTitle) error {
	id, _ := strconv.Atoi(title.GetExternalIds()["tmdb"])
	b.left = append(b.left, id)
	return nil
}
func (b *both) KeepWatchlisted(context.Context, requestsystem.Person, *pluginv1.RequestTitle) (bool, error) {
	return false, nil
}
func (b *both) RequestsUsed(_ context.Context, _ requestsystem.Owner, accountID, days int) (int, error) {
	return accountID * days, nil
}
func (b *both) AskedFor(context.Context, requestsystem.Person, []string) (map[string]bool, error) {
	return b.ofPlugins, nil
}
func (b *both) RequestedBefore(_ context.Context, _ mediarequests.Viewer, titles []mediarequests.WatchlistTitle) (map[mediarequests.WatchlistKey]bool, error) {
	out := map[mediarequests.WatchlistKey]bool{}
	for _, title := range titles {
		out[mediarequests.WatchlistKey{MediaType: title.MediaType, TMDBID: title.TMDBID}] = b.before[title.TMDBID]
	}
	return out, nil
}
func (b *both) RequestFromWatchlist(_ context.Context, _ mediarequests.Viewer, added mediarequests.WatchlistTitle) (mediarequests.RequestState, error) {
	if !added.FollowOnly {
		b.asked = append(b.asked, "create")
	}
	return mediarequests.RequestState{Following: true}, nil
}
func (b *both) RequestQueuedWatchlistTitles(_ context.Context, _ mediarequests.Viewer, titles []mediarequests.WatchlistTitle) error {
	for _, title := range titles {
		b.asked = append(b.asked, strconv.Itoa(title.TMDBID))
	}
	return nil
}

func (b *both) Active(context.Context) (*portal.System, error) {
	if b.inactive {
		return nil, nil
	}
	return &b.system, nil
}
func (b *both) Titles(_ context.Context, _ portal.Viewer, titles []*pluginv1.RequestTitle) ([]portal.Title, error) {
	b.lookups++
	if len(titles) > requestsystem.MaxTitles {
		return nil, requestsystem.ErrTooMany
	}
	out := make([]portal.Title, len(titles))
	for i, title := range titles {
		id, _ := strconv.Atoi(title.GetExternalIds()["tmdb"])
		out[i] = portal.Title{Records: b.records[id], Requestable: id != 666 && id != 667, Closed: id == 667, LimitReached: title.GetMediaType() == b.full || b.room > 0 && len(b.acted) >= b.room}
	}
	return out, nil
}
func (b *both) List(_ context.Context, _ portal.Viewer, _ portal.View, after *requestsystem.Cursor, limit int) ([]*portal.Record, *requestsystem.Cursor, error) {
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
func (b *both) Get(_ context.Context, _ portal.Viewer, id string) (*portal.Record, error) {
	if b.inactive {
		return nil, portal.ErrInactive
	}
	for _, records := range b.records {
		for _, record := range records {
			if record.GetId() == id {
				return record, nil
			}
		}
	}
	return nil, portal.ErrNotFound
}
func (b *both) Act(_ context.Context, _ portal.Viewer, action portal.Action) (*pluginv1.RequestActionResponse, error) {
	b.acted = append(b.acted, action)
	return b.response, nil
}
func (b *both) Delivered(context.Context, *requestsystem.Person, int) ([]*pluginv1.RequestRecord, error) {
	return nil, nil
}
func (b *both) CreateRequest(context.Context, mediarequests.Viewer, mediarequests.CreateRequestInput) (*mediarequests.Request, error) {
	b.asked = append(b.asked, "create")
	return &mediarequests.Request{ID: "1"}, nil
}
func (b *both) Cancel(context.Context, mediarequests.Viewer, string, string) (*mediarequests.Request, error) {
	b.asked = append(b.asked, "cancel")
	return &mediarequests.Request{ID: "1"}, nil
}
func (b *both) ListMine(context.Context, mediarequests.Viewer, mediarequests.ListFilter) ([]*mediarequests.Request, error) {
	return slices.Clone(b.oldList), nil
}
func (b *both) WatchlistRequestStates(_ context.Context, _ mediarequests.Viewer, titles []mediarequests.WatchlistTitle) (map[mediarequests.WatchlistKey]mediarequests.RequestState, error) {
	out := map[mediarequests.WatchlistKey]mediarequests.RequestState{}
	for _, title := range titles {
		state, open := b.old[title.TMDBID]
		if !open {
			state.Requestable = b.library[title.TMDBID] == ""
		}
		out[mediarequests.WatchlistKey{MediaType: title.MediaType, TMDBID: title.TMDBID}] = state
	}
	return out, nil
}
func (b *both) WatchlistRequestsEnabled(context.Context, mediarequests.Viewer) (bool, error) {
	return b.watchlist, nil
}
func (b *both) WithdrawWatchlistRequest(context.Context, mediarequests.Viewer, mediarequests.MediaType, int) error {
	b.asked = append(b.asked, "withdraw")
	return nil
}
func (b *both) AttachLibrary(_ context.Context, reqs ...*mediarequests.Request) error {
	for _, req := range reqs {
		req.LibraryContentID = b.library[req.TMDBID]
	}
	return nil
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
	b := &both{library: map[int]string{5: "content"}, records: map[int][]*portal.Record{
		1: {record(1, waiting, pending)}, 2: {record(2, waiting, granted)}, 3: {record(3, working, granted)},
		5: {record(5, phaseDone, granted)}, 6: {record(6, phaseEnded, declined)}, 7: {record(7, phaseEnded, granted)}, 8: {record(8, phaseRemoved, granted)},
		9: {record(9, pluginv1.RequestPhase_REQUEST_PHASE_ATTENTION, granted)}, 10: {collection},
	}, oldList: []*mediarequests.Request{{ID: "77", TMDBID: 77, Status: mediarequests.StatusQueued, Outcome: mediarequests.OutcomeActive, CreatedAt: time.Unix(1004, 0)}}}
	got, err := b.service().ListMine(t.Context(), me, mediarequests.ListFilter{Limit: 50})
	if err != nil {
		t.Fatal(err)
	}
	want := []struct {
		tmdb  int
		state mediarequests.State
	}{
		{9, mediarequests.StateProcessing}, {7, mediarequests.StateCancelled}, {6, mediarequests.StateDeclined}, {5, mediarequests.StateAvailable},
		{77, mediarequests.StateProcessing}, {3, mediarequests.StateProcessing}, {2, mediarequests.StateApproved}, {1, mediarequests.StatePending},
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
	if got, err = b.service().ListMine(t.Context(), me, mediarequests.ListFilter{Limit: 50, BuiltInOnly: true}); err != nil || len(got) != 1 || got[0].ID != "77" {
		t.Errorf("the built-in system's alone = %v, %v", got, err)
	}
}

// A filter finds a request however many others are newer.
func TestFilteredListReadsFarBack(t *testing.T) {
	b := &both{records: map[int][]*portal.Record{1: {record(1, waiting, pending)}}}
	for id := range 4000 {
		b.records[id+2] = []*portal.Record{record(id+2, phaseDone, granted)}
	}
	got, err := b.service().ListMine(t.Context(), me, mediarequests.ListFilter{Limit: 20, Status: mediarequests.StatusPending})
	if err != nil || len(got) != 1 || got[0].TMDBID != 1 {
		t.Fatalf("the pending request = %v, %v", got, err)
	}
}

// A create goes to the system that runs requests, and to no other.
func TestCreateGoesToOneSystem(t *testing.T) {
	b := &both{response: done(recordID(1)), records: map[int][]*portal.Record{1: {record(1, waiting, pending)}}}
	got, err := b.service().CreateRequest(t.Context(), me, mediarequests.CreateRequestInput{MediaType: movie, TMDBID: 1})
	if err != nil || got.ID != recordID(1) || len(b.asked) != 0 {
		t.Fatalf("CreateRequest = %v, %v; built-in calls %v", got, err, b.asked)
	}
	sent := b.acted[0]
	if sent.Interactive || sent.SubmissionID == "" || sent.TMDBID != 1 || sent.Origin != "direct" {
		t.Errorf("sent %+v", sent)
	}

	b = &both{inactive: true}
	if _, err := b.service().CreateRequest(t.Context(), me, mediarequests.CreateRequestInput{MediaType: movie, TMDBID: 1}); err != nil || !slices.Equal(b.asked, []string{"create"}) {
		t.Errorf("without a plugin = %v, built-in calls %v", err, b.asked)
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
		"own rule":     {refused("too-long", "Films over three hours are not taken."), mediarequests.ErrInvalidState, "Films over three hours are not taken."},
		"needs a form": {&pluginv1.RequestActionResponse{Result: &pluginv1.RequestActionResponse_Form{Form: &pluginv1.RequestForm{}}}, mediarequests.ErrInvalidState, needsChoices},
	} {
		b := &both{response: tc.response}
		_, err := b.service().CreateRequest(t.Context(), me, mediarequests.CreateRequestInput{MediaType: movie, TMDBID: 1})
		if !errors.Is(err, tc.want) || tc.says != "" && err.Error() != tc.says {
			t.Errorf("%s = %v, want %v %q", name, err, tc.want, tc.says)
		}
	}
}

func TestCancelGoesToTheSystemThatHasIt(t *testing.T) {
	mine := record(1, waiting, pending)
	mine.Actions = []*pluginv1.RequestAction{{Id: "withdraw", Kind: kindCancel}}
	b := &both{response: done(recordID(1)), records: map[int][]*portal.Record{1: {mine}, 2: {record(2, working, granted)}}}
	if _, err := b.service().Cancel(t.Context(), me, recordID(1), ""); err != nil || len(b.acted) != 1 || b.acted[0].ID != "withdraw" || b.acted[0].RecordRevision != 1 {
		t.Errorf("cancel = %v, sent %+v", err, b.acted)
	}
	if _, err := b.service().Cancel(t.Context(), me, recordID(2), ""); !errors.Is(err, mediarequests.ErrInvalidState) {
		t.Errorf("cancel of one that offers none = %v", err)
	}
	if _, err := b.service().Cancel(t.Context(), me, "1834729", ""); err != nil || !slices.Equal(b.asked, []string{"cancel"}) || len(b.acted) != 1 {
		t.Errorf("cancel of a built-in request = %v, calls %v", err, b.asked)
	}
	b.inactive = true
	if _, err := b.service().GetRequest(t.Context(), me, recordID(1)); !errors.Is(err, mediarequests.ErrNotFound) {
		t.Errorf("a request of a plugin that is not active = %v, want not found", err)
	}
}

// Titles show the plugin's open request, keep the built-in system's, and can
// be asked for again after a decline, a withdrawal or a deletion.
func TestTitlesShowEitherSystem(t *testing.T) {
	theirs := record(2, working, granted)
	theirs.Mine, theirs.Id = false, ""
	partial := record(4, working, granted)
	partial.Title.MediaType, partial.Seasons = "series", []int32{2}
	b := &both{records: map[int][]*portal.Record{
		1: {record(1, waiting, pending)}, 2: {theirs}, 3: {record(3, phaseRemoved, granted), record(3, phaseEnded, declined)}, 4: {partial},
	}, old: map[int]mediarequests.RequestState{9: {Status: mediarequests.StatusDownloading, RequestID: "9"}}}
	open := mediarequests.RequestState{Requestable: true}
	results := []mediarequests.MediaResult{
		{MediaType: movie, TMDBID: 1, Request: open}, {MediaType: movie, TMDBID: 2, Request: open}, {MediaType: movie, TMDBID: 3, Request: open},
		{MediaType: movie, TMDBID: 9, Request: b.old[9]}, {MediaType: movie, TMDBID: 666, Request: open},
		{MediaType: movie, TMDBID: 667, Request: open},
	}
	if err := b.service().overlay(t.Context(), me, titlesOf(results)); err != nil {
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
	if got := results[3].Request; got.RequestID != "9" {
		t.Errorf("a built-in request = %+v", got)
	}
	if got := results[4].Request; got.Requestable || got.Reason != "blocked" {
		t.Errorf("a title the viewer may not ask for = %+v", got)
	}
	if got := results[5].Request; got.Requestable || got.Reason != "requests_disabled" {
		t.Errorf("a title nobody can ask for = %+v", got)
	}

	// The plugin's limit decides, for the title's own media type.
	b.full = "series"
	mixed := []mediarequests.MediaResult{{MediaType: series, TMDBID: 5, Request: open}, {MediaType: movie, TMDBID: 5, Request: open}}
	if err := b.service().overlay(t.Context(), me, titlesOf(mixed)); err != nil || mixed[0].Request.Requestable || mixed[0].Request.Reason != "quota_exceeded" || !mixed[1].Request.Requestable {
		t.Errorf("with no series left: %+v and %+v, %v", mixed[0].Request, mixed[1].Request, err)
	}
	b.full = ""

	page := title{mediaType: series, tmdbID: 4, state: &mediarequests.RequestState{Requestable: true}, seasons: []mediarequests.RequestSeason{{Number: 1}, {Number: 2}}}
	if err := b.service().overlay(t.Context(), me, []title{page}); err != nil || page.seasons[0].Requested || !page.seasons[1].Requested {
		t.Errorf("seasons = %+v, %v", page.seasons, err)
	}

	many := make([]mediarequests.MediaResult, 250)
	for i := range many {
		many[i] = mediarequests.MediaResult{MediaType: movie, TMDBID: i + 1, Request: open}
	}
	if err := b.service().overlay(t.Context(), me, titlesOf(many)); err != nil || many[0].Request.Status == "" {
		t.Errorf("a page of 250 titles = %+v, %v", many[0].Request, err)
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
	b := &both{watchlist: true, room: 9, response: done(recordID(6)), library: map[int]string{4: "content"}, records: map[int][]*portal.Record{3: {open}, 5: {theirs}},
		before: map[int]bool{1: true}, ofPlugins: map[string]bool{"movie:tmdb:2": true, "movie:tmdb:80": true},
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

	// The built-in system does not know what a plugin was asked for.
	b.inactive = true
	if err := b.service().RequestQueuedWatchlistTitles(t.Context(), me, queue); err != nil || !slices.Equal(b.asked, []string{"3", "4", "5", "6", "7", "9"}) {
		t.Fatalf("after switching back the built-in system was given %v, %v", b.asked, err)
	}
	b.inactive, b.asked = false, nil

	b.watchlist, b.acted = false, nil
	if state, err := b.service().RequestFromWatchlist(t.Context(), me, queue[5]); err != nil || len(b.acted) != 0 || !state.Requestable {
		t.Errorf("a profile that opted out = %+v, %v; sent %v", state, err, b.acted)
	}
	b.watchlist, b.response = true, refused("own-rule", "No.")
	if state, err := b.service().RequestFromWatchlist(t.Context(), me, queue[5]); err != nil || !state.Requestable {
		t.Errorf("a refusal = %+v, %v; want the entry kept", state, err)
	}
	b.inactive = true // its requests wait, and so does what it has to know
	if err := b.service().WithdrawWatchlistRequest(t.Context(), me, movie, 3); err != nil || !slices.Equal(b.left, []int{3}) || !slices.Equal(b.asked, []string{"withdraw"}) {
		t.Errorf("removal = %v; plugin told %v, built-in %v", err, b.left, b.asked)
	}
}

// The provider can import a title again after its library copy was removed.
// Only someone adding the title themselves may ask for it again.
func TestWatchlistImportRespectsRequestHistory(t *testing.T) {
	b := &both{watchlist: true, room: 1, response: done(recordID(1)), ofPlugins: map[string]bool{"movie:tmdb:1": true}}
	title := mediarequests.WatchlistTitle{MediaType: movie, TMDBID: 1, Synced: true}
	if _, err := b.service().RequestFromWatchlist(t.Context(), me, title); err != nil || len(b.acted) != 0 {
		t.Fatalf("automatic import made %d requests, error %v", len(b.acted), err)
	}
	// Switching back to built-in requests still allows a follow, never a new order.
	b.inactive = true
	if state, err := b.service().RequestFromWatchlist(t.Context(), me, title); err != nil || !state.Following || len(b.asked) != 0 {
		t.Errorf("after switching back: state %+v, calls %v, error %v", state, b.asked, err)
	}
	b.inactive = false
	title.Synced = false
	if _, err := b.service().RequestFromWatchlist(t.Context(), me, title); err != nil || len(b.acted) != 1 {
		t.Errorf("manual add made %d requests, error %v", len(b.acted), err)
	}
}

type manualStore struct{ mediarequests.Store }

func (manualStore) GetSettings(context.Context) (mediarequests.Settings, error) {
	return mediarequests.Settings{RequestsEnabled: true}, nil
}

func TestSeasonSupportFollowsTheSystemThatTakesRequests(t *testing.T) {
	b := &both{system: portal.System{Ready: true, MediaTypes: []string{"movie"}}}
	service := New(mediarequests.NewService(manualStore{}, nil, nil), b, b)
	check := func(want bool) {
		t.Helper()
		status, err := service.GetFeatureStatus(t.Context(), me)
		if err != nil || status.MissingSeasonsRequestable != want {
			t.Fatalf("can request missing seasons = %t, %v, want %t", status.MissingSeasonsRequestable, err, want)
		}
	}
	check(false)
	b.system.MediaTypes = []string{"series"}
	check(true)
	b.system.Ready = false
	check(false)
	b.inactive = true
	check(true)
}

func TestUsageIsOfTheSystemThatTakesRequests(t *testing.T) {
	if used, ok, err := (&both{}).service().used(t.Context(), 3, 7); used != 21 || !ok || err != nil {
		t.Errorf("with a plugin: used %d, %t, %v; want what the plugin was asked for", used, ok, err)
	}
	if _, ok, err := (&both{inactive: true}).service().used(t.Context(), 3, 7); ok || err != nil {
		t.Errorf("without a plugin: %t, %v; want the built-in system to count its own", ok, err)
	}
}
