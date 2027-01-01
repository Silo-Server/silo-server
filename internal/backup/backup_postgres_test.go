package backup

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/Silo-Server/silo-server/internal/adminjob"
	"github.com/Silo-Server/silo-server/internal/appkeys/appkeystest"
	"github.com/Silo-Server/silo-server/internal/backup/backuptest"
	"github.com/Silo-Server/silo-server/internal/blobstore"
	"github.com/Silo-Server/silo-server/internal/config"
	"github.com/Silo-Server/silo-server/internal/s3client/s3test"
	"github.com/Silo-Server/silo-server/internal/secret"
	"github.com/Silo-Server/silo-server/internal/serveridentity"
	"github.com/Silo-Server/silo-server/internal/serversettings"
	"github.com/Silo-Server/silo-server/internal/tv"
)

// testDB opens SILO_TEST_DATABASE_URL, a migrated database other tests share.
// A test that runs pg_dump or pg_restore uses backuptest.Database instead:
// other packages' tests create and drop schemas here while a dump reads them.
func testDB(t *testing.T) (*pgxpool.Pool, string) {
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
	return pool, dsn
}

func testTools(t *testing.T) Tools {
	t.Helper()
	tools, err := FindTools(t.Context())
	if err != nil {
		t.Skipf("PostgreSQL client tools: %v", err)
	}
	return tools
}

func randomHex(t *testing.T, n int) string {
	t.Helper()
	b := make([]byte, n)
	if _, err := rand.Read(b); err != nil {
		t.Fatal(err)
	}
	return hex.EncodeToString(b)
}

// createDatabase makes an empty database on the test server and drops it at
// the end of the test.
func createDatabase(t *testing.T, pool *pgxpool.Pool, dsn string) string {
	t.Helper()
	name := "silo_backup_test_" + randomHex(t, 4)
	if _, err := pool.Exec(t.Context(), "CREATE DATABASE "+ident(name)); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		_, _ = pool.Exec(context.Background(), "DROP DATABASE IF EXISTS "+ident(name)+" WITH (FORCE)")
	})
	url, err := WithDatabase(dsn, name)
	if err != nil {
		t.Fatal(err)
	}
	return url
}

// setSetting writes a setting for the test and puts the previous state back.
// Other packages' tests share the database, so the keys a test sets are ones
// nothing else reads.
func setSetting(t *testing.T, pool *pgxpool.Pool, settings *serversettings.EncryptedSettingsRepo, key, value string) {
	t.Helper()
	ctx := t.Context()
	var previous string
	err := pool.QueryRow(ctx, `SELECT value FROM server_settings WHERE key = $1`, key).Scan(&previous)
	existed := err == nil
	if err != nil && !errors.Is(err, pgx.ErrNoRows) {
		t.Fatal(err)
	}
	if err := settings.Set(ctx, key, value); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if existed {
			_, _ = pool.Exec(context.Background(), `UPDATE server_settings SET value = $2 WHERE key = $1`, key, previous)
			return
		}
		_, _ = pool.Exec(context.Background(), `DELETE FROM server_settings WHERE key = $1`, key)
	})
}

// roundTripSeed is what the round trip writes before backing up.
var storageIdentities = []string{blobstore.IdentitySettingKey, blobstore.OperationalIdentitySettingKey}

type roundTripSeed struct {
	secretKey, secretValue string
	missingKey             string
	blobs                  map[string][]byte
	userID                 int64
	// profileID is the account's profile, and collections the collections
	// the account and the profile are allowed.
	profileID   string
	collections [2]string
	// leftOut is a stored blob the backup must not copy.
	leftOut string
}

// seedRoundTrip writes an encrypted setting, recorded storage identities, a
// branding asset, a library with a poster, a library whose poster is gone,
// and a profile with an uploaded avatar, all removed again when the test
// ends.
func seedRoundTrip(t *testing.T, pool *pgxpool.Pool, settings *serversettings.EncryptedSettingsRepo, store blobstore.Store) roundTripSeed {
	t.Helper()
	ctx := t.Context()
	suffix := randomHex(t, 4)
	seed := roundTripSeed{secretKey: "s3.operational_token_secret", secretValue: "token-" + suffix, missingKey: "library-posters/" + suffix + "-gone.jpg"}
	setSetting(t, pool, settings, seed.secretKey, seed.secretValue)
	setSetting(t, pool, settings, "branding.mark_light_ref", suffix+".webp")
	// A signing key, which no restore brings back (rotatedSettings).
	setSetting(t, pool, settings, settingJWTSecret, "backup-jwt-"+suffix)
	// The source's recorded stores, which a separate restore must not keep.
	for _, key := range storageIdentities {
		setSetting(t, pool, settings, key, "local|/elsewhere")
	}
	exec := func(sql string, args ...any) {
		t.Helper()
		if _, err := pool.Exec(ctx, sql, args...); err != nil {
			t.Fatal(err)
		}
	}
	var folderID, userID int64
	if err := pool.QueryRow(ctx, `SELECT (SELECT COALESCE(MAX(id), 0) + 1000 FROM media_folders), (SELECT COALESCE(MAX(id), 0) + 1000 FROM users)`).Scan(&folderID, &userID); err != nil {
		t.Fatal(err)
	}
	posterKey := "library-posters/" + suffix + ".jpg"
	exec(`INSERT INTO media_folders (id, type, name, poster_path) VALUES ($1, 'movies', $2, $3), ($4, 'movies', $5, $6)`,
		folderID, "Backup test "+suffix, posterKey, folderID+1, "Backup test gone "+suffix, seed.missingKey)
	t.Cleanup(func() {
		_, _ = pool.Exec(context.Background(), `DELETE FROM media_folders WHERE id IN ($1, $2)`, folderID, folderID+1)
	})
	profileID := "backup-test-" + suffix
	avatarKey := "profile-avatars/" + profileID + "/original.webp"
	exec(`INSERT INTO users (id, role, username) VALUES ($1, 'user', $2)`, userID, "backup-test-"+suffix)
	t.Cleanup(func() { _, _ = pool.Exec(context.Background(), `DELETE FROM users WHERE id = $1`, userID) })
	exec(`INSERT INTO user_profiles (id, user_id, name, avatar) VALUES ($1, $2, 'Backup', $3)`, profileID, userID, "upload:"+avatarKey)
	// A sign-in the restore must not bring back (secretTables, secretLeftOut).
	exec(`INSERT INTO auth_sessions (id, user_id, expires_at) VALUES ($1, $2, now() + interval '1 day')`, "backup-test-"+suffix, userID)
	// An API key, which a full restore replaces with the live ones and a
	// separate restore leaves out (secretTables, secretCarried).
	exec(`INSERT INTO api_keys (user_id, label, key_hash) VALUES ($1, 'in backup', encode(sha256(convert_to($2, 'UTF8')), 'hex'))`, userID, "in-backup-"+suffix)
	// A browser push subscription, which a full restore also takes from the
	// live server.
	exec(`INSERT INTO web_push_subscriptions (id, user_id, profile_id, endpoint, p256dh, auth, device_name, enabled, consecutive_failures, created_at, updated_at)
		VALUES ($1, $2, $3, 'https://push.example.test/'||$1, 'key', 'auth', 'Browser', true, 0, now(), now())`, "push-"+suffix, userID, profileID)
	// App keys of this passwordless account, which a separate restore
	// leaves out and a full restore carries.
	person, device := appkeystest.NewKey(t), appkeystest.NewKey(t)
	personID := uuid.NewString()
	exec(`INSERT INTO auth_person_keys (id, user_id, public_key, key_id, enrolled_via) VALUES ($1, $2, $3, $4, 'session')`,
		personID, userID, person.Public().Bytes(), person.Public().KeyID())
	exec(`INSERT INTO auth_device_keys (id, user_id, public_key, key_id, kind, name, enrolled_via, person_key_id)
		VALUES ($1, $2, $3, $4, 'device', 'Phone', 'introduce', $5)`, uuid.NewString(), userID, device.Public().Bytes(), device.Public().KeyID(), personID)
	seed.userID = userID
	// Live TV allowances in restricted mode: the account's and its
	// profile's, each of a collection.
	seed.profileID = profileID
	seed.collections = [2]string{"backup-col-a-" + suffix, "backup-col-b-" + suffix}
	exec(`INSERT INTO tv_collections (id, name) VALUES ($1, $1), ($2, $2)`, seed.collections[0], seed.collections[1])
	exec(`INSERT INTO tv_access_allowances (user_id, target, collection_id) VALUES ($1, 'collection', $2)`, userID, seed.collections[0])
	exec(`INSERT INTO tv_access_allowances (user_id, profile_id, target, collection_id) VALUES ($1, $2, 'collection', $3)`, userID, profileID, seed.collections[1])
	exec(`INSERT INTO server_settings (key, value) VALUES ('tv.access_mode', 'restricted') ON CONFLICT (key) DO UPDATE SET value = EXCLUDED.value`)
	t.Cleanup(func() { _, _ = pool.Exec(context.Background(), `DELETE FROM user_profiles WHERE id = $1`, profileID) })
	// Only subtitle sites can supply their tracks again. The backup keeps
	// uploads and both tracks of a transcription and translation job.
	setSetting(t, pool, settings, config.BackupIncludeSubtitlesSettingKey, "false")
	uploadedSub, providerSub := "subtitles/"+suffix+"-upload.srt", "subtitles/"+suffix+"-provider.srt"
	transcribed, translated := "subtitles/"+suffix+"-transcribed.srt", "subtitles/"+suffix+"-translated.srt"
	exec(`INSERT INTO media_items (content_id, type, title) VALUES ($1, 'movie', 'Backup subtitles')`, "backup-test-"+suffix)
	exec(`INSERT INTO media_files (id, media_folder_id, file_path, content_id) VALUES ($1, $2, $3, $4)`,
		folderID, folderID, "/backup-test/"+suffix+".mkv", "backup-test-"+suffix)
	t.Cleanup(func() {
		_, _ = pool.Exec(context.Background(), `DELETE FROM media_items WHERE content_id = $1`, "backup-test-"+suffix)
	})
	exec(`INSERT INTO downloaded_subtitles (media_file_id, provider, language, format, s3_key) VALUES
		($1, 'upload', 'en', 'srt', $2), ($1, 'opensubtitles', 'en', 'srt', $3),
		($1, 'transcribed', 'en', 'srt', $4), ($1, 'translated', 'fr', 'srt', $5)`,
		folderID, uploadedSub, providerSub, transcribed, translated)
	if err := store.Put(ctx, providerSub, []byte("provider "+suffix)); err != nil {
		t.Fatal(err)
	}
	seed.leftOut = providerSub
	seed.blobs = map[string][]byte{
		uploadedSub: []byte("uploaded subtitle " + suffix),
		transcribed: []byte("transcript " + suffix),
		translated:  []byte("translation " + suffix),
		posterKey:   []byte("poster " + suffix),
		"branding/mark-light/" + suffix + ".webp": []byte("mark " + suffix),
		avatarKey: []byte("avatar " + suffix),
		"profile-avatars/" + profileID + "/w256.webp": []byte("avatar display " + suffix),
	}
	for key, data := range seed.blobs {
		if err := store.Put(ctx, key, data); err != nil {
			t.Fatal(err)
		}
	}
	return seed
}

