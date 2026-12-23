package backup

import (
	"archive/tar"
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Silo-Server/silo-server/internal/blobstore"
	"github.com/Silo-Server/silo-server/internal/blobstore/blobstoretest"
)

// overlapStore holds every read until a second one is in flight, so a copy
// that reads one object at a time fails instead of finishing.
type overlapStore struct {
	*blobstoretest.Memory
	inflight   atomic.Int32
	once       sync.Once
	overlapped chan struct{}
}

func (s *overlapStore) Get(ctx context.Context, key string) (io.ReadCloser, blobstore.ObjectInfo, error) {
	if s.inflight.Add(1) >= 2 {
		s.once.Do(func() { close(s.overlapped) })
	}
	defer s.inflight.Add(-1)
	select {
	case <-s.overlapped:
	case <-time.After(5 * time.Second):
		return nil, blobstore.ObjectInfo{}, errors.New("no other read started while this one waited")
	case <-ctx.Done():
		return nil, blobstore.ObjectInfo{}, ctx.Err()
	}
	return s.Memory.Get(ctx, key)
}

// tarEntries reads every entry of a tar, in order.
func tarEntries(t *testing.T, data []byte) (names []string, contents map[string]string) {
	t.Helper()
	contents = map[string]string{}
	tr := tar.NewReader(bytes.NewReader(data))
	for {
		h, err := tr.Next()
		if errors.Is(err, io.EOF) {
			return names, contents
		}
		if err != nil {
			t.Fatal(err)
		}
		body, err := io.ReadAll(tr)
		if err != nil {
			t.Fatal(err)
		}
		names = append(names, h.Name)
		contents[h.Name] = string(body)
	}
}

// TestWriteBlobTarReadsAhead: a backup reads several blobs at once, because
// a remote store answers each read in tens to hundreds of milliseconds and
// reading tens of thousands of uploaded images one at a time took hours
// (#6316). The tar still lists each ref's object, then its variants, in ref
// order, and a ref whose object is gone is recorded as missing.
func TestWriteBlobTarReadsAhead(t *testing.T) {
	ctx := context.Background()
	store := &overlapStore{Memory: blobstoretest.New(), overlapped: make(chan struct{})}
	var refs []blobRef
	var want []string
	for _, item := range []string{"m1", "m2", "m3", "m4"} {
		original := "local/movies/" + item + "/abcd1234/poster/original.r1.jpg"
		variant := "local/movies/" + item + "/abcd1234/poster/w500.r1.jpg"
		for _, key := range []string{original, variant} {
			if err := store.Put(ctx, key, []byte(key)); err != nil {
				t.Fatal(err)
			}
		}
		refs = append(refs, blobRef{store: storeAssets, key: original, ladder: true, source: "uploaded artwork"})
		want = append(want, storeAssets+"/"+original, storeAssets+"/"+variant)
	}
	gone := "local/movies/m5/abcd1234/poster/original.r1.jpg"
	refs = slices.Insert(refs, 2, blobRef{store: storeAssets, key: gone, ladder: true, source: "uploaded artwork"})

	var out bytes.Buffer
	result, err := writeBlobTar(ctx, &out, blobStores{storeAssets: store}, refs)
	if err != nil {
		t.Fatalf("writing blobs.tar: %v", err)
	}
	names, contents := tarEntries(t, out.Bytes())
	if !slices.Equal(names, want) {
		t.Fatalf("entries = %v, want %v", names, want)
	}
	for _, name := range names {
		if storeAssets+"/"+contents[name] != name {
			t.Errorf("%s holds %q", name, contents[name])
		}
	}
	if result.count != len(want) {
		t.Errorf("count = %d, want %d", result.count, len(want))
	}
	if len(result.missing) != 1 || result.missing[0].Key != gone {
		t.Errorf("missing = %+v, want only %s", result.missing, gone)
	}
}

// gatedStore holds the read of first until two other objects were read in
// full, which fills a budget of two objects before the ref being written
// asks for room.
type gatedStore struct {
	*blobstoretest.Memory
	first string
	read  atomic.Int32
	once  sync.Once
	open  chan struct{}
}

func (s *gatedStore) Get(ctx context.Context, key string) (io.ReadCloser, blobstore.ObjectInfo, error) {
	if key == s.first {
		select {
		case <-s.open:
		case <-ctx.Done():
			return nil, blobstore.ObjectInfo{}, ctx.Err()
		}
	}
	body, info, err := s.Memory.Get(ctx, key)
	if err != nil || key == s.first {
		return body, info, err
	}
	return &countedBody{ReadCloser: body, size: info.Size, done: func() {
		if s.read.Add(1) == 2 {
			s.once.Do(func() { close(s.open) })
		}
	}}, info, nil
}

