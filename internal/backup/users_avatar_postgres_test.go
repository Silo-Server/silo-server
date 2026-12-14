package backup

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/binary"
	"encoding/json"
	"fmt"
	"image"
	"image/png"
	"io"
	"path"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/Silo-Server/silo-server/internal/artworkkey"
	"github.com/Silo-Server/silo-server/internal/auth"
	"github.com/Silo-Server/silo-server/internal/blobstore"
	"github.com/Silo-Server/silo-server/internal/imageutil"
	"github.com/Silo-Server/silo-server/internal/models"
)

// ---- Versioned avatars ----
//
// The cases TestUserRestoreDB runs for an avatar stored in a version folder:
// what a selective restore keeps, drops or refuses, and its order against an
// account delete.

// noisePNG is a square PNG whose pixels follow seed.
func noisePNG(t *testing.T, side int, seed string) []byte {
	t.Helper()
	img := image.NewNRGBA(image.Rect(0, 0, side, side))
	sum := sha256.Sum256([]byte(seed))
	for i := range img.Pix {
		img.Pix[i] = (sum[i%len(sum)] ^ byte(i>>3)) | 1
	}
	var buf bytes.Buffer
	if err := png.Encode(&buf, img); err != nil {
		t.Fatal(err)
	}
	return buf.Bytes()
}

// avatarFiles are the two files of one avatar version.
type avatarFiles struct{ original, small []byte }

// revision is the folder name an upload gives the pair.
func (a avatarFiles) revision() string {
	result := &imageutil.VariantResult{Ext: ".webp", Variants: []imageutil.Variant{
		{Key: "original", Data: a.original}, {Key: "w256", Data: a.small},
	}}
	return result.Revision()
}

// uploadedAvatar is the pair the upload path makes of a picture.
func uploadedAvatar(t *testing.T, seed string) avatarFiles {
	t.Helper()
	result, err := imageutil.GenerateSquareVariants(noisePNG(t, 512, seed), []int{256})
	if err != nil {
		t.Fatal(err)
	}
	var files avatarFiles
	for _, v := range result.Variants {
		switch v.Key {
		case "original":
			files.original = v.Data
		case "w256":
			files.small = v.Data
		}
	}
	if files.original == nil || files.small == nil {
		t.Fatalf("the upload path made %d variants, want original and w256", len(result.Variants))
	}
	if files.revision() != result.Revision() {
		t.Fatalf("revision of the pair = %s, the upload path's = %s", files.revision(), result.Revision())
	}
	return files
}

// squareWebP is a WebP square of the given side, as the picture's own width.
func squareWebP(t *testing.T, side int, seed string) []byte {
	t.Helper()
	data, err := imageutil.EncodeWebPWidth(noisePNG(t, side, seed), side)
	if err != nil {
		t.Fatal(err)
	}
	return data
}

// withTrailingChunk appends an unknown RIFF chunk of n zero bytes (n even) to
// a WebP. Decoders skip it, so the picture is the same and only the file is
// larger.
func withTrailingChunk(webp []byte, n int) []byte {
	out := append(bytes.Clone(webp), 'J', 'U', 'N', 'K')
	out = binary.LittleEndian.AppendUint32(out, uint32(n))
	out = append(out, make([]byte, n)...)
	binary.LittleEndian.PutUint32(out[4:8], uint32(len(out)-8))
	return out
}

// avatarRestore is a backup of one account whose profile "gone" carries a
// versioned avatar, and the account after the profile and its files are lost:
// a restore of "gone" into the existing account creates it under new ids.
type avatarRestore struct {
	f        *selectiveFixture
	account  int
	profile  string
	revision string
	backupID string
	digest   string
}

