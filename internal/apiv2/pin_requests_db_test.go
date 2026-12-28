package apiv2

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/google/uuid"
	"golang.org/x/crypto/bcrypt"

	"github.com/Silo-Server/silo-server/internal/access"
	"github.com/Silo-Server/silo-server/internal/api/handlers"
	"github.com/Silo-Server/silo-server/internal/auth"
	"github.com/Silo-Server/silo-server/internal/models"
	"github.com/Silo-Server/silo-server/internal/ratelimit"
	"github.com/Silo-Server/silo-server/internal/userdb"
	"github.com/Silo-Server/silo-server/internal/userstore"
	"github.com/Silo-Server/silo-server/internal/userstore/pgstore"
)

// observedPINs is the real PIN check with the hashes it ran counted and a
// step that lands after the PIN was compared and before the outcome is
// recorded.
type observedPINs struct {
	*handlers.ProfileHandler
	hashes    atomic.Int32
	afterHash func()
}

func (o *observedPINs) CheckPIN(ctx context.Context, userID int, profile *userstore.Profile, pin string, admit func(context.Context) error) (bool, func(context.Context), error) {
	valid, clearAttempts, err := o.ProfileHandler.CheckPIN(ctx, userID, profile, pin, func(ctx context.Context) error {
		if err := admit(ctx); err != nil {
			return err
		}
		o.hashes.Add(1)
		return nil
	})
	if err == nil && o.afterHash != nil {
		o.afterHash()
	}
	return valid, clearAttempts, err
}

// pinRequestDB drives the PIN request operations through the router against
// Postgres sessions and requests. Profiles live in Postgres, or in SQLite
// files.
type pinRequestDB struct {
	*reachDB
	pins      *observedPINs
	tokens    *access.ProfileTokenService
	profiles  userstore.UserStore
	userID    int
	profileID string
	tv        string
}

func newPINRequestDB(t *testing.T, sqlite bool) *pinRequestDB {
	t.Helper()
	d := &pinRequestDB{reachDB: newReachDB(t), tokens: access.NewProfileTokenService("synthetic-profile-token-secret", 0), profileID: uuid.NewString()}
	d.userID = d.account(t)
	var stores userstore.UserStoreProvider = pgstore.NewPostgresProvider(d.pool)
	if sqlite {
		provider := userdb.NewSQLiteProvider(userdb.NewUserDBPool(userdb.PoolConfig{DataDir: t.TempDir()}))
		t.Cleanup(func() { _ = provider.Close() })
		stores = provider
	}
	var err error
	if d.profiles, err = stores.ForUser(t.Context(), d.userID); err != nil {
		t.Fatal(err)
	}
	if err := d.profiles.CreateProfile(t.Context(), userstore.Profile{ID: d.profileID, Name: "Kid", PINHash: *pinHash(t, grantPINRight)}); err != nil {
		t.Fatal(err)
	}
	profiles := handlers.NewProfileHandler(stores)
	profiles.PINAttempts = ratelimit.NewMemoryAttemptLimiter(ratelimit.ProfilePINPolicy)
	profiles.GrantedAppPINAttempts = ratelimit.NewMemoryAttemptLimiter(ratelimit.GrantedAppPINPolicy)
	profiles.ProfileTokens = d.tokens
	profiles.UserRepo = auth.NewUserRepository(d.pool)
	d.pins = &observedPINs{ProfileHandler: profiles}
	d.deps.Profiles = profiles
	d.deps.PINRequests = auth.NewPINRequestService(d.pool, stores, d.tokens, d.pins)
	d.handler = newTestHandler(t, d.deps)
	d.tv = d.session(t, models.SessionOpenedDeviceLogin)
	return d
}

func pinHash(t *testing.T, pin string) *string {
	t.Helper()
	hash, err := bcrypt.GenerateFromPassword([]byte(pin), bcrypt.MinCost)
	if err != nil {
		t.Fatal(err)
	}
	return new(string(hash))
}

func (d *pinRequestDB) session(t *testing.T, opened string) string {
	t.Helper()
	return d.store(t, d.userID, reachSession{opened: opened})
}

func (d *pinRequestDB) start(t *testing.T, token string) PINRequestStarted {
	t.Helper()
	rec := d.call(t, http.MethodPost, "", `{"profile_id":"`+d.profileID+`","device_name":"Living room TV","device_platform":"tvos"}`, token)
	return decodePINRequest[PINRequestStarted](t, rec, http.StatusCreated)
}

