package notifications

import (
	"context"
	"encoding/base64"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"slices"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/Silo-Server/silo-server/internal/secret"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
)

func testPushCipher(t *testing.T) *secret.Cipher {
	t.Helper()
	cipher, err := secret.New([]byte("01234567890123456789012345678901"))
	if err != nil {
		t.Fatalf("new cipher: %v", err)
	}
	return cipher
}

func validApplePushInput() ApplePushRegistrationInput {
	return ApplePushRegistrationInput{
		DeviceID:        "local-device",
		APNsToken:       strings.Repeat("a", 64),
		APNsEnvironment: APNsEnvironmentProd,
		APNsTopic:       ApplePushTopicSilo,
		PushMode:        PushModePrivatePush,
	}
}

// newPushDeviceTestRepo connects to SILO_TEST_DATABASE_URL (skipping when
// unset) and shadows push_devices with a session-local temp table, pinning the
// pool to one connection so every query sees it.
func newPushDeviceTestRepo(t *testing.T) (*PushDeviceRepository, *pgxpool.Pool) {
	t.Helper()
	dsn := os.Getenv("SILO_TEST_DATABASE_URL")
	if dsn == "" {
		t.Skip("set SILO_TEST_DATABASE_URL to run DB-backed push device repository test")
	}

	ctx := context.Background()
	config, err := pgxpool.ParseConfig(dsn)
	if err != nil {
		t.Fatalf("parse db config: %v", err)
	}
	config.MaxConns = 1
	pool, err := pgxpool.NewWithConfig(ctx, config)
	if err != nil {
		t.Fatalf("connect db: %v", err)
	}
	t.Cleanup(pool.Close)

	if _, err := pool.Exec(ctx, `
		CREATE TEMP TABLE push_devices (
			id text PRIMARY KEY,
			user_id integer NOT NULL,
			profile_id text NOT NULL,
			device_id varchar(128) NOT NULL,
			platform text NOT NULL,
			provider text NOT NULL,
			apns_environment text,
			apns_topic text,
			apns_token_ciphertext text,
			apns_token_hash text,
			fcm_token_ciphertext text,
			fcm_token_hash text,
			server_device_id text NOT NULL,
			push_mode text NOT NULL DEFAULT 'private_push',
			enabled boolean NOT NULL DEFAULT true,
			last_seen_at timestamptz,
			last_success_at timestamptz,
			last_failure_at timestamptz,
			last_failure_code text,
			login_session_id text,
			created_at timestamptz NOT NULL DEFAULT now(),
			updated_at timestamptz NOT NULL DEFAULT now(),
			CONSTRAINT push_devices_profile_device_platform_key UNIQUE (profile_id, device_id, platform),
			CONSTRAINT push_devices_server_device_id_key UNIQUE (server_device_id)
		) ON COMMIT PRESERVE ROWS`); err != nil {
		t.Fatalf("create temp push_devices table: %v", err)
	}
	for _, name := range []string{"20260906054410_ordered_android_push_registrations.sql", "20260906184134_ordered_apple_push_registrations.sql"} {
		migration, err := os.ReadFile("../../migrations/sql/" + name)
		if err != nil {
			t.Fatal(err)
		}
		ddl := strings.Split(strings.Split(string(migration), "-- +goose StatementBegin")[1], "-- +goose StatementEnd")[0]
		ddl = strings.ReplaceAll(ddl, "CREATE TABLE public.", "CREATE TEMP TABLE ")
		if _, err = pool.Exec(ctx, ddl); err != nil {
			t.Fatal(err)
		}
	}

	return NewPushDeviceRepository(pool), pool
}

