package backup

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/json"
	"image"
	"image/png"
	"io"
	"strconv"
	"testing"

	"github.com/Silo-Server/silo-server/internal/artworkkey"
	"github.com/Silo-Server/silo-server/internal/blobstore"
	"github.com/Silo-Server/silo-server/internal/imageutil"
)

// ---- Versioned avatars ----
//
// The case TestUserRestoreDB runs for an avatar stored in a version folder.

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
