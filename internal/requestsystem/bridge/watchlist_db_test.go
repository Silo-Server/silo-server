package bridge

import (
	"bytes"
	"context"
	"errors"
	"os"
	"strconv"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	pluginv1 "github.com/Silo-Server/silo-plugin-sdk/pkg/pluginproto/silo/plugin/v1"
	contract "github.com/Silo-Server/silo-plugin-sdk/pkg/pluginsdk/requestsystem"

	mediarequests "github.com/Silo-Server/silo-server/internal/requests"
	"github.com/Silo-Server/silo-server/internal/requestsystem"
	"github.com/Silo-Server/silo-server/internal/requestsystem/events"
	"github.com/Silo-Server/silo-server/internal/requestsystem/portal"
	"github.com/Silo-Server/silo-server/internal/secret"
)

// stored is the bridge over the real request store and event outbox. The
// plugin makes one request per person and title, and ends it when the title
// leaves their watchlist.
type stored struct {
	*both
	*requestsystem.Store
	requestsystem.Plugin
	t     *testing.T
	pool  *pgxpool.Pool
	owner requestsystem.Owner
	down  bool
	hands chan chan struct{} // gets a channel to close for each removal held
}

type everyone struct{}

func (everyone) ResolveGrants(context.Context, pgx.Tx, requestsystem.Owner, requestsystem.Person, string) (map[string]requestsystem.Grant, error) {
	return map[string]requestsystem.Grant{requestsystem.PermissionRequest: {Level: pluginv1.RequestPermissionLevel_REQUEST_PERMISSION_LEVEL_ALLOWED}}, nil
}

func newStored(t *testing.T) *stored {
	t.Helper()
	dsn := os.Getenv("SILO_TEST_DATABASE_URL")
	if dsn == "" {
		t.Skip("SILO_TEST_DATABASE_URL is not set")
	}
	pool, err := pgxpool.New(t.Context(), dsn)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(pool.Close)
	cipher, err := secret.New(bytes.Repeat([]byte("k"), secret.MinMasterKeyLen))
	if err != nil {
		t.Fatal(err)
	}
	s := &stored{both: &both{watchlist: true}, Store: requestsystem.NewStore(pool, cipher, everyone{}), t: t, pool: pool,
		owner: requestsystem.Owner{PluginID: "test." + uuid.NewString(), CapabilityID: "requests"}}
	t.Cleanup(func() {
		for _, table := range []string{"request_system_events", "request_system_turns"} {
			s.exec(`DELETE FROM `+table+` WHERE plugin_id = $1`, s.owner.PluginID)
		}
	})
	return s
}

func (s *stored) exec(query string, args ...any) {
	s.t.Helper()
	if _, err := s.pool.Exec(context.WithoutCancel(s.t.Context()), query, args...); err != nil {
		s.t.Fatal(err)
	}
}

func (s *stored) person() mediarequests.Viewer {
	s.t.Helper()
	name := "watchlist-" + uuid.NewString()
	viewer := mediarequests.Viewer{ProfileID: uuid.NewString()}
	if err := s.pool.QueryRow(s.t.Context(), `INSERT INTO users (username, email, password_hash, role) VALUES ($1, $2, 'x', 'user') RETURNING id`,
		name, name+"@example.test").Scan(&viewer.UserID); err != nil {
		s.t.Fatal(err)
	}
	s.t.Cleanup(func() { s.exec(`DELETE FROM users WHERE id = $1`, viewer.UserID) })
	s.exec(`INSERT INTO user_profiles (user_id, id, name) VALUES ($1, $2, $2)`, viewer.UserID, viewer.ProfileID)
	return viewer
}

func (s *stored) bridge() *Service { return &Service{builtIn: s.both, system: s, records: s} }

// The bridge's view of the portal and the store.