// call sends a request below /pin-requests, signed in when token is not empty.
func (d *pinRequestDB) call(t *testing.T, method, path, body, token string) *httptest.ResponseRecorder {
	t.Helper()
	var headers map[string]string
	if token != "" {
		headers = bearer(token)
	}
	return do(t, d.handler, method, pinRequestsPath+path, body, headers)
}

func (d *pinRequestDB) verifyCode(t *testing.T, code, pin string) *httptest.ResponseRecorder {
	t.Helper()
	return d.call(t, http.MethodPost, "/verify", `{"code":"`+code+`","pin":"`+pin+`"}`, "")
}

func (d *pinRequestDB) poll(t *testing.T, id string) PINRequestState {
	t.Helper()
	return decodePINRequest[PINRequestState](t, d.call(t, http.MethodGet, "/"+id, "", d.tv), http.StatusOK)
}

func (d *pinRequestDB) requireApproved(t *testing.T, code string) {
	t.Helper()
	if got := decodePINRequest[PINRequestCheck](t, d.verifyCode(t, code, grantPINRight), http.StatusOK); got != (PINRequestCheck{Valid: true, Status: "approved"}) {
		t.Fatalf("right PIN = %+v, want approved", got)
	}
}

// requireNoToken checks a poll of id from the starting session yields no
// token, whatever the reason.
func (d *pinRequestDB) requireNoToken(t *testing.T, id string) {
	t.Helper()
	rec := d.call(t, http.MethodGet, "/"+id, "", d.tv)
	var state PINRequestState
	_ = json.Unmarshal(rec.Body.Bytes(), &state)
	if state.Status == auth.PINRequestStatusApproved || state.ProfileToken != "" || strings.Contains(rec.Body.String(), `"profile_token":`) {
		t.Fatalf("poll = %d %s, want no approval and no token", rec.Code, rec.Body.String())
	}
}

func (d *pinRequestDB) householdVerify(t *testing.T, token, pin string) *httptest.ResponseRecorder {
	t.Helper()
	return do(t, d.handler, http.MethodPost, Prefix+"/profiles/"+d.profileID+"/verify-pin", `{"pin":"`+pin+`"}`, bearer(token))
}

func (d *pinRequestDB) exec(t *testing.T, sql string, args ...any) {
	t.Helper()
	if tag, err := d.pool.Exec(t.Context(), sql, args...); err != nil || tag.RowsAffected() != 1 {
		t.Errorf("%s: %v, %d rows", sql, err, tag.RowsAffected())
	}
}

func (d *pinRequestDB) setPIN(t *testing.T, hash *string) {
	t.Helper()
	if err := d.profiles.UpdateProfile(t.Context(), d.profileID, userstore.UpdateProfileInput{PINHash: hash}); err != nil {
		t.Error(err)
	}
}

func decodePINRequest[T any](t *testing.T, rec *httptest.ResponseRecorder, status int) T {
	t.Helper()
	var out T
	if rec.Code != status || json.Unmarshal(rec.Body.Bytes(), &out) != nil {
		t.Fatalf("answer = %d %s, want %d", rec.Code, rec.Body.String(), status)
	}
	return out
}

// pinRequestEnders are the events that end a request, each with whether an
// approval made before it still stands afterwards (none does).
func (d *pinRequestDB) enders() map[string]func(t *testing.T, id string) {
	return map[string]func(t *testing.T, id string){
		"replacement": func(t *testing.T, _ string) { d.start(t, d.tv) },
		"cancel": func(t *testing.T, id string) {
			if rec := d.call(t, http.MethodDelete, "/"+id, "", d.tv); rec.Code != http.StatusNoContent {
				t.Errorf("cancel = %d %s", rec.Code, rec.Body.String())
			}
		},
		"expiry": func(t *testing.T, id string) {
			d.exec(t, `UPDATE profile_pin_requests SET expires_at = now() - interval '1 second' WHERE id = $1::uuid`, id)
		},
		"PIN change":  func(t *testing.T, _ string) { d.setPIN(t, pinHash(t, grantPINRight)) },
		"PIN removal": func(t *testing.T, _ string) { d.setPIN(t, new("")) },
		"profile deletion": func(t *testing.T, _ string) {
			if _, err := d.profiles.DeleteProfile(t.Context(), d.profileID); err != nil {
				t.Error(err)
			}
		},
		"session revocation": func(t *testing.T, _ string) {
			if err := auth.NewSessionRepository(d.pool).Revoke(t.Context(), d.claims[d.tv].SessionID); err != nil {
				t.Error(err)
			}
		},
		"account disabled": func(t *testing.T, _ string) {
			d.exec(t, `UPDATE users SET enabled = false WHERE id = $1`, d.userID)
		},
	}
}

