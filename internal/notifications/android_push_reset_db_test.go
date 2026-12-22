package notifications

import (
	"encoding/base64"
	"errors"
	"strings"
	"testing"

	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/Silo-Server/silo-server/internal/secret"
)

// androidResetFixture is an Android installation that account 7 registered
// with key "1", then reinstalled with key "2", and the registrations that
// follow: the owner's with the new key and another account's.
type androidResetFixture struct {
	t                           *testing.T
	repo                        *PushDeviceRepository
	pool                        *pgxpool.Pool
	cipher                      *secret.Cipher
	owner, reinstalled, foreign AndroidPushCommand
	first                       AndroidPushReceipt
}

func androidResetKey(c string) string {
	return base64.RawURLEncoding.EncodeToString([]byte(strings.Repeat(c, 32)))
}

func newAndroidResetFixture(t *testing.T) *androidResetFixture {
	t.Helper()
	repo, pool := newPushDeviceTestRepo(t)
	f := &androidResetFixture{t: t, repo: repo, pool: pool, cipher: testPushCipher(t)}
	f.owner = AndroidPushCommand{UserID: 7, ProfileID: "default", DeviceID: "phone", InstallationKey: androidResetKey("1"), Generation: 5, Token: strings.Repeat("a", 64), PushMode: PushModePrivatePush}
	first, err := repo.ApplyAndroidPush(t.Context(), f.owner, f.cipher)
	if err != nil {
		t.Fatal(err)
	}
	f.first = first
	f.reinstalled = f.owner
	f.reinstalled.InstallationKey, f.reinstalled.Generation, f.reinstalled.Token = androidResetKey("2"), 1, strings.Repeat("b", 64)
	f.foreign = f.reinstalled
	f.foreign.UserID, f.foreign.ProfileID, f.foreign.InstallationKey = 8, "other", androidResetKey("3")
	return f
}

func (f *androidResetFixture) count(query string, args ...any) int {
	f.t.Helper()
	var n int
	if err := f.pool.QueryRow(f.t.Context(), query, args...).Scan(&n); err != nil {
		f.t.Fatal(err)
	}
	return n
}

func (f *androidResetFixture) reset(user int, key string) (bool, error) {
	return f.repo.ResetAndroidPushInstallation(f.t.Context(), AndroidPushReset{UserID: user, DeviceID: f.owner.DeviceID, InstallationKey: key})
}

// mustReset resets the installation for its owner with key and requires that
// it cleared a binding.
func (f *androidResetFixture) mustReset(key string) {
	f.t.Helper()
	if done, err := f.reset(f.owner.UserID, key); err != nil || !done {
		f.t.Fatalf("owner reset=%v err=%v", done, err)
	}
}

// requireForeignRefused requires that another account's registration gets the
// plain proof refusal, which names no owner.
func (f *androidResetFixture) requireForeignRefused(when string) {
	f.t.Helper()
	if _, err := f.repo.ApplyAndroidPush(f.t.Context(), f.foreign, f.cipher); !errors.Is(err, ErrPushInstallationProof) || errors.Is(err, ErrPushInstallationKeyMismatch) {
		f.t.Fatalf("another account %s=%v", when, err)
	}
}