// backUpAvatar backs up an account whose profile "gone" names the avatar
// version folder revision, holding files; then it deletes the profile and
// every avatar file, as a loss would.
func (f *selectiveFixture) backUpAvatar(t *testing.T, revision string, files avatarFiles) avatarRestore {
	t.Helper()
	ctx := t.Context()
	sfx := randomHex(t, 4)
	account := testAccount(t, f.pool, "avatar-"+sfx, "h", nil, nil)
	keep, gone := "keep-"+sfx, "gone-"+sfx
	testProfile(t, f.pool, account, keep, "Keep", true, "")
	testProfile(t, f.pool, account, gone, "Gone", false, "")
	original := artworkkey.AvatarKey(account, gone, revision, "original")
	small := artworkkey.AvatarKey(account, gone, revision, "w256")
	dbExec(t, f.pool, `UPDATE user_profiles SET avatar = $3 WHERE user_id = $1 AND id = $2`, account, gone, uploadedAvatarPrefix+original)
	for key, data := range map[string][]byte{original: files.original, small: files.small} {
		if err := f.store.Put(ctx, key, data); err != nil {
			t.Fatal(err)
		}
	}
	source, err := backupUnderLock(t, f.svc, KindManual)
	if err != nil {
		t.Fatal(err)
	}
	dbExec(t, f.pool, `DELETE FROM user_profiles WHERE user_id = $1 AND id = $2`, account, gone)
	if _, err := f.store.Delete(ctx, []string{original, small}); err != nil {
		t.Fatal(err)
	}
	preview, err := f.svc.Preview(ctx, source.ID, false)
	if err != nil {
		t.Fatal(err)
	}
	return avatarRestore{f: f, account: account, profile: gone, revision: revision, backupID: source.ID, digest: preview.Digest}
}

// run restores the lost profile into its account. Unlike restoreUsers it
// leaves the test alone, so a goroutine can call it.
func (r avatarRestore) run(ctx context.Context) (*SelectiveReport, error) {
	id := strconv.Itoa(r.account)
	payload, _ := json.Marshal(RestoreRequest{BackupID: r.backupID, Digest: r.digest, Users: []UserSelection{
		{Account: id, Target: id, Profiles: []ProfileSelection{{Profile: r.profile, Target: TargetNew}}},
	}})
	result, err := r.f.svc.ExecuteRestore(ctx, RestoreRun{Payload: payload, Fenced: (&testFence{pool: r.f.pool}).run})
	if err != nil {
		return nil, err
	}
	return result.(*SelectiveReport), nil
}

