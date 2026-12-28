package requestsystem_test

import (
	"context"
	"slices"
	"strconv"
	"testing"

	"github.com/google/uuid"
	"google.golang.org/protobuf/types/known/structpb"

	v1 "github.com/Silo-Server/silo-plugin-sdk/pkg/pluginproto/silo/plugin/v1"
	contract "github.com/Silo-Server/silo-plugin-sdk/pkg/pluginsdk/requestsystem"

	"github.com/Silo-Server/silo-server/internal/access"
	"github.com/Silo-Server/silo-server/internal/auth"
	"github.com/Silo-Server/silo-server/internal/pluginhost"
	"github.com/Silo-Server/silo-server/internal/requestsystem"
	"github.com/Silo-Server/silo-server/internal/requestsystem/events"
	"github.com/Silo-Server/silo-server/internal/requestsystem/library"
	"github.com/Silo-Server/silo-server/internal/requestsystem/manual"
	"github.com/Silo-Server/silo-server/internal/userstore/pgstore"
)

// A title can be on the server before it becomes visible to the requester.
type manualLibrary struct {
	visibleTo string
	copy      *v1.LibraryTitleFacts
	notices   []string
}

func (l *manualLibrary) GetLibraryFacts(_ context.Context, _ requestsystem.Owner, req *v1.GetLibraryFactsRequest) (*v1.GetLibraryFactsResponse, error) {
	facts := l.copy
	if req.GetProfileId() != "" && req.GetProfileId() != l.visibleTo {
		facts = &v1.LibraryTitleFacts{}
	}
	return &v1.GetLibraryFactsResponse{Titles: []*v1.LibraryTitleFacts{facts}}, nil
}

func (l *manualLibrary) NotifyRequest(_ context.Context, _ requestsystem.Owner, req *v1.NotifyRequestRequest) error {
	l.notices = append(l.notices, req.Audience+"/"+req.Kind)
	return contract.ValidateNotification(req)
}

