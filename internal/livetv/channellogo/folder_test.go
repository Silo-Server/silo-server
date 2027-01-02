package channellogo

import (
	"context"
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func folderPicture(fill string) map[int][]byte {
	out := map[int][]byte{}
	for _, size := range ProgramImageKind.Sizes {
		out[size] = []byte(strings.Repeat(fill, size))
	}
	return out
}

// A folder an administrator chose can hold files of their own. Opening,
// filling, clearing and leaving the cache touches none of them.
func TestTheCacheLeavesOtherFilesInItsFolder(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "chosen")
	theirs := []string{"notes.txt", "movies/film.mkv", "ab/photo.webp", "ab/" + strings.Repeat("c", 32) + ".320.webp",
		"ab/ab" + strings.Repeat("1", 30) + ".jpg", "ab/ab" + strings.Repeat("2", 30) + ".320.webp.bak",
		"ab/ab" + strings.Repeat("3", 62), "zz/keep.txt",
		// A channel logo's, and another server's write under way.
		"ab/ab" + strings.Repeat("4", 30) + ".256.webp", "ab/ab" + strings.Repeat("5", 30) + ".320.webp.0123456789abcdef.tmp"}
	for _, name := range theirs {
		if err := os.MkdirAll(filepath.Dir(filepath.Join(dir, name)), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(dir, name), []byte("theirs"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	digest := "ab" + strings.Repeat("0", 30)
	left := digest[:2] + "/" + digest + ".320.webp.00112233aabbccdd.tmp"
	if err := os.WriteFile(filepath.Join(dir, left), []byte("cut short"), 0o600); err != nil {
		t.Fatal(err)
	}
	yesterday := time.Now().Add(-24 * time.Hour)
	if err := os.Chtimes(filepath.Join(dir, left), yesterday, yesterday); err != nil {
		t.Fatal(err)
	}
	empty := filepath.Join(dir, "zy")
	if err := os.Mkdir(empty, 0o700); err != nil {
		t.Fatal(err)
	}
	cache, err := openDiskCacheFor(dir, 1<<20, time.Now, ProgramImageKind.Sizes)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(filepath.Join(dir, left)); !errors.Is(err, fs.ErrNotExist) {
		t.Errorf("a write of the cache's own that was cut short is kept: %v", err)
	}
	if err := cache.putAt(digest, folderPicture("x"), time.Time{}, nil); err != nil {
		t.Fatal(err)
	}
	_ = cache.close()
	if err := RemoveCache(dir, ProgramImageKind); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(filepath.Join(dir, variantName(digest, 320))); !errors.Is(err, fs.ErrNotExist) {
		t.Errorf("the cache's own image is left: %v", err)
	}
	for _, name := range theirs {
		if data, err := os.ReadFile(filepath.Join(dir, name)); err != nil || string(data) != "theirs" {
			t.Errorf("%s: %q, %v; want it untouched", name, data, err)
		}
	}
	if _, err := os.Stat(empty); err != nil {
		t.Errorf("an empty folder that is not the cache's: %v", err)
	}
}

// A former cache folder with nothing else in it goes whole, and one that is
// not there is no error.
func TestAFormerCacheFolderIsRemoved(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "former")
	if err := RemoveCache(dir, ProgramImageKind); err != nil {
		t.Fatal(err)
	}
	cache, err := openDiskCacheFor(dir, 1<<20, time.Now, ProgramImageKind.Sizes)
	if err != nil {
		t.Fatal(err)
	}
	if err := cache.putAt(strings.Repeat("a", 32), folderPicture("x"), time.Time{}, nil); err != nil {
		t.Fatal(err)
	}
	_ = cache.close()
	if err := RemoveCache(dir, ProgramImageKind); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(dir); !errors.Is(err, fs.ErrNotExist) {
		t.Errorf("the folder is left: %v", err)
	}
}

// A folder is checked as the cache will use it, and left as it was.
func TestCheckDirWritesAndLeavesNothing(t *testing.T) {
	root := t.TempDir()
	missing := filepath.Join(root, "new")
	if err := CheckDir(filepath.Join(missing, "under", "it")); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(missing); !errors.Is(err, fs.ErrNotExist) {
		t.Errorf("the check left the folder it made: %v", err)
	}
	shared := filepath.Join(root, "shared")
	if err := os.Mkdir(shared, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := CheckDir(shared); err != nil {
		t.Fatal(err)
	}
	if entries, err := os.ReadDir(shared); err != nil || len(entries) != 0 {
		t.Errorf("the check left %v, %v", entries, err)
	}
	link := filepath.Join(root, "link")
	if err := os.Symlink(shared, link); err != nil {
		t.Fatal(err)
	}
	if err := CheckDir(link); err == nil {
		t.Error("a link passed the check; the cache refuses to open one")
	}
}

// A new limit applies while the service runs, clearing lets go of what was
// saved before it and of nothing saved after, and a picture nothing has named
// or asked for in a week goes.
func TestTuningAndCleaningTheCache(t *testing.T) {
	tuning := Tuning{MaxBytes: 1 << 20}
	h := newHarnessOf(t, func(h *harness, cfg *Config) {
		cfg.Kind = ProgramImageKind
		cfg.Tune = func(context.Context) (Tuning, error) { return tuning, nil }
	})
	cache := h.svc.cache.Load()
	put := func(c string) string {
		digest := strings.Repeat(c, 32)
		if err := cache.putAt(digest, folderPicture(c), time.Time{}, nil); err != nil {
			t.Fatal(err)
		}
		h.advance(time.Minute)
		return digest
	}
	one := int64(320 + 640 + 1280)
	a, b := put("a"), put("b")
	tuning.MaxBytes = one + one/2
	h.svc.SettingsWritten(t.Context())
	if images, bytes, err := h.svc.Usage(t.Context()); err != nil || images != 1 || bytes != one || cache.has(a) {
		t.Errorf("under a smaller limit: %d images, %d bytes, %v; want the newest alone", images, bytes, err)
	}
	tuning = Tuning{MaxBytes: 1 << 20, ClearedAt: *h.now.Load()}
	h.advance(time.Minute)
	c := put("c")
	h.svc.SettingsWritten(t.Context())
	h.svc.SettingsWritten(t.Context())
	if cache.has(b) || !cache.has(c) {
		t.Errorf("cleared: the older image is kept %v, the one saved since %v", cache.has(b), cache.has(c))
	}
	d := put("d")
	h.advance(forgetAfter - time.Hour)
	cache.name([]string{d}, *h.now.Load())
	h.advance(2 * time.Hour)
	h.svc.forgetUnused()
	if cache.has(c) || !cache.has(d) {
		t.Errorf("after a week: unused kept %v, named kept %v", cache.has(c), cache.has(d))
	}
}

// The bucket's images count once however many addresses name them, and those
// named longest ago go when they pass the limit.
func TestTheBucketsImagesAreCountedAndTrimmedDB(t *testing.T) {
	pool := sharedTestPool(t)
	ctx := context.Background()
	index, kind, store := PGIndex{DB: pool}, ProgramImageKind.Domain, "s3|trim-"+randomDigest(t)
	now := time.Now().UTC().Truncate(time.Second)
	key := func() string {
		return sharedRoot + "/programs/c" + randomDigest(t) + "/still/original." + randomDigest(t) + randomDigest(t) + ".webp"
	}
	old, shared, recent := key(), key(), key()
	digests := []string{randomDigest(t), randomDigest(t), randomDigest(t), randomDigest(t)}
	cleanUpImages(t, pool, digests...)
	t.Cleanup(func() {
		_, _ = pool.Exec(ctx, `DELETE FROM blob_gc_queue WHERE prefix = ANY($1)`, []string{old, shared, recent})
	})
	for i, row := range []struct {
		key string
		at  time.Time
	}{{old, now.Add(-3 * time.Hour)}, {shared, now.Add(-2 * time.Hour)}, {shared, now.Add(-2 * time.Hour)}, {recent, now}} {
		if err := index.Record(ctx, kind, store, digests[i], row.key, "", row.at, 100); err != nil {
			t.Fatal(err)
		}
	}
	usage := func(images int, bytes int64) {
		t.Helper()
		if n, size, err := index.Usage(ctx, kind, store); err != nil || n != images || size != bytes {
			t.Errorf("usage: %d images, %d bytes, %v; want %d, %d", n, size, err, images, bytes)
		}
	}
	usage(3, 300)
	if n, err := index.Trim(ctx, kind, store, 300); err != nil || n != 0 {
		t.Errorf("at the limit: trimmed %d, %v", n, err)
	}
	if n, err := index.Trim(ctx, kind, store, 250); err != nil || n != 1 {
		t.Errorf("past the limit: trimmed %d, %v; want the one named longest ago", n, err)
	}
	usage(2, 200)
}