// TestBackupRestoreRoundTripDB is the full restore round trip: a seeded
// database with blobs and an encrypted setting is backed up, restored in
// separate mode into an empty database and a blob directory, and the restored
// inventory, blobs, and decrypted value are compared with the source. The
// drill refuses a database in use, and another SECRET_KEY refuses to restore.
func TestBackupRestoreRoundTripDB(t *testing.T) {
	pool, dsn := backuptest.Database(t)
	tools := testTools(t)
	masterKey := []byte("round-trip-test-key-0123456789abcdef")
	cipher, err := secret.New(masterKey)
	if err != nil {
		t.Fatal(err)
	}
	keyCheck, err := secret.KeyCheckValue(masterKey)
	if err != nil {
		t.Fatal(err)
	}
	manifestKey := manifestKeyOf(t, masterKey)
	settings := serversettings.NewEncryptedSettingsRepo(serversettings.NewServerSettingsRepo(pool), cipher)
	root := t.TempDir()
	store, err := blobstore.NewFilesystem(root)
	if err != nil {
		t.Fatal(err)
	}
	seed := seedRoundTrip(t, pool, settings, store)
	// The profile hid a server channel, hid the whole server lineup, and
	// starred its own channel. Its schedule was current at backup time.
	dbExec(t, pool, `INSERT INTO tv_channels (id, source_id, source_channel_id, name) VALUES ('shared', 'scheduled', 'shared', 'Shared')`)
	dbExec(t, pool, `INSERT INTO tv_profile_hidden_channels (user_id, profile_id, channel_id) VALUES ($1, $2, 'shared')`, seed.userID, seed.profileID)
	dbExec(t, pool, `INSERT INTO tv_profile_lineups (user_id, profile_id, show_server_channels) VALUES ($1, $2, false)`, seed.userID, seed.profileID)
	dbExec(t, pool, `INSERT INTO tv_personal_channels (id, user_id, profile_id, name, selector, ordering, seed, anchor_at, revision, favorite,
		build_state, progress, built_revision, built_policy, built_at, refresh_at)
		VALUES ('pc_mine', $1, $2, 'Mine', '{}', 'shuffle', 42, now(), 3, true, 'ready', '{}', 3, 'before', now(), now() + interval '1 day')`, seed.userID, seed.profileID)
	dbExec(t, pool, `INSERT INTO tv_personal_requests (user_id, profile_id, request_id, fingerprint, channel_id)
		VALUES ($1, $2, gen_random_uuid(), 'request', 'pc_mine')`, seed.userID, seed.profileID)
	dbExec(t, pool, `INSERT INTO tv_personal_programs (id, channel_id, start_at, end_at, origin, file_id)
		VALUES ('pp_mine', 'pc_mine', now(), now() + interval '1 hour', 'scheduled', (SELECT min(id) FROM media_files))`)
	// A backup taken mid-pass must not carry progress for omitted data.
	dbExec(t, pool, `INSERT INTO marker_packing_cursor
		(through_file_id, rows_scanned, rows_packed, payload_bytes_saved, requires_space_check)
		VALUES (100, 64, 50, 4096, true)`)

	serverID := "round-trip-" + randomHex(t, 4)
	svc := New(Options{
		Pool: pool, DatabaseURL: dsn, Settings: settings,
		Stores: blobstore.Stores{Assets: store, Operational: store}, Destination: NewStoreDestination(store),
		Locker:      PostgresLocker{Pool: pool},
		ServerID:    func(context.Context) (string, error) { return serverID, nil },
		KeyCheck:    keyCheck,
		ManifestKey: manifestKey,
		FindTools:   func(context.Context) (Tools, error) { return tools, nil },
	})
	result, err := backupUnderLock(t, svc, KindManual)
	if err != nil {
		t.Fatal(err)
	}
	if result.Status != StatusCompleteWithWarnings || len(result.MissingBlobs) != 1 || result.MissingBlobs[0].Key != seed.missingKey {
		t.Fatalf("backup result = %+v, want complete with warnings naming %s", result, seed.missingKey)
	}

	folder := filepath.Join(root, "backups", serverID, result.ID)

	// The restores read the same archive and each writes to its own target.
	// Open a Source per subtest because validation records authentication on it.
	loader := PGLoader{Tools: tools}
	t.Run("separate restore", func(t *testing.T) {
		t.Parallel()
		ctx := t.Context()
		src := openTestSource(t, folder)
		if !slices.Contains(src.Manifest.ExcludedTableData, tableMarkerPackingCursor) {
			t.Fatal("default backup includes progress for omitted fingerprints")
		}
		into := createDatabase(t, pool, dsn)
		blobsInto := t.TempDir()
		if _, err := RestoreSeparate(ctx, src, loader, SeparateOptions{
			Validate: ValidateOptions{KeyCheck: keyCheck, ManifestKey: manifestKey}, Into: into, BlobsInto: blobsInto,
		}); err != nil {
			t.Fatal(err)
		}

		in, err := loader.Inspect(ctx, into)
		if err != nil {
			t.Fatal(err)
		}
		// Everything the manifest counts, less the storage identities, the
		// signing keys, and the API keys the restore cleared.
		var signingKeys int64
		if err := pool.QueryRow(ctx, `SELECT count(*) FROM server_settings WHERE key = ANY($1)`, rotatedSettingKeys()).Scan(&signingKeys); err != nil {
			t.Fatal(err)
		}
		want := slices.Clone(src.Manifest.Tables)
		for i := range want {
			switch want[i].Name {
			case "server_settings":
				want[i].Rows -= int64(len(storageIdentities)) + signingKeys
			case "api_keys":
				want[i].Rows = 0
			}
		}
		if in.GooseVersion != src.Manifest.GooseVersion || !slices.Equal(in.Tables, want) {
			t.Fatalf("restored inventory %d %+v, want %d %+v", in.GooseVersion, in.Tables, src.Manifest.GooseVersion, want)
		}
		if len(src.Manifest.AppliedMigrations) == 0 || !slices.Equal(in.Applied, src.Manifest.AppliedMigrations) {
			t.Fatalf("restored applied migrations %v, manifest %v", in.Applied, src.Manifest.AppliedMigrations)
		}
		restoredPool, err := pgxpool.New(ctx, into)
		if err != nil {
			t.Fatal(err)
		}
		defer restoredPool.Close()
		checkRestoredFiles(t, seed, blobsInto, restoredPool)
		var preserved, rebuild bool
		err = restoredPool.QueryRow(ctx, `SELECT c.revision = 3 AND c.seed = 42 AND c.favorite AND NOT l.show_server_channels,
			c.build_state = 'pending' AND c.progress IS NULL AND c.built_revision = 0 AND c.built_policy = ''
			AND c.built_at IS NULL AND c.refresh_at <= now() AND NOT EXISTS (SELECT 1 FROM tv_personal_programs)
			FROM tv_personal_channels c JOIN tv_profile_lineups l USING (user_id, profile_id)
			JOIN tv_profile_hidden_channels h USING (user_id, profile_id)
			JOIN tv_personal_requests r USING (user_id, profile_id)
			WHERE c.user_id = $1 AND c.profile_id = $2 AND c.id = 'pc_mine' AND h.channel_id = 'shared' AND r.channel_id = c.id`,
			seed.userID, seed.profileID).Scan(&preserved, &rebuild)
		if err != nil || !preserved || !rebuild {
			t.Errorf("restored personal channel and preferences preserved=%t, due for a fresh schedule=%t (%v)", preserved, rebuild, err)
		}
		var keys int
		if err := restoredPool.QueryRow(ctx, `SELECT (SELECT count(*) FROM auth_person_keys) + (SELECT count(*) FROM auth_device_keys)`).Scan(&keys); err != nil || keys != 0 {
			t.Fatalf("the separate copy holds %d app keys (%v), want none", keys, err)
		}
		checkCredentials(t, loader, pool, dsn, into, restoredPool, seed.userID)
		checkRestoredAllowances(t, restoredPool, seed)
		restoredSettings := serversettings.NewEncryptedSettingsRepo(serversettings.NewServerSettingsRepo(restoredPool), cipher)
		if got, err := restoredSettings.Get(ctx, seed.secretKey); err != nil || got != seed.secretValue {
			t.Fatalf("restored encrypted setting = %q, %v; want %q", got, err, seed.secretValue)
		}

		if err := VerifyBackup(ctx, src, loader, into, ValidateOptions{KeyCheck: keyCheck, ManifestKey: manifestKey}, io.Discard); err == nil || !strings.Contains(err.Error(), "not empty") {
			t.Fatalf("verify into a used database = %v, want refusal", err)
		}
	})
	t.Run("another key", func(t *testing.T) {
		t.Parallel()
		checkAnotherKey(t, openTestSource(t, folder), loader, pool, dsn, seed.secretKey)
	})
}

// checkRestoredFiles: every blob the backup holds is restored, and a
// provider subtitle the setting left out is neither restored nor listed.
func checkRestoredFiles(t *testing.T, seed roundTripSeed, blobsInto string, restored *pgxpool.Pool) {
	t.Helper()
	for key, want := range seed.blobs {
		got, err := os.ReadFile(filepath.Join(blobsInto, filepath.FromSlash(key)))
		if err != nil || !bytes.Equal(got, want) {
			t.Fatalf("restored blob %s = %q, %v; want %q", key, got, err, want)
		}
		if strings.HasPrefix(key, "subtitles/") && countRows(t, restored, `SELECT count(*) FROM downloaded_subtitles WHERE s3_key = $1`, key) != 1 {
			t.Errorf("restored subtitle %s is missing from the track list", key)
		}
	}
	if _, err := os.Stat(filepath.Join(blobsInto, filepath.FromSlash(seed.leftOut))); !errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("restored %s, a provider subtitle the setting leaves out (%v)", seed.leftOut, err)
	}
	var omitted int
	if err := restored.QueryRow(t.Context(), `SELECT count(*) FROM downloaded_subtitles WHERE s3_key = $1`, seed.leftOut).Scan(&omitted); err != nil || omitted != 0 {
		t.Fatalf("restored %d rows of the subtitle the backup left out (%v), want none", omitted, err)
	}
}

