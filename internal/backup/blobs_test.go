package backup

import (
	"archive/tar"
	"bytes"
	"context"
	"errors"
	"io"
	"slices"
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

// TestWriteReadSkipsAFailedReadOfAWrittenObject: legacy originals in one
// directory share their variants, so a later ref can read an object an
// earlier ref already wrote. A failed read of that copy fails nothing; a
// failed read of an object not yet written does.
func TestWriteReadSkipsAFailedReadOfAWrittenObject(t *testing.T) {
	ctx := context.Background()
	dir := "local/movies/m1/abcd1234/poster/"
	failed := errors.New("connection reset")
	c := blobCopy{ref: blobRef{store: storeAssets, key: dir + "original.webp", ladder: true}, store: blobstoretest.New(), dir: storeAssets + "/"}
	read := blobRead{objects: []readObject{
		{key: dir + "original.webp", found: true, info: blobstore.ObjectInfo{Size: 1}, data: []byte("o")},
		{key: dir + "w500.jpg", err: failed},
	}}
	written := map[string]bool{storeAssets + "/" + dir + "w500.jpg": true}
	var out bytes.Buffer
	tw := tar.NewWriter(&out)
	var result blobCopyResult
	noMissing := func(ref blobRef) { t.Errorf("%s reported missing", ref.key) }
	if err := writeRead(ctx, tw, c, read, written, &result, noMissing); err != nil {
		t.Fatalf("a failed read of a written object failed the copy: %v", err)
	}
	if result.count != 1 {
		t.Errorf("count = %d, want the original only", result.count)
	}

	delete(written, storeAssets+"/"+dir+"w500.jpg")
	delete(written, storeAssets+"/"+dir+"original.webp")
	if err := writeRead(ctx, tw, c, read, written, &result, noMissing); !errors.Is(err, failed) {
		t.Fatalf("writeRead = %v, want the failed read of an object not yet written", err)
	}
}

// failingStore fails every read of one key.
type failingStore struct {
	*blobstoretest.Memory
	key string
	err error
}

func (s failingStore) Get(ctx context.Context, key string) (io.ReadCloser, blobstore.ObjectInfo, error) {
	if key == s.key {
		return nil, blobstore.ObjectInfo{}, s.err
	}
	return s.Memory.Get(ctx, key)
}

// TestReadBlobsReadsVariantsPastAFailedRead: a failed read of a variant an
// earlier ref already wrote does not end the ref's ladder, so a variant
// listed after it is still read and written.
func TestReadBlobsReadsVariantsPastAFailedRead(t *testing.T) {
	ctx := context.Background()
	dir := "local/movies/m1/abcd1234/poster/"
	store := failingStore{Memory: blobstoretest.New(), key: dir + "w300.jpg", err: errors.New("connection reset")}
	for _, name := range []string{"original.webp", "w300.jpg", "w500.jpg"} {
		if err := store.Put(ctx, dir+name, []byte(name)); err != nil {
			t.Fatal(err)
		}
	}
	c := blobCopy{ref: blobRef{store: storeAssets, key: dir + "original.webp", ladder: true}, store: store, dir: storeAssets + "/"}
	read := readBlobs(ctx, 0, c, newReadBudget(ctx, 1<<20))

	written := map[string]bool{storeAssets + "/" + dir + "w300.jpg": true}
	var out bytes.Buffer
	tw := tar.NewWriter(&out)
	var result blobCopyResult
	if err := writeRead(ctx, tw, c, read, written, &result, func(ref blobRef) { t.Errorf("%s reported missing", ref.key) }); err != nil {
		t.Fatalf("writeRead: %v", err)
	}
	if err := tw.Close(); err != nil {
		t.Fatal(err)
	}
	names, _ := tarEntries(t, out.Bytes())
	if want := []string{storeAssets + "/" + dir + "original.webp", storeAssets + "/" + dir + "w500.jpg"}; !slices.Equal(names, want) {
		t.Fatalf("entries = %v, want %v", names, want)
	}
}