func TestManualRequestsDB(t *testing.T) {
	w := newWorld(t)
	w.owner = manual.Owner
	t.Cleanup(func() {
		for _, table := range []string{"request_system_library", "request_system_events", "request_system_turns"} {
			if _, err := w.pool.Exec(context.Background(), "DELETE FROM "+table+" WHERE plugin_id=$1", w.owner.PluginID); err != nil {
				t.Error(err)
			}
		}
	})
	w.store.UseLibrary(library.Complete)
	user := w.person(grants{"request": {Level: needsApproval}})
	admin := w.person(grants{"request.approve": {Level: allowed}})
	lib := &manualLibrary{copy: &v1.LibraryTitleFacts{}}
	p := manual.New(pluginhost.RequestServices{RequestRecordStore: w.store, RequestLibrary: lib, RequestNotifier: lib})
	act := func(req *v1.RequestActionRequest) *v1.RequestActionResponse {
		t.Helper()
		response, err := w.store.Act(t.Context(), w.owner, p, req, requestsystem.Source{})
		if err != nil {
			t.Fatal(err)
		}
		return response
	}
	event := func(e *v1.RequestEvent) {
		t.Helper()
		e.Id = uuid.NewString()
		response, err := p.Handle(t.Context(), []*v1.RequestEvent{e})
		if err != nil || !slices.Contains(response.GetHandledIds(), e.Id) {
			t.Fatalf("event not handled: %v, %v", response, err)
		}
	}

	title := &v1.RequestTitle{MediaType: "series", Name: "Test", ExternalIds: map[string]string{"tmdb": strconv.Itoa(user.AccountID)}}
	req := action(user, create, &v1.RequestRecord{Title: title}, uuid.NewString())
	req.Viewer.Grants = []*v1.RequestGrant{{Key: "request", Level: needsApproval}}
	req.TitleSeasons = []*v1.RequestTitleSeason{{Number: 1}, {Number: 2}}
	req.Preview, req.Interactive = true, true
	if len(act(req).GetForm().GetFields()) == 0 {
		t.Fatal("no season picker")
	}
	req.Seasons = []int32{1}
	if form := act(req).GetForm(); form == nil || len(form.GetFields()) != 0 {
		t.Error("the season already chosen on a catalog card was editable")
	}
	req.Values, _ = structpb.NewStruct(map[string]any{"seasons": []any{"2"}})
	if act(req).GetRefused() == nil {
		t.Fatal("form values could override an explicit season request")
	}
	req.Seasons, req.Preview = nil, false
	submit := act(req)
	if len(submit.GetDone().GetRecordIds()) != 1 {
		t.Fatalf("season not requested: %v", submit)
	}
	r := w.get(submit.GetDone().GetRecordIds()[0])
	if r.Approval != pending || !slices.Equal(r.Seasons, []int32{2}) {
		t.Fatalf("approval or selected season lost: %v", r)
	}

	req.IdempotencyKey = uuid.NewString()
	if act(req).GetRefused().GetCode() != contract.RefusedRequested {
		t.Fatal("an open request did not block another for the same title")
	}

	change := action(admin, approve, r, uuid.NewString())
	change.ActionId = "approve"
	w.perms.set(user, nil)
	if act(change).GetRefused() == nil || w.get(r.Id).Approval != pending {
		t.Fatal("approved a request after its owner lost access")
	}
	w.perms.set(user, basic())
	change.IdempotencyKey = uuid.NewString()
	if act(change).GetDone() == nil || w.get(r.Id).Approval != granted {
		t.Fatal("request not approved")
	}

	present := []*v1.LibraryFileFacts{{Height: 1080}}
	lib.copy = &v1.LibraryTitleFacts{Present: true, Seasons: []*v1.LibrarySeasonFacts{
		{Number: 1, Episodes: []*v1.LibraryEpisodeFacts{{Files: present}}},
		{Number: 2, Episodes: []*v1.LibraryEpisodeFacts{{AirDate: "2000-01-01", Files: present}, {AirDate: "2000-01-02"}}},
	}}
	changed := &v1.RequestEvent{Event: &v1.RequestEvent_LibraryChanged{LibraryChanged: title}}
	lib.visibleTo = user.ProfileID
	event(changed)
	lib.copy.Seasons[1].Episodes[1].Files = present
	lib.visibleTo = admin.ProfileID
	event(changed)
	if !contract.OpenPhase(w.get(r.Id).Phase) {
		t.Fatal("finished with an incomplete or hidden season")
	}
	lib.visibleTo = user.ProfileID
	event(changed)
	event(changed)
	if got := w.get(r.Id); got.Phase != done || len(got.Actions) != 0 ||
		!slices.Equal(lib.notices, []string{"approvers/submitted", "requester/approved", "requester/available"}) {
		t.Fatalf("delivery: %v, notices: %v", got, lib.notices)
	}
	lib.copy.Seasons = lib.copy.Seasons[:1]
	lib.copy.Settling = true
	event(changed)
	if w.get(r.Id).Phase != done {
		t.Fatal("file replacement marked as deletion")
	}
	lib.copy.Settling = false
	event(changed)
	if w.get(r.Id).Phase != removed {
		t.Fatal("another season hid the removal")
	}

	// A removed season is requestable again. The previous record and a
	// declined retry must not prevent another request for that season.
	w.perms.set(user, grants{"request": {Level: needsApproval}})
	req.Seasons, req.Values = []int32{2}, nil
	askAgain := func() *v1.RequestRecord {
		t.Helper()
		req.IdempotencyKey = uuid.NewString()
		saved := act(req)
		if len(saved.GetDone().GetRecordIds()) != 1 {
			t.Fatalf("request refused: %v", saved)
		}
		return w.get(saved.GetDone().RecordIds[0])
	}
	again := askAgain()
	reject := action(admin, decline, again, uuid.NewString())
	reject.ActionId = "decline"
	reject.Values, _ = structpb.NewStruct(map[string]any{"reason": "Unavailable"})
	if act(reject).GetDone() == nil || w.get(again.Id).Approval != declined || w.get(again.Id).Reason != "Unavailable" {
		t.Fatal("declining a manual request lost the decision or reason")
	}
	again = askAgain()
	removedFromList := &v1.RequestWatchlistRemoved{AccountId: r.AccountId, ProfileId: r.ProfileId, Title: title}
	removal := &v1.RequestEvent{Event: &v1.RequestEvent_WatchlistRemoved{WatchlistRemoved: removedFromList}}
	event(removal)
	if w.get(again.Id).Phase != waiting {
		t.Fatal("watchlist removal cancelled a direct request")
	}
	stop := action(user, cancel, again, uuid.NewString())
	stop.ActionId = "cancel"
	if act(stop).GetDone() == nil || w.get(again.Id).Phase != ended || w.get(r.Id).Phase != removed {
		t.Fatal("cancelling a new request changed an earlier one")
	}

	req.Origin = "watchlist"
	auto := askAgain()
	removedFromList.ProfileId = w.profile(user.AccountID, basic()).ProfileID
	event(removal)
	if w.get(auto.Id).Phase != waiting {
		t.Fatal("a different profile cancelled a watchlist request")
	}
	removedFromList.ProfileId = r.ProfileId
	event(removal)
	if w.get(auto.Id).Phase != ended {
		t.Fatal("watchlist request was not withdrawn")
	}
	req.Origin = ""

	// A missing season can be listed by TMDB before it exists in the catalog.
	show := uuid.NewString()
	var folder int
	if err := w.pool.QueryRow(t.Context(), "INSERT INTO media_folders(type,name,enabled) VALUES ('series',$1,true) RETURNING id", show).Scan(&folder); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		for _, query := range []string{
			"DELETE FROM media_items WHERE content_id=$1",
			"DELETE FROM media_folders WHERE name=$1",
		} {
			if _, err := w.pool.Exec(context.Background(), query, show); err != nil {
				t.Error(err)
			}
		}
	})
	w.exec(`INSERT INTO media_items(content_id,type,title,tmdb_id,status) VALUES ($1,'series','Test',$2,'matched')`, show, title.ExternalIds["tmdb"])
	w.exec(`INSERT INTO media_item_libraries(content_id,media_folder_id) VALUES ($1,$2)`, show, folder)
	w.exec(`INSERT INTO episodes(content_id,series_id,season_number,episode_number,title,air_date) VALUES ($1||'-e1',$1,1,1,'First',current_date-3)`, show)
	w.exec(`INSERT INTO media_files(media_folder_id,content_id,episode_id,file_path) VALUES ($1,$2,$2||'-e1',$2||'.mkv')`, folder, show)
	scopes := access.NewResolver(auth.NewUserRepository(w.pool), pgstore.NewPostgresProvider(w.pool), nil)
	p = manual.New(pluginhost.RequestServices{RequestRecordStore: w.store, RequestLibrary: library.NewFacts(w.pool, scopes), RequestNotifier: lib})
	req.Seasons, req.Preview = nil, true
	form := act(req).GetForm()
	if len(form.GetFields()) != 1 || len(form.Fields[0].Options) != 2 || form.Fields[0].Options[0].DisabledReason == "" || form.Fields[0].Options[1].DisabledReason != "" {
		t.Errorf("season 2 missing from the catalog should be requestable, got %v", form)
	}

	// Aired seasons with missing metadata prevent whole-series delivery,
	// both before and after approval. The due event must still be acknowledged.
	req.Preview = false
	w.exec(`INSERT INTO seasons(content_id,series_id,season_number,air_date) VALUES ($1||'-s2',$1,2,current_date-1)`, show)
	whole := askAgain()
	checkDue := func() {
		t.Helper()
		if n, err := w.store.DeliverDue(t.Context(), w.owner, p, false, lease); err != nil || n != 1 {
			t.Fatalf("due events delivered: %d, %v", n, err)
		}
		if got := w.get(whole.Id); got.Phase != waiting || got.DueAt != nil {
			t.Fatalf("request should wait for a library change: %v", got)
		}
	}
	checkDue()
	change = action(admin, approve, whole, uuid.NewString())
	change.ActionId = "approve"
	if act(change).GetDone() == nil {
		t.Fatal("whole series not approved")
	}
	checkDue()
	watcher, outbox := library.NewWatcher(w.pool), events.NewOutbox(w.pool)
	sweep := func() {
		t.Helper()
		w.exec(`UPDATE request_system_turns SET swept_at = NULL WHERE plugin_id=$1`, w.owner.PluginID)
		if _, err := watcher.Sweep(t.Context(), w.owner); err != nil {
			t.Fatal(err)
		}
		if _, err := outbox.Deliver(t.Context(), w.owner, func(context.Context) (requestsystem.Plugin, error) { return p, nil }, lease); err != nil {
			t.Fatal(err)
		}
	}
	sweep()
	if !contract.OpenPhase(w.get(whole.Id).Phase) {
		t.Fatal("season with missing metadata marked available")
	}
	w.exec(`UPDATE seasons SET air_date = current_date+1 WHERE series_id=$1`, show)
	sweep()
	if w.get(whole.Id).Phase != done {
		t.Error("corrected metadata did not trigger delivery")
	}

	// An order already in progress when imported survives watchlist removal.
	req.Origin, req.Title, req.TitleSeasons = "watchlist", movie(strconv.Itoa(user.AccountID)), nil
	removedFromList.Title = req.Title
	w.perms.set(user, basic())
	order := askAgain()
	w.must("", updating(with(order, working)))
	event(removal)
	if w.get(order.Id).Phase != working {
		t.Fatal("watchlist removal cancelled work in progress")
	}
}