// checkCredentials: a restore brings back no sign-in session. A full
// restore keeps the live server's API keys and pending invitations as they
// are at the swap, not the backup's, and drops a live key whose account is
// not in the backup.
func checkCredentials(t *testing.T, loader PGLoader, pool *pgxpool.Pool, dsn, into string, restored *pgxpool.Pool, userID int64) {
	t.Helper()
	ctx := t.Context()
	var sessions int
	if err := restored.QueryRow(ctx, `SELECT count(*) FROM auth_sessions`).Scan(&sessions); err != nil || sessions != 0 {
		t.Fatalf("restored %d sign-in sessions (%v), want none", sessions, err)
	}
	suffix := randomHex(t, 4)
	exec := func(sql string, args ...any) {
		t.Helper()
		if _, err := pool.Exec(ctx, sql, args...); err != nil {
			t.Fatal(err)
		}
	}
	// After the backup: the backed-up key is revoked, one is created for
	// the backed-up account, and one for an account the backup lacks; the
	// browser that subscribed to push notifications is removed.
	exec(`DELETE FROM api_keys WHERE user_id = $1`, userID)
	exec(`DELETE FROM web_push_subscriptions WHERE user_id = $1`, userID)
	exec(`INSERT INTO api_keys (user_id, label, key_hash) VALUES ($1, 'after backup', encode(sha256(convert_to($2, 'UTF8')), 'hex'))`, userID, "live-"+suffix)
	var newUser, keptID int64
	if err := pool.QueryRow(ctx, `INSERT INTO users (role, username) VALUES ('user', $1) RETURNING id`, "after-backup-"+suffix).Scan(&newUser); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _, _ = pool.Exec(context.Background(), `DELETE FROM users WHERE id = $1`, newUser) })
	exec(`INSERT INTO api_keys (user_id, label, key_hash) VALUES ($1, 'new account', encode(sha256(convert_to($2, 'UTF8')), 'hex'))`, newUser, "orphan-"+suffix)
	// A pending invitation, carried too.
	exec(`INSERT INTO invitations (token_hash, invited_by, expires_at, delivery, library_ids)
		VALUES ($1, $2, now() + interval '1 day', 'link', '{}')`, "invite-"+suffix, userID)
	var liveKeys, liveInvitations int
	if err := pool.QueryRow(ctx, `SELECT count(*), max(id) FILTER (WHERE user_id = $1),
		(SELECT count(*) FROM invitations WHERE accepted_at IS NULL AND revoked_at IS NULL) FROM api_keys`, userID).Scan(&liveKeys, &keptID, &liveInvitations); err != nil {
		t.Fatal(err)
	}

	carried, err := loader.CarryCredentials(ctx, into, dsn, AppKeysKept)
	if err != nil {
		t.Fatal(err)
	}
	var orphan int64
	if err := pool.QueryRow(ctx, `SELECT id FROM api_keys WHERE user_id = $1`, newUser).Scan(&orphan); err != nil {
		t.Fatal(err)
	}
	wantDropped := []string{fmt.Sprintf("API key %d 'new account' (account %d)", orphan, newUser)}
	if carried.Kept["api_keys"] != liveKeys-1 || carried.Kept["invitations"] != liveInvitations || !slices.Equal(carried.Dropped, wantDropped) {
		t.Fatalf("carried %+v, want %d keys and %d invitations kept and dropped %q", carried, liveKeys-1, liveInvitations, wantDropped)
	}
	var invited int
	if err := restored.QueryRow(ctx, `SELECT count(*) FROM invitations WHERE token_hash = $1`, "invite-"+suffix).Scan(&invited); err != nil || invited != 1 {
		t.Fatalf("restored %d copies of the live invitation (%v), want 1", invited, err)
	}
	var subscriptions int
	if err := restored.QueryRow(ctx, `SELECT count(*) FROM web_push_subscriptions WHERE user_id = $1`, userID).Scan(&subscriptions); err != nil || subscriptions != 0 {
		t.Fatalf("restored %d push subscriptions removed since the backup (%v), want none", subscriptions, err)
	}
	rows, err := restored.Query(ctx, `SELECT label FROM api_keys WHERE user_id = $1`, userID)
	if err != nil {
		t.Fatal(err)
	}
	if labels, err := pgx.CollectRows(rows, pgx.RowTo[string]); err != nil || !slices.Equal(labels, []string{"after backup"}) {
		t.Fatalf("restored keys of the backed-up account = %v (%v), want only the live one", labels, err)
	}
	// The next key the restored server creates must not reuse a live id.
	var next int64
	if err := restored.QueryRow(ctx, `INSERT INTO api_keys (user_id, label, key_hash) VALUES ($1, 'next', encode(sha256(convert_to($2, 'UTF8')), 'hex')) RETURNING id`, userID, "next-"+suffix).Scan(&next); err != nil || next <= keptID {
		t.Fatalf("next restored key id %d (%v), want above %d", next, err, keptID)
	}
	checkCarryAuthority(t, loader, pool, dsn, into, restored, userID, keptID, liveKeys)
	checkCarryInvitation(t, loader, pool, dsn, into, restored, "invite-"+suffix)
	checkOutboundConnections(t, loader, pool, dsn, into, restored, userID)
	checkInterruptedWork(t, loader, pool, dsn, into, restored, userID)
	checkOutboundSettings(t, loader, pool, dsn, into, restored)
	checkLiveReleasesAndNodes(t, loader, pool, dsn, into, restored)
	checkStricterFlags(t, loader, pool, dsn, into, restored, userID)
	checkStricterSettings(t, loader, pool, dsn, into, restored)
	checkOtherDeployment(t, loader, pool, dsn, into, restored)
	checkNoLiveServerTurnsOffDialogueProcessing(t, loader, into, restored)
}

// checkNoLiveServerTurnsOffDialogueProcessing: a restore with no live server
// (another deployment's full restore, or a separate restore) leaves every
// restored library with dialogue processing off, because the destination
// keeps its own AI settings, and says which.
func checkNoLiveServerTurnsOffDialogueProcessing(t *testing.T, loader PGLoader, into string, restored *pgxpool.Pool) {
	t.Helper()
	ctx := t.Context()
	var id int64
	if err := restored.QueryRow(ctx, `INSERT INTO media_folders (name, type, enabled, dialogue_processing_enabled)
		VALUES ('Dialogue on in the backup', 'movies', true, true) RETURNING id`).Scan(&id); err != nil {
		t.Fatal(err)
	}
	carried, err := loader.CarryCredentials(ctx, into, "", AppKeysLeftOut)
	if err != nil {
		t.Fatal(err)
	}
	var on bool
	if err := restored.QueryRow(ctx, `SELECT dialogue_processing_enabled FROM media_folders WHERE id = $1`, id).Scan(&on); err != nil || on {
		t.Fatalf("a restore with no live server left dialogue processing %v (%v), want it off", on, err)
	}
	if !slices.Contains(carried.DialogueOff, "Dialogue on in the backup") {
		t.Fatalf("reported %v, want the library turned off", carried.DialogueOff)
	}
}

// checkOtherDeployment: the restore reads this server's identity to tell its
// own backups from another deployment's. A full restore of another
// deployment's backup (no live URL) leaves the restored database none of the
// carried rows, its own copies included, but the backup's app keys; a
// separate restore leaves none at all.
func checkOtherDeployment(t *testing.T, loader PGLoader, pool *pgxpool.Pool, dsn, into string, restored *pgxpool.Pool) {
	t.Helper()
	ctx := t.Context()
	var want string
	if err := pool.QueryRow(ctx, `INSERT INTO server_settings (key, value) VALUES ($1, 'live-deployment')
		ON CONFLICT (key) DO UPDATE SET value = server_settings.value RETURNING value`, serveridentity.Key).Scan(&want); err != nil {
		t.Fatal(err)
	}
	if got, err := loader.ServerID(ctx, dsn); err != nil || got != want || got == "" {
		t.Fatalf("live server id = %q (%v), want %q", got, err, want)
	}
	count := func(table string) int {
		t.Helper()
		var n int
		if err := restored.QueryRow(ctx, `SELECT count(*) FROM `+table).Scan(&n); err != nil {
			t.Fatal(err)
		}
		return n
	}
	kept := map[string]int{tableAuthPersonKeys: count(tableAuthPersonKeys), tableAuthDeviceKeys: count(tableAuthDeviceKeys)}
	if kept[tableAuthDeviceKeys] == 0 {
		t.Fatal("the restored database holds no app keys to keep")
	}
	for _, keys := range []AppKeyCarry{AppKeysKept, AppKeysLeftOut} {
		if _, err := loader.CarryCredentials(ctx, into, "", keys); err != nil {
			t.Fatal(err)
		}
		for _, table := range secretTablesHandled(secretCarried) {
			want := 0
			if keys == AppKeysKept && table.carry.restoredStay {
				want = kept[table.name]
			}
			if n := count(table.name); n != want {
				t.Fatalf("a restore for another deployment (app keys %d) kept %d %s rows, want %d", keys, n, table.name, want)
			}
		}
	}
}