func (s *stored) Active(ctx context.Context) (*portal.System, error) { return s.both.Active(ctx) }
func (s *stored) Get(ctx context.Context, viewer portal.Viewer, id string) (*portal.Record, error) {
	return s.both.Get(ctx, viewer, id)
}
func (s *stored) List(ctx context.Context, viewer portal.Viewer, view portal.View, after *requestsystem.Cursor, limit int) ([]*portal.Record, *requestsystem.Cursor, error) {
	return s.both.List(ctx, viewer, view, after, limit)
}
func (s *stored) RequestsUsed(context.Context, requestsystem.Owner, int, int) (int, error) {
	return 0, nil
}
func (s *stored) AskedFor(ctx context.Context, person requestsystem.Person, keys []string) (map[string]bool, error) {
	return s.Store.AskedFor(ctx, person, keys)
}
func (s *stored) KeepWatchlisted(ctx context.Context, person requestsystem.Person, title *pluginv1.RequestTitle) (bool, error) {
	return s.Store.KeepWatchlisted(ctx, person, title)
}
func (s *stored) WatchlistRemoved(ctx context.Context, person requestsystem.Person, title *pluginv1.RequestTitle) error {
	return events.WatchlistRemoved(ctx, s.pool, person, title.GetMediaType(), title.GetExternalIds())
}
func (s *stored) Titles(ctx context.Context, viewer portal.Viewer, titles []*pluginv1.RequestTitle) ([]portal.Title, error) {
	found, err := s.TitleRecords(ctx, s.owner, titles)
	out := make([]portal.Title, len(found))
	for i, records := range found {
		out[i].Requestable = true
		for _, record := range records {
			if record.GetProfileId() == viewer.ProfileID {
				out[i].Records = append(out[i].Records, &portal.Record{RequestRecord: record, Mine: true})
			}
		}
	}
	return out, err
}
func (s *stored) Act(ctx context.Context, viewer portal.Viewer, action portal.Action) (*pluginv1.RequestActionResponse, error) {
	return s.Store.Act(ctx, s.owner, plugin{s}, &pluginv1.RequestActionRequest{
		ActionId: action.ID, Kind: action.Kind, IdempotencyKey: action.SubmissionID, Origin: action.Origin, Title: titleRef(mediarequests.MediaType(action.MediaType), action.TMDBID),
		Viewer: &pluginv1.RequestViewer{AccountId: strconv.Itoa(viewer.UserID), ProfileId: viewer.ProfileID},
	}, requestsystem.Source{})
}

// plugin is what stored hands requests and events to.
type plugin struct{ *stored }

func (p plugin) open(ctx context.Context, title *pluginv1.RequestTitle, profile string) (*pluginv1.RequestRecord, error) {
	found, _, err := p.FindRecords(ctx, p.owner, &pluginv1.FindRequestRecordsRequest{By: &pluginv1.FindRequestRecordsRequest_Title{Title: title}, OpenOnly: true})
	for _, record := range found {
		if record.GetProfileId() == profile {
			return record, err
		}
	}
	return nil, err
}

func (p plugin) commit(ctx context.Context, token string, write *pluginv1.RequestRecordWrite) ([]string, error) {
	response, err := p.Commit(ctx, p.owner, &pluginv1.CommitRequestRecordsRequest{ActToken: token, Writes: []*pluginv1.RequestRecordWrite{write}})
	if err != nil || response.GetProblem() != nil {
		return nil, errors.Join(err, errors.New(response.GetProblem().String()))
	}
	return []string{response.GetRecords()[0].GetId()}, nil
}

func (p plugin) Act(ctx context.Context, req *pluginv1.RequestActionRequest) (*pluginv1.RequestActionResponse, error) {
	if record, err := p.open(ctx, req.GetTitle(), req.GetViewer().GetProfileId()); err != nil || record != nil {
		return refused(contract.RefusedRequested, "Already requested."), err
	}
	ids, err := p.commit(ctx, req.GetActToken(), &pluginv1.RequestRecordWrite{Write: &pluginv1.RequestRecordWrite_Create{
		Create: &pluginv1.RequestRecord{Title: req.GetTitle(), Phase: waiting},
	}})
	return done(ids...), err
}

func (p plugin) Handle(ctx context.Context, batch []*pluginv1.RequestEvent) (*pluginv1.HandleRequestEventsResponse, error) {
	if p.down {
		return nil, errors.New("the plugin is down")
	}
	out := &pluginv1.HandleRequestEventsResponse{}
	for _, event := range batch {
		removal := event.GetWatchlistRemoved()
		record, err := p.open(ctx, removal.GetTitle(), removal.GetProfileId())
		if err != nil {
			return nil, err
		}
		if p.hands != nil {
			resume := make(chan struct{})
			p.hands <- resume
			<-resume
		}
		if record != nil {
			record.Phase = pluginv1.RequestPhase_REQUEST_PHASE_ENDED
			if _, err := p.commit(ctx, "", &pluginv1.RequestRecordWrite{Write: &pluginv1.RequestRecordWrite_Update{Update: record}}); err != nil {
				return nil, err
			}
		}
		out.HandledIds = append(out.HandledIds, event.GetId())
	}
	return out, nil
}