// TestPINRequestOpensProfileOnWaitingDeviceDB: a PIN entered by code or by id
// gives the waiting device, and only its login session, a token the profile
// gate accepts, on every poll until the request ends.
func TestPINRequestOpensProfileOnWaitingDeviceDB(t *testing.T) {
	for _, tc := range []struct {
		name         string
		sqlite, byID bool
	}{{"code", false, false}, {"id", false, true}, {"SQLite profiles", true, false}} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			d := newPINRequestDB(t, tc.sqlite)
			phone := d.session(t, models.SessionOpenedPassword)
			started := d.start(t, d.tv)
			if !strings.HasSuffix(started.VerificationURI, "/unlock#"+started.Code) || len(started.Code) != 43 || started.ExpiresIn != 300 || started.PollAfter != 2 {
				t.Fatalf("started = %+v", started)
			}
			if got := d.poll(t, started.ID); got.Status != "pending" || got.ProfileToken != "" {
				t.Fatalf("poll before the PIN = %+v", got)
			}
			for _, rec := range []*httptest.ResponseRecorder{
				d.call(t, http.MethodPost, "/lookup", `{"code":"`+started.Code+`"}`, ""),
				d.call(t, http.MethodGet, "/"+started.ID+"/summary", "", phone),
			} {
				got := decodePINRequest[PINRequestSummary](t, rec, http.StatusOK)
				if got.Status != "pending" || got.ProfileName != "Kid" || got.DeviceName != "Living room TV" || got.DevicePlatform != "tvos" || got.ServerName == "" {
					t.Fatalf("summary = %+v", got)
				}
			}
			if tc.byID {
				rec := d.call(t, http.MethodPost, "/"+started.ID+"/verify", `{"pin":"`+grantPINRight+`"}`, phone)
				if got := decodePINRequest[PINRequestCheck](t, rec, http.StatusOK); !got.Valid || got.Status != "approved" {
					t.Fatalf("verify by id = %+v", got)
				}
			} else {
				d.requireApproved(t, started.Code)
			}
			profile, err := d.profiles.GetProfile(t.Context(), d.profileID)
			if err != nil {
				t.Fatal(err)
			}
			session := d.claims[d.tv].SessionID
			for range 2 {
				got := d.poll(t, started.ID)
				if got.Status != "approved" || access.CheckProfileToken(d.tokens, got.ProfileToken, d.userID, session, profile) != nil {
					t.Fatalf("poll after the PIN = %+v, want a working token", got)
				}
				if access.CheckProfileToken(d.tokens, got.ProfileToken, d.userID, d.claims[phone].SessionID, profile) == nil {
					t.Fatal("the token works in another session")
				}
			}
			requireProblem(t, d.call(t, http.MethodGet, "/"+started.ID, "", phone), TypeNotFound)
			requireProblem(t, d.call(t, http.MethodDelete, "/"+started.ID, "", phone), TypeNotFound)
			// Closing the prompt after the approval withdraws it.
			for range 2 {
				if rec := d.call(t, http.MethodDelete, "/"+started.ID, "", d.tv); rec.Code != http.StatusNoContent {
					t.Fatalf("cancel = %d %s", rec.Code, rec.Body.String())
				}
			}
			if got := d.poll(t, started.ID); got.Status != "canceled" || got.ProfileToken != "" {
				t.Fatalf("poll after cancel = %+v", got)
			}
		})
	}
}