// A reinstalled Android phone keeps its device ID but loses its installation
// key. The owning account may reset the installation and register from
// scratch; any other account is refused and learns nothing beyond the generic
// refusal. Regression: Android had no reset, so the owner's every registration
// after a reinstall answered permission_denied for good.
func TestAndroidPushInstallationResetDB(t *testing.T) {
	f := newAndroidResetFixture(t)
	if _, err := f.repo.ApplyAndroidPush(f.t.Context(), f.reinstalled, f.cipher); !errors.Is(err, ErrPushInstallationKeyMismatch) {
		t.Fatalf("owner with a new key=%v", err)
	}
	f.requireForeignRefused("with a new key")
	if _, err := f.reset(f.foreign.UserID, f.foreign.InstallationKey); !errors.Is(err, ErrPushInstallationProof) {
		t.Fatalf("another account's reset=%v", err)
	}
	if current, _, e := f.repo.getPushDeviceByID(f.t.Context(), f.first.RegistrationID); e != nil || !current.Enabled {
		t.Fatalf("refused reset touched the registration: %+v err=%v", current, e)
	}
	f.mustReset(f.reinstalled.InstallationKey)
	if n := f.count(`SELECT count(*) FROM push_devices WHERE device_id=$1`, f.owner.DeviceID); n != 0 {
		t.Fatalf("reset installation keeps %d rows", n)
	}
	// Until the owner registers again, the cleared installation stays reserved
	// for its account against the ordered and the legacy writer alike.
	if _, err := f.reset(f.foreign.UserID, f.foreign.InstallationKey); !errors.Is(err, ErrPushInstallationProof) {
		t.Fatalf("another account resetting a reserved installation=%v", err)
	}
	if done, e := f.reset(f.owner.UserID, f.reinstalled.InstallationKey); e != nil || done {
		t.Fatalf("owner retrying a cleared installation reset=%v err=%v", done, e)
	}
	f.requireForeignRefused("binding a reset installation")
	legacy := FCMPushDeviceRegistration{UserID: f.foreign.UserID, ProfileID: f.foreign.ProfileID, DeviceID: f.foreign.DeviceID, FCMToken: f.foreign.Token, PushMode: f.foreign.PushMode}
	if _, err := f.repo.UpsertFCM(f.t.Context(), legacy, f.cipher); !errors.Is(err, ErrPushGenerationConflict) {
		t.Fatalf("legacy writer of another account on a reset installation=%v", err)
	}
	again, err := f.repo.ApplyAndroidPush(f.t.Context(), f.reinstalled, f.cipher)
	if err != nil || again.Removed || again.Generation != 1 {
		t.Fatalf("register after reset=%+v err=%v", again, err)
	}
	// A reset retried after its response was lost finds the caller's own key and
	// leaves the new registration alone.
	if done, e := f.reset(f.owner.UserID, f.reinstalled.InstallationKey); e != nil || done {
		t.Fatalf("replayed reset=%v err=%v", done, e)
	}
	if current, _, e := f.repo.getPushDeviceByID(f.t.Context(), again.RegistrationID); e != nil || !current.Enabled {
		t.Fatalf("replayed reset touched the new registration: %+v err=%v", current, e)
	}
	f.requireForeignRefused("after reset")
	if done, e := f.repo.ResetAndroidPushInstallation(f.t.Context(), AndroidPushReset{UserID: f.owner.UserID, DeviceID: "never-registered", InstallationKey: androidResetKey("2")}); e != nil || done {
		t.Fatalf("unknown installation reset=%v err=%v", done, e)
	}
	if n := f.count(`SELECT count(*) FROM android_push_installations WHERE device_id='never-registered'`); n != 0 {
		t.Fatalf("unknown installation reset wrote %d rows", n)
	}
}

