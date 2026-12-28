package watchtogether

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/Silo-Server/silo-server/internal/database/databasetest"
	"github.com/Silo-Server/silo-server/internal/models"
	"github.com/Silo-Server/silo-server/internal/playback"
)

const (
	guestsOnSQL  = `INSERT INTO server_settings (key, value) VALUES ('watch_party.guests_enabled', 'true') ON CONFLICT (key) DO UPDATE SET value = 'true'`
	guestsOffSQL = `UPDATE server_settings SET value = 'false' WHERE key = 'watch_party.guests_enabled'`
)

// partyGuestFixture is a playing room of a host whose account may invite
// guests, on a server that allows them.
type partyGuestFixture struct {
	t         *testing.T
	pool      *pgxpool.Pool
	s         *Service
	hostID    int
	groupID   int64
	folderID  int
	fileID    int
	roomID    string
	login     string
	sessionID string
	stream    string // a guest's session, where a test has one
}

func newPartyGuestFixture(t *testing.T, pool *pgxpool.Pool) *partyGuestFixture {
	t.Helper()
	f := &partyGuestFixture{t: t, pool: pool, roomID: uuid.NewString(), login: uuid.NewString(), sessionID: uuid.NewString()}
	f.exec(guestsOnSQL)
	name := "party-guests-" + f.roomID
	if err := pool.QueryRow(t.Context(), `INSERT INTO access_groups (name) VALUES ($1) RETURNING id`, name).Scan(&f.groupID); err != nil {
		t.Fatal(err)
	}
	if err := pool.QueryRow(t.Context(), `INSERT INTO users (username, role, access_group_id) VALUES ($1, 'user', $2) RETURNING id`, name, f.groupID).Scan(&f.hostID); err != nil {
		t.Fatal(err)
	}
	if err := pool.QueryRow(t.Context(), `INSERT INTO media_folders (type, name) VALUES ('movies', $1) RETURNING id`, name).Scan(&f.folderID); err != nil {
		t.Fatal(err)
	}
	if err := pool.QueryRow(t.Context(), `INSERT INTO media_files (media_folder_id, file_path) VALUES ($1, $2) RETURNING id`, f.folderID, "/synthetic/"+name).Scan(&f.fileID); err != nil {
		t.Fatal(err)
	}
	f.exec(`INSERT INTO auth_sessions (id, user_id, expires_at) VALUES ($1, $2, now() + interval '1 day')`, f.login, f.hostID)
	f.saveAttempt("host-attempt-"+f.roomID, f.sessionID, "host")

	room := baseRoom(time.Now())
	room.ID, room.Code, room.JoinToken = f.roomID, f.roomID, f.roomID
	room.HostUserID, room.SelectedFileID = f.hostID, new(f.fileID)
	repo := NewRepository(pool)
	if _, err := repo.CreateRoom(t.Context(), room); err != nil {
		t.Fatal(err)
	}
	f.s = f.newService()
	host, _, err := f.s.Connect(t.Context(), f.roomID, f.hostID, "host", new(recordingConn), f.login)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := f.s.AttachSessionForConnection(t.Context(), host, f.hostID, "host", f.sessionID); err != nil {
		t.Fatal(err)
	}
	return f
}

// newService returns another server's view of the same rooms.
func (f *partyGuestFixture) newService() *Service {
	sessions := &stubSessions{session: &playback.Session{UserID: f.hostID, ProfileID: "host", MediaFileID: f.fileID}}
	s := NewService(NewRepository(f.pool), sessions, &stubFiles{file: &models.MediaFile{ID: f.fileID, ContentID: "movie-1"}}, nil, nil, nil)
	s.SetGuestStore(NewGuestStore(f.pool))
	f.t.Cleanup(s.Close)
	return s
}

func (f *partyGuestFixture) exec(sql string, args ...any) {
	f.t.Helper()
	if _, err := f.pool.Exec(f.t.Context(), sql, args...); err != nil {
		f.t.Fatal(err)
	}
}

func (f *partyGuestFixture) saveAttempt(attemptID, sessionID, profileID string) {
	f.t.Helper()
	f.exec(`INSERT INTO playback_v3_attempts (playback_attempt_id, session_id, user_id, profile_id, requested_media_file_id,
			effective_media_file_id, current_plan_id, current_plan, normalized_request, expires_at)
		VALUES ($1, $2, $3, $4, $5, $5, 'plan', '{}', '{}', now() + interval '1 day')`, attemptID, sessionID, f.hostID, profileID, f.fileID)
}

func (f *partyGuestFixture) invite() GuestInvite { return f.newInvite(false) }

func (f *partyGuestFixture) newInvite(reusable bool) GuestInvite {
	f.t.Helper()
	invite, err := f.s.CreateGuestInvite(f.t.Context(), f.roomID, f.hostID, "host", reusable)
	if err != nil {
		f.t.Fatal(err)
	}
	return invite
}

func (f *partyGuestFixture) seat() (GuestPrincipal, string) {
	f.t.Helper()
	pass := newTestGuestPass()
	guest, err := f.s.ClaimGuestInvite(f.t.Context(), f.invite().Token, pass, "Alex")
	if err != nil {
		f.t.Fatal(err)
	}
	return guest, pass
}