// Steps of a test. Every one is about the same film.

const film = 603

func (s *stored) add(who mediarequests.Viewer) mediarequests.RequestState {
	s.t.Helper()
	state, err := s.bridge().RequestFromWatchlist(s.t.Context(), who, mediarequests.WatchlistTitle{MediaType: movie, TMDBID: film})
	if err != nil {
		s.t.Fatal(err)
	}
	return state
}

func (s *stored) remove(who mediarequests.Viewer) {
	s.t.Helper()
	if err := s.bridge().WithdrawWatchlistRequest(s.t.Context(), who, movie, film); err != nil {
		s.t.Fatal(err)
	}
}

func (s *stored) deliver() error {
	_, err := events.NewOutbox(s.pool).Deliver(context.WithoutCancel(s.t.Context()), s.owner, func(context.Context) (requestsystem.Plugin, error) { return plugin{s}, nil }, 10*time.Second)
	return err
}

// hears delivers what waits for the plugin and expects it to be taken.
func (s *stored) hears() {
	s.t.Helper()
	s.now()
	if err := s.deliver(); err != nil {
		s.t.Fatal(err)
	}
}

// now ends the time a plugin that failed is left alone for.
func (s *stored) now() {
	s.t.Helper()
	s.exec(`UPDATE request_system_turns SET retry_at = NULL WHERE plugin_id = $1`, s.owner.PluginID)
	s.exec(`UPDATE request_system_events SET retry_at = now() WHERE plugin_id = $1`, s.owner.PluginID)
}

// held starts a delivery and returns once the plugin has a removal in hand. It
// goes on when finish is called, which also waits for the delivery to end.
func (s *stored) held() (finish func()) {
	s.t.Helper()
	s.hands = make(chan chan struct{})
	delivered := make(chan error, 1)
	go func() { delivered <- s.deliver() }()
	resume := <-s.hands
	return func() {
		s.t.Helper()
		close(resume)
		if err := <-delivered; err != nil {
			s.t.Error(err)
		}
	}
}

// adding is add by someone who may leave before the answer.
func (s *stored) adding(ctx context.Context, who mediarequests.Viewer) <-chan error {
	added := make(chan error, 1)
	go func() {
		_, err := s.bridge().RequestFromWatchlist(ctx, who, mediarequests.WatchlistTitle{MediaType: movie, TMDBID: film})
		added <- err
	}()
	return added
}

// requested returns the person's open request for the film, "" for none.
func (s *stored) requested(who mediarequests.Viewer) string {
	s.t.Helper()
	record, err := plugin{s}.open(s.t.Context(), titleRef(movie, film), who.ProfileID)
	if err != nil {
		s.t.Fatal(err)
	}
	return record.GetId()
}