func TestPushDeviceRepositoryUpsertApplePreservesStableIDs(t *testing.T) {
	ctx := context.Background()
	repo, pool := newPushDeviceTestRepo(t)
	cipher := testPushCipher(t)
	registration := ApplePushDeviceRegistration{
		UserID:          42,
		ProfileID:       "profile-1",
		DeviceID:        "local-device",
		APNsToken:       strings.Repeat("a", 64),
		APNsEnvironment: APNsEnvironmentProd,
		APNsTopic:       ApplePushTopicSilo,
		PushMode:        PushModePrivatePush,
	}

	first, err := repo.UpsertApple(ctx, registration, cipher)
	if err != nil {
		t.Fatalf("first upsert: %v", err)
	}
	registration.APNsToken = strings.Repeat("b", 64)
	registration.PushMode = PushModeInAppOnly
	second, err := repo.UpsertApple(ctx, registration, cipher)
	if err != nil {
		t.Fatalf("second upsert: %v", err)
	}

	if second.ID != first.ID {
		t.Fatalf("row id changed on token rotation: %q != %q", second.ID, first.ID)
	}
	if second.ServerDeviceID != first.ServerDeviceID {
		t.Fatalf("server device id changed on token rotation: %q != %q", second.ServerDeviceID, first.ServerDeviceID)
	}
	if second.APNsTokenHash != apnsTokenHash(registration.APNsToken) {
		t.Fatalf("token hash = %q, want rotated hash", second.APNsTokenHash)
	}
	if first.APNsTokenHash == second.APNsTokenHash {
		t.Fatalf("token hash did not change after rotation")
	}
	plaintext, err := cipher.Decrypt(second.APNsTokenCiphertext, pushDeviceAPNsTokenAAD(second.ID))
	if err != nil {
		t.Fatalf("decrypt rotated token: %v", err)
	}
	if plaintext != registration.APNsToken {
		t.Fatalf("rotated plaintext = %q", plaintext)
	}
	if strings.Contains(second.APNsTokenCiphertext, registration.APNsToken) {
		t.Fatal("stored ciphertext exposes the token")
	}
	if _, err := cipher.Decrypt(second.APNsTokenCiphertext, pushDeviceAPNsTokenAAD(second.ID+"-other")); err == nil {
		t.Fatal("stored token decrypted with another row's AAD")
	}
	if apnsTokenHash(strings.ToUpper(registration.APNsToken)) != second.APNsTokenHash {
		t.Fatal("APNs token hash must ignore token case")
	}
	if !second.Enabled || second.PushMode != PushModeInAppOnly {
		t.Fatalf("upsert did not re-enable/update mode: %+v", second)
	}

	var count int
	if err := pool.QueryRow(ctx, `SELECT count(*) FROM push_devices`).Scan(&count); err != nil {
		t.Fatalf("count rows: %v", err)
	}
	if count != 1 {
		t.Fatalf("row count = %d, want 1", count)
	}
}