func newTestGuestPass() string {
	a, b := uuid.New(), uuid.New()
	return guestPassPrefix + base64.RawURLEncoding.EncodeToString(slices.Concat(a[:], b[:]))
}

// waitBlocked returns once a statement waits for a lock the transaction with
// this backend holds.
func (f *partyGuestFixture) waitBlocked(backend uint32) {
	f.t.Helper()
	deadline := time.Now().Add(10 * time.Second)
	for time.Now().Before(deadline) {
		var blocked bool
		if err := f.pool.QueryRow(f.t.Context(), `SELECT EXISTS (SELECT 1 FROM pg_stat_activity WHERE $1::int = ANY(pg_blocking_pids(pid)))`, int64(backend)).Scan(&blocked); err != nil {
			f.t.Fatal(err)
		}
		if blocked {
			return
		}
		time.Sleep(5 * time.Millisecond) //nolint:forbidigo // polls pg_stat_activity, the only place a lock wait shows
	}
	f.t.Fatal("nothing waited for the transaction")
}

func TestGuestInviteSeatsOnePersonDB(t *testing.T) {
	f := newPartyGuestFixture(t, databasetest.New(t))
	invite := f.invite()
	for range 2 {
		if _, err := f.s.LookupGuestInvite(t.Context(), invite.Token); err != nil {
			t.Fatalf("looking at an invite used it: %v", err)
		}
	}
	var won atomic.Pointer[string]
	var seats atomic.Int32
	var wg sync.WaitGroup
	for range 20 {
		wg.Go(func() {
			pass := newTestGuestPass()
			_, err := f.s.ClaimGuestInvite(t.Context(), invite.Token, pass, "Alex")
			switch {
			case err == nil:
				seats.Add(1)
				won.Store(&pass)
			case !errors.Is(err, ErrGuestInviteInvalid):
				t.Error(err)
			}
		})
	}
	wg.Wait()
	if seats.Load() != 1 {
		t.Fatalf("one invite seated %d people", seats.Load())
	}
	// The answer to a claim can be lost. Asking again keeps the seat and name.
	again, err := f.s.ClaimGuestInvite(t.Context(), invite.Token, *won.Load(), "Someone else")
	if err != nil || again.GuestID != invite.Guest.ID || again.DisplayName != "Alex" {
		t.Fatalf("repeated claim: %+v %v", again, err)
	}
	if _, err := f.s.LookupGuestInvite(t.Context(), invite.Token); !errors.Is(err, ErrGuestInviteInvalid) {
		t.Fatalf("used invite: %v", err)
	}
	if _, err := f.s.ClaimGuestInvite(t.Context(), f.invite().Token, *won.Load(), "Alex"); !errors.Is(err, ErrGuestPassReused) {
		t.Fatalf("one pass for two seats: %v", err)
	}
}

// Whatever takes the right to have guests away ends invites and seats for good:
// giving it back must not let anyone in again. No sweep runs here.
func TestGuestAccessEndsForGoodDB(t *testing.T) {
	pool := databasetest.New(t)
	for name, test := range map[string]struct {
		off, on string
		reason  string
	}{
		"switch": {guestsOffSQL, guestsOnSQL, GuestEndDisabled},
		"setting_removed": {
			`DELETE FROM server_settings WHERE key = 'watch_party.guests_enabled'`, guestsOnSQL, GuestEndDisabled,
		},
		"account_permission": {
			`UPDATE users SET watch_party_guests_allowed = false WHERE id = $1`,
			`UPDATE users SET watch_party_guests_allowed = NULL WHERE id = $1`, GuestEndNotAllowed,
		},
		"group_permission": {
			`UPDATE access_groups SET watch_party_guests_allowed = false WHERE id = (SELECT access_group_id FROM users WHERE id = $1)`,
			`UPDATE access_groups SET watch_party_guests_allowed = true WHERE id = (SELECT access_group_id FROM users WHERE id = $1)`, GuestEndNotAllowed,
		},
		"moved_to_a_group_without_it": {
			`WITH g AS (INSERT INTO access_groups (name, watch_party_guests_allowed) VALUES (gen_random_uuid()::text, false) RETURNING id)
				UPDATE users SET access_group_id = (SELECT id FROM g) WHERE id = $1`,
			`WITH g AS (DELETE FROM access_groups WHERE NOT watch_party_guests_allowed)
				UPDATE users SET access_group_id = NULL WHERE id = $1`, GuestEndNotAllowed,
		},
		"account_disabled": {
			`UPDATE users SET enabled = false WHERE id = $1`, `UPDATE users SET enabled = true WHERE id = $1`, GuestEndNotAllowed,
		},
	} {
		t.Run(name, func(t *testing.T) {
			f := newPartyGuestFixture(t, pool)
			guest, pass := f.seat()
			unused, reusable := f.invite(), f.newInvite(true)
			stream, err := f.s.ReserveGuestStart(t.Context(), guest, "guest-attempt-"+f.roomID, 1)
			if err != nil {
				t.Fatal(err)
			}
			for _, change := range []string{test.off, test.on} {
				var args []any
				if change != guestsOffSQL && change != guestsOnSQL && name != "setting_removed" {
					args = append(args, f.hostID)
				}
				f.exec(change, args...)
				var ended *GuestEndedError
				if _, err := f.s.AuthenticateGuest(t.Context(), pass); !errors.As(err, &ended) || ended.Reason != test.reason {
					t.Fatalf("seat: %v", err)
				}
				for _, invite := range []GuestInvite{unused, reusable} {
					if _, err := f.s.ClaimGuestInvite(t.Context(), invite.Token, newTestGuestPass(), "Kim"); !errors.Is(err, ErrGuestInviteInvalid) {
						t.Fatalf("invite, reusable %v: %v", invite.Guest.Reusable, err)
					}
				}
				if allowed, err := f.s.GuestStreamAllowed(t.Context(), stream.AttemptID); err != nil || allowed {
					t.Fatalf("stream: %v %v", allowed, err)
				}
			}
			f.invite()
		})
	}
}

