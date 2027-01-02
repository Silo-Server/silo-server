package channellogo

import (
	"context"
	"io/fs"
	"net/http"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/Silo-Server/silo-server/internal/livetv"
)

func programImages(_ *harness, cfg *Config) { cfg.Kind = ProgramImageKind }

// One picture a guide names under two addresses is written to the store once,
// and both programs are given its one URL.
func TestOnePictureUnderTwoAddressesIsUploadedOnce(t *testing.T) {
	host := tinyLogoHost(t)
	d := newDeployment()
	h := d.server(t, programImages)
	_, first := storeOne(t, d, h, host.URL+"/l/a.png?v=1")
	_, second := storeOne(t, d, h, host.URL+"/l/a.png?v=2")
	if first != second || !contentKey.MatchString(first) {
		t.Errorf("stored under %q and %q; want one key for the picture", first, second)
	}
	if n := d.store.puts.Load(); n != 1 || len(d.keys()) != 1 {
		t.Errorf("%d writes, %d objects; want one of each", n, len(d.keys()))
	}
	if strings.Contains(first, "img") || !strings.HasPrefix(h.urlOf("ch"), assetBase) {
		t.Errorf("key %q, URL %q", first, h.urlOf("ch"))
	}
}

// Addresses of one picture that are fetched at the same time, as a guide page
// does, write it once between them.
func TestAddressesOfOnePictureFetchedTogetherUploadItOnce(t *testing.T) {
	host := tinyLogoHost(t)
	d := newDeployment()
	gate := make(chan struct{})
	d.store.gate.Store(&gate)
	h := d.server(t, programImages)
	ids := []string{"a", "b", "c", "d"}
	for _, id := range ids {
		h.candidates.set(id, playlistLogo(host.URL+"/l/a.png?v="+id))
		if rec, err := h.get(h.urlOf(id), "", nil); err != nil || rec.Code != http.StatusOK {
			t.Fatal(err)
		}
	}
	// Each has asked for its object before the first write may end.
	waitFor(t, "every upload under way", func() bool {
		d.index.mu.Lock()
		defer d.index.mu.Unlock()
		return len(d.index.postponed) == len(ids)
	})
	settle()
	close(gate)
	waitFor(t, "every address recorded", func() bool { return d.index.count() == len(ids) })
	if n := d.store.puts.Load(); n != 1 {
		t.Errorf("%d writes of one picture; want 1", n)
	}
}

// An image whose guide moved it is served as it is stored, under the URL it
// had, and asks the source for nothing until its weekly check, which asks the
// new address.
func TestAMovedImageIsNotDownloadedAgain(t *testing.T) {
	host := tinyLogoHost(t)
	h := newHarnessOf(t, programImages)
	first, second := host.URL+"/l/a.png?v=1", host.URL+"/l/a.png?v=2"
	h.candidates.set("ch", playlistLogo(first))
	before := h.urlOf("ch")
	if rec, err := h.get(before, "", nil); err != nil || rec.Code != http.StatusOK {
		t.Fatal(err)
	}
	moved := playlistLogo(second)
	moved.SavedAs = livetv.NewSecret(first)
	h.candidates.set("ch", moved)
	if after := h.urlOf("ch"); after != before {
		t.Errorf("the URL changed from %q to %q", before, after)
	}
	if rec, err := h.get(before, "", nil); err != nil || rec.Code != http.StatusOK || host.requests.Load() != 1 {
		t.Errorf("served: %v after %d requests; want the stored image and no other request", err, host.requests.Load())
	}
}