// A reinstalled iPhone keeps its device ID but loses its installation key. The
// owning account may reset the installation and register from scratch; any
// other account is refused and learns nothing beyond the generic refusal.
func TestApplePushInstallationResetDB(t *testing.T) {
	repo, pool := newPushDeviceTestRepo(t)
	ctx, cipher := t.Context(), testPushCipher(t)
	key := func(c string) string { return base64.RawURLEncoding.EncodeToString([]byte(strings.Repeat(c, 32))) }
	owner := ApplePushCommand{UserID: 7, ProfileID: "profile", InstallationKey: key("1"), Generation: 5, ApplePushRegistrationInput: validApplePushInput()}
	first, err := repo.ApplyApplePushAndFinalize(ctx, owner, cipher, nil)
	if err != nil {
		t.Fatal(err)
	}
	reinstalled := owner
	reinstalled.InstallationKey, reinstalled.Generation, reinstalled.APNsToken = key("2"), 1, strings.Repeat("b", 64)
	foreign := reinstalled
	foreign.UserID, foreign.ProfileID, foreign.InstallationKey = 8, "other", key("3")
	if _, err = repo.ApplyApplePushAndFinalize(ctx, reinstalled, cipher, nil); !errors.Is(err, ErrPushInstallationKeyMismatch) {
		t.Fatalf("owner with a new key=%v", err)
	}
	if _, err = repo.ApplyApplePushAndFinalize(ctx, foreign, cipher, nil); !errors.Is(err, ErrPushInstallationProof) || errors.Is(err, ErrPushInstallationKeyMismatch) {
		t.Fatalf("another account with a new key=%v", err)
	}
	count := func(query string, args ...any) int {
		t.Helper()
		var n int
		if err := pool.QueryRow(ctx, query, args...).Scan(&n); err != nil {
			t.Fatal(err)
		}
		return n
	}
	reset := func(user int, k string) (bool, error) {
		return repo.ResetApplePushInstallation(ctx, ApplePushReset{UserID: user, DeviceID: owner.DeviceID, InstallationKey: k})
	}

	if _, err = reset(foreign.UserID, foreign.InstallationKey); !errors.Is(err, ErrPushInstallationProof) {
		t.Fatalf("another account's reset=%v", err)
	}
	if current, _, e := repo.getPushDeviceByID(ctx, first.RegistrationID); e != nil || !current.Enabled {
		t.Fatalf("refused reset touched the registration: %+v err=%v", current, e)
	}
	if done, e := reset(owner.UserID, reinstalled.InstallationKey); e != nil || !done {
		t.Fatalf("owner reset=%v err=%v", done, e)
	}
	if n := count(`SELECT count(*) FROM push_devices`); n != 0 {
		t.Fatalf("reset installation keeps %d rows", n)
	}
	// Until the owner registers again, the cleared installation stays reserved
	// for its account against the ordered and the legacy writer alike.
	if _, err = reset(foreign.UserID, foreign.InstallationKey); !errors.Is(err, ErrPushInstallationProof) {
		t.Fatalf("another account resetting a reserved installation=%v", err)
	}
	if done, e := reset(owner.UserID, reinstalled.InstallationKey); e != nil || done {
		t.Fatalf("owner retrying a cleared installation reset=%v err=%v", done, e)
	}
	if _, err = repo.ApplyApplePushAndFinalize(ctx, foreign, cipher, nil); !errors.Is(err, ErrPushInstallationProof) || errors.Is(err, ErrPushInstallationKeyMismatch) {
		t.Fatalf("another account binding a reset installation=%v", err)
	}
	legacy := ApplePushDeviceRegistration{UserID: foreign.UserID, ProfileID: foreign.ProfileID, DeviceID: foreign.DeviceID, APNsToken: foreign.APNsToken, APNsEnvironment: foreign.APNsEnvironment, APNsTopic: foreign.APNsTopic, PushMode: foreign.PushMode}
	if _, err = repo.UpsertApple(ctx, legacy, cipher); !errors.Is(err, ErrPushGenerationConflict) {
		t.Fatalf("legacy writer of another account on a reset installation=%v", err)
	}
	again, err := repo.ApplyApplePushAndFinalize(ctx, reinstalled, cipher, nil)
	if err != nil || !again.Enabled || again.Generation != 1 {
		t.Fatalf("register after reset=%+v err=%v", again, err)
	}
	// A reset retried after its response was lost finds the caller's own key and
	// leaves the new registration alone.
	if done, e := reset(owner.UserID, reinstalled.InstallationKey); e != nil || done {
		t.Fatalf("replayed reset=%v err=%v", done, e)
	}
	if current, _, e := repo.getPushDeviceByID(ctx, again.RegistrationID); e != nil || !current.Enabled {
		t.Fatalf("replayed reset touched the new registration: %+v err=%v", current, e)
	}
	if _, err = repo.ApplyApplePushAndFinalize(ctx, foreign, cipher, nil); !errors.Is(err, ErrPushInstallationProof) || errors.Is(err, ErrPushInstallationKeyMismatch) {
		t.Fatalf("another account after reset=%v", err)
	}

	// The app resets and sends register 2, loses the answer, then removes the
	// server and retires at 3. The retirement must fence the late registration.
	fenced := reinstalled
	fenced.InstallationKey, fenced.Generation = key("4"), 2
	if done, e := reset(owner.UserID, fenced.InstallationKey); e != nil || !done {
		t.Fatalf("second reset=%v err=%v", done, e)
	}
	retire := ApplePushRetirement{DeviceID: owner.DeviceID, InstallationKey: fenced.InstallationKey, Generation: 3}
	for range 2 { // the second call is an exact replay after a lost response
		if got, e := repo.RetireApplePush(ctx, retire); e != nil || !got.Removed || got.Generation != 3 {
			t.Fatalf("retire after reset=%+v err=%v", got, e)
		}
	}
	if _, err = repo.ApplyApplePushAndFinalize(ctx, fenced, cipher, nil); !errors.Is(err, ErrPushGenerationConflict) {
		t.Fatalf("registration older than the retirement after reset=%v", err)
	}
	if n := count(`SELECT count(*) FROM push_devices`); n != 0 {
		t.Fatalf("late registration revived %d rows", n)
	}
	if _, err = repo.ApplyApplePushAndFinalize(ctx, foreign, cipher, nil); !errors.Is(err, ErrPushInstallationProof) || errors.Is(err, ErrPushInstallationKeyMismatch) {
		t.Fatalf("another account on a fenced installation=%v", err)
	}
	fenced.Generation = 4
	if resumed, e := repo.ApplyApplePushAndFinalize(ctx, fenced, cipher, nil); e != nil || !resumed.Enabled {
		t.Fatalf("registration newer than the retirement=%+v err=%v", resumed, e)
	}

	// Anyone who knows the device_id can call the retire route without a
	// session. A key other than the reset's must not fence, or the owner's
	// registration right after its reset would get a second key mismatch.
	recovered := reinstalled
	recovered.InstallationKey = key("5")
	if done, e := reset(owner.UserID, recovered.InstallationKey); e != nil || !done {
		t.Fatalf("third reset=%v err=%v", done, e)
	}
	planted := ApplePushRetirement{DeviceID: owner.DeviceID, InstallationKey: foreign.InstallationKey, Generation: 1}
	if got, e := repo.RetireApplePush(ctx, planted); e != nil || !got.Removed {
		t.Fatalf("retirement with another key=%+v err=%v", got, e)
	}
	if _, err = repo.ApplyApplePushAndFinalize(ctx, foreign, cipher, nil); !errors.Is(err, ErrPushInstallationProof) || errors.Is(err, ErrPushInstallationKeyMismatch) {
		t.Fatalf("another account after a retirement with its key=%v", err)
	}
	if got, e := repo.ApplyApplePushAndFinalize(ctx, recovered, cipher, nil); e != nil || !got.Enabled || got.Generation != 1 {
		t.Fatalf("owner registering after a retirement with another key=%+v err=%v", got, e)
	}

	if done, e := repo.ResetApplePushInstallation(ctx, ApplePushReset{UserID: owner.UserID, DeviceID: "never-registered", InstallationKey: key("2")}); e != nil || done {
		t.Fatalf("unknown installation reset=%v err=%v", done, e)
	}
	if n := count(`SELECT count(*) FROM apple_push_installations WHERE device_id='never-registered'`); n != 0 {
		t.Fatalf("unknown installation reset wrote %d rows", n)
	}
}