func TestGuestInviteEndsWithItsRoomOrTimeDB(t *testing.T) {
	pool := databasetest.New(t)
	for name, end := range map[string]func(*partyGuestFixture, GuestInvite){
		"expired": func(f *partyGuestFixture, invite GuestInvite) {
			f.exec(`UPDATE watch_together_guests SET expires_at = now() WHERE id = $1`, invite.Guest.ID)
		},
		"cancelled": func(f *partyGuestFixture, invite GuestInvite) {
			if err := f.s.EndGuestAsHost(f.t.Context(), f.roomID, f.hostID, "host", invite.Guest.ID); err != nil {
				f.t.Fatal(err)
			}
		},
		"room_ended": func(f *partyGuestFixture, _ GuestInvite) {
			if err := f.s.CloseRoom(f.t.Context(), f.roomID, f.hostID, "host"); err != nil {
				f.t.Fatal(err)
			}
		},
	} {
		for _, reusable := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s/reusable_%v", name, reusable), func(t *testing.T) {
				f := newPartyGuestFixture(t, pool)
				invite := f.newInvite(reusable)
				end(f, invite)
				if _, err := f.s.ClaimGuestInvite(t.Context(), invite.Token, newTestGuestPass(), "Alex"); !errors.Is(err, ErrGuestInviteInvalid) {
					t.Fatalf("claim: %v", err)
				}
			})
		}
	}
}

// The server's log says once who came and why they went, and holds nothing that
// opens the party.
func TestGuestsAreLoggedByNameDB(t *testing.T) {
	pool := databasetest.New(t)
	for reason, end := range map[string]func(*partyGuestFixture, GuestPrincipal) error{
		GuestEndLeft: func(f *partyGuestFixture, guest GuestPrincipal) error {
			return f.s.EndGuest(f.t.Context(), guest.GuestID, GuestEndLeft)
		},
		GuestEndRemoved: func(f *partyGuestFixture, guest GuestPrincipal) error {
			return f.s.EndGuestAsHost(f.t.Context(), f.roomID, f.hostID, "host", guest.GuestID)
		},
		GuestEndRoomEnded: func(f *partyGuestFixture, _ GuestPrincipal) error {
			f.exec(`UPDATE watch_together_rooms SET phase = 'ended' WHERE id = $1`, f.roomID)
			return f.s.ReconcileGuestSeats(f.t.Context())
		},
		GuestEndAdmin: func(f *partyGuestFixture, guest GuestPrincipal) error {
			_, err := f.s.EndGuestBySession(f.t.Context(), f.stream, GuestEndAdmin)
			return err
		},
	} {
		t.Run(reason, func(t *testing.T) {
			f := newPartyGuestFixture(t, pool)
			var logs bytes.Buffer
			previous := slog.Default()
			slog.SetDefault(slog.New(slog.NewJSONHandler(&logs, nil)))
			t.Cleanup(func() { slog.SetDefault(previous) })
			invite, pass := f.invite(), newTestGuestPass()
			var guest GuestPrincipal
			for range 2 {
				var err error
				if guest, err = f.s.ClaimGuestInvite(t.Context(), invite.Token, pass, "Alex"); err != nil {
					t.Fatal(err)
				}
			}
			f.stream = f.startStream(guest, "guest-attempt-"+f.roomID)
			for range 2 {
				if err := end(f, guest); err != nil {
					t.Fatal(err)
				}
			}
			type entry struct {
				Msg     string `json:"msg"`
				GuestID string `json:"guest_id"`
				Name    string `json:"guest_name"`
				RoomID  string `json:"room_id"`
				HostID  int    `json:"host_user_id"`
				Reason  string `json:"reason"`
			}
			var got []entry
			for line := range strings.Lines(logs.String()) {
				var e entry
				if err := json.Unmarshal([]byte(line), &e); err != nil {
					t.Fatal(err)
				}
				if e.GuestID != "" {
					got = append(got, e)
				}
			}
			want := []entry{{"watch party guest joined", guest.GuestID, "Alex", f.roomID, f.hostID, ""},
				{"watch party guest ended", guest.GuestID, "Alex", f.roomID, f.hostID, reason}}
			if !slices.Equal(got, want) {
				t.Errorf("logged %+v, want %+v", got, want)
			}
			for _, secret := range []string{invite.Token, pass} {
				if strings.Contains(logs.String(), secret[len(guestPassPrefix):]) {
					t.Errorf("the log holds a secret: %s", logs.String())
				}
			}
		})
	}
}