// Identical pictures share their files and count once, also after a restart;
// one digest's removal leaves the other's.
func TestIdenticalPicturesAreKeptOnceOnDisk(t *testing.T) {
	dir := t.TempDir() + "/images"
	open := func() *diskCache {
		t.Helper()
		cache, err := openDiskCacheFor(dir, 1<<20, time.Now, Sizes)
		if err != nil {
			t.Fatal(err)
		}
		return cache
	}
	picture := func(fill string) map[int][]byte {
		out := map[int][]byte{}
		for _, size := range Sizes {
			out[size] = []byte(strings.Repeat(fill, size))
		}
		return out
	}
	one := int64(0)
	for _, size := range Sizes {
		one += int64(size)
	}
	a, b, other := strings.Repeat("a", 32), strings.Repeat("b", 32), strings.Repeat("c", 32)
	cache := open()
	for digest, fill := range map[string]string{a: "x", b: "x", other: "y"} {
		if err := cache.putAt(digest, picture(fill), time.Time{}, nil); err != nil {
			t.Fatal(err)
		}
	}
	check := func(when string, images int, bytes int64) {
		t.Helper()
		if n, total := cache.stats(); n != images || total != bytes {
			t.Errorf("%s: %d images, %d bytes; want %d, %d", when, n, total, images, bytes)
		}
	}
	check("stored", 3, 2*one)
	infoA, errA := os.Stat(dir + "/" + variantName(a, Sizes[0]))
	infoB, errB := os.Stat(dir + "/" + variantName(b, Sizes[0]))
	if errA != nil || errB != nil || !os.SameFile(infoA, infoB) {
		t.Errorf("the identical pictures have files of their own (%v, %v)", errA, errB)
	}
	_ = cache.close()
	cache = open()
	defer func() { _ = cache.close() }()
	check("reopened", 3, 2*one)
	// A refresh that finds another picture changes one and not the other.
	if err := cache.putAt(a, picture("z"), time.Time{}, nil); err != nil {
		t.Fatal(err)
	}
	check("one changed", 3, 3*one)
	if data, err := os.ReadFile(dir + "/" + variantName(b, Sizes[0])); err != nil || data[0] != 'x' {
		t.Errorf("the other image: %.1q, %v", data, err)
	}
}

// The weekly check of a picture that is the same leaves nothing but its files,
// and a restart knows of the check: it does not ask for the picture again.
func TestAnUnchangedPictureKeepsItsFilesAndTheTimeOfItsCheck(t *testing.T) {
	dir := t.TempDir() + "/images"
	now := time.Now()
	open := func() *diskCache {
		t.Helper()
		cache, err := openDiskCacheFor(dir, 1<<20, func() time.Time { return now }, Sizes)
		if err != nil {
			t.Fatal(err)
		}
		return cache
	}
	picture := map[int][]byte{}
	for _, size := range Sizes {
		picture[size] = []byte(strings.Repeat("x", size))
	}
	digests := []string{strings.Repeat("a", 32), strings.Repeat("b", 32)}
	cache := open()
	check := func() {
		t.Helper()
		for _, digest := range digests {
			if err := cache.putAt(digest, picture, time.Time{}, nil); err != nil {
				t.Fatal(err)
			}
		}
	}
	check()
	now = now.Add(RefreshAfter + time.Hour)
	check()
	files := 0
	_ = fs.WalkDir(os.DirFS(dir), ".", func(_ string, d fs.DirEntry, err error) error {
		if err == nil && !d.IsDir() {
			files++
		}
		return err
	})
	if want := len(digests) * len(Sizes); files != want {
		t.Errorf("%d files on disk; want %d", files, want)
	}
	_ = cache.close()
	cache = open()
	defer func() { _ = cache.close() }()
	for _, digest := range digests {
		if at, ok := cache.fetchedAt(digest); !ok || now.Sub(at) > time.Minute {
			t.Errorf("%s: reopened as fetched %v ago, %v; want the time of its last check", digest[:2], now.Sub(at), ok)
		}
	}
}

// An object several addresses name is queued for deletion by its own key as
// each row goes, and is live until the last has.
func TestASharedObjectIsLiveWhileAnyAddressNamesItDB(t *testing.T) {
	pool := sharedTestPool(t)
	ctx := context.Background()
	index := PGIndex{DB: pool}
	a, b := randomDigest(t), randomDigest(t)
	key := sharedRoot + "/programs/c" + randomDigest(t) + "/still/original." + randomDigest(t) + randomDigest(t) + ".webp"
	cleanUpImages(t, pool, a, b)
	t.Cleanup(func() { _, _ = pool.Exec(ctx, `DELETE FROM blob_gc_queue WHERE prefix = $1`, key) })
	for _, digest := range []string{a, b} {
		if err := index.Record(ctx, ProgramImageKind.Domain, "s3|test-bucket", digest, key, "", time.Now()); err != nil {
			t.Fatal(err)
		}
	}
	ns := BlobNamespace()
	if group, ok := ns.Group(key); !ok || group != key {
		t.Errorf("group %q, %v; want the key itself", group, ok)
	}
	for i, digest := range []string{a, b} {
		if err := index.Drop(ctx, ProgramImageKind.Domain, digest, key); err != nil {
			t.Fatal(err)
		}
		var queued int
		if err := pool.QueryRow(ctx, `SELECT count(*) FROM blob_gc_queue WHERE prefix = $1`, key).Scan(&queued); err != nil || queued != 1 {
			t.Errorf("queued %d times, %v; want once, by its key", queued, err)
		}
		live, err := ns.Live(ctx, pool, []string{key})
		if err != nil || live[key] != (i == 0) {
			t.Errorf("with %d rows left: live %v, %v", 1-i, live[key], err)
		}
	}
}