// restore runs the restore and returns the account's item.
func (r avatarRestore) restore(t *testing.T) ReportItem {
	t.Helper()
	report, err := r.run(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	return reportItem(t, report, SectionUsers, strconv.Itoa(r.account))
}

// avatarOf is a profile's avatar ref.
func (r avatarRestore) avatarOf(t *testing.T, profile string) string {
	t.Helper()
	var avatar string
	if err := r.f.pool.QueryRow(t.Context(), `SELECT avatar FROM user_profiles WHERE user_id = $1 AND id = $2`, r.account, profile).Scan(&avatar); err != nil {
		t.Fatal(err)
	}
	return avatar
}

// requireNoFiles fails when any avatar file of the account stands in storage.
func (r avatarRestore) requireNoFiles(t *testing.T, what string) {
	t.Helper()
	objects, _, err := r.f.store.List(t.Context(), "profile-avatars/"+strconv.Itoa(r.account)+"/", "", 0)
	if err != nil {
		t.Fatal(err)
	}
	if len(objects) != 0 {
		keys := make([]string, 0, len(objects))
		for _, obj := range objects {
			keys = append(keys, obj.Key)
		}
		t.Fatalf("%s: files stand under the account's avatar prefix: %v, want none", what, keys)
	}
}

// requireDropped restores and requires the profile without its avatar, the
// existing note, and no avatar file written.
func (r avatarRestore) requireDropped(t *testing.T, what string) {
	t.Helper()
	item := r.restore(t)
	if item.Outcome != OutcomeRestored || item.Account == nil || len(item.Account.Profiles) != 1 {
		t.Fatalf("%s: item = %+v, want restored with its one profile", what, item)
	}
	restored := item.Account.Profiles[0]
	if avatar := r.avatarOf(t, restored.LocalID); avatar != "" {
		t.Fatalf("%s: the restored profile's avatar = %q, want none", what, avatar)
	}
	if !slices.Contains(restored.Notes, "Its avatar was missing from the backup.") {
		t.Fatalf("%s: notes = %q, want the missing-avatar note", what, restored.Notes)
	}
	r.requireNoFiles(t, what)
}

// storedBytes reads one object.
func storedBytes(t *testing.T, store blobstore.Store, key string) []byte {
	t.Helper()
	body, _, err := store.Get(t.Context(), key)
	if err != nil {
		t.Fatalf("reading %s: %v", key, err)
	}
	defer func() { _ = body.Close() }()
	data, err := io.ReadAll(body)
	if err != nil {
		t.Fatal(err)
	}
	return data
}

func testVersionedAvatarRestored(t *testing.T) {
	f := newSelectiveFixture(t)
	files := uploadedAvatar(t, "restored")
	r := f.backUpAvatar(t, files.revision(), files)
	item := r.restore(t)
	if item.Outcome != OutcomeRestored || item.Account == nil || len(item.Account.Profiles) != 1 || !item.Account.Profiles[0].Created {
		t.Fatalf("item = %+v, want restored with one created profile", item)
	}
	created := item.Account.Profiles[0].LocalID
	want := uploadedAvatarPrefix + artworkkey.AvatarKey(r.account, created, r.revision, "original")
	if got := r.avatarOf(t, created); got != want {
		t.Fatalf("avatar = %q, want %q", got, want)
	}
	for variant, data := range map[string][]byte{"original": files.original, "w256": files.small} {
		key := artworkkey.AvatarKey(r.account, created, r.revision, variant)
		if got := storedBytes(t, f.store, key); !bytes.Equal(got, data) {
			t.Fatalf("%s holds %d bytes, want the backup's %d", key, len(got), len(data))
		}
	}
}

func testTamperedAvatarDropped(t *testing.T) {
	f := newSelectiveFixture(t)
	good, other := uploadedAvatar(t, "tampered"), uploadedAvatar(t, "another picture")
	// The folder names the first pair; the display file is another picture's.
	f.backUpAvatar(t, good.revision(), avatarFiles{original: good.original, small: other.small}).requireDropped(t, "a w256.webp that does not match its folder")
}

func testWrongSizeAvatarDropped(t *testing.T) {
	f := newSelectiveFixture(t)
	good := uploadedAvatar(t, "wrong size")
	// Self-consistent: the folder is the hash of exactly these bytes.
	files := avatarFiles{original: good.original, small: squareWebP(t, 300, "300 px")}
	f.backUpAvatar(t, files.revision(), files).requireDropped(t, "a w256.webp of 300 px")
}

func testOversizedAvatarDropped(t *testing.T) {
	f := newSelectiveFixture(t)
	good := uploadedAvatar(t, "oversized")
	files := avatarFiles{original: good.original, small: withTrailingChunk(good.small, 2<<20)}
	if len(files.small) <= 2<<20 || len(files.small) > maxRestoredImage {
		t.Fatalf("test file is %d bytes, want over 2 MiB and within the %d an uploaded image may be", len(files.small), maxRestoredImage)
	}
	f.backUpAvatar(t, files.revision(), files).requireDropped(t, "a w256.webp over 2 MiB")
}

func testRefusedAvatarFails(t *testing.T) {
	f := newSelectiveFixture(t)
	good := uploadedAvatar(t, "refused")
	// Self-consistent, and the original is a good image: only the display
	// file fails the upload path's checks, so nothing may be written for it.
	files := avatarFiles{original: good.original, small: []byte("this is not an image")}
	r := f.backUpAvatar(t, files.revision(), files)
	item := r.restore(t)
	if item.Outcome != OutcomeFailed || !strings.Contains(item.Error, ErrRestoredFileRefused.Error()) {
		t.Fatalf("item = outcome %q error %q, want failed with %q", item.Outcome, item.Error, ErrRestoredFileRefused)
	}
	r.requireNoFiles(t, "a refused w256.webp")
	if n := countRows(t, f.pool, `SELECT count(*) FROM user_profiles WHERE user_id = $1`, r.account); n != 1 {
		t.Fatalf("the account has %d profiles after the failed item, want its one", n)
	}
}

// gatedAvatarStore holds the first avatar create of a restore until release
// closes, and logs each avatar create after it is done.
type gatedAvatarStore struct {
	blobstore.Store
	reached chan struct{}
	release chan struct{}
	once    sync.Once
	log     func(string)
}

func (g *gatedAvatarStore) CreateExclusive(ctx context.Context, key string, r io.Reader, contentType string) error {
	if !strings.HasPrefix(key, "profile-avatars/") {
		return blobstore.CreateExclusive(ctx, g.Store, key, r, contentType)
	}
	g.once.Do(func() { close(g.reached) })
	select {
	case <-g.release:
	case <-ctx.Done():
		return ctx.Err()
	}
	if err := blobstore.CreateExclusive(ctx, g.Store, key, r, contentType); err != nil {
		return err
	}
	g.log("create " + path.Base(key))
	return nil
}

// eventLog records what happened in order.
type eventLog struct {
	mu     sync.Mutex
	events []string
}

func (l *eventLog) add(event string) {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.events = append(l.events, event)
}

func (l *eventLog) list() []string {
	l.mu.Lock()
	defer l.mu.Unlock()
	return slices.Clone(l.events)
}

// waitForLockWait polls, on conn, until a backend of this database waits on
// a lock in a statement that matches one of like (ILIKE patterns). It returns
// false when stop closes first.
func waitForLockWait(t *testing.T, conn *pgxpool.Conn, like []string, stop <-chan struct{}) bool {
	t.Helper()
	deadline := time.Now().Add(30 * time.Second)
	for time.Now().Before(deadline) {
		var waiting int
		if err := conn.QueryRow(t.Context(), `
			SELECT count(*) FROM pg_stat_activity
			WHERE datname = current_database() AND wait_event_type = 'Lock' AND query ILIKE ANY($1)`, like).Scan(&waiting); err != nil {
			t.Fatal(err)
		}
		if waiting > 0 {
			return true
		}
		select {
		case <-stop:
			return false
		case <-time.After(20 * time.Millisecond):
		}
	}
	t.Fatalf("no backend waited on a lock in a statement like %q within 30 s", like)
	return false
}

// testAccountDeleteRace: a restore into an existing account and a delete of
// that account order by the account row, both ways, with the observer on its
// own connection.
//
//nolint:funlen // The two orders share one setup and read as one walk through the race.
func testAccountDeleteRace(t *testing.T) {
	type restored struct {
		report *SelectiveReport
		err    error
	}
	setup := func(t *testing.T, seed string) (r avatarRestore, observer *pgxpool.Conn, wg *sync.WaitGroup) {
		f := newSelectiveFixture(t)
		files := uploadedAvatar(t, seed)
		r = f.backUpAvatar(t, files.revision(), files)
		var err error
		if observer, err = f.pool.Acquire(t.Context()); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(observer.Release)
		return r, observer, new(sync.WaitGroup)
	}
	deleteAccount := func(ctx context.Context, r avatarRestore, validate func(pgx.Tx) error) error {
		_, err := auth.NewUserRepository(r.f.pool).MutateAdminAccount(ctx, r.account, -1, nil, func(_ *models.User, tx pgx.Tx) (bool, error) {
			return false, validate(tx)
		})
		return err
	}

	t.Run("restore first", func(t *testing.T) {
		r, observer, wg := setup(t, "restore first")
		var events eventLog
		gate := &gatedAvatarStore{Store: r.f.store, reached: make(chan struct{}), release: make(chan struct{}), log: events.add}
		r.f.svc.stores[storeOperational] = gate
		var open sync.Once
		release := func() { open.Do(func() { close(gate.release) }) }
		t.Cleanup(func() { release(); wg.Wait() })

		restoreDone, restoreResult := make(chan struct{}), make(chan restored, 1)
		wg.Add(1)
		go func() {
			defer wg.Done()
			defer close(restoreDone)
			report, err := r.run(t.Context())
			restoreResult <- restored{report, err}
		}()
		select {
		case <-gate.reached:
		case <-restoreDone:
			t.Fatalf("the restore finished without reaching its first avatar write: %+v", <-restoreResult)
		}

		deleteDone, deleteResult := make(chan struct{}), make(chan error, 1)
		wg.Add(1)
		go func() {
			defer wg.Done()
			defer close(deleteDone)
			deleteResult <- deleteAccount(t.Context(), r, func(tx pgx.Tx) error {
				var profiles int
				if err := tx.QueryRow(t.Context(), `SELECT count(*) FROM user_profiles WHERE user_id = $1`, r.account).Scan(&profiles); err != nil {
					return err
				}
				events.add(fmt.Sprintf("validate with %d profiles", profiles))
				return nil
			})
		}()
		if !waitForLockWait(t, observer, []string{"%FOR UPDATE%"}, deleteDone) {
			t.Fatalf("the account delete finished (error %v, events %q) while the restore held its first avatar write; it must wait for the restore to commit", <-deleteResult, events.list())
		}
		release()
		res := <-restoreResult
		if err := <-deleteResult; err != nil {
			t.Fatalf("account delete: %v", err)
		}
		if res.err != nil {
			t.Fatal(res.err)
		}
		if item := reportItem(t, res.report, SectionUsers, strconv.Itoa(r.account)); item.Outcome != OutcomeRestored {
			t.Fatalf("restore item = %+v, want restored", item)
		}
		// The restore committed with both files written, and only then did
		// the delete's validator run: it saw the restored profile.
		want := []string{"create original.webp", "create w256.webp", "validate with 2 profiles"}
		if got := events.list(); !slices.Equal(got, want) {
			t.Fatalf("order of events = %q, want %q", got, want)
		}
		if n := countRows(t, r.f.pool, `SELECT count(*) FROM users WHERE id = $1`, r.account); n != 0 {
			t.Fatalf("the account has %d rows after its delete, want none", n)
		}
	})

	t.Run("delete first", func(t *testing.T) {
		r, observer, wg := setup(t, "delete first")
		holding, resume := make(chan struct{}), make(chan struct{})
		var open sync.Once
		release := func() { open.Do(func() { close(resume) }) }
		t.Cleanup(func() { release(); wg.Wait() })

		deleteResult := make(chan error, 1)
		wg.Add(1)
		go func() {
			defer wg.Done()
			deleteResult <- deleteAccount(t.Context(), r, func(pgx.Tx) error {
				// The account row is locked FOR UPDATE here, and stays so
				// until the transaction ends.
				close(holding)
				select {
				case <-resume:
					return nil
				case <-t.Context().Done():
					return t.Context().Err()
				}
			})
		}()
		select {
		case <-holding:
		case err := <-deleteResult:
			t.Fatalf("the account delete finished (%v) before its validator ran", err)
		}

		restoreDone, restoreResult := make(chan struct{}), make(chan restored, 1)
		wg.Add(1)
		go func() {
			defer wg.Done()
			defer close(restoreDone)
			report, err := r.run(t.Context())
			restoreResult <- restored{report, err}
		}()
		// The restore waits on the account row: at its KEY SHARE read, or,
		// without one, at the profile insert's foreign-key check.
		if !waitForLockWait(t, observer, []string{"%FOR KEY SHARE%", "%INSERT INTO user_profiles%"}, restoreDone) {
			t.Fatalf("the restore finished (%+v) while the account delete held the account row; it must wait for it", <-restoreResult)
		}
		release()
		if err := <-deleteResult; err != nil {
			t.Fatalf("account delete: %v", err)
		}
		res := <-restoreResult
		if res.err != nil {
			t.Fatal(res.err)
		}
		item := reportItem(t, res.report, SectionUsers, strconv.Itoa(r.account))
		if item.Outcome != OutcomeFailed || item.Error == "" {
			t.Fatalf("restore item = outcome %q error %q, want failed with an error: the account was deleted", item.Outcome, item.Error)
		}
		r.requireNoFiles(t, "a restore into a deleted account")
		if n := countRows(t, r.f.pool, `SELECT count(*) FROM users WHERE id = $1`, r.account); n != 0 {
			t.Fatalf("the account has %d rows after its delete, want none", n)
		}
	})
}