// Two invites made at once cannot both take the last place. An invite counts
// until it expires or ends.
func TestGuestLimitHoldsForConcurrentInvitesDB(t *testing.T) {
	f := newPartyGuestFixture(t, databasetest.New(t))
	f.exec(`INSERT INTO server_settings (key, value) VALUES ('watch_party.max_guests', '2')`)
	first := f.invite()
	servers := []*Service{f.s, f.newService()}
	create := func() int32 {
		var made atomic.Int32
		var wg sync.WaitGroup
		for i := range 8 {
			wg.Go(func() {
				_, err := servers[i%2].CreateGuestInvite(t.Context(), f.roomID, f.hostID, "host", false)
				if err == nil {
					made.Add(1)
				} else if !errors.Is(err, ErrGuestLimit) {
					t.Error(err)
				}
			})
		}
		wg.Wait()
		return made.Load()
	}
	if made := create(); made != 1 {
		t.Fatalf("%d invites for the last place", made)
	}
	f.exec(`UPDATE watch_together_guests SET expires_at = now() WHERE id = $1`, first.Guest.ID)
	if made := create(); made != 1 {
		t.Fatalf("%d invites for the place of an expired one", made)
	}
}

// A reusable invite lets people in until the party is full, on whichever server
// they ask, and again once a guest has left. It holds no place itself.
func TestReusableGuestInviteFillsThePartyDB(t *testing.T) {
	f := newPartyGuestFixture(t, databasetest.New(t))
	f.exec(`INSERT INTO server_settings (key, value) VALUES ('watch_party.max_guests', '3')`)
	invite := f.newInvite(true)
	servers := []*Service{f.s, f.newService()}
	passes := make([]string, 12)
	guests := make([]GuestPrincipal, len(passes))
	errs := make([]error, len(passes))
	var wg sync.WaitGroup
	for i := range passes {
		passes[i] = newTestGuestPass()
		wg.Go(func() {
			guests[i], errs[i] = servers[i%2].ClaimGuestInvite(t.Context(), invite.Token, passes[i], "Alex")
		})
	}
	wg.Wait()
	seats := map[string]int{}
	refused := -1
	for i, err := range errs {
		if err == nil {
			seats[guests[i].GuestID] = i
		} else if refused = i; !errors.Is(err, ErrGuestLimit) {
			t.Errorf("claim: %v", err)
		}
	}
	if len(seats) != 3 {
		t.Fatalf("%d seats in a party for 3", len(seats))
	}
	views, _, err := f.s.ListGuests(t.Context(), f.roomID, f.hostID, "host")
	if err != nil || len(views) != 4 || views[0].ID != invite.Guest.ID || !views[0].Reusable || views[1].Reusable {
		t.Fatalf("list: %+v %v", views, err)
	}
	if _, err := f.s.LookupGuestInvite(t.Context(), invite.Token); err != nil {
		t.Fatalf("lookup while full: %v", err)
	}
	for id, i := range seats {
		again, err := f.s.ClaimGuestInvite(t.Context(), invite.Token, passes[i], "Alex")
		if err != nil || again.GuestID != id {
			t.Fatalf("repeated claim in a full party: %+v %v", again, err)
		}
		if err := f.s.EndGuest(t.Context(), id, GuestEndLeft); err != nil {
			t.Fatal(err)
		}
		break
	}
	if _, err := f.s.ClaimGuestInvite(t.Context(), invite.Token, passes[refused], "Kim"); err != nil {
		t.Fatalf("claim of the place someone left: %v", err)
	}
}

// A second try with one pass, sent before the first is answered, waits for it
// and gets the same place.
func TestReusableGuestInviteRepeatedClaimDB(t *testing.T) {
	f := newPartyGuestFixture(t, databasetest.New(t))
	invite, pass := f.newInvite(true), newTestGuestPass()
	tx, err := f.pool.Begin(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = tx.Rollback(context.Background()) }()
	if _, err := tx.Exec(t.Context(), `SELECT 1 FROM watch_together_rooms WHERE id = $1 FOR UPDATE`, f.roomID); err != nil {
		t.Fatal(err)
	}
	ctx := context.WithValue(t.Context(), roomOperationKey{}, &roomOperation{tx: tx})
	first, err := f.s.guests.claimReusable(ctx, Room{ID: f.roomID, HostUserID: f.hostID, HostProfileID: "host"}, guestSecretHash(invite.Token), guestSecretHash(pass), "Alex")
	if err != nil {
		t.Fatal(err)
	}
	var second GuestPrincipal
	done := make(chan error, 1)
	go func() {
		var err error
		second, err = f.s.ClaimGuestInvite(t.Context(), invite.Token, pass, "Alex")
		done <- err
	}()
	f.waitBlocked(tx.Conn().PgConn().PID())
	if err := errors.Join(tx.Commit(t.Context()), <-done); err != nil || second != first {
		t.Fatalf("second try: %+v %v, first %+v", second, err, first)
	}
	other := newPartyGuestFixture(t, f.pool)
	if _, err := other.s.ClaimGuestInvite(t.Context(), other.newInvite(true).Token, pass, "Alex"); !errors.Is(err, ErrGuestPassReused) {
		t.Fatalf("one pass in two parties: %v", err)
	}
}