// The app resets and sends register 2, loses the answer, then removes the
// server and retires at 3. The retirement must fence the late registration.
func TestAndroidPushResetRetirementFencesALateRegistrationDB(t *testing.T) {
	f := newAndroidResetFixture(t)
	fenced := f.reinstalled
	fenced.InstallationKey, fenced.Generation = androidResetKey("4"), 2
	f.mustReset(fenced.InstallationKey)
	retire := AndroidPushRetirement{DeviceID: f.owner.DeviceID, InstallationKey: fenced.InstallationKey, Generation: 3}
	for range 2 { // the second call is an exact replay after a lost response
		if got, e := f.repo.RetireAndroidPush(f.t.Context(), retire); e != nil || !got.Removed || got.Generation != 3 {
			t.Fatalf("retire after reset=%+v err=%v", got, e)
		}
	}
	if _, err := f.repo.ApplyAndroidPush(f.t.Context(), fenced, f.cipher); !errors.Is(err, ErrPushGenerationConflict) {
		t.Fatalf("registration older than the retirement after reset=%v", err)
	}
	if n := f.count(`SELECT count(*) FROM push_devices WHERE device_id=$1`, f.owner.DeviceID); n != 0 {
		t.Fatalf("late registration revived %d rows", n)
	}
	f.requireForeignRefused("on a fenced installation")
	// Signing out, the app sends its session removal at the retirement's
	// generation when the retirement's answer is slow. The reset left no profile
	// to match, and a refusal there would stop the app registering again.
	removal := AndroidPushCommand{UserID: f.owner.UserID, ProfileID: f.owner.ProfileID, DeviceID: f.owner.DeviceID, InstallationKey: fenced.InstallationKey, Generation: 3, Remove: true}
	if got, e := f.repo.ApplyAndroidPush(f.t.Context(), removal, f.cipher); e != nil || !got.Removed {
		t.Fatalf("owner removal at the retirement's generation=%+v err=%v", got, e)
	}
	foreignRemoval := removal
	foreignRemoval.UserID = f.foreign.UserID
	if _, err := f.repo.ApplyAndroidPush(f.t.Context(), foreignRemoval, f.cipher); !errors.Is(err, ErrPushGenerationConflict) {
		t.Fatalf("another account's removal with the reset's key=%v", err)
	}
	fenced.Generation = 4
	if resumed, e := f.repo.ApplyAndroidPush(f.t.Context(), fenced, f.cipher); e != nil || resumed.Removed {
		t.Fatalf("registration newer than the retirement=%+v err=%v", resumed, e)
	}
}

// The app is reinstalled again before it registers, so a second reset carries
// another key. A retirement with that key must fence the registration sent
// with it, so the second reset has to replace the first one's key.
func TestAndroidPushSecondResetReplacesTheKeyThatFencesDB(t *testing.T) {
	f := newAndroidResetFixture(t)
	f.mustReset(f.reinstalled.InstallationKey)
	late := f.reinstalled
	late.InstallationKey, late.Generation = androidResetKey("4"), 2
	f.mustReset(late.InstallationKey)
	retire := AndroidPushRetirement{DeviceID: f.owner.DeviceID, InstallationKey: late.InstallationKey, Generation: 3}
	if got, e := f.repo.RetireAndroidPush(f.t.Context(), retire); e != nil || !got.Removed {
		t.Fatalf("retire after the second reset=%+v err=%v", got, e)
	}
	if _, err := f.repo.ApplyAndroidPush(f.t.Context(), late, f.cipher); !errors.Is(err, ErrPushGenerationConflict) {
		t.Fatalf("registration older than the retirement=%v", err)
	}
}

// Anyone who knows the device_id can call the retire route without a session.
// A key other than the reset's must not fence, or the owner's registration
// right after its reset would get a second key mismatch.
func TestAndroidPushResetIgnoresARetirementWithAnotherKeyDB(t *testing.T) {
	f := newAndroidResetFixture(t)
	f.mustReset(f.reinstalled.InstallationKey)
	planted := AndroidPushRetirement{DeviceID: f.owner.DeviceID, InstallationKey: f.foreign.InstallationKey, Generation: 1}
	if got, e := f.repo.RetireAndroidPush(f.t.Context(), planted); e != nil || !got.Removed {
		t.Fatalf("retirement with another key=%+v err=%v", got, e)
	}
	f.requireForeignRefused("after a retirement with its key")
	if got, e := f.repo.ApplyAndroidPush(f.t.Context(), f.reinstalled, f.cipher); e != nil || got.Removed || got.Generation != 1 {
		t.Fatalf("owner registering after a retirement with another key=%+v err=%v", got, e)
	}
}