// loginSessionPushDB returns a repository on a schema with its own copies of
// the push and login session tables, holding one session in each state a
// registration can find its login in.
func loginSessionPushDB(t *testing.T) (*PushDeviceRepository, *pgxpool.Pool) {
	t.Helper()
	repo, pool := noLoginsPushDB(t)
	if _, err := pool.Exec(t.Context(), `
		INSERT INTO auth_sessions (id, user_id, expires_at, revoked_at) VALUES
			('live', 7, now() + interval '1 hour', NULL),
			('revoked', 7, now() + interval '1 hour', now()),
			('expired', 7, now() - interval '1 hour', NULL)`); err != nil {
		t.Fatal(err)
	}
	return repo, pool
}

// noLoginsPushDB returns a repository on a schema with its own empty copies of
// the push, login session and API key tables.
func noLoginsPushDB(t *testing.T) (*PushDeviceRepository, *pgxpool.Pool) {
	t.Helper()
	pool := schemaDB(t, "push_login_session_")
	if _, err := pool.Exec(t.Context(), `
		CREATE TABLE auth_sessions (LIKE public.auth_sessions INCLUDING ALL);
		CREATE TABLE api_keys (LIKE public.api_keys INCLUDING ALL);
		CREATE TABLE push_devices (LIKE public.push_devices INCLUDING ALL);
		CREATE TABLE push_delivery_attempts (LIKE public.push_delivery_attempts INCLUDING ALL);
		CREATE TABLE push_profile_set_wakes (LIKE public.push_profile_set_wakes INCLUDING ALL);
		ALTER TABLE push_delivery_attempts ADD FOREIGN KEY (push_device_id) REFERENCES push_devices(id) ON DELETE CASCADE;
		CREATE TABLE apple_push_installations (LIKE public.apple_push_installations INCLUDING ALL);
		CREATE TABLE android_push_installations (LIKE public.android_push_installations INCLUDING ALL)`); err != nil {
		t.Fatal(err)
	}
	return NewPushDeviceRepository(pool), pool
}

// sessionDevice is one ordered registration made by registerForSession.
type sessionDevice struct{ id, platform, serverDeviceID string }