// TestPINRequestSharesHouseholdLockDB: wrong PINs at the TV's keypad, by code
// and by id spend one count, and its lock refuses all three.
func TestPINRequestSharesHouseholdLockDB(t *testing.T) {
	d := newPINRequestDB(t, false)
	phone := d.session(t, models.SessionOpenedPassword)
	started := d.start(t, d.tv)
	byID := func(pin string) *httptest.ResponseRecorder {
		return d.call(t, http.MethodPost, "/"+started.ID+"/verify", `{"pin":"`+pin+`"}`, phone)
	}
	for _, rec := range []*httptest.ResponseRecorder{
		d.householdVerify(t, d.tv, grantPINWrong), d.householdVerify(t, phone, grantPINWrong),
		d.verifyCode(t, started.Code, grantPINWrong), byID(grantPINWrong), byID(grantPINWrong),
	} {
		if got := decodePINRequest[PINRequestCheck](t, rec, http.StatusOK); got.Valid {
			t.Fatalf("wrong PIN = %s", rec.Body.String())
		}
	}
	for _, rec := range []*httptest.ResponseRecorder{
		d.householdVerify(t, d.tv, grantPINRight), d.verifyCode(t, started.Code, grantPINRight), byID(grantPINRight),
	} {
		requireProblem(t, rec, TypeRateLimited)
		if retry, err := strconv.Atoi(rec.Header().Get("Retry-After")); err != nil || retry < 1 || retry > 300 {
			t.Fatalf("Retry-After = %q", rec.Header().Get("Retry-After"))
		}
	}
	if d.pins.hashes.Load() != 3 {
		t.Fatalf("%d hashes, want only the three before the lock", d.pins.hashes.Load())
	}
}

// TestPINRequestChecksAreBoundedDB: a request allows five checks in all, also
// when they arrive together and nothing else limits the profile, and the
// fifth wrong one fails it.
func TestPINRequestChecksAreBoundedDB(t *testing.T) {
	t.Run("parallel", func(t *testing.T) {
		t.Parallel()
		d := newPINRequestDB(t, false)
		d.pins.PINAttempts = nil
		started := d.start(t, d.tv)
		var wg sync.WaitGroup
		for range 20 {
			wg.Go(func() { d.verifyCode(t, started.Code, grantPINWrong) })
		}
		wg.Wait()
		if n := d.pins.hashes.Load(); n != 5 {
			t.Fatalf("%d hashes for one request, want 5", n)
		}
		if got := d.poll(t, started.ID); got.Status != "failed" {
			t.Fatalf("poll = %+v, want failed", got)
		}
	})
	t.Run("in turn", func(t *testing.T) {
		t.Parallel()
		d := newPINRequestDB(t, false)
		started := d.start(t, d.tv)
		for i := range 5 {
			want := "pending"
			if i == 4 {
				want = "failed"
			}
			if got := decodePINRequest[PINRequestCheck](t, d.verifyCode(t, started.Code, grantPINWrong), http.StatusOK); got.Valid || got.Status != want {
				t.Fatalf("wrong PIN %d = %+v, want %s", i+1, got, want)
			}
		}
		requireProblem(t, d.verifyCode(t, started.Code, grantPINRight), TypeNotFound)
	})
	// The last wrong check finishes while the right PIN is still compared.
	t.Run("right PIN finishes last", func(t *testing.T) {
		t.Parallel()
		d := newPINRequestDB(t, false)
		started := d.start(t, d.tv)
		for range 3 {
			d.verifyCode(t, started.Code, grantPINWrong)
		}
		d.pins.afterHash = func() {
			d.pins.afterHash = nil
			if got := decodePINRequest[PINRequestCheck](t, d.verifyCode(t, started.Code, grantPINWrong), http.StatusOK); got.Valid || got.Status != "pending" {
				t.Errorf("wrong PIN beside the right one = %+v, want pending", got)
			}
		}
		d.requireApproved(t, started.Code)
		if got := d.poll(t, started.ID); got.Status != "approved" || got.ProfileToken == "" {
			t.Fatalf("poll = %+v, want a token", got)
		}
	})
	// The server stopped during the fifth check: the request must not look
	// open to the TV until it expires.
	t.Run("lost last check", func(t *testing.T) {
		t.Parallel()
		d := newPINRequestDB(t, false)
		started := d.start(t, d.tv)
		d.exec(t, `UPDATE profile_pin_requests SET attempts = 5, updated_at = now() - interval '31 seconds' WHERE id = $1::uuid`, started.ID)
		if got := d.poll(t, started.ID); got.Status != "failed" {
			t.Fatalf("poll = %+v, want failed", got)
		}
	})
	// The fifth check outlasts the time a spent request is given: the TV has
	// read that it failed, so the right PIN must not approve it any more.
	t.Run("late last check", func(t *testing.T) {
		t.Parallel()
		d := newPINRequestDB(t, false)
		started := d.start(t, d.tv)
		d.exec(t, `UPDATE profile_pin_requests SET attempts = 4 WHERE id = $1::uuid`, started.ID)
		d.pins.afterHash = func() {
			d.exec(t, `UPDATE profile_pin_requests SET updated_at = now() - interval '31 seconds' WHERE id = $1::uuid`, started.ID)
			if got := d.poll(t, started.ID); got.Status != "failed" {
				t.Errorf("poll during the check = %+v, want failed", got)
			}
		}
		requireSamePINRequestProblem(t, d, d.verifyCode(t, started.Code, grantPINRight))
		if got := d.poll(t, started.ID); got.Status != "failed" {
			t.Fatalf("poll after the check = %+v, want failed", got)
		}
	})
}