// checkStricterSettings: a full restore keeps the live value of each access
// setting the backup would widen (password sign-in turned off since, a
// narrower proxy list), and the backup's where it is as strict or stricter.
func checkStricterSettings(t *testing.T, loader PGLoader, pool *pgxpool.Pool, dsn, into string, restored *pgxpool.Pool) {
	t.Helper()
	ctx := t.Context()
	set := func(db *pgxpool.Pool, key, value string) {
		if _, err := db.Exec(ctx, `INSERT INTO server_settings (key, value) VALUES ($1, $2)
			ON CONFLICT (key) DO UPDATE SET value = EXCLUDED.value`, key, value); err != nil {
			t.Fatal(err)
		}
	}
	set(pool, settingLocalPasswordLogin, "false")
	set(restored, settingLocalPasswordLogin, "true")
	set(pool, settingTrustedProxies, "10.0.0.0/8")
	set(restored, settingTrustedProxies, "10.0.0.0/8, 0.0.0.0/0")
	set(pool, config.AuthRefreshTokenExpirySettingKey, "30d")
	set(restored, config.AuthRefreshTokenExpirySettingKey, "7d")
	const uiEnabled = "notifications.ui_enabled"
	set(pool, uiEnabled, "false")
	set(restored, uiEnabled, "true")
	kept, err := loader.KeepStricterSettings(ctx, into, dsn, nil)
	if err != nil {
		t.Fatal(err)
	}
	for key, want := range map[string]string{settingLocalPasswordLogin: "false", settingTrustedProxies: "10.0.0.0/8",
		config.AuthRefreshTokenExpirySettingKey: "7d", uiEnabled: "false"} {
		var got string
		if err := restored.QueryRow(ctx, `SELECT value FROM server_settings WHERE key = $1`, key).Scan(&got); err != nil || got != want {
			t.Fatalf("restored %s = %q (%v), want %q", key, got, err, want)
		}
	}
	if !slices.Contains(kept, settingLocalPasswordLogin) || slices.Contains(kept, config.AuthRefreshTokenExpirySettingKey) {
		t.Fatalf("kept %v", kept)
	}
	checkStricterAccessMode(t, loader, pool, dsn, into, restored)
}

// Keep the stricter TV switches and access mode independently. An older
// backup has no settings rows, so it turns TV off and defaults to everyone.
func checkStricterAccessMode(t *testing.T, loader PGLoader, pool *pgxpool.Pool, dsn, into string, restored *pgxpool.Pool) {
	t.Helper()
	ctx := t.Context()
	const missing = "<unset>"
	set := func(db *pgxpool.Pool, key, value string) {
		t.Helper()
		var err error
		if value == missing {
			_, err = db.Exec(ctx, `DELETE FROM server_settings WHERE key = $1`, key)
		} else {
			_, err = db.Exec(ctx, `INSERT INTO server_settings (key, value) VALUES ($1, $2)
				ON CONFLICT (key) DO UPDATE SET value = EXCLUDED.value`, key, value)
		}
		if err != nil {
			t.Fatal(err)
		}
	}
	defer func() {
		for _, db := range []*pgxpool.Pool{pool, restored} {
			set(db, tv.SettingAccessMode, string(tv.AccessRestricted))
			set(db, tv.SettingEnabled, missing)
			set(db, tv.SettingLiveEnabled, missing)
			set(db, tv.SettingPersonalChannelsEnabled, missing)
		}
	}()
	for _, tt := range []struct {
		key, live, backup, want string
		kept                    bool
	}{
		{tv.SettingAccessMode, "restricted", "everyone", "restricted", true},
		{tv.SettingAccessMode, "restricted", missing, "restricted", true},
		{tv.SettingAccessMode, missing, "restricted", "restricted", false},
		{tv.SettingAccessMode, "everyone", missing, missing, false},
		{tv.SettingAccessMode, "", missing, "", true},
		{tv.SettingEnabled, "false", "true", "false", true},
		{tv.SettingEnabled, "true", "false", "false", false},
		{tv.SettingLiveEnabled, missing, "true", missing, true},
		{tv.SettingLiveEnabled, "true", missing, missing, false},
		{tv.SettingLiveEnabled, "1", "true", "1", true},
		{tv.SettingPersonalChannelsEnabled, missing, "true", missing, true},
		{tv.SettingPersonalChannelsEnabled, "true", "false", "false", false},
	} {
		set(pool, tt.key, tt.live)
		set(restored, tt.key, tt.backup)
		kept, err := loader.KeepStricterSettings(ctx, into, dsn, nil)
		if err != nil {
			t.Fatal(err)
		}
		var got string
		if err := restored.QueryRow(ctx, `SELECT coalesce(max(value), $2) FROM server_settings WHERE key = $1`, tt.key, missing).Scan(&got); err != nil {
			t.Fatal(err)
		}
		if got != tt.want || slices.Contains(kept, tt.key) != tt.kept {
			t.Errorf("%s restored %q over %q: got %q, kept %v, want %q, kept %v", tt.key, tt.backup, tt.live, got, kept, tt.want, tt.kept)
		}
	}
}