// registerForSession registers one ordered device per platform, named after
// the login session that registers it: Apple first, then Android.
func registerForSession(t *testing.T, repo *PushDeviceRepository, session string) (apple, android sessionDevice) {
	t.Helper()
	ctx, cipher := t.Context(), testPushCipher(t)
	key := base64.RawURLEncoding.EncodeToString([]byte(strings.Repeat("k", 32)))
	input := validApplePushInput()
	input.DeviceID, input.LoginSessionID = "apple-"+session, session
	appleReceipt, err := repo.ApplyApplePush(ctx, ApplePushCommand{UserID: 7, ProfileID: "default", InstallationKey: key, Generation: 1, ApplePushRegistrationInput: input}, cipher)
	if err != nil {
		t.Fatal(err)
	}
	androidReceipt, err := repo.ApplyAndroidPush(ctx, AndroidPushCommand{UserID: 7, ProfileID: "default", DeviceID: "android-" + session, InstallationKey: key, Generation: 1,
		Token: strings.Repeat("a", 64), PushMode: PushModePrivatePush, LoginSessionID: session}, cipher)
	if err != nil {
		t.Fatal(err)
	}
	return sessionDevice{input.DeviceID, PushPlatformApple, appleReceipt.ServerDeviceID},
		sessionDevice{"android-" + session, PushPlatformAndroid, androidReceipt.ServerDeviceID}
}

// Push follows the login that registered the device, whichever way that login
// ended: fan-out and test sends refuse the device and retention removes its
// token. A registration with no known session keeps delivering, and a session a
// restored backup no longer holds counts as ended.
func TestPushStopsWhenTheRegisteringLoginEndsDB(t *testing.T) {
	repo, pool := loginSessionPushDB(t)
	ctx := t.Context()
	wantDelivered := map[string]bool{"live": true, "": true, "revoked": false, "expired": false, "deleted": false}
	devices := map[sessionDevice]string{}
	for session := range wantDelivered {
		apple, android := registerForSession(t, repo, session)
		devices[apple], devices[android] = session, session
	}

	tx, err := pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	listed, err := repo.ListEnabledPushByProfiles(ctx, tx, []profileKey{{7, "default"}}, []string{PushPlatformApple, PushPlatformAndroid})
	_ = tx.Rollback(ctx)
	if err != nil {
		t.Fatal(err)
	}
	picked := map[string]bool{}
	for _, device := range listed[profileKey{7, "default"}] {
		picked[device.DeviceID] = true
	}
	for device, session := range devices {
		want := wantDelivered[session]
		if picked[device.id] != want {
			t.Errorf("fan-out picked %s (session %q) = %v, want %v", device.id, session, picked[device.id], want)
		}
		_, _, err := repo.EnqueueTestAttempt(ctx, device.platform, 7, "default", device.serverDeviceID)
		if delivered := !errors.Is(err, ErrPushDeliveryNotFound); delivered != want {
			t.Errorf("test send to %s (session %q): err=%v, want delivered=%v", device.id, session, err, want)
		}
	}

	if _, err := repo.DeleteEndedLoginRegistrations(ctx); err != nil {
		t.Fatal(err)
	}
	rows, err := pool.Query(ctx, `SELECT device_id FROM push_devices`)
	if err != nil {
		t.Fatal(err)
	}
	kept, err := pgx.CollectRows(rows, pgx.RowTo[string])
	if err != nil {
		t.Fatal(err)
	}
	for device, session := range devices {
		if got := slices.Contains(kept, device.id); got != wantDelivered[session] {
			t.Errorf("retention kept %s (session %q) = %v, want %v", device.id, session, got, wantDelivered[session])
		}
	}
}