// TestPINRequestEndedMeansNoTokenDB: whatever ends a request, before, during
// or after the PIN check, no approval and no token follow. A device whose
// profile or PIN is gone reads failed at once, so it can start again.
func TestPINRequestEndedMeansNoTokenDB(t *testing.T) {
	for name := range (&pinRequestDB{}).enders() {
		for _, when := range []string{"before the check", "during a right check", "during a wrong check", "after the approval"} {
			t.Run(name+" "+when, func(t *testing.T) {
				t.Parallel()
				d := newPINRequestDB(t, false)
				started := d.start(t, d.tv)
				end := func() { d.enders()[name](t, started.ID) }
				var rec *httptest.ResponseRecorder
				switch when {
				case "before the check":
					end()
					rec = d.verifyCode(t, started.Code, grantPINRight)
					if d.pins.hashes.Load() != 0 {
						t.Fatal("an ended request still hashed a PIN")
					}
				case "during a right check":
					d.pins.afterHash = end
					rec = d.verifyCode(t, started.Code, grantPINRight)
				case "during a wrong check":
					d.pins.afterHash = end
					rec = d.verifyCode(t, started.Code, grantPINWrong)
				case "after the approval":
					d.requireApproved(t, started.Code)
					end()
				}
				if rec != nil {
					requireSamePINRequestProblem(t, d, rec)
				}
				requireSamePINRequestProblem(t, d, d.call(t, http.MethodPost, "/lookup", `{"code":"`+started.Code+`"}`, ""))
				d.requireNoToken(t, started.ID)
				switch name {
				case "PIN change", "PIN removal", "profile deletion":
					if got := d.poll(t, started.ID); got.Status != "failed" {
						t.Fatalf("poll = %+v, want failed", got)
					}
				}
			})
		}
	}
}

// brokenStores is a user store provider that cannot be reached.
type brokenStores struct{ userstore.UserStoreProvider }

func (brokenStores) ForUser(context.Context, int) (userstore.UserStore, error) {
	return nil, errors.New("user store unavailable")
}

// TestPINRequestPollStoreErrorDB: a profile that cannot be read is a server
// error, not a failed request the device would give up on.
func TestPINRequestPollStoreErrorDB(t *testing.T) {
	d := newPINRequestDB(t, false)
	started := d.start(t, d.tv)
	working := d.handler
	d.deps.PINRequests = auth.NewPINRequestService(d.pool, brokenStores{}, d.tokens, d.pins)
	d.handler = newTestHandler(t, d.deps)
	if rec := d.call(t, http.MethodGet, "/"+started.ID, "", d.tv); rec.Code < 500 {
		t.Fatalf("poll = %d %s, want a server error", rec.Code, rec.Body.String())
	}
	d.handler = working
	d.requireApproved(t, started.Code)
}

// requireSamePINRequestProblem checks rec is the answer an unknown code gets.
func requireSamePINRequestProblem(t *testing.T, d *pinRequestDB, rec *httptest.ResponseRecorder) {
	t.Helper()
	unknown := d.verifyCode(t, strings.Repeat("A", 43), grantPINRight)
	got, want := requireProblem(t, rec, TypeNotFound), requireProblem(t, unknown, TypeNotFound)
	if got.Detail != want.Detail || len(got.Errors) != len(want.Errors) {
		t.Fatalf("ended code = %+v, unknown code = %+v, want the same answer", got, want)
	}
}

