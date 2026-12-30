package handlers

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"testing"

	"github.com/Silo-Server/silo-server/internal/settingscontract"
	"github.com/Silo-Server/silo-server/internal/settingskeys"
	"github.com/Silo-Server/silo-server/internal/userstore"
)

// The intro-skip pair is one preference stored under two keys for one release:
// revision 7 replaced the boolean playback.auto_skip_intro with the three-way
// playback.intro_skip_mode, and every shipped client still reads the boolean.
// These tests hold the canonical write path to keeping the two in step, because
// a household whose two keys disagree gets a different intro behavior on every
// device it owns.

// storedValueAt reads one explicit row, whatever scope it lives at.
func storedValueAt(
	t *testing.T, store userstore.UserStore, identity userstore.SettingIdentity,
) *userstore.SettingValue {
	t.Helper()
	value, err := store.GetSettingValue(context.Background(), identity)
	if err != nil {
		t.Fatalf("reading %s at %s: %v", identity.Key, identity.Scope, err)
	}
	return value
}

func profileIdentity(key string) userstore.SettingIdentity {
	return userstore.SettingIdentity{
		Key: key, Scope: settingscontract.ScopeProfile, ProfileID: "profile-1",
	}
}

// requireColumn asserts what user_profiles.auto_skip_intro holds, which is
// still what GET /profiles serves and what the web player reads.
func requireColumn(t *testing.T, store userstore.UserStore, want bool, when string) {
	t.Helper()
	profile, err := store.GetProfile(context.Background(), "profile-1")
	if err != nil || profile == nil {
		t.Fatalf("reading profile: %v", err)
	}
	if profile.AutoSkipIntro != want {
		t.Errorf("user_profiles.auto_skip_intro = %v %s, want %v",
			profile.AutoSkipIntro, when, want)
	}
}

// --- Atomicity ---
//
// A mirrored write is three writes: the addressed row, its companion, and (at
// profile scope) the legacy column GET /profiles serves. Landing some of them
// is worse than landing none. The pair disagreeing is exactly the drift the
// mirror exists to prevent, and the client has no way to notice, let alone
// repair it — a 500 tells it the write failed while a preference it never chose
// is now stored.

// failingMirrorStore injects a failure into one write inside the mutation
// transaction, standing in for a store that dies partway through it.
type failingMirrorStore struct {
	userstore.UserStore
	failUpsertKey  string
	failProfileCol bool
}

func (s failingMirrorStore) WithSettingMutationTransaction(
	ctx context.Context,
	mutationID string,
	fn func(userstore.SettingMutationWriter) error,
) error {
	transactioner, ok := s.UserStore.(userstore.SettingMutationTransactioner)
	if !ok {
		return errors.New("wrapped store does not support setting mutation transactions")
	}
	return transactioner.WithSettingMutationTransaction(ctx, mutationID,
		func(writer userstore.SettingMutationWriter) error {
			return fn(failingMirrorWriter{
				SettingMutationWriter: writer,
				failUpsertKey:         s.failUpsertKey,
				failProfileCol:        s.failProfileCol,
			})
		})
}

type failingMirrorWriter struct {
	userstore.SettingMutationWriter
	failUpsertKey  string
	failProfileCol bool
}

func (w failingMirrorWriter) UpsertSettingValue(
	ctx context.Context, id userstore.SettingIdentity, value json.RawMessage,
) (*userstore.SettingValue, error) {
	if w.failUpsertKey != "" && id.Key == w.failUpsertKey {
		return nil, errors.New("storage unavailable")
	}
	return w.SettingMutationWriter.UpsertSettingValue(ctx, id, value)
}

func (w failingMirrorWriter) UpdateProfile(
	ctx context.Context, id string, u userstore.UpdateProfileInput,
) error {
	if w.failProfileCol {
		return errors.New("profile storage unavailable")
	}
	return w.SettingMutationWriter.UpdateProfile(ctx, id, u)
}

func handlerOverStore(t *testing.T, store userstore.UserStore) *SettingValuesHandler {
	t.Helper()
	contract, err := settingscontract.Load()
	if err != nil {
		t.Fatalf("loading contract: %v", err)
	}
	return NewSettingValuesHandler(testUserStoreProvider{store: store}, contract)
}

// TestDeletingEitherHalfClearsBoth. A row left behind would go on resolving as
// an explicit choice at the very scope the caller asked to inherit at.
func TestDeletingEitherHalfClearsBoth(t *testing.T) {
	for _, deleted := range []string{
		settingskeys.PlaybackIntroSkipMode,
		settingskeys.PlaybackAutoSkipIntro,
	} {
		t.Run(deleted, func(t *testing.T) {
			handler, store := newValuesTestHandler(t)
			ctx := seamCtx(t, "profile-1")

			seamSet(t, ctx, handler,
				seamReq(settingskeys.PlaybackIntroSkipMode, settingscontract.ScopeProfile), `"always"`)
			requireColumn(t, store, true, "after the seeding write")

			if err := handler.DeleteSettingValue(ctx, seamUserID, seamReq(deleted, settingscontract.ScopeProfile)); err != nil {
				t.Fatalf("delete %s: %v", deleted, err)
			}
			for _, key := range []string{
				settingskeys.PlaybackIntroSkipMode,
				settingskeys.PlaybackAutoSkipIntro,
			} {
				if value := storedValueAt(t, store, profileIdentity(key)); value != nil {
					t.Errorf("%s survived a delete of %s: %s", key, deleted, value.Value)
				}
			}
			requireColumn(t, store, false, "after the profile-scope value was cleared")
		})
	}
}

// TestAFailedHalfRollsBackTheWholeMirroredWrite: a mirrored write is the
// addressed row, its companion and (at profile scope) the legacy column.
// Landing some of them is worse than landing none, and a write without a
// mutation id leaves no receipt a retry could repair the half-applied state from.
func TestAFailedHalfRollsBackTheWholeMirroredWrite(t *testing.T) {
	for name, failure := range map[string]failingMirrorStore{
		// The pair is written in key order, so failing the enum fails the
		// second row and proves the first one was rolled back rather than
		// merely never attempted.
		"the addressed row fails after its companion landed": {
			failUpsertKey: settingskeys.PlaybackIntroSkipMode,
		},
		"the companion row fails": {
			failUpsertKey: settingskeys.PlaybackAutoSkipIntro,
		},
		"the legacy profile column fails": {failProfileCol: true},
	} {
		t.Run(name, func(t *testing.T) {
			_, store := newValuesTestHandler(t)
			failure.UserStore = store
			handler := handlerOverStore(t, failure)

			_, err := handler.SetSettingValue(seamCtx(t, "profile-1"), seamUserID,
				seamReq(settingskeys.PlaybackIntroSkipMode, settingscontract.ScopeProfile), json.RawMessage(`"always"`))
			requireSettingStatus(t, err, http.StatusInternalServerError, "failed mirrored write")

			for _, key := range []string{
				settingskeys.PlaybackIntroSkipMode,
				settingskeys.PlaybackAutoSkipIntro,
			} {
				if value := storedValueAt(t, store, profileIdentity(key)); value != nil {
					t.Errorf("%s survived a failed write: %s", key, value.Value)
				}
			}
			requireColumn(t, store, false, "after a failed write")
		})
	}
}