// A push queued while the login was live must not leave once it has ended: the
// retry schedule can hold an attempt for half an hour after the revoke.
func TestQueuedPushStopsWhenTheRegisteringLoginEndsDB(t *testing.T) {
	repo, pool := loginSessionPushDB(t)
	ctx := t.Context()
	var relayed atomic.Int32
	relay := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		relayed.Add(1)
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"request_id":"r","status":"accepted"}`))
	}))
	t.Cleanup(relay.Close)
	sender := newRelayTestSender(relay)
	sender.devices, sender.cipher = repo, testPushCipher(t)
	sender.settings = NewSettings(mapSettingReader{
		SettingPushRelayURL: relay.URL, SettingPushRelayAPIKey: "relay-key", SettingAndroidPushDeliveryEnabled: "true",
	})

	_, device := registerForSession(t, repo, "live")
	queue := func() PushDeliveryAttempt {
		t.Helper()
		attempt, _, err := repo.EnqueueTestAttempt(ctx, device.platform, 7, "default", device.serverDeviceID)
		if err != nil {
			t.Fatal(err)
		}
		// Sent as the dispatcher sends it: under a claim.
		claimed, err := repo.ClaimPushAttemptByID(ctx, attempt.ID)
		if err != nil || len(claimed) != 1 {
			t.Fatalf("claim = %v, %v", claimed, err)
		}
		return claimed[0]
	}
	queued := queue()

	if got := sender.processAttempt(ctx, queue()); got == nil || got.Outcome != PushOutcomeDelivered || relayed.Load() != 1 {
		t.Fatalf("attempt with a live login = %+v after %d relay calls, want delivered after 1", got, relayed.Load())
	}

	if _, err := pool.Exec(ctx, `UPDATE auth_sessions SET revoked_at = now() WHERE id = 'live'`); err != nil {
		t.Fatal(err)
	}
	got := sender.processAttempt(ctx, queued)
	if got == nil || got.Outcome != PushOutcomeFailed || got.NextRetryAt != nil || got.UpstreamReason == nil || *got.UpstreamReason != "login_session_ended" {
		t.Fatalf("attempt after the revoke = %+v, want failed for good", got)
	}
	if relayed.Load() != 1 {
		t.Fatalf("relay calls after the revoke = %d, want 1", relayed.Load())
	}
}

// Retirement needs no login session: the installation key is its only proof.
// Another key leaves the phone registered, and the phone's own key stops its
// deliveries.
func TestRetireApplePushStopsDeliveryAndOrdersAgainstRegistrationDB(t *testing.T) {
	repo, pool := newPushDeviceTestRepo(t)
	key := func(fill string) string {
		return base64.RawURLEncoding.EncodeToString([]byte(strings.Repeat(fill, 32)))
	}
	cmd := ApplePushCommand{UserID: 7, ProfileID: "profile", InstallationKey: key("k"), Generation: 1, ApplePushRegistrationInput: validApplePushInput()}
	if _, err := repo.ApplyApplePush(t.Context(), cmd, testPushCipher(t)); err != nil {
		t.Fatal(err)
	}
	requireRetireNeedsKey(t, pool, func(installationKey string) error {
		_, err := repo.RetireApplePush(t.Context(), ApplePushRetirement{DeviceID: cmd.DeviceID, InstallationKey: installationKey, Generation: 2})
		return err
	}, key("k"), key("x"))
}

func TestRetireAndroidPushStopsDeliveryAndOrdersAgainstRegistrationDB(t *testing.T) {
	repo, pool := newPushDeviceTestRepo(t)
	key := func(fill string) string {
		return base64.RawURLEncoding.EncodeToString([]byte(strings.Repeat(fill, 32)))
	}
	cmd := AndroidPushCommand{UserID: 7, ProfileID: "default", DeviceID: "phone", InstallationKey: key("k"), Generation: 1, Token: strings.Repeat("a", 64), PushMode: PushModePrivatePush}
	if _, err := repo.ApplyAndroidPush(t.Context(), cmd, testPushCipher(t)); err != nil {
		t.Fatal(err)
	}
	requireRetireNeedsKey(t, pool, func(installationKey string) error {
		_, err := repo.RetireAndroidPush(t.Context(), AndroidPushRetirement{DeviceID: cmd.DeviceID, InstallationKey: installationKey, Generation: 2})
		return err
	}, key("k"), key("x"))
}

func requireRetireNeedsKey(t *testing.T, pool *pgxpool.Pool, retire func(installationKey string) error, own, other string) {
	t.Helper()
	registered := func() (n int) {
		t.Helper()
		if err := pool.QueryRow(t.Context(), `SELECT count(*) FROM push_devices WHERE enabled`).Scan(&n); err != nil {
			t.Fatal(err)
		}
		return n
	}
	if err := retire(other); !errors.Is(err, ErrPushInstallationProof) || registered() != 1 {
		t.Fatalf("retirement with another key = %v with %d phones registered, want ErrPushInstallationProof and 1", err, registered())
	}
	if err := retire(own); err != nil || registered() != 0 {
		t.Fatalf("retirement = %v with %d phones registered, want 0", err, registered())
	}
}