// TestPINRequestResetsCountOnlyOnApprovalDB: a right PIN whose request ended
// meanwhile leaves the household's count where it was; the approval that wins
// clears it.
func TestPINRequestResetsCountOnlyOnApprovalDB(t *testing.T) {
	d := newPINRequestDB(t, false)
	started := d.start(t, d.tv)
	for range 3 {
		d.verifyCode(t, started.Code, grantPINWrong)
	}
	var next PINRequestStarted
	d.pins.afterHash = func() { next = d.start(t, d.tv) }
	requireProblem(t, d.verifyCode(t, started.Code, grantPINRight), TypeNotFound)
	d.pins.afterHash = nil
	// Four attempts spent: the fifth is the last before the lock.
	d.requireApproved(t, next.Code)
	for i := range 5 {
		if rec := d.householdVerify(t, d.tv, grantPINWrong); rec.Code != http.StatusOK {
			t.Fatalf("attempt %d after the approval = %d, want a cleared count", i+1, rec.Code)
		}
	}

	d = newPINRequestDB(t, false)
	started = d.start(t, d.tv)
	for range 4 {
		d.verifyCode(t, started.Code, grantPINWrong)
	}
	d.pins.afterHash = func() { d.start(t, d.tv) }
	requireProblem(t, d.verifyCode(t, started.Code, grantPINRight), TypeNotFound)
	requireProblem(t, d.householdVerify(t, d.tv, grantPINRight), TypeRateLimited)
}

// TestPINRequestCallersDB: only the account's own ordinary login sessions
// reach the signed-in operations, and only for their own account.
func TestPINRequestCallersDB(t *testing.T) {
	d := newPINRequestDB(t, false)
	started := d.start(t, d.tv)
	requests := []struct{ method, path, body string }{
		{http.MethodPost, "", `{"profile_id":"` + d.profileID + `"}`},
		{http.MethodGet, "/" + started.ID, ""},
		{http.MethodDelete, "/" + started.ID, ""},
		{http.MethodGet, "/" + started.ID + "/summary", ""},
		{http.MethodPost, "/" + started.ID + "/verify", `{"pin":"` + grantPINRight + `"}`},
	}

	impersonation := d.session(t, models.SessionOpenedPassword)
	d.claims[impersonation].ImpersonatorUserID = new(d.account(t))
	handoff := d.session(t, models.SessionOpenedDeviceLogin)
	d.exec(t, `UPDATE auth_sessions SET purpose = $2, bound_profile_id = $3, absolute_expires_at = expires_at WHERE id = $1`,
		d.claims[handoff].SessionID, models.SessionPurposeRemotePlayback, d.profileID)
	temporary := d.session(t, models.SessionOpenedPassword)
	d.claims[temporary].PasswordChangeRequired = true
	d.keys["sa_pin_request"] = &models.APIKey{ID: 1, UserID: d.userID}
	refused := map[string]struct {
		token string
		want  ProblemType
	}{
		"API key":            {"sa_pin_request", TypePermissionDenied},
		"impersonation":      {impersonation, TypePermissionDenied},
		"remote playback":    {handoff, TypePermissionDenied},
		"granted app":        {d.store(t, d.userID, reachSession{opened: models.SessionOpenedAppKey, keyVia: models.AppKeyEnrolledGrant}), TypePermissionDenied},
		"temporary password": {temporary, TypePasswordChangeRequired},
		"no session":         {"", TypeAuthenticationRequired},
	}
	for name, tc := range refused {
		for _, r := range requests {
			t.Run(name+" "+r.method+" "+r.path, func(t *testing.T) {
				requireProblem(t, d.call(t, r.method, r.path, r.body, tc.token), tc.want)
			})
		}
	}
	other := d.store(t, d.account(t), reachSession{opened: models.SessionOpenedPassword})
	for _, r := range requests {
		t.Run("another account "+r.method+" "+r.path, func(t *testing.T) {
			requireProblem(t, d.call(t, r.method, r.path, r.body, other), TypeNotFound)
		})
	}
	if d.pins.hashes.Load() != 0 || d.poll(t, started.ID).Status != "pending" {
		t.Fatal("a refused caller changed the request")
	}

	// A profile without a PIN has nothing to enter.
	open := uuid.NewString()
	if err := d.profiles.CreateProfile(t.Context(), userstore.Profile{ID: open, Name: "Open"}); err != nil {
		t.Fatal(err)
	}
	requireProblem(t, d.call(t, http.MethodPost, "", `{"profile_id":"`+open+`"}`, d.tv), TypeNotFound)
	if d.poll(t, started.ID).Status != "pending" {
		t.Fatal("a refused start replaced the request")
	}
}