// checkStricterFlags: an account an admin disabled since the backup stays
// disabled after a full restore, with its required password change; every
// plugin turned off since stays off, a sign-in provider included; a plugin
// removed since comes back off, and so does a library deleted since; each
// is reported. A plugin on here and in the backup stays on.
func checkStricterFlags(t *testing.T, loader PGLoader, pool *pgxpool.Pool, dsn, into string, restored *pgxpool.Pool, userID int64) {
	t.Helper()
	ctx := t.Context()
	var username string
	if err := pool.QueryRow(ctx, `UPDATE users SET enabled = false, password_change_required = true WHERE id = $1 RETURNING username`, userID).Scan(&username); err != nil {
		t.Fatal(err)
	}
	defer func() {
		_, _ = pool.Exec(context.Background(), `UPDATE users SET enabled = true, password_change_required = false WHERE id = $1`, userID)
	}()
	if _, err := restored.Exec(ctx, `UPDATE users SET enabled = true, password_change_required = false WHERE id = $1`, userID); err != nil {
		t.Fatal(err)
	}
	// A sign-in provider and another plugin, off here and on in the backup;
	// a plugin removed here since; one on in both.
	install := func(db *pgxpool.Pool, id int64, pluginID string, enabled bool) int64 {
		if id == 0 {
			if err := db.QueryRow(ctx, `INSERT INTO plugin_installations (plugin_id, version, install_path, enabled) VALUES ($1, '1.0.0', '/plugins/x', $2) RETURNING id`, pluginID, enabled).Scan(&id); err != nil {
				t.Fatal(err)
			}
			return id
		}
		if _, err := db.Exec(ctx, `INSERT INTO plugin_installations (id, plugin_id, version, install_path, enabled) VALUES ($1, $2, '1.0.0', '/plugins/x', $3)`, id, pluginID, enabled); err != nil {
			t.Fatal(err)
		}
		return id
	}
	provider := install(pool, 0, "sso-provider", false)
	install(restored, provider, "sso-provider", true)
	other := install(pool, 0, "other-plugin", false)
	install(restored, other, "other-plugin", true)
	removed := install(restored, other+1000, "removed-plugin", true)
	running := install(pool, 0, "running-plugin", true)
	install(restored, running, "running-plugin", true)
	if _, err := pool.Exec(ctx, `INSERT INTO plugin_auth_bindings (plugin_installation_id, capability_id) VALUES ($1, 'sso')`, provider); err != nil {
		t.Fatal(err)
	}
	// Autoscan turned off here since the backup: its carried token stays
	// unusable.
	if _, err := pool.Exec(ctx, `INSERT INTO autoscan_settings (id, enabled) VALUES (true, false) ON CONFLICT (id) DO UPDATE SET enabled = false`); err != nil {
		t.Fatal(err)
	}
	if _, err := restored.Exec(ctx, `INSERT INTO autoscan_settings (id, enabled) VALUES (true, true) ON CONFLICT (id) DO UPDATE SET enabled = true`); err != nil {
		t.Fatal(err)
	}
	// A library whose dialogue processing an admin turned off here since the
	// backup, and one that is on here and in the backup.
	var offHere, onHere int64
	for name, id := range map[string]*int64{"Dialogue off here": &offHere, "Dialogue on here": &onHere} {
		if err := pool.QueryRow(ctx, `INSERT INTO media_folders (name, type, enabled, dialogue_processing_enabled) VALUES ($1, 'movies', true, $2) RETURNING id`,
			name, id == &onHere).Scan(id); err != nil {
			t.Fatal(err)
		}
		if _, err := restored.Exec(ctx, `INSERT INTO media_folders (id, name, type, enabled, dialogue_processing_enabled) VALUES ($1, $2, 'movies', true, true)`, *id, name); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := restored.Exec(ctx, `SELECT setval(pg_get_serial_sequence('media_folders', 'id'), (SELECT max(id) FROM media_folders))`); err != nil {
		t.Fatal(err)
	}
	// A library, an autoscan source, and a history import source deleted
	// here since the backup: each comes back off.
	var library, source, history string
	if err := restored.QueryRow(ctx, `INSERT INTO media_folders (name, type, enabled) VALUES ('Removed since', 'movies', true) RETURNING id::text`).Scan(&library); err != nil {
		t.Fatal(err)
	}
	if err := restored.QueryRow(ctx, `INSERT INTO autoscan_sources (plugin_id, capability_id, enabled) VALUES ('arr', 'sonarr', true) RETURNING id::text`).Scan(&source); err != nil {
		t.Fatal(err)
	}
	if err := restored.QueryRow(ctx, `INSERT INTO history_import_sources (id, name, source_type, base_url, enabled)
		VALUES (987654321, 'removed', 'plex', 'http://plex.example', true) RETURNING id::text`).Scan(&history); err != nil {
		t.Fatal(err)
	}
	carried, err := loader.CarryCredentials(ctx, into, dsn, AppKeysKept)
	if err != nil {
		t.Fatal(err)
	}
	for id, want := range map[int64]bool{offHere: false, onHere: true} {
		var on bool
		if err := restored.QueryRow(ctx, `SELECT dialogue_processing_enabled FROM media_folders WHERE id = $1`, id).Scan(&on); err != nil || on != want {
			t.Fatalf("restored library %d has dialogue processing %v (%v), want %v: a restore keeps this server's off", id, on, err, want)
		}
	}
	for table, id := range map[string]string{tableLibraries: library, "autoscan_sources": source, "history_import_sources": history} {
		var on bool
		if err := restored.QueryRow(ctx, `SELECT enabled FROM `+table+` WHERE id::text = $1`, id).Scan(&on); err != nil || on {
			t.Fatalf("restored %s row removed since on %v (%v), want it off", table, on, err)
		}
	}
	var autoscanOn bool
	if err := restored.QueryRow(ctx, `SELECT enabled FROM autoscan_settings`).Scan(&autoscanOn); err != nil || autoscanOn {
		t.Fatalf("restored autoscan on %v (%v), want it kept off", autoscanOn, err)
	}
	var enabled, mustChange, providerOn, otherOn, removedOn, runningOn bool
	if err := restored.QueryRow(ctx, `SELECT enabled, password_change_required, (SELECT enabled FROM plugin_installations WHERE id = $2),
		(SELECT enabled FROM plugin_installations WHERE id = $3), (SELECT enabled FROM plugin_installations WHERE id = $4),
		(SELECT enabled FROM plugin_installations WHERE id = $5) FROM users WHERE id = $1`, userID, provider, other, removed, running).Scan(
		&enabled, &mustChange, &providerOn, &otherOn, &removedOn, &runningOn); err != nil {
		t.Fatal(err)
	}
	if enabled || !mustChange || providerOn || otherOn || removedOn || !runningOn {
		t.Fatalf("restored account enabled %v, must change its password %v; plugins on: provider %v, other %v, removed %v, running %v",
			enabled, mustChange, providerOn, otherOn, removedOn, runningOn)
	}
	for _, want := range []string{"account " + username + " kept disabled", "account " + username + " still must change its password",
		"plugin sso-provider kept off", "plugin other-plugin kept off", "plugin removed-plugin restored off: removed after the backup",
		"library Removed since restored disabled: removed after the backup",
		"library Dialogue off here kept without dialogue processing",
		"autoscan_sources " + source + " restored with enabled off: removed after the backup"} {
		if !slices.Contains(carried.Stricter, want) {
			t.Fatalf("reported %v, want %q", carried.Stricter, want)
		}
	}
}

// checkLiveReleasesAndNodes: what the server launches or routes clients
// through is the live server's. A plugin both have runs the live release,
// archive and capabilities included; one whose id is another plugin here
// comes back off and is reported; a stream node removed since the backup
// stays removed.
func checkLiveReleasesAndNodes(t *testing.T, loader PGLoader, pool *pgxpool.Pool, dsn, into string, restored *pgxpool.Pool) {
	t.Helper()
	ctx := t.Context()
	exec := func(db *pgxpool.Pool, sql string, args ...any) {
		t.Helper()
		if _, err := db.Exec(ctx, sql, args...); err != nil {
			t.Fatal(err)
		}
	}
	base, err := strconv.ParseInt(randomHex(t, 3), 16, 64)
	if err != nil {
		t.Fatal(err)
	}
	same, other := 700_000_000+base, 710_000_000+base
	install := func(db *pgxpool.Pool, id int64, plugin, version, checksum string) {
		t.Helper()
		exec(db, `INSERT INTO plugin_installations (id, plugin_id, version, install_path, enabled) VALUES ($1, $2, $3, '/plugins/'||$3, true)`, id, plugin, version)
		exec(db, `INSERT INTO plugin_archives (plugin_installation_id, manifest_json, checksum, archive_bytes) VALUES ($1, '\x7b7d', $2, '\x00')`, id, checksum)
		exec(db, `INSERT INTO plugin_capabilities (plugin_installation_id, capability_type, capability_id, metadata) VALUES ($1, 'metadata', $2, '{}')`, id, version)
	}
	t.Cleanup(func() {
		_, _ = pool.Exec(context.Background(), `DELETE FROM plugin_installations WHERE id = ANY($1)`, []int64{same, other})
		_, _ = pool.Exec(context.Background(), `DELETE FROM stream_nodes WHERE name = ANY($1)`, []string{"live-node", "removed-node"})
	})
	install(pool, same, "release-plugin", "2.0.0", "live")
	install(restored, same, "release-plugin", "1.0.0", "backup")
	install(pool, other, "live-plugin", "1.0.0", "live")
	install(restored, other, "backup-plugin", "1.0.0", "backup")
	// The backup refused an update the live server has since installed.
	exec(restored, `UPDATE plugin_installations SET update_failed_version = '2.0.0', update_failure_reason = 'refused', update_failed_at = now() WHERE id = $1`, same)
	off, err := loader.CarryPluginReleases(ctx, into, dsn)
	if err != nil {
		t.Fatal(err)
	}
	var version, checksum, capability string
	var refused *string
	var enabled bool
	if err := restored.QueryRow(ctx, `SELECT i.version, a.checksum, c.capability_id, i.update_failed_version FROM plugin_installations i
		JOIN plugin_archives a ON a.plugin_installation_id = i.id JOIN plugin_capabilities c ON c.plugin_installation_id = i.id
		WHERE i.id = $1`, same).Scan(&version, &checksum, &capability, &refused); err != nil || version != "2.0.0" || checksum != "live" || capability != "2.0.0" || refused != nil {
		t.Fatalf("a plugin both have runs %s %s %s, refused update %v (%v), want the live release", version, checksum, capability, refused, err)
	}
	if err := restored.QueryRow(ctx, `SELECT enabled FROM plugin_installations WHERE id = $1`, other).Scan(&enabled); err != nil || enabled ||
		!slices.ContainsFunc(off, func(s string) bool { return strings.Contains(s, "backup-plugin") }) {
		t.Fatalf("an installation of another plugin here: enabled %v (%v), reported %v; want it off and reported", enabled, err, off)
	}
	exec(pool, `INSERT INTO stream_nodes (name, type, url, enabled) VALUES ('live-node', 'transcode', 'http://live.invalid', true)`)
	exec(restored, `INSERT INTO stream_nodes (name, type, url, enabled) VALUES ('removed-node', 'transcode', 'http://removed.invalid', true)`)
	if _, err := loader.CarryCredentials(ctx, into, dsn, AppKeysKept); err != nil {
		t.Fatal(err)
	}
	var removed, liveNodes int
	if err := restored.QueryRow(ctx, `SELECT count(*) FILTER (WHERE name = 'removed-node'), count(*) FILTER (WHERE name = 'live-node') FROM stream_nodes`).Scan(&removed, &liveNodes); err != nil ||
		removed != 0 || liveNodes != 1 {
		t.Fatalf("stream nodes: %d removed since, %d live (%v); want the live set", removed, liveNodes, err)
	}
}

// checkInterruptedWork: after a full restore nothing the backup had queued
// or running runs by itself. A storage transition queued when the backup
// was taken, and canceled on the live server since, ends canceled, its
// staged target is not revived, and a finished job stays as it was.
func checkInterruptedWork(t *testing.T, loader PGLoader, pool *pgxpool.Pool, dsn, into string, restored *pgxpool.Pool, userID int64) {
	t.Helper()
	ctx := t.Context()
	var queued, done string
	for status, id := range map[string]*string{"queued": &queued, "completed": &done} {
		if err := restored.QueryRow(ctx, `INSERT INTO admin_jobs (id, job_type, status, created_by_user_id, requested_at, updated_at)
			VALUES (gen_random_uuid()::text, 'storage_transition', $1, $2, now(), now()) RETURNING id`, status, userID).Scan(id); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := restored.Exec(ctx, `INSERT INTO server_settings (key, value) VALUES ($1, 'staged-elsewhere')
		ON CONFLICT (key) DO UPDATE SET value = EXCLUDED.value`, config.StorageTransitionTargetKey); err != nil {
		t.Fatal(err)
	}
	if _, err := pool.Exec(ctx, `DELETE FROM server_settings WHERE key = $1`, config.StorageTransitionTargetKey); err != nil {
		t.Fatal(err)
	}
	// The search engine's index as the backup knew it.
	if _, err := restored.Exec(ctx, `INSERT INTO catalog_search_index_state (provider, active_index_uid, schema_version, updated_at)
		VALUES ('meilisearch', 'silo_catalog_then', 1, now()) ON CONFLICT (provider) DO UPDATE SET active_index_uid = EXCLUDED.active_index_uid`); err != nil {
		t.Fatal(err)
	}
	// During a rolling upgrade an older writer can save the current
	// schema and its checkpoint, but leave out the fingerprint data.
	dbExec(t, restored, `INSERT INTO marker_packing_cursor
		(through_file_id, rows_scanned, rows_packed, payload_bytes_saved)
		VALUES (100, 64, 50, 4096)`)
	changed, err := loader.InterruptWork(ctx, into, dsn)
	if err != nil {
		t.Fatal(err)
	}
	status := func(id string) (s string) {
		t.Helper()
		if err := restored.QueryRow(ctx, `SELECT status FROM admin_jobs WHERE id = $1`, id).Scan(&s); err != nil {
			t.Fatal(err)
		}
		return s
	}
	var pending bool
	if err := restored.QueryRow(ctx, `SELECT EXISTS(SELECT FROM marker_packing_cursor)`).Scan(&pending); err != nil || pending {
		t.Fatalf("kept an older writer's orphaned packing checkpoint: pending=%v err=%v", pending, err)
	}
	// A restored pass with data keeps its place, but the source
	// server's disk measurement cannot describe the destination.
	dbExec(t, restored, `INSERT INTO media_intro_fingerprints
		(media_file_id, algorithm_version, config_hash, file_hash, duration_seconds,
		 window_end_seconds, sample_duration_seconds, point_count, fingerprint_format, points)
		SELECT id, 1, 'packing', 'hash', 60, 60, 60, 1, 'chromaprint:raw:uint32le', decode('abcdef01','hex')
		FROM media_files LIMIT 1`)
	dbExec(t, restored, `INSERT INTO marker_packing_cursor
		(through_file_id, rows_packed, requires_space_check, space_retry_at)
		VALUES (100, 50, true, now() + interval '1 minute')`)
	if _, err := loader.InterruptWork(ctx, into, dsn); err != nil {
		t.Fatal(err)
	}
	if err := restored.QueryRow(ctx, `SELECT rows_packed = 50 AND NOT requires_space_check AND space_retry_at IS NULL
		FROM marker_packing_cursor`).Scan(&pending); err != nil || !pending {
		t.Fatalf("restored packing checkpoint must retain progress and discard source disk state: %v", err)
	}
	var staged, indexes int
	if err := restored.QueryRow(ctx, `SELECT count(*) FROM server_settings WHERE key = $1`, config.StorageTransitionTargetKey).Scan(&staged); err != nil {
		t.Fatal(err)
	}
	if err := restored.QueryRow(ctx, `SELECT count(*) FROM catalog_search_index_state`).Scan(&indexes); err != nil || indexes != 0 {
		t.Fatalf("search index state %d (%v), want none so the index is rebuilt", indexes, err)
	}
	if status(queued) != adminjob.StatusCancelled || status(done) != adminjob.StatusCompleted || staged != 0 || len(changed) == 0 {
		t.Fatalf("queued job %s, finished job %s, staged targets %d, changed %v; want it ended, history kept, no target",
			status(queued), status(done), staged, changed)
	}
}

// checkOutboundConnections: what this server presents to outside services
// never comes back from the backup. A watch-provider connection removed
// since the backup stays removed; a history import source keeps the
// backup's row but takes the live address and token, and one the live
// server no longer has comes back with its token cleared and turned off.
func checkOutboundConnections(t *testing.T, loader PGLoader, pool *pgxpool.Pool, dsn, into string, restored *pgxpool.Pool, userID int64) {
	t.Helper()
	ctx := t.Context()
	var profile string
	if err := restored.QueryRow(ctx, `SELECT id FROM user_profiles WHERE user_id = $1 LIMIT 1`, userID).Scan(&profile); err != nil {
		t.Fatal(err)
	}
	var connection string
	if err := restored.QueryRow(ctx, `INSERT INTO watch_provider_connections (provider, user_id, profile_id, access_token, scrobble_enabled)
		VALUES ('trakt', $1, $2, 'removed-since', true) RETURNING id::text`, userID, profile).Scan(&connection); err != nil {
		t.Fatal(err)
	}
	base, err := strconv.ParseUint(randomHex(t, 2), 16, 32)
	if err != nil {
		t.Fatal(err)
	}
	kept, gone := 900_000_000+int(base), 900_100_000+int(base)
	source := func(db *pgxpool.Pool, id int, url, token string) {
		t.Helper()
		if _, err := db.Exec(ctx, `INSERT INTO history_import_sources (id, name, source_type, base_url, admin_token, enabled)
			VALUES ($1, 'Source', 'jellyfin', $2, $3, true)`, id, url, token); err != nil {
			t.Fatal(err)
		}
	}
	source(pool, kept, "https://now.invalid", "live-token")
	t.Cleanup(func() {
		_, _ = pool.Exec(context.Background(), `DELETE FROM history_import_sources WHERE id = $1`, kept)
	})
	source(restored, kept, "https://then.invalid", "backup-token")
	source(restored, gone, "https://gone.invalid", "gone-token")
	carried, err := loader.CarryCredentials(ctx, into, dsn, AppKeysKept)
	if err != nil {
		t.Fatal(err)
	}
	var left int
	if err := restored.QueryRow(ctx, `SELECT count(*) FROM watch_provider_connections WHERE id::text = $1`, connection).Scan(&left); err != nil || left != 0 {
		t.Fatalf("a watch-provider connection removed since the backup: %d rows (%v), want none", left, err)
	}
	read := func(id int) (url, token string, enabled bool) {
		t.Helper()
		if err := restored.QueryRow(ctx, `SELECT base_url, coalesce(admin_token, ''), enabled FROM history_import_sources WHERE id = $1`, id).Scan(&url, &token, &enabled); err != nil {
			t.Fatal(err)
		}
		return url, token, enabled
	}
	if url, token, enabled := read(kept); url != "https://now.invalid" || token != "live-token" || !enabled {
		t.Fatalf("a source both have = %s %s %v, want the live address and token", url, token, enabled)
	}
	if _, token, enabled := read(gone); token != "" || enabled || !slices.ContainsFunc(carried.Cleared, func(s string) bool { return strings.HasPrefix(s, fmt.Sprintf("history import source %d", gone)) }) {
		t.Fatalf("a source only the backup has: token %q, enabled %v, cleared %v; want it cleared, off, and reported", token, enabled, carried.Cleared)
	}
}

// checkCarryInvitation: a pending invitation is dropped when the account it
// would create gets more under the restored data than live (its default
// group had no stream cap in the backup and has one now), and kept when the
// policies match.
func checkCarryInvitation(t *testing.T, loader PGLoader, pool *pgxpool.Pool, dsn, into string, restored *pgxpool.Pool, tokenHash string) {
	t.Helper()
	ctx := t.Context()
	var id int64
	var streams int
	if err := pool.QueryRow(ctx, `SELECT i.id, g.max_streams FROM invitations i, access_groups g WHERE i.token_hash = $1 AND g.is_default`, tokenHash).Scan(&id, &streams); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		_, _ = pool.Exec(context.Background(), `UPDATE access_groups SET max_streams = $1 WHERE is_default`, streams)
	})
	setStreams := func(db *pgxpool.Pool, limit int) {
		t.Helper()
		if _, err := db.Exec(ctx, `UPDATE access_groups SET max_streams = $1 WHERE is_default`, limit); err != nil {
			t.Fatal(err)
		}
	}
	invited := func() int {
		t.Helper()
		var n int
		if err := restored.QueryRow(ctx, `SELECT count(*) FROM invitations WHERE token_hash = $1`, tokenHash).Scan(&n); err != nil {
			t.Fatal(err)
		}
		return n
	}
	setStreams(pool, 1)
	setStreams(restored, 0)
	carried, err := loader.CarryCredentials(ctx, into, dsn, AppKeysKept)
	want := fmt.Sprintf("invitation %d", id)
	if err != nil || !slices.Contains(carried.Dropped, want) || invited() != 0 {
		t.Fatalf("carried %+v (%v), want %q dropped: its group had no stream cap in the backup", carried, err, want)
	}
	setStreams(restored, 1)
	if carried, err = loader.CarryCredentials(ctx, into, dsn, AppKeysKept); err != nil || slices.Contains(carried.Dropped, want) || invited() != 1 {
		t.Fatalf("carried %+v (%v), want the invitation kept under the same policy", carried, err)
	}
}