// Whoever is thrown out still has the link, so it goes with them. Cancelling
// the link, or replacing it with a new one, leaves the guests it let in.
func TestReusableGuestInviteEndsWithARemovedGuestDB(t *testing.T) {
	pool := databasetest.New(t)
	for name, test := range map[string]struct {
		end       func(*partyGuestFixture, GuestInvite, GuestPrincipal) error
		alexStays bool
		linkWorks bool
	}{
		"removed": {end: func(f *partyGuestFixture, _ GuestInvite, alex GuestPrincipal) error {
			return f.s.EndGuestAsHost(f.t.Context(), f.roomID, f.hostID, "host", alex.GuestID)
		}},
		"ended_by_admin": {end: func(f *partyGuestFixture, _ GuestInvite, alex GuestPrincipal) error {
			_, err := f.s.EndGuestBySession(f.t.Context(), f.startStream(alex, "guest-attempt-"+f.roomID), GuestEndAdmin)
			return err
		}},
		"left": {linkWorks: true, end: func(f *partyGuestFixture, _ GuestInvite, alex GuestPrincipal) error {
			return f.s.EndGuest(f.t.Context(), alex.GuestID, GuestEndLeft)
		}},
		"cancelled": {alexStays: true, end: func(f *partyGuestFixture, invite GuestInvite, _ GuestPrincipal) error {
			return f.s.EndGuestAsHost(f.t.Context(), f.roomID, f.hostID, "host", invite.Guest.ID)
		}},
		"replaced": {alexStays: true, end: func(f *partyGuestFixture, _ GuestInvite, _ GuestPrincipal) error {
			f.newInvite(true)
			return nil
		}},
	} {
		t.Run(name, func(t *testing.T) {
			f := newPartyGuestFixture(t, pool)
			invite, single := f.newInvite(true), f.invite()
			passes := []string{newTestGuestPass(), newTestGuestPass()}
			var guests [2]GuestPrincipal
			for i, pass := range passes {
				var err error
				if guests[i], err = f.s.ClaimGuestInvite(t.Context(), invite.Token, pass, "Alex"); err != nil {
					t.Fatal(err)
				}
			}
			if err := test.end(f, invite, guests[0]); err != nil {
				t.Fatal(err)
			}
			if _, err := f.s.AuthenticateGuest(t.Context(), passes[0]); (err == nil) != test.alexStays {
				t.Errorf("Alex: %v", err)
			}
			if _, err := f.s.AuthenticateGuest(t.Context(), passes[1]); err != nil {
				t.Errorf("the other guest: %v", err)
			}
			if _, err := f.s.ClaimGuestInvite(t.Context(), invite.Token, newTestGuestPass(), "Alex"); (err == nil) != test.linkWorks || err != nil && !errors.Is(err, ErrGuestInviteInvalid) {
				t.Errorf("the link: %v", err)
			}
			if _, err := f.s.LookupGuestInvite(t.Context(), single.Token); err != nil {
				t.Errorf("another link: %v", err)
			}
		})
	}
}

// Someone joining with a reusable invite while guests are being turned off is
// refused or ended by that change, and stays out when it is undone.
func TestReusableGuestClaimDuringSwitchOffDB(t *testing.T) {
	f := newPartyGuestFixture(t, databasetest.New(t))
	for name, change := range map[string][2]string{
		"switch":  {guestsOffSQL, guestsOnSQL},
		"account": {`UPDATE users SET watch_party_guests_allowed = false`, `UPDATE users SET watch_party_guests_allowed = NULL`},
		"group":   {`UPDATE access_groups SET watch_party_guests_allowed = false`, `UPDATE access_groups SET watch_party_guests_allowed = true`},
	} {
		t.Run(name+"/claim_first", func(t *testing.T) {
			invite, pass := f.newInvite(true), newTestGuestPass()
			tx, err := f.pool.Begin(t.Context())
			if err != nil {
				t.Fatal(err)
			}
			defer func() { _ = tx.Rollback(context.Background()) }()
			ctx := context.WithValue(t.Context(), roomOperationKey{}, &roomOperation{tx: tx})
			if _, err := f.s.guests.claimReusable(ctx, Room{ID: f.roomID, HostUserID: f.hostID, HostProfileID: "host"}, guestSecretHash(invite.Token), guestSecretHash(pass), "Alex"); err != nil {
				t.Fatal(err)
			}
			done := make(chan error, 1)
			go func() {
				_, err := f.pool.Exec(t.Context(), change[0])
				done <- err
			}()
			f.waitBlocked(tx.Conn().PgConn().PID())
			if err := errors.Join(tx.Commit(t.Context()), <-done); err != nil {
				t.Fatal(err)
			}
			f.exec(change[1])
			var ended *GuestEndedError
			if _, err := f.s.AuthenticateGuest(t.Context(), pass); !errors.As(err, &ended) {
				t.Fatalf("seat outlived the change: %v", err)
			}
		})
		t.Run(name+"/change_first", func(t *testing.T) {
			invite, pass := f.newInvite(true), newTestGuestPass()
			tx, err := f.pool.Begin(t.Context())
			if err != nil {
				t.Fatal(err)
			}
			defer func() { _ = tx.Rollback(context.Background()) }()
			if _, err := tx.Exec(t.Context(), change[0]); err != nil {
				t.Fatal(err)
			}
			done := make(chan error, 1)
			go func() {
				_, err := f.s.ClaimGuestInvite(t.Context(), invite.Token, pass, "Alex")
				done <- err
			}()
			f.waitBlocked(tx.Conn().PgConn().PID())
			if err := tx.Commit(t.Context()); err != nil {
				t.Fatal(err)
			}
			if err := <-done; !errors.Is(err, ErrGuestInviteInvalid) {
				t.Fatalf("claim after the change: %v", err)
			}
			f.exec(change[1])
		})
	}
}