// A title that is back on the watchlist is wanted, whatever the plugin has
// still to hear about its removal.
func TestTitleBackOnTheWatchlistStaysRequestedDB(t *testing.T) {
	t.Run("before the plugin hears of the removal", func(t *testing.T) {
		s := newStored(t)
		who := s.person()
		s.add(who)
		first := s.requested(who)
		s.remove(who)
		if state := s.add(who); string(state.RequestID) != first {
			t.Fatalf("back on the watchlist = %+v, want request %s", state, first)
		}
		s.hears()
		if got := s.requested(who); got != first {
			t.Fatalf("open request %q, want %q as before", got, first)
		}
		// Taking it off once more counts.
		s.remove(who)
		s.hears()
		if got := s.requested(who); got != "" {
			t.Fatalf("request %s outlived the second removal", got)
		}
	})
	t.Run("another person's removal stands", func(t *testing.T) {
		s := newStored(t)
		stays, leaves := s.person(), s.person()
		for _, who := range []mediarequests.Viewer{stays, leaves} {
			s.add(who)
			s.remove(who)
		}
		first := s.requested(stays)
		s.add(stays)
		s.hears()
		if got := s.requested(stays); got != first {
			t.Errorf("open request %q, want %q", got, first)
		}
		if got := s.requested(leaves); got != "" {
			t.Errorf("request %s is still open for the one who gave the title up", got)
		}
	})
	t.Run("while the plugin is down", func(t *testing.T) {
		s := newStored(t)
		who := s.person()
		s.add(who)
		first := s.requested(who)
		s.remove(who)
		s.down = true
		for range 3 {
			s.now()
			if s.deliver() == nil {
				t.Fatal("a plugin that is down took the removal")
			}
		}
		s.add(who)
		s.down = false
		s.hears()
		if got := s.requested(who); got != first {
			t.Fatalf("open request %q, want %q", got, first)
		}
	})
	t.Run("while another system runs requests", func(t *testing.T) {
		s := newStored(t)
		who := s.person()
		s.add(who)
		first := s.requested(who)
		s.remove(who)
		s.inactive = true
		s.add(who)
		s.inactive = false
		s.hears()
		if got := s.requested(who); got != first {
			t.Fatalf("open request %q, want %q", got, first)
		}
	})
	t.Run("asked for by hand", func(t *testing.T) {
		s := newStored(t)
		who := s.person()
		s.add(who)
		first := s.requested(who)
		s.remove(who)
		if _, err := s.bridge().CreateRequest(t.Context(), who, mediarequests.CreateRequestInput{MediaType: movie, TMDBID: film}); !errors.Is(err, mediarequests.ErrAlreadyRequested) {
			t.Fatalf("CreateRequest = %v, want it requested already", err)
		}
		s.hears()
		if got := s.requested(who); got != first {
			t.Fatalf("open request %q, want %q", got, first)
		}
	})
	t.Run("while the plugin deals with the removal", func(t *testing.T) {
		s := newStored(t)
		who := s.person()
		s.add(who)
		first := s.requested(who)
		s.remove(who)
		finish := s.held()
		// Another server cleans up after an administrator switched systems.
		if err := events.NewOutbox(s.pool).KeepOnly(t.Context(), nil); err != nil {
			t.Fatal(err)
		}
		added := s.adding(t.Context(), who)
		// An add that does not wait is over by now. One that only starts later
		// finds the request ended, which is as good.
		select {
		case err := <-added:
			t.Errorf("did not wait for the plugin: %v", err)
			added = s.adding(t.Context(), who)
		case <-time.After(200 * time.Millisecond):
		}
		finish()
		if err := <-added; err != nil {
			t.Fatal(err)
		}
		if got := s.requested(who); got == "" || got == first {
			t.Fatalf("open request %q, want a new one after %q", got, first)
		}
	})
	t.Run("someone who leaves, and comes back", func(t *testing.T) {
		for _, back := range []bool{false, true} {
			s := newStored(t)
			who := s.person()
			s.add(who)
			first := s.requested(who)
			s.remove(who)
			finish := s.held()
			ctx, leave := context.WithCancel(t.Context())
			adds := []<-chan error{s.adding(ctx, who)}
			time.AfterFunc(100*time.Millisecond, leave)
			<-ctx.Done()
			if back {
				adds = append(adds, s.adding(t.Context(), who))
			}
			select {
			case err := <-adds[len(adds)-1]:
				t.Errorf("back %v: did not wait for the plugin: %v", back, err)
			case <-time.After(200 * time.Millisecond):
				finish()
				for _, added := range adds {
					if err := <-added; err != nil {
						t.Errorf("back %v: %v", back, err)
					}
				}
			}
			if got := s.requested(who); got == "" || got == first {
				t.Errorf("back %v: open request %q, want a new one after %q", back, got, first)
			}
		}
	})
	t.Run("the plugin is busy with someone else", func(t *testing.T) {
		s := newStored(t)
		who, other := s.person(), s.person()
		for _, person := range []mediarequests.Viewer{who, other} {
			s.add(person)
			s.remove(person)
		}
		first := s.requested(who)
		// The plugin did not take this removal before, and hears of it later.
		s.exec(`UPDATE request_system_events SET retry_at = now() + interval '1 hour' WHERE plugin_id = $1 AND user_id = $2`, s.owner.PluginID, who.UserID)
		finish := s.held()
		defer finish()
		select {
		case err := <-s.adding(t.Context(), who):
			if got := s.requested(who); err != nil || got != first {
				t.Errorf("open request %q, %v; want %q", got, err, first)
			}
		case <-time.After(5 * time.Second):
			t.Error("waited for a removal that is not theirs")
		}
	})
}