// checkCarryAuthority: a live key is dropped when its account has more
// authority in the restored data than live (an admin there, or every
// library there and one here), and kept when the policies match.
func checkCarryAuthority(t *testing.T, loader PGLoader, pool *pgxpool.Pool, dsn, into string, restored *pgxpool.Pool, userID, keptID int64, liveKeys int) {
	t.Helper()
	ctx := t.Context()
	// An account that was an admin in the backup and is a user here: its
	// live key would carry admin authority, so it is dropped.
	if _, err := restored.Exec(ctx, `UPDATE users SET role = 'admin' WHERE id = $1`, userID); err != nil {
		t.Fatal(err)
	}
	carried, err := loader.CarryCredentials(ctx, into, dsn, AppKeysKept)
	if err != nil {
		t.Fatal(err)
	}
	demoted := fmt.Sprintf("API key %d 'after backup' (account %d)", keptID, userID)
	var left int
	if err := restored.QueryRow(ctx, `SELECT count(*) FROM api_keys WHERE user_id = $1`, userID).Scan(&left); err != nil {
		t.Fatal(err)
	}
	if carried.Kept["api_keys"] != liveKeys-2 || !slices.Contains(carried.Dropped, demoted) || left != 0 {
		t.Fatalf("carried %+v with %d keys left for the demoted account, want its key %q dropped", carried, left, demoted)
	}
	// The same account with the same role, narrowed here to one library
	// since the backup: the restored account sees every library, so its
	// live key is dropped too.
	var library int64
	if err := restored.QueryRow(ctx, `UPDATE users SET role = 'user' WHERE id = $1 RETURNING (SELECT min(id) FROM media_folders)`, userID).Scan(&library); err != nil {
		t.Fatal(err)
	}
	if _, err := pool.Exec(ctx, `UPDATE users SET library_ids = ARRAY[$2::int] WHERE id = $1`, userID, library); err != nil {
		t.Fatal(err)
	}
	if carried, err = loader.CarryCredentials(ctx, into, dsn, AppKeysKept); err != nil {
		t.Fatal(err)
	}
	if !slices.Contains(carried.Dropped, demoted) {
		t.Fatalf("carried %+v, want the narrowed account's key %q dropped", carried, demoted)
	}
	// Narrowed the same way in the restored data, it keeps its key.
	if _, err := restored.Exec(ctx, `UPDATE users SET library_ids = ARRAY[$2::int] WHERE id = $1`, userID, library); err != nil {
		t.Fatal(err)
	}
	if carried, err = loader.CarryCredentials(ctx, into, dsn, AppKeysKept); err != nil {
		t.Fatal(err)
	}
	if slices.Contains(carried.Dropped, demoted) || carried.Kept["api_keys"] != liveKeys-1 {
		t.Fatalf("carried %+v, want the key of an account with the same policy kept", carried)
	}
}

// checkAnotherKey: a backup taken with another SECRET_KEY restores only
// with the operator's explicit acceptance, and then without the encrypted
// settings this key cannot read, which Silo could not start on.
func checkAnotherKey(t *testing.T, src *Source, loader PGLoader, pool *pgxpool.Pool, dsn, secretKey string) {
	t.Helper()
	ctx := t.Context()
	other, err := secret.New([]byte("another-test-key-0123456789abcdefgh"))
	if err != nil {
		t.Fatal(err)
	}
	into := createDatabase(t, pool, dsn)
	if _, err := RestoreSeparate(ctx, src, loader, SeparateOptions{
		Validate: ValidateOptions{KeyCheck: "0000-0000-0000-0000"}, Into: into, DatabaseOnly: true,
	}); !errors.Is(err, ErrKeyMismatch) {
		t.Fatalf("restore with another key = %v, want ErrKeyMismatch", err)
	}
	var out strings.Builder
	if _, err := RestoreSeparate(ctx, src, loader, SeparateOptions{
		Validate: ValidateOptions{KeyCheck: "0000-0000-0000-0000", AcceptLostCredentials: true, AcceptSuperuser: true}, Cipher: other,
		Into: into, DatabaseOnly: true, Out: &out,
	}); err != nil {
		t.Fatal(err)
	}
	restored, err := pgxpool.New(ctx, into)
	if err != nil {
		t.Fatal(err)
	}
	defer restored.Close()
	var left int
	if err := restored.QueryRow(ctx, `SELECT count(*) FROM server_settings WHERE value LIKE 'enc:%'`).Scan(&left); err != nil {
		t.Fatal(err)
	}
	if left != len(rotatedSettings) || !strings.Contains(out.String(), secretKey) || strings.Contains(out.String(), "enter them again after Silo starts: auth.jwt_secret") {
		t.Fatalf("%d encrypted settings left, want only the new signing keys; output %q must name %s and not the signing key", left, out.String(), secretKey)
	}
	// The signing key is a new one, encrypted with this server's key.
	jwt, err := serversettings.NewEncryptedSettingsRepo(serversettings.NewServerSettingsRepo(restored), other).Get(ctx, settingJWTSecret)
	if err != nil || jwt == "" || strings.HasPrefix(jwt, "backup-jwt-") {
		t.Fatalf("restored signing key = %q, %v; want a new one", jwt, err)
	}
}