// An invite made while guests are being turned off is ended by that change or
// refused, whichever comes first.
func TestGuestInviteDuringSwitchOffDB(t *testing.T) {
	pool := databasetest.New(t)
	for name, off := range map[string]string{
		"switch":  `UPDATE server_settings SET value = 'false' WHERE key = 'watch_party.guests_enabled' AND $1::int > 0`,
		"account": `UPDATE users SET watch_party_guests_allowed = false WHERE id = $1`,
		"group":   `UPDATE access_groups SET watch_party_guests_allowed = false WHERE id = (SELECT access_group_id FROM users WHERE id = $1)`,
	} {
		t.Run(name+"/invite_first", func(t *testing.T) {
			f := newPartyGuestFixture(t, pool)
			tx, err := f.pool.Begin(t.Context())
			if err != nil {
				t.Fatal(err)
			}
			defer func() { _ = tx.Rollback(context.Background()) }()
			token, hash, err := newGuestInviteToken()
			if err != nil {
				t.Fatal(err)
			}
			ctx := context.WithValue(t.Context(), roomOperationKey{}, &roomOperation{tx: tx})
			if _, err := f.s.guests.createInvite(ctx, Room{ID: f.roomID, HostUserID: f.hostID, HostProfileID: "host"}, hash, false); err != nil {
				t.Fatal(err)
			}
			done := make(chan error, 1)
			go func() {
				_, err := f.pool.Exec(t.Context(), off, f.hostID)
				done <- err
			}()
			f.waitBlocked(tx.Conn().PgConn().PID())
			if err := errors.Join(tx.Commit(t.Context()), <-done); err != nil {
				t.Fatal(err)
			}
			if _, err := f.s.LookupGuestInvite(t.Context(), token); !errors.Is(err, ErrGuestInviteInvalid) {
				t.Fatalf("invite outlived the change: %v", err)
			}
			var open bool
			if err := f.pool.QueryRow(t.Context(), `SELECT EXISTS (SELECT 1 FROM watch_together_guests WHERE room_id = $1 AND ended_at IS NULL)`, f.roomID).Scan(&open); err != nil || open {
				t.Fatalf("invite would work again after the change is undone: %v %v", open, err)
			}
		})
		t.Run(name+"/change_first", func(t *testing.T) {
			f := newPartyGuestFixture(t, pool)
			tx, err := f.pool.Begin(t.Context())
			if err != nil {
				t.Fatal(err)
			}
			defer func() { _ = tx.Rollback(context.Background()) }()
			if _, err := tx.Exec(t.Context(), off, f.hostID); err != nil {
				t.Fatal(err)
			}
			done := make(chan error, 1)
			go func() {
				_, err := f.s.CreateGuestInvite(t.Context(), f.roomID, f.hostID, "host", false)
				done <- err
			}()
			f.waitBlocked(tx.Conn().PgConn().PID())
			if err := tx.Commit(t.Context()); err != nil {
				t.Fatal(err)
			}
			if err := <-done; !errors.Is(err, ErrGuestsDisabled) && !errors.Is(err, ErrGuestsNotAllowed) {
				t.Fatalf("invite after the change: %v", err)
			}
		})
	}
}

// The rooms read the permission in SQL. What they offer a host, let them do and
// let their guests do agrees, and an account's own value wins over its group's.
// Changing the group's makes an administrator's older copy of the group stale.
func TestGuestPermissionResolvesOneWayDB(t *testing.T) {
	f := newPartyGuestFixture(t, databasetest.New(t))
	// The migration replaces the function that also counts the Live TV allowance.
	for _, column := range []string{"watch_party_guests_allowed", "conditional_live_streams"} {
		change := map[string]string{"watch_party_guests_allowed": "NOT g.watch_party_guests_allowed", "conditional_live_streams": "g.conditional_live_streams + 1"}[column]
		var advanced bool
		if err := f.pool.QueryRow(t.Context(), `UPDATE access_groups g SET `+column+` = `+change+`
			FROM access_groups old WHERE g.id = $1 AND old.id = g.id RETURNING g.configuration_revision > old.configuration_revision`, f.groupID).Scan(&advanced); err != nil || !advanced {
			t.Errorf("%s: the group's revision advanced = %v, %v", column, advanced, err)
		}
	}
	for _, test := range []struct {
		role  string
		group bool
		own   *bool
		want  bool
	}{
		{"user", true, nil, true},
		{"user", false, nil, false},
		{"user", false, new(true), true},
		{"user", true, new(false), false},
		{"admin", false, nil, true},
		{"admin", true, new(false), false},
	} {
		f.exec(`UPDATE access_groups SET watch_party_guests_allowed = $2 WHERE id = $1`, f.groupID, test.group)
		f.exec(`UPDATE users SET role = $2, watch_party_guests_allowed = $3 WHERE id = $1`, f.hostID, test.role, test.own)
		offered, _, err := f.s.GuestInvitesAvailable(t.Context(), f.hostID)
		if err != nil || offered != test.want {
			t.Errorf("%+v: offered %v, %v", test, offered, err)
		}
		invite, err := f.s.CreateGuestInvite(t.Context(), f.roomID, f.hostID, "host", false)
		if test.want != (err == nil) || err != nil && !errors.Is(err, ErrGuestsNotAllowed) {
			t.Errorf("%+v: invite %v", test, err)
		}
		if err == nil {
			if _, err := f.s.LookupGuestInvite(t.Context(), invite.Token); err != nil {
				t.Errorf("%+v: use %v", test, err)
			}
		}
	}
}