// countedBody calls done when it is closed after being read in full.
type countedBody struct {
	io.ReadCloser
	size, n int64
	done    func()
}

func (b *countedBody) Read(p []byte) (int, error) {
	n, err := b.ReadCloser.Read(p)
	b.n += int64(n)
	return n, err
}

func (b *countedBody) Close() error {
	if b.n >= b.size {
		b.done()
	}
	return b.ReadCloser.Close()
}

// TestCopyBlobsFinishesPastItsBudget: the ref being written reads even when
// the refs after it hold the whole read-ahead budget, since they are written
// only after it; waiting there would stall the backup for good. Objects
// larger than the whole budget are copied too.
func TestCopyBlobsFinishesPastItsBudget(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	const budget = 64
	store := &gatedStore{Memory: blobstoretest.New(), open: make(chan struct{})}
	var copies []blobCopy
	var want []string
	for i := range 3 * blobReadAhead {
		key := "subtitles/" + string(rune('a'+i%26)) + string(rune('a'+i/26)) + ".srt"
		size := budget / 2
		if i%7 == 3 {
			size = budget * 3
		}
		if err := store.Put(ctx, key, bytes.Repeat([]byte{byte(i)}, size)); err != nil {
			t.Fatal(err)
		}
		if i == 0 {
			store.first = key
		}
		copies = append(copies, blobCopy{ref: blobRef{store: storeAssets, key: key}, store: store, dir: storeAssets + "/"})
		want = append(want, storeAssets+"/"+key)
	}

	var out bytes.Buffer
	tw := tar.NewWriter(&out)
	var result blobCopyResult
	if err := copyBlobs(ctx, tw, copies, budget, &result, func(ref blobRef) { t.Errorf("%s reported missing", ref.key) }); err != nil {
		t.Fatalf("copying: %v", err)
	}
	if err := tw.Close(); err != nil {
		t.Fatal(err)
	}
	names, _ := tarEntries(t, out.Bytes())
	if !slices.Equal(names, want) {
		t.Fatalf("entries = %v, want %v", names, want)
	}
	if result.count != len(want) {
		t.Errorf("count = %d, want %d", result.count, len(want))
	}
}

// stalledStore answers no read until its context ends.
type stalledStore struct{ *blobstoretest.Memory }

func (s stalledStore) Get(ctx context.Context, _ string) (io.ReadCloser, blobstore.ObjectInfo, error) {
	<-ctx.Done()
	return nil, blobstore.ObjectInfo{}, ctx.Err()
}

// refusingDestination fails every upload without reading it.
type refusingDestination struct {
	Destination
	err error
}

func (d refusingDestination) Put(context.Context, string, io.Reader) error { return d.err }

// TestWriteBlobsStopsReadingWhenTheUploadFails: once the destination fails,
// the blob reads stop and the backup reports the destination's error,
// instead of waiting on a store read that has no write to fail on. The
// backup keeps the subsystem lock until it returns.
func TestWriteBlobsStopsReadingWhenTheUploadFails(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	refused := errors.New("the destination refused the upload")
	s := New(Options{Stores: blobstore.Stores{Assets: stalledStore{blobstoretest.New()}}})
	dest := refusingDestination{Destination: NewStoreDestination(blobstoretest.New()), err: refused}
	refs := []blobRef{{store: storeAssets, key: "subtitles/a.srt", source: "uploaded subtitle"}}

	_, _, err := s.writeBlobs(ctx, target{Destination: dest}, "folder/blobs.tar", refs)
	if !errors.Is(err, refused) {
		t.Fatalf("writeBlobs = %v, want the destination's error", err)
	}
	if ctx.Err() != nil {
		t.Fatal("writeBlobs returned only when the test's deadline ended the reads")
	}
}

// failingStore fails every read with err.
type failingStore struct {
	*blobstoretest.Memory
	err error
}

func (s failingStore) Get(context.Context, string) (io.ReadCloser, blobstore.ObjectInfo, error) {
	return nil, blobstore.ObjectInfo{}, s.err
}

// abortingDestination reads the upload and, when the stream fails, returns
// an error of its own, as a destination may.
type abortingDestination struct{ Destination }