// TestPINRequestMalformedInputDB: damaged input is the caller's error on
// every operation, never a server error, and is not echoed.
func TestPINRequestMalformedInputDB(t *testing.T) {
	d := newPINRequestDB(t, false)
	started := d.start(t, d.tv)
	code := started.Code
	verify := "/" + started.ID + "/verify"
	const secretPIN = "73915824"
	bodies := map[string][]string{
		"": {``, `null`, `[]`, `"x"`, `{`, `{}`, `{"profile_id":7}`, `{"profile_id":null}`, `{"profile_id":["` + d.profileID + `"]}`,
			`{"profile_id":""}`, `{"profile_id":"\u0000"}`, `{"profile_id":"nope"}`,
			`{"profile_id":"` + d.profileID + `","device_name":["a",["b"]]}`, `{"profile_id":"` + d.profileID + `","device_name":null}`,
			`{"profile_id":"` + d.profileID + `","device_name":"` + strings.Repeat("n", 129) + `"}`,
			`{"profile_id":"` + d.profileID + `","device_platform":"` + strings.Repeat("p", 65) + `"}`,
			`{"profile_id":"` + d.profileID + `","device_name":"` + strings.Repeat("n", 9<<10) + `"}`},
		"/lookup": {``, `[]`, `{}`, `{"code":null}`, `{"code":5}`, `{"code":["` + code + `"]}`, `{"code":""}`, `{"code":"` + code[:42] + `"}`,
			`{"code":"` + code + `="}`, `{"code":"` + code[:42] + `\u0000"}`, `{"code":"` + code[:42] + `\n"}`, `{"code":"` + strings.Repeat("A", 5<<10) + `"}`},
		"/verify": {``, `[]`, `{"code":"` + code + `"}`, `{"pin":"` + secretPIN + `"}`, `{"code":"` + code + `","pin":null}`,
			`{"code":"` + code + `","pin":73915824}`, `{"code":"` + code + `","pin":[["` + secretPIN + `"]]}`, `{"code":"` + code + `","pin":""}`,
			`{"code":"` + code + `","pin":"` + strings.Repeat("9", 73) + `"}`, `{"code":"` + code + `","pin":"` + strings.Repeat("é", 40) + `"}`,
			`{"code":"` + code[:20] + `","pin":"` + secretPIN + `"}`},
		verify: {``, `[]`, `{}`, `{"pin":null}`, `{"pin":73915824}`, `{"pin":{"a":"` + secretPIN + `"}}`, `{"pin":""}`, `{"pin":"` + strings.Repeat("é", 40) + `"}`},
	}
	for path, list := range bodies {
		for _, body := range list {
			token := d.tv
			if path == "/lookup" || path == "/verify" {
				token = ""
			}
			rec := d.call(t, http.MethodPost, path, body, token)
			if rec.Code < 400 || rec.Code > 499 {
				t.Errorf("POST %s %.80s = %d %s, want a 4xx", path, body, rec.Code, rec.Body.String())
			}
			if answer := rec.Body.String(); strings.Contains(answer, code[:20]) || strings.Contains(answer, secretPIN) {
				t.Errorf("POST %s %.80s echoed a secret: %s", path, body, answer)
			}
		}
	}
	for _, id := range []string{"nope", "%00", "..%2f", strings.Repeat("a", 4<<10), "00000000-0000-0000-0000-000000000000"} {
		for _, r := range []struct{ method, path, body string }{
			{http.MethodGet, "/" + id, ""}, {http.MethodDelete, "/" + id, ""}, {http.MethodGet, "/" + id + "/summary", ""},
			{http.MethodPost, "/" + id + "/verify", `{"pin":"` + grantPINRight + `"}`},
		} {
			if rec := d.call(t, r.method, r.path, r.body, d.tv); rec.Code < 400 || rec.Code > 499 {
				t.Errorf("%s %.40s = %d %s, want a 4xx", r.method, r.path, rec.Code, rec.Body.String())
			}
		}
	}
	// Other spellings of a live request's id name no request.
	for _, id := range []string{"urn:uuid:" + started.ID, "%7B" + started.ID + "%7D", strings.ReplaceAll(started.ID, "-", "")} {
		for _, r := range []struct{ method, path, body string }{
			{http.MethodGet, "/" + id, ""}, {http.MethodDelete, "/" + id, ""}, {http.MethodGet, "/" + id + "/summary", ""},
			{http.MethodPost, "/" + id + "/verify", `{"pin":"` + grantPINRight + `"}`},
		} {
			if rec := d.call(t, r.method, r.path, r.body, d.tv); rec.Code != http.StatusNotFound {
				t.Errorf("%s %s = %d %s, want 404", r.method, r.path, rec.Code, rec.Body.String())
			}
		}
	}
	if d.pins.hashes.Load() != 0 || d.poll(t, started.ID).Status != "pending" {
		t.Fatal("damaged input reached the PIN check or changed the request")
	}
}