// Only the host's account and profile manage guests, and only their room's.
func TestGuestsAreManagedByTheirHostDB(t *testing.T) {
	pool := databasetest.New(t)
	f, other := newPartyGuestFixture(t, pool), newPartyGuestFixture(t, pool)
	guest, _ := f.seat()
	if _, err := f.s.CreateGuestInvite(t.Context(), f.roomID, f.hostID, "second-profile", false); !errors.Is(err, ErrRoomForbidden) {
		t.Errorf("another profile invited: %v", err)
	}
	if _, _, err := f.s.ListGuests(t.Context(), f.roomID, other.hostID, "host"); !errors.Is(err, ErrRoomForbidden) {
		t.Errorf("another account listed: %v", err)
	}
	if err := other.s.EndGuestAsHost(t.Context(), other.roomID, other.hostID, "host", guest.GuestID); !errors.Is(err, ErrGuestNotFound) {
		t.Errorf("another party's host removed the guest: %v", err)
	}
	if err := f.s.EndGuestAsHost(t.Context(), f.roomID, f.hostID, "host", "guest\x00"); !errors.Is(err, ErrGuestNotFound) {
		t.Errorf("malformed guest ID: %v", err)
	}
	if _, err := f.s.CreateGuestInvite(t.Context(), "room\x00", f.hostID, "host", false); !errors.Is(err, ErrRoomNotFound) {
		t.Errorf("malformed room ID: %v", err)
	}
	if _, err := f.s.SeatByID(t.Context(), guest.GuestID); err != nil {
		t.Errorf("guest lost their seat: %v", err)
	}
}

// Removing a guest on one server closes the connection another one holds, and
// their invite and pass do not let them back in.
func TestRemovedGuestLeavesEveryServerDB(t *testing.T) {
	f := newPartyGuestFixture(t, databasetest.New(t))
	guest, _ := f.seat()
	remote := f.newService()
	conn := &closingGuestConn{ended: make(chan struct{}, 1)}
	reg, err := remote.ConnectGuest(t.Context(), guest, conn)
	if err != nil {
		t.Fatal(err)
	}
	if snapshot, err := remote.GuestSnapshot(t.Context(), guest); err != nil || len(snapshot.Members) != 2 || !snapshot.CanStart {
		t.Fatalf("guest's first view: %+v, %v", snapshot, err)
	}
	views, _, err := f.s.ListGuests(t.Context(), f.roomID, f.hostID, "host")
	if err != nil || len(views) != 1 || !views[0].Connected || views[0].DisplayName != "Alex" {
		t.Fatalf("host's list: %+v %v", views, err)
	}
	for range 2 {
		if err := f.s.EndGuestAsHost(t.Context(), f.roomID, f.hostID, "host", guest.GuestID); err != nil {
			t.Fatal(err)
		}
	}
	if err := remote.reconcileRoom(t.Context(), f.roomID); err != nil {
		t.Fatal(err)
	}
	select {
	case <-conn.ended:
	case <-time.After(5 * time.Second):
		t.Fatal("the other server kept the connection")
	}
	if err := remote.HandleGuestMessage(t.Context(), reg, guest, GuestMessage{Type: "ready", Report: StateReport{SessionID: f.sessionID}}); err == nil {
		t.Fatal("a removed guest's message was accepted")
	}
	var ended *GuestEndedError
	if _, err := remote.ConnectGuest(t.Context(), guest, new(recordingConn)); !errors.As(err, &ended) || ended.Reason != GuestEndRemoved {
		t.Fatalf("removed guest came back: %v", err)
	}
}

type closingGuestConn struct {
	recordingConn
	ended chan struct{}
}

func (c *closingGuestConn) CloseGuestEnded() { c.ended <- struct{}{} }

// A guest may attach only the stream they were given, not the host's.
func TestGuestAttachesOnlyTheirStreamDB(t *testing.T) {
	f := newPartyGuestFixture(t, databasetest.New(t))
	guest, _ := f.seat()
	reg, err := f.s.ConnectGuest(t.Context(), guest, new(recordingConn))
	if err != nil {
		t.Fatal(err)
	}
	attach := func(sessionID string) error {
		return f.s.HandleGuestMessage(t.Context(), reg, guest, GuestMessage{Type: "attach_session", Report: StateReport{SessionID: sessionID}})
	}
	if err := attach(f.sessionID); !errors.Is(err, ErrSessionMismatch) {
		t.Fatalf("host's session: %v", err)
	}
	stream := f.startStream(guest, "guest-attempt-"+f.roomID)
	if err := attach(stream); err != nil {
		t.Fatalf("own session: %v", err)
	}
	snapshot, err := f.s.GuestSnapshot(t.Context(), guest)
	// Joining is not falling behind: the player would say the party went on.
	if err != nil || snapshot.AttachedSessionID != stream || snapshot.SelfIgnoreWait {
		t.Fatalf("snapshot %+v %v", snapshot, err)
	}
}