func (abortingDestination) Put(_ context.Context, _ string, r io.Reader) error {
	if _, err := io.Copy(io.Discard, r); err != nil {
		return errors.New("the upload was aborted")
	}
	return nil
}

// TestWriteBlobsReportsTheReadThatEndedTheUpload: a failed store read ends
// the upload too, and the backup reports the read, not the upload it ended.
func TestWriteBlobsReportsTheReadThatEndedTheUpload(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	unavailable := errors.New("the artwork store is unavailable")
	s := New(Options{Stores: blobstore.Stores{Assets: failingStore{Memory: blobstoretest.New(), err: unavailable}}})
	dest := abortingDestination{NewStoreDestination(blobstoretest.New())}
	refs := []blobRef{{store: storeAssets, key: "subtitles/a.srt", source: "uploaded subtitle"}}

	_, _, err := s.writeBlobs(ctx, target{Destination: dest}, "folder/blobs.tar", refs)
	if !errors.Is(err, unavailable) {
		t.Fatalf("writeBlobs = %v, want the store's error", err)
	}
}

// countingStore counts the reads of each key.
type countingStore struct {
	*blobstoretest.Memory
	mu    sync.Mutex
	reads map[string]int
}

func (s *countingStore) Get(ctx context.Context, key string) (io.ReadCloser, blobstore.ObjectInfo, error) {
	s.mu.Lock()
	s.reads[key]++
	s.mu.Unlock()
	return s.Memory.Get(ctx, key)
}

// TestCopyBlobsReadsASharedObjectOnce: legacy originals in one directory
// list each other and their variants as one ladder. Each object is read and
// written once, so a second read of an object already copied can neither
// fail the copy nor hold it up.
func TestCopyBlobsReadsASharedObjectOnce(t *testing.T) {
	ctx := context.Background()
	dir := "local/movies/m1/abcd1234/poster/"
	store := &countingStore{Memory: blobstoretest.New(), reads: map[string]int{}}
	var want []string
	for _, name := range []string{"original.jpg", "original.webp", "w300.jpg", "w500.jpg"} {
		if err := store.Put(ctx, dir+name, []byte(name)); err != nil {
			t.Fatal(err)
		}
		want = append(want, storeAssets+"/"+dir+name)
	}
	var copies []blobCopy
	for _, name := range []string{"original.jpg", "original.webp"} {
		copies = append(copies, blobCopy{ref: blobRef{store: storeAssets, key: dir + name, ladder: true}, store: store, dir: storeAssets + "/"})
	}

	var out bytes.Buffer
	tw := tar.NewWriter(&out)
	var result blobCopyResult
	if err := copyBlobs(ctx, tw, copies, blobReadAheadBytes, &result, func(ref blobRef) { t.Errorf("%s reported missing", ref.key) }); err != nil {
		t.Fatalf("copying: %v", err)
	}
	if err := tw.Close(); err != nil {
		t.Fatal(err)
	}
	names, _ := tarEntries(t, out.Bytes())
	slices.Sort(names)
	if !slices.Equal(names, want) {
		t.Fatalf("entries = %v, want each object once: %v", names, want)
	}
	for key, n := range store.reads {
		if n != 1 {
			t.Errorf("%s read %d times", key, n)
		}
	}
}

// phantomStore lists a key it no longer holds, as a store does when an
// object is deleted between a listing and a read.
type phantomStore struct {
	*blobstoretest.Memory
	phantom string
}

func (s phantomStore) List(ctx context.Context, prefix, cursor string, limit int) ([]blobstore.ObjectInfo, string, error) {
	objects, next, err := s.Memory.List(ctx, prefix, cursor, limit)
	if err == nil && strings.HasPrefix(s.phantom, strings.TrimSuffix(prefix, "/")+"/") {
		objects = append(objects, blobstore.ObjectInfo{Key: s.phantom, Size: 1})
	}
	return objects, next, err
}