// TestPINRequestSecretsStayInTheirAnswersDB: the code appears only in the
// start answer, the token only in the poll, the PIN nowhere, and none of them
// in a log line or the table.
func TestPINRequestSecretsStayInTheirAnswersDB(t *testing.T) {
	var logs bytes.Buffer
	before := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(&logs, &slog.HandlerOptions{Level: slog.LevelDebug})))
	t.Cleanup(func() { slog.SetDefault(before) })

	d := newPINRequestDB(t, false)
	phone := d.session(t, models.SessionOpenedPassword)
	started := d.start(t, d.tv)
	var answers strings.Builder
	record := func(rec *httptest.ResponseRecorder) {
		answers.WriteString(rec.Body.String())
		for name, values := range rec.Header() {
			answers.WriteString(name + strings.Join(values, ","))
		}
	}
	record(d.call(t, http.MethodPost, "/lookup", `{"code":"`+started.Code+`"}`, ""))
	record(d.call(t, http.MethodGet, "/"+started.ID+"/summary", "", phone))
	record(d.verifyCode(t, started.Code, "918273"))
	record(d.verifyCode(t, started.Code, grantPINRight))
	token := d.poll(t, started.ID).ProfileToken
	if token == "" {
		t.Fatal("no token after the right PIN")
	}
	record(d.call(t, http.MethodGet, "/"+started.ID+"/summary", "", phone))
	record(d.verifyCode(t, started.Code, grantPINRight))
	var row string
	if err := d.pool.QueryRow(t.Context(), `SELECT row_to_json(r)::text FROM profile_pin_requests r WHERE id = $1::uuid`, started.ID).Scan(&row); err != nil {
		t.Fatal(err)
	}
	for name, secret := range map[string]string{"code": started.Code, "token": token, "wrong PIN": "918273"} {
		for where, text := range map[string]string{"an answer": answers.String(), "the log": logs.String(), "the table": row} {
			if strings.Contains(text, secret) {
				t.Errorf("the %s is in %s", name, where)
			}
		}
	}
	if strings.Contains(answers.String(), "profile_token") {
		t.Error("an answer other than the poll names a token")
	}
}

// TestPINRequestRetentionDB: the device sign-in retention step removes
// requests expired for over an hour and keeps the rest.
func TestPINRequestRetentionDB(t *testing.T) {
	d := newPINRequestDB(t, false)
	other := d.session(t, models.SessionOpenedPassword)
	old, recent := d.start(t, d.tv), d.start(t, other)
	d.exec(t, `UPDATE profile_pin_requests SET expires_at = now() - interval '61 minutes' WHERE id = $1::uuid`, old.ID)
	d.exec(t, `UPDATE profile_pin_requests SET expires_at = now() - interval '59 minutes' WHERE id = $1::uuid`, recent.ID)
	if _, err := auth.NewDeviceLoginRetention(d.pool).DeleteExpired(t.Context()); err != nil {
		t.Fatal(err)
	}
	requireProblem(t, d.call(t, http.MethodGet, "/"+old.ID, "", d.tv), TypeNotFound)
	if got := decodePINRequest[PINRequestState](t, d.call(t, http.MethodGet, "/"+recent.ID, "", other), http.StatusOK); got.Status != "expired" {
		t.Fatalf("recently expired = %+v", got)
	}
}