// startStream takes a start through to a saved attempt and returns its session.
func (f *partyGuestFixture) startStream(guest GuestPrincipal, attemptID string) string {
	f.t.Helper()
	if _, err := f.s.ReserveGuestStart(f.t.Context(), guest, attemptID, 1); err != nil {
		f.t.Fatal(err)
	}
	sessionID := uuid.NewString()
	if err := f.s.BindGuestSession(f.t.Context(), attemptID, sessionID, f.fileID); err != nil {
		f.t.Fatal(err)
	}
	f.saveAttempt(attemptID, sessionID, guest.ProfileID())
	return sessionID
}

// A guest's stream lives only while the party plays what it was started for and
// its host is signed in and watching.
func TestGuestStreamFollowsThePartyDB(t *testing.T) {
	pool := databasetest.New(t)
	for name, test := range map[string]struct {
		change string
		runs   bool
	}{
		"nothing":                      {`SELECT $1::text`, true},
		"host_stopped_a_minute_ago":    {`UPDATE playback_v3_attempts SET stopped_at = now() - interval '1 minute' WHERE session_id = (SELECT (r.runtime->'members'->(r.host_user_id || ':host')->>'session_id')::uuid FROM watch_together_rooms r WHERE r.id = $1)`, true},
		"host_stopped_minutes_ago":     {`UPDATE playback_v3_attempts SET stopped_at = now() - interval '3 minutes' WHERE session_id = (SELECT (r.runtime->'members'->(r.host_user_id || ':host')->>'session_id')::uuid FROM watch_together_rooms r WHERE r.id = $1)`, false},
		"host_signed_out":              {`UPDATE auth_sessions SET revoked_at = now() WHERE user_id = (SELECT host_user_id FROM watch_together_rooms WHERE id = $1)`, false},
		"another_title":                {`UPDATE watch_together_rooms SET selection_revision = 2 WHERE id = $1`, false},
		"another_version_of_the_title": {`UPDATE watch_together_rooms SET selected_file_id = selected_file_id + 1 WHERE id = $1`, false},
		"back_in_the_lobby":            {`UPDATE watch_together_rooms SET phase = 'lobby' WHERE id = $1`, false},
		"guest_removed":                {`UPDATE watch_together_guests SET ended_at = now(), end_reason = 'removed' WHERE room_id = $1`, false},
	} {
		t.Run(name, func(t *testing.T) {
			f := newPartyGuestFixture(t, pool)
			guest, _ := f.seat()
			session := f.startStream(guest, "guest-attempt-"+f.roomID)
			f.exec(test.change, f.roomID)
			if _, runs, err := f.s.GuestStreamAuthorized(t.Context(), session); err != nil || runs != test.runs {
				t.Fatalf("runs = %v, %v", runs, err)
			}
			if err := f.s.RevokeGuestStreams(t.Context()); err != nil {
				t.Fatal(err)
			}
			due, err := f.s.NextGuestStreamsToEnd(t.Context(), GuestStreamKey{}, 10)
			if ends := slices.ContainsFunc(due, func(s GuestStream) bool { return s.SessionID == session }); err != nil || ends == test.runs {
				t.Fatalf("sweep ends it = %v, %v", ends, err)
			}
		})
	}
}

// A guest has one stream. A new start takes the authority of the last one, even
// of one that is still being prepared, and a repeated start is itself.
func TestGuestStartReplacesTheirLastDB(t *testing.T) {
	f := newPartyGuestFixture(t, databasetest.New(t))
	guest, _ := f.seat()
	other, _ := f.seat()
	first, second := "first-"+f.roomID, "second-"+f.roomID
	reserved, err := f.s.ReserveGuestStart(t.Context(), guest, first, 1)
	if err != nil {
		t.Fatal(err)
	}
	f.exec(`UPDATE watch_together_rooms SET anchor_position_seconds = 4000 WHERE id = $1`, f.roomID)
	if again, err := f.s.ReserveGuestStart(t.Context(), guest, first, 1); err != nil || again.StartPosition != reserved.StartPosition || again.Revoked {
		t.Fatalf("repeated start: %+v %v", again, err)
	}
	if _, err := f.s.ReserveGuestStart(t.Context(), other, first, 1); !errors.Is(err, ErrGuestAttemptReused) {
		t.Fatalf("another guest's attempt: %v", err)
	}
	if _, err := f.s.ReserveGuestStart(t.Context(), guest, second, 1); err != nil {
		t.Fatal(err)
	}
	if err := f.s.BindGuestSession(t.Context(), first, uuid.NewString(), f.fileID); !errors.Is(err, ErrGuestStreamRevoked) {
		t.Fatalf("replaced start went on: %v", err)
	}
	if err := f.s.BindGuestSession(t.Context(), second, uuid.NewString(), f.fileID+1); !errors.Is(err, ErrGuestStreamRevoked) {
		t.Fatalf("start of another file went on: %v", err)
	}
	if _, err := f.s.ReserveGuestStart(t.Context(), guest, "old-title-"+f.roomID, 0); !errors.Is(err, ErrGuestNotReady) {
		t.Fatalf("start of an earlier title: %v", err)
	}
}