// TestEveryTableIsClassifiedDB: every table of the schema, after the
// migrations, is in exactly one list (secretTables, loggedTables,
// restoredDataTables, serverStateTables), and every listed name is a table,
// so a new table cannot reach a backup or a restore without someone
// deciding whether it is data, server state, a log, or a credential the
// restore leaves out or takes from the live server.
func TestEveryTableIsClassifiedDB(t *testing.T) {
	pool, _ := backuptest.Database(t)
	ctx := t.Context()
	tables, err := collectStrings(ctx, pool, `
		SELECT c.relname::text FROM pg_class c JOIN pg_namespace n ON n.oid = c.relnamespace
		WHERE n.nspname = 'public' AND c.relkind IN ('r', 'p') AND NOT c.relispartition ORDER BY 1`)
	if err != nil {
		t.Fatal(err)
	}
	listed := map[string]string{}
	add := func(list, name string) {
		if other, ok := listed[name]; ok {
			t.Errorf("%s is in %s and %s", name, other, list)
		}
		listed[name] = list
	}
	for _, table := range secretTables {
		add("secretTables", table.name)
		if (table.handling == secretCarried) != (table.carry != nil) || table.why == "" {
			t.Errorf("secretTables entry %s: a carried table needs a carry spec, every entry a reason", table.name)
		}
	}
	for _, name := range loggedTables {
		add("loggedTables", name)
	}
	for _, name := range liveTables {
		add("liveTables", name)
	}
	for _, name := range restoredDataTables {
		add("restoredDataTables", name)
	}
	for _, name := range serverStateTables {
		add("serverStateTables", name)
	}
	present := map[string]bool{}
	for _, table := range tables {
		present[table] = true
		if _, ok := listed[table]; !ok {
			t.Errorf("table %s is not classified: add it to internal/backup (tables.go or secretTables in credentials.go) as data, "+
				"server state, a log, or a credential a restore leaves out or carries from the live server", table)
		}
	}
	for name, list := range listed {
		if !present[name] {
			t.Errorf("%s names %s, which is not a table", list, name)
		}
	}
	// A security switch kept at its stricter value is a column of a table
	// the restore otherwise restores as the backup has it.
	restoredAsBackedUp := map[string]bool{}
	for _, name := range restoredDataTables {
		restoredAsBackedUp[name] = true
	}
	for _, h := range []secretHandling{secretRestored, secretScrubbed} {
		for _, table := range secretTablesHandled(h) {
			restoredAsBackedUp[table.name] = true
		}
	}
	for _, f := range stricterFlags {
		var boolean bool
		if err := pool.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM information_schema.columns
			WHERE table_schema = 'public' AND table_name = $1 AND column_name = $2 AND data_type = 'boolean')`, f.table, f.column).Scan(&boolean); err != nil {
			t.Fatal(err)
		}
		if !restoredAsBackedUp[f.table] || !boolean {
			t.Errorf("stricterFlags %s.%s: want a boolean column of a table restored as the backup has it, it is in %q", f.table, f.column, listed[f.table])
		}
		// A row removed since the backup comes back with an off-wins switch
		// off, unless the flag says why it rolls back as it was.
		if !f.stricter && !f.absentOff && f.rollsBack == "" {
			t.Errorf("stricterFlags %s.%s: a row removed since the backup would come back on; set absentOff or say why it rolls back", f.table, f.column)
		}
	}
	checkFlagColumnsDecided(t, pool, restoredAsBackedUp)
}

// checkFlagColumnsDecided: every boolean column of a table the restore
// brings back as the backup has it is either a stricterFlags switch or in
// restoredFlagColumns with its reason, never both, so a new switch cannot
// be restored without a decision; and every restoredFlagColumns entry is
// such a column.
func checkFlagColumnsDecided(t *testing.T, pool *pgxpool.Pool, restored map[string]bool) {
	t.Helper()
	columns, err := collectStrings(t.Context(), pool, `SELECT c.table_name || '.' || c.column_name FROM information_schema.columns c
		JOIN information_schema.tables t ON t.table_schema = c.table_schema AND t.table_name = c.table_name
		WHERE c.table_schema = 'public' AND t.table_type = 'BASE TABLE' AND c.data_type = 'boolean' ORDER BY 1`)
	if err != nil {
		t.Fatal(err)
	}
	stricter := map[string]bool{}
	for _, f := range stricterFlags {
		stricter[f.table+"."+f.column] = true
	}
	present := map[string]bool{}
	for _, column := range columns {
		present[column] = true
		table, _, _ := strings.Cut(column, ".")
		_, decided := restoredFlagColumns[column]
		switch {
		case !restored[table]:
		case stricter[column] && decided:
			t.Errorf("%s is a stricterFlags switch and in restoredFlagColumns", column)
		case !stricter[column] && !decided:
			t.Errorf("%s is a switch with no decision: add it to stricterFlags, or to restoredFlagColumns with why the backup's value is safe", column)
		}
	}
	for column := range restoredFlagColumns {
		table, _, _ := strings.Cut(column, ".")
		if !present[column] || !restored[table] {
			t.Errorf("restoredFlagColumns names %s, which is not a boolean column of a restored table", column)
		}
	}
}

// failingDestination fails writes of one object name.
type failingDestination struct {
	Destination
	failName string
}

func (d failingDestination) Put(ctx context.Context, key string, r io.Reader) error {
	if strings.HasSuffix(key, "/"+d.failName) {
		_, _ = io.Copy(io.Discard, r)
		return errors.New("injected write failure")
	}
	return d.Destination.Put(ctx, key, r)
}

// TestBackupWritesManifestLastDB: a backup that fails after the dump leaves a
// folder with no manifest, which listing reports as incomplete and the sweep
// deletes once it is a day old.
func TestBackupWritesManifestLastDB(t *testing.T) {
	pool, dsn := backuptest.Database(t)
	tools := testTools(t)
	ctx := t.Context()
	store, err := blobstore.NewFilesystem(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	now := time.Date(2026, 10, 1, 4, 0, 0, 0, time.UTC)
	serverID := "manifest-last-" + randomHex(t, 4)
	opts := Options{
		Pool: pool, DatabaseURL: dsn,
		Stores:      blobstore.Stores{Assets: store, Operational: store},
		Destination: failingDestination{Destination: NewStoreDestination(store), failName: BlobsName},
		Locker:      PostgresLocker{Pool: pool},
		Status:      PostgresStatus{Pool: pool},
		ServerID:    func(context.Context) (string, error) { return serverID, nil },
		FindTools:   func(context.Context) (Tools, error) { return tools, nil },
		Now:         func() time.Time { return now },
	}
	resetStatus := func() { _, _ = pool.Exec(context.Background(), `DELETE FROM backup_status`) }
	resetStatus()
	t.Cleanup(resetStatus)
	failing := New(opts)
	if _, err := backupUnderLock(t, failing, KindNightly); err == nil {
		t.Fatal("backup with a failing blobs.tar write succeeded")
	}
	failedID := FolderName(now, KindNightly)
	if _, err := store.Stat(ctx, objectKey(serverID, failedID, ManifestName)); !errors.Is(err, blobstore.ErrNotFound) {
		t.Fatalf("failed backup wrote a manifest: %v", err)
	}
	if _, err := store.Stat(ctx, objectKey(serverID, failedID, DumpName)); err != nil {
		t.Fatalf("the dump before the failure is gone: %v", err)
	}
	listing, err := failing.List(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if len(listing.Backups) != 1 || listing.Backups[0].Status != StatusIncomplete {
		t.Fatalf("listing = %+v, want one incomplete folder", listing.Backups)
	}

	// The folder's own objects carry real modification times; the day has
	// to pass for those too, so move the clock well past both.
	opts.Destination = NewStoreDestination(store)
	opts.Now = func() time.Time { return time.Now().Add(25 * time.Hour) }
	result, err := backupUnderLock(t, New(opts), KindNightly)
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(result.Swept, []string{failedID}) {
		t.Fatalf("swept %v, want [%s]", result.Swept, failedID)
	}
	if objects, _, _ := store.List(ctx, folderPrefix(serverID, failedID), "", 0); len(objects) != 0 {
		t.Fatalf("swept folder still holds %d objects", len(objects))
	}
}

// backupUnderLock takes the subsystem lock and backs up under it.
func backupUnderLock(t *testing.T, svc *Service, kind Kind) (RunResult, error) {
	t.Helper()
	held, err := svc.opts.Locker.TryLock(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	defer held.Release(t.Context())
	return svc.Backup(t.Context(), held, kind, "", nil)
}

// setBackupBucket gives the test server a backup bucket of its own, which a
// copy restored from its backup must not use.
func setBackupBucket(t *testing.T, pool *pgxpool.Pool, settings *serversettings.EncryptedSettingsRepo) {
	t.Helper()
	setSetting(t, pool, settings, config.BackupDestinationSettingKey, DestinationS3)
	setSetting(t, pool, settings, config.BackupS3SecretKeySettingKey, "bucket-secret")
}

// checkNoBackupBucket fails unless a restored copy has no backup bucket
// settings, so it never writes to the original's bucket.
func checkNoBackupBucket(t *testing.T, settings *serversettings.EncryptedSettingsRepo) {
	t.Helper()
	bucket, err := settings.GetMany(t.Context(), config.BackupDestinationSettingKey, config.BackupS3SecretKeySettingKey)
	if err != nil || len(bucket) != 0 {
		t.Fatalf("the copy's backup bucket settings = %v, %v; want none", bucket, err)
	}
}

func manifestKeyOf(t *testing.T, masterKey []byte) []byte {
	t.Helper()
	key, err := secret.BackupManifestKey(masterKey)
	if err != nil {
		t.Fatal(err)
	}
	return key
}

// TestEncryptedS3RoundTripDB is the round trip through an S3 destination:
// every object but the manifest is stored encrypted, the backup previews
// on this server, and the full restore fetches it from the bucket,
// decrypting as it streams, into an empty database and a bucket prefix.
// Another SECRET_KEY cannot fetch it, and a damaged object fails the fetch.
func TestEncryptedS3RoundTripDB(t *testing.T) {
	pool, dsn := backuptest.Database(t)
	tools := testTools(t)
	ctx := t.Context()
	masterKey := []byte("s3-round-trip-test-key-0123456789abcdef")
	cipher, err := secret.New(masterKey)
	if err != nil {
		t.Fatal(err)
	}
	key, err := NewArchiveKey(masterKey)
	if err != nil {
		t.Fatal(err)
	}
	settings := serversettings.NewEncryptedSettingsRepo(serversettings.NewServerSettingsRepo(pool), cipher)
	store, err := blobstore.NewFilesystem(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	seed := seedRoundTrip(t, pool, settings, store)
	setBackupBucket(t, pool, settings)
	manifestKey := manifestKeyOf(t, masterKey)
	srv := s3test.New(t, testBucket)
	serverID := "s3-round-trip-" + randomHex(t, 4)
	opts := Options{
		KeyCheck: key.Check, ManifestKey: manifestKey,
		Pool: pool, DatabaseURL: dsn, Settings: s3Settings(srv, key.Check),
		Stores: blobstore.Stores{Assets: store, Operational: store}, Destination: NewStoreDestination(store),
		Locker:     PostgresLocker{Pool: pool},
		ServerID:   func(context.Context) (string, error) { return serverID, nil },
		ArchiveKey: key,
		FindTools:  func(context.Context) (Tools, error) { return tools, nil },
	}
	svc := New(opts)
	result, err := backupUnderLock(t, svc, KindManual)
	if err != nil {
		t.Fatal(err)
	}
	folder := "silo/" + folderPrefix(serverID, result.ID)
	keys := srv.Keys(testBucket, folder)
	if want := []string{"blobs.tar.age", "db.dump.age", ManifestName, "restore-set.tar.age"}; len(keys) != len(want) {
		t.Fatalf("stored %v, want %v", keys, want)
	}
	for _, k := range keys {
		data, _ := srv.Object(testBucket, k)
		if strings.HasSuffix(k, EncryptedSuffix) != isAgeHeader(data) {
			t.Fatalf("%s: encrypted %v", k, isAgeHeader(data))
		}
	}
	manifestData, _ := srv.Object(testBucket, folder+ManifestName)
	m, err := ParseManifest(manifestData)
	if dump, _ := srv.Object(testBucket, folder+"db.dump.age"); err != nil || !m.Encrypted || m.KeyCheck != key.Check || m.TOCCheck == "" || bytes.Contains(dump, []byte("PGDMP")) {
		t.Fatalf("manifest = %+v, %v; or the stored dump holds plaintext", m, err)
	}
	// A preview reads the restore set decrypted and checks it against the
	// stored digest. (The seeded account has no email, which the users
	// section's account reader does not take, so the read stops short of
	// planning.)
	if rs, _, authenticated, err := svc.previewSet(ctx, restoreSource{backupID: result.ID}, false); err != nil || !authenticated || rs.Index.ServerID != serverID {
		t.Fatalf("reading the encrypted restore set: %v", err)
	}
	otherKey, err := NewArchiveKey([]byte("another-servers-key-0123456789abcdefgh"))
	if err != nil {
		t.Fatal(err)
	}

	// The command names the folder by its whole key, as Location shows it.
	whole := s3TestConfig(srv)
	whole.KeyPrefix = ""
	objects := BucketObjects{Client: whole.Client(), Prefix: strings.TrimSuffix(folder, "/")}
	if _, err := FetchSource(ctx, objects, m, FetchOptions{Key: otherKey, WorkDir: t.TempDir()}); !errors.Is(err, ErrKeyMismatch) {
		t.Fatalf("fetch with another key = %v, want ErrKeyMismatch", err)
	}
	src, err := FetchSource(ctx, objects, m, FetchOptions{Key: key, WorkDir: t.TempDir()})
	if err != nil {
		t.Fatal(err)
	}
	into := createDatabase(t, pool, dsn)
	restored := S3Config{Endpoint: srv.URL, Bucket: testBucket, KeyPrefix: "restored", AccessKey: "a", SecretKey: "s", PathStyle: true}
	if _, err := RestoreSeparate(ctx, src, PGLoader{Tools: tools}, SeparateOptions{
		Validate: ValidateOptions{KeyCheck: key.Check, ManifestKey: manifestKey}, Into: into, BlobsInto: "s3://backups/restored",
		BlobStore: blobstore.NewS3(restored.Client()),
	}); err != nil {
		t.Fatal(err)
	}
	for k, want := range seed.blobs {
		if got, ok := srv.Object(testBucket, "restored/"+k); !ok || !bytes.Equal(got, want) {
			t.Fatalf("restored blob %s = %q, want %q", k, got, want)
		}
	}
	restoredPool, err := pgxpool.New(ctx, into)
	if err != nil {
		t.Fatal(err)
	}
	defer restoredPool.Close()
	restoredSettings := serversettings.NewEncryptedSettingsRepo(serversettings.NewServerSettingsRepo(restoredPool), cipher)
	if got, err := restoredSettings.Get(ctx, seed.secretKey); err != nil || got != seed.secretValue {
		t.Fatalf("restored encrypted setting = %q, %v; want %q", got, err, seed.secretValue)
	}
	checkNoBackupBucket(t, restoredSettings)

	// A damaged object fails the fetch before anything is restored.
	damaged, _ := srv.Object(testBucket, folder+"blobs.tar.age")
	srv.Put(testBucket, folder+"blobs.tar.age", append(damaged[:len(damaged)-1:len(damaged)-1], damaged[len(damaged)-1]^1))
	if _, err := FetchSource(ctx, objects, m, FetchOptions{Key: key, WorkDir: t.TempDir()}); err == nil {
		t.Fatal("a damaged blobs.tar.age fetched")
	}
}

// TestFullRestoresAreSerializedDB: two full restores of one database cannot
// run at once. Each control connection is on the maintenance database, so
// neither preflight sees the other; the restore lock refuses the second
// before it reads the backup or changes anything, names the holder, and
// frees when its holder returns or its connection dies.
func TestFullRestoresAreSerializedDB(t *testing.T) {
	_, dsn := backuptest.Database(t)
	ctx := t.Context()
	live, err := databaseName(dsn)
	if err != nil {
		t.Fatal(err)
	}
	connect := func() *PGControl {
		ctl, err := ConnectControl(ctx, dsn)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = ctl.Close(context.Background()) })
		return ctl
	}
	first, second := connect(), connect()
	unlock, err := first.LockRestore(ctx, live)
	if err != nil {
		t.Fatal(err)
	}
	err = RestoreSwap(ctx, &Source{Manifest: &Manifest{}}, nil, second, SwapOptions{LiveURL: dsn})
	if !errors.Is(err, ErrRestoreRunning) || !strings.Contains(err.Error(), "process ") {
		t.Fatalf("a second restore = %v, want ErrRestoreRunning naming the holder", err)
	}
	other, err := second.LockRestore(ctx, live+"_other")
	if err != nil {
		t.Fatalf("another database's restore: %v", err)
	}
	other(ctx)
	unlock(ctx)
	if _, err := second.LockRestore(ctx, live); err != nil {
		t.Fatalf("after the first returned: %v", err)
	}
	// A restore that dies, still holding it, frees the lock with its
	// connection.
	if err := second.Close(ctx); err != nil {
		t.Fatal(err)
	}
	third := connect()
	if unlock, err := third.LockRestore(ctx, live); err != nil {
		t.Fatalf("after the holder's connection closed: %v", err)
	} else {
		unlock(ctx)
	}
}

// openTestSource opens a backup folder and removes its private copies when
// the test ends.
func openTestSource(t *testing.T, dir string) *Source {
	t.Helper()
	src, err := OpenSource(dir)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = src.Close() })
	return src
}

// TestCustomPoliciesComeFromTheLiveServerDB: a full restore runs the live
// server's custom access policies, as one unit: a newer policy and its
// running version replace the backup's. With no live policy, the backup's
// come back turned off and are reported. Each side is a database of its
// own.
func TestCustomPoliciesComeFromTheLiveServerDB(t *testing.T) {
	ctx := t.Context()
	// Two migrated databases: the policy tables' ids are GENERATED ALWAYS
	// identities there, which an insert of explicit ids must override.
	open := func() (*pgxpool.Pool, string) { return backuptest.Database(t) }
	policy := func(db *pgxpool.Pool, version int, author *int) {
		t.Helper()
		var doc, ver int64
		if err := db.QueryRow(ctx, `INSERT INTO policy_documents (domain, name, enabled) VALUES ('scope', 'house rules', true) RETURNING id`).Scan(&doc); err != nil {
			t.Fatal(err)
		}
		if err := db.QueryRow(ctx, `INSERT INTO policy_document_versions (document_id, version_number, rego_source, source_sha256, compiled_ok, created_by_user_id)
			VALUES ($1, $2, 'package x', 'sha', true, $3) RETURNING id`, doc, version, author).Scan(&ver); err != nil {
			t.Fatal(err)
		}
		if _, err := db.Exec(ctx, `UPDATE policy_documents SET active_version_id = $2 WHERE id = $1`, doc, ver); err != nil {
			t.Fatal(err)
		}
	}
	live, liveURL := open()
	restored, restoredURL := open()
	var author int
	if err := live.QueryRow(ctx, `INSERT INTO users (username, password_hash, role, permissions) VALUES ('policy-author', 'h', 'admin', '{}') RETURNING id`).Scan(&author); err != nil {
		t.Fatal(err)
	}
	policy(restored, 1, nil)
	policy(live, 2, &author) // the live author is not in the restored data
	if _, err := (PGLoader{}).CarryPolicies(ctx, restoredURL, liveURL); err != nil {
		t.Fatal(err)
	}
	var running int
	var by *int
	if err := restored.QueryRow(ctx, `SELECT v.version_number, v.created_by_user_id FROM policy_documents d JOIN policy_document_versions v ON v.id = d.active_version_id
		WHERE d.enabled`).Scan(&running, &by); err != nil || running != 2 || by != nil {
		t.Fatalf("the restored database runs version %d by %v (%v), want the live version 2 without its absent author", running, by, err)
	}
	if _, err := live.Exec(ctx, `DELETE FROM policy_documents`); err != nil {
		t.Fatal(err)
	}
	off, err := (PGLoader{}).CarryPolicies(ctx, restoredURL, liveURL)
	if err != nil {
		t.Fatal(err)
	}
	var enabled int
	if err := restored.QueryRow(ctx, `SELECT count(*) FROM policy_documents WHERE enabled`).Scan(&enabled); err != nil || enabled != 0 || len(off) != 1 {
		t.Fatalf("with no live policy: %d enabled (%v), reported %v; want the backup's off and reported", enabled, err, off)
	}
}