// TestWriteBlobTarReportsANamedKeyListedAsAVariant: a legacy original can
// also be listed as another original's variant. Its own ref still reads it,
// so when it is gone the manifest's missing files name it.
func TestWriteBlobTarReportsANamedKeyListedAsAVariant(t *testing.T) {
	ctx := context.Background()
	dir := "local/movies/m1/abcd1234/poster/"
	store := phantomStore{Memory: blobstoretest.New(), phantom: dir + "original.webp"}
	refs := []blobRef{{store: storeAssets, key: dir + "original.jpg", ladder: true}}
	for _, key := range []string{dir + "original.jpg", dir + "w500.jpg"} {
		if err := store.Put(ctx, key, []byte(key)); err != nil {
			t.Fatal(err)
		}
	}
	// Past the read-ahead window, so the first ladder is listed before the
	// gone original's own ref is read.
	for i := range blobReadAhead + 8 {
		key := fmt.Sprintf("subtitles/%d.srt", i)
		if err := store.Put(ctx, key, []byte(key)); err != nil {
			t.Fatal(err)
		}
		refs = append(refs, blobRef{store: storeAssets, key: key})
	}
	refs = append(refs, blobRef{store: storeAssets, key: dir + "original.webp", ladder: true})

	result, err := writeBlobTar(ctx, io.Discard, blobStores{storeAssets: store}, refs)
	if err != nil {
		t.Fatal(err)
	}
	if len(result.missing) != 1 || result.missing[0].Key != dir+"original.webp" {
		t.Fatalf("missing = %+v, want %soriginal.webp", result.missing, dir)
	}
}

// vanishingStore orders a race: a later legacy original, too large to read
// ahead, claims a variant both ladders list, then is gone when its turn
// comes to copy it.
type vanishingStore struct {
	*blobstoretest.Memory
	early, late, shared string
	listed, sharedRead  chan struct{}
	listOnce, readOnce  sync.Once
	lists, lateReads    atomic.Int32
}

func (s *vanishingStore) Get(ctx context.Context, key string) (io.ReadCloser, blobstore.ObjectInfo, error) {
	switch key {
	case s.early:
		if err := waitFor(ctx, s.listed); err != nil { // the late ladder is listed first
			return nil, blobstore.ObjectInfo{}, err
		}
	case s.late:
		if s.lateReads.Add(1) > 1 {
			return nil, blobstore.ObjectInfo{}, blobstore.ErrNotFound
		}
	case s.shared:
		defer s.readOnce.Do(func() { close(s.sharedRead) })
	}
	return s.Memory.Get(ctx, key)
}

func (s *vanishingStore) List(ctx context.Context, prefix, cursor string, limit int) ([]blobstore.ObjectInfo, string, error) {
	if s.lists.Add(1) > 1 {
		// The early ladder is listed after the late one claimed the variant.
		if err := waitFor(ctx, s.sharedRead); err != nil {
			return nil, "", err
		}
	}
	defer s.listOnce.Do(func() { close(s.listed) })
	return s.Memory.List(ctx, prefix, cursor, limit)
}

func waitFor(ctx context.Context, ch <-chan struct{}) error {
	select {
	case <-ch:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

// TestCopyBlobsWritesAVariantItsGoneOriginalClaimed: the ladder that claimed
// a shared variant still writes it when its own original is gone, since the
// other ladder left it alone.
func TestCopyBlobsWritesAVariantItsGoneOriginalClaimed(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	const budget = 64
	dir := "local/movies/m1/abcd1234/poster/"
	store := &vanishingStore{
		Memory: blobstoretest.New(), early: dir + "original.jpg", late: dir + "original.webp", shared: dir + "w500.jpg",
		listed: make(chan struct{}), sharedRead: make(chan struct{}),
	}
	for key, size := range map[string]int{store.early: 8, store.late: budget * 3, store.shared: 8} {
		if err := store.Put(ctx, key, bytes.Repeat([]byte{'x'}, size)); err != nil {
			t.Fatal(err)
		}
	}
	var copies []blobCopy
	for _, key := range []string{store.early, store.late} {
		copies = append(copies, blobCopy{ref: blobRef{store: storeAssets, key: key, ladder: true}, store: store, dir: storeAssets + "/"})
	}

	var out bytes.Buffer
	tw := tar.NewWriter(&out)
	var result blobCopyResult
	var missing []string
	if err := copyBlobs(ctx, tw, copies, budget, &result, func(ref blobRef) { missing = append(missing, ref.key) }); err != nil {
		t.Fatalf("copying: %v", err)
	}
	if err := tw.Close(); err != nil {
		t.Fatal(err)
	}
	names, _ := tarEntries(t, out.Bytes())
	if want := []string{storeAssets + "/" + store.early, storeAssets + "/" + store.shared}; !slices.Equal(names, want) {
		t.Fatalf("entries = %v, want %v", names, want)
	}
	if !slices.Equal(missing, []string{store.late}) {
		t.Fatalf("missing = %v, want %s", missing, store.late)
	}
}
