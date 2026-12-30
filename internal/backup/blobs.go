package backup

import (
	"archive/tar"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path"
	"strings"
	"sync"

	"github.com/Silo-Server/silo-server/internal/artworkkey"
	"github.com/Silo-Server/silo-server/internal/blobstore"
	"github.com/Silo-Server/silo-server/internal/overlays"
)

// blobStores are the stores a backup reads blobs from and a restore writes
// them to, by their name in blobs.tar.
type blobStores map[string]blobstore.Store

// blobNamespaces are the key prefixes a backup may carry for each store: the
// irreplaceable blobs of docs/architecture/backups.md, and nothing else. A
// restore refuses any other key, so an archive can never write over
// backups/, the restore journal, or anything a backup does not own.
var blobNamespaces = map[string][]string{
	storeAssets: {
		artworkkey.LocalPrefix, // uploaded item artwork is cached as library artwork
		"collection-images/", "user-collection-images/", "library-posters/", "branding/", "subtitles/",
		"tv-channel-images/", // channel logos; tv_channels.artwork_ref and on_screen_logo_ref name them
		overlays.ImageKeyPrefix,
	},
	storeOperational: {"profile-avatars/"},
}

// allowedBlobKey reports whether key is a valid key inside store's backup
// namespaces.
func allowedBlobKey(store, key string) bool {
	if blobstore.ValidateKey(key) != nil || strings.HasPrefix(key, RootPrefix) {
		return false
	}
	for _, prefix := range blobNamespaces[store] {
		if strings.HasPrefix(key, prefix) {
			return true
		}
	}
	return false
}

// blobCopyResult is what writing blobs.tar found.
type blobCopyResult struct {
	count   int
	bytes   int64
	missing []MissingBlob
}

// writeBlobTar copies refs into a tar on w. Blobs are copied after the
// snapshot's enumeration, so a key replaced in place may carry newer bytes;
// a key deleted meanwhile is recorded as missing rather than failing the
// backup. Any other read error fails it.
func writeBlobTar(ctx context.Context, w io.Writer, stores blobStores, refs []blobRef) (blobCopyResult, error) {
	var result blobCopyResult
	tw := tar.NewWriter(w)
	copies := make([]blobCopy, 0, len(refs))
	for _, ref := range refs {
		store := stores[ref.store]
		if store != nil && !allowedBlobKey(ref.store, ref.key) {
			// Provider artwork a collection borrows, for example: it can be
			// fetched again, so it is not a backup's to carry.
			continue
		}
		copies = append(copies, blobCopy{ref: ref, store: store, dir: ref.store + "/"})
	}
	err := copyBlobs(ctx, tw, copies, blobReadAheadBytes, &result, func(ref blobRef) {
		result.missing = append(result.missing, MissingBlob{Store: ref.store, Key: ref.key, Source: ref.source})
	})
	if err != nil {
		return result, err
	}
	return result, tw.Close()
}

// blobReadWorkers is how many store reads a blob copy keeps in flight. A
// remote store answers each read in tens to hundreds of milliseconds, and an
// uploaded image takes several (the original, a listing of its variants, and
// each variant), so reading one at a time kept a server with tens of
// thousands of uploaded images at "Writing the restore set" for hours
// (#6316). It stays below the S3 client's connections per host
// (s3client.s3MaxConnsPerHost), which artwork requests and the backup's own
// upload share.
const blobReadWorkers = 8

// blobReadAhead is how many refs the reads may run ahead of the one being
// written.
const blobReadAhead = 4 * blobReadWorkers

// blobReadAheadBytes bounds the bytes read ahead and not yet written. The
// ref being written always reads, so its objects can take memory past the
// bound. An object larger than the whole bound is never read ahead: it is
// copied straight from the store when its turn comes.
const blobReadAheadBytes = 64 << 20

// blobCopy is one ref to copy: the store it is read from (nil when the
// server has no such store, which reports the ref missing) and the tar
// directory its objects are written under.
type blobCopy struct {
	ref   blobRef
	store blobstore.Store
	dir   string
}

// blobRead is what a worker read for one ref: the referenced object, then
// its ladder variants. err is a failed read or listing, which fails the copy.
type blobRead struct {
	objects []readObject
	err     error
}

// readObject is one object read ahead of its turn. data is nil for an
// object too large to read ahead. shared marks an object another ref reads
// and writes: this ref leaves it alone.
type readObject struct {
	key    string
	found  bool
	shared bool
	info   blobstore.ObjectInfo
	data   []byte
}

// copyBlobs writes each copy's object, and a ladder ref's variants, into tw
// in order, while blobReadWorkers goroutines read the refs ahead of it,
// keeping about budgetBytes (blobReadAheadBytes) read and not yet written.
// missing is called, in order, for each ref whose object is gone; a variant
// gone between the listing and the read is left out. Each object is read
// and written once: a ref's own object by the first ref that names it, and
// a variant two ladders share (legacy originals in one directory list each
// other and the same variants) by the ladder that claims it first. A key
// some ref names is never taken as another's variant, so its own ref reads
// it and reports it if it is gone.
func copyBlobs(ctx context.Context, tw *tar.Writer, copies []blobCopy, budgetBytes int64, result *blobCopyResult, missing func(blobRef)) error {
	ctx, cancel := context.WithCancel(ctx)
	var wg sync.WaitGroup
	defer func() {
		cancel()
		wg.Wait()
	}()
	budget := newReadBudget(ctx, budgetBytes)
	owners := make(map[string]int, len(copies))
	for i, c := range copies {
		if _, ok := owners[c.dir+c.ref.key]; !ok {
			owners[c.dir+c.ref.key] = i
		}
	}
	var claimed sync.Map
	reads := make([]chan blobRead, len(copies))
	for i := range reads {
		reads[i] = make(chan blobRead, 1)
	}
	ahead := make(chan struct{}, blobReadAhead)
	next := make(chan int)
	wg.Go(func() {
		defer close(next)
		for i := range copies {
			select {
			case ahead <- struct{}{}:
			case <-ctx.Done():
				return
			}
			select {
			case next <- i:
			case <-ctx.Done():
				return
			}
		}
	})
	for range blobReadWorkers {
		wg.Go(func() {
			for i := range next {
				reads[i] <- readBlobs(ctx, i, copies[i], budget, owners, &claimed)
			}
		})
	}
	written := make(map[string]bool)
	for i, c := range copies {
		if err := ctx.Err(); err != nil {
			return err
		}
		budget.setHead(i)
		var read blobRead
		select {
		case read = <-reads[i]:
		case <-ctx.Done():
			return ctx.Err()
		}
		err := writeRead(ctx, tw, c, read, written, result, missing)
		for _, obj := range read.objects {
			if obj.data != nil {
				budget.release(obj.info.Size)
			}
		}
		<-ahead
		if err != nil {
			return err
		}
	}
	return nil
}

// readBudget counts the bytes read ahead and not yet written. A read waits
// for room unless its ref is the one being written: the refs holding the
// budget come after it, and are written only once it is.
type readBudget struct {
	mu   sync.Mutex
	cond *sync.Cond
	size int64
	left int64
	head int
}

// newReadBudget wakes every waiting read when ctx ends.
func newReadBudget(ctx context.Context, size int64) *readBudget {
	b := &readBudget{size: size, left: size}
	b.cond = sync.NewCond(&b.mu)
	context.AfterFunc(ctx, b.wake)
	return b
}

func (b *readBudget) wake() {
	b.mu.Lock()
	b.cond.Broadcast()
	b.mu.Unlock()
}

// take reserves n bytes for ref i, without waiting.
func (b *readBudget) take(i int, n int64) bool {
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.left < n && b.head != i {
		return false
	}
	b.left -= n
	return true
}

// wait reserves n bytes for ref i once there is room or i is being written.
// ctx is the one the budget was made with.
func (b *readBudget) wait(ctx context.Context, i int, n int64) error {
	b.mu.Lock()
	defer b.mu.Unlock()
	for b.left < n && b.head != i {
		if err := ctx.Err(); err != nil {
			return err
		}
		b.cond.Wait()
	}
	b.left -= n
	return nil
}

func (b *readBudget) release(n int64) {
	if n == 0 {
		return
	}
	b.mu.Lock()
	b.left += n
	b.cond.Broadcast()
	b.mu.Unlock()
}

func (b *readBudget) setHead(i int) {
	b.mu.Lock()
	b.head = i
	b.cond.Broadcast()
	b.mu.Unlock()
}

// readBlobs reads ref i's object, unless an earlier ref names the same key
// (owners maps each named key to the first ref naming it), and, for a ladder
// ref, its variants: keys no ref names that no other ladder claimed in
// claimed. Every object it reads is one only this ref writes, so the first
// failed read fails the copy and ends the ref's reads.
func readBlobs(ctx context.Context, i int, c blobCopy, budget *readBudget, owners map[string]int, claimed *sync.Map) blobRead {
	var read blobRead
	if c.store == nil {
		return read
	}
	claim := func(key string) bool {
		if _, named := owners[c.dir+key]; named {
			return false
		}
		_, taken := claimed.LoadOrStore(c.dir+key, struct{}{})
		return !taken
	}
	first := readObject{key: c.ref.key, shared: true}
	if owners[c.dir+c.ref.key] == i {
		obj, err := readAhead(ctx, i, c.store, c.dir+c.ref.key, c.ref.key, budget)
		if err != nil {
			read.err = err
			return read
		}
		first = obj
	}
	read.objects = append(read.objects, first)
	if (!first.shared && !first.found) || !c.ref.ladder {
		return read
	}
	siblings, err := ladderSiblings(ctx, c.store, c.ref.key)
	if err != nil {
		read.err = err
		return read
	}
	for _, key := range siblings {
		if !claim(key) {
			continue
		}
		obj, err := readAhead(ctx, i, c.store, c.dir+key, key, budget)
		if err != nil {
			read.err = err
			return read
		}
		read.objects = append(read.objects, obj)
	}
	return read
}

// readAhead reads one object of ref i into memory, holding its size in the
// budget. When the budget has no room, the response is closed while the read
// waits, so no connection sits idle, and the object is read again.
func readAhead(ctx context.Context, i int, store blobstore.Store, name, key string, budget *readBudget) (readObject, error) {
	var held int64
	for {
		body, info, err := store.Get(ctx, key)
		if errors.Is(err, blobstore.ErrNotFound) {
			budget.release(held)
			return readObject{key: key}, nil
		}
		if err != nil {
			budget.release(held)
			return readObject{}, fmt.Errorf("reading blob %s: %w", name, err)
		}
		obj := readObject{key: key, found: true, info: info}
		if info.Size < 0 || info.Size > budget.size {
			_ = body.Close()
			budget.release(held)
			return obj, nil
		}
		if held != info.Size {
			// First read, or the object changed size since the last one.
			budget.release(held)
			held = 0
		}
		if held == 0 && info.Size > 0 && !budget.take(i, info.Size) {
			_ = body.Close()
			if err := budget.wait(ctx, i, info.Size); err != nil {
				return readObject{}, err
			}
			held = info.Size
			continue
		}
		held = info.Size
		data, err := readBody(body, name, info.Size)
		_ = body.Close()
		if err != nil {
			budget.release(held)
			return readObject{}, err
		}
		obj.data = data
		return obj, nil
	}
}

// readBody reads exactly size bytes, failing on a body shorter or longer
// than the size the store reported.
func readBody(body io.Reader, name string, size int64) ([]byte, error) {
	data := make([]byte, size+1)
	n, err := io.ReadFull(body, data)
	if err != nil && !errors.Is(err, io.ErrUnexpectedEOF) && !errors.Is(err, io.EOF) {
		return nil, fmt.Errorf("copying blob %s: %w", name, err)
	}
	if int64(n) != size {
		return nil, fmt.Errorf("copying blob %s: read %d of %d bytes", name, n, size)
	}
	return data[:n], nil
}

// writeRead writes what a worker read for c. An object too large to read
// ahead is copied now, straight from the store.
func writeRead(ctx context.Context, tw *tar.Writer, c blobCopy, read blobRead, written map[string]bool, result *blobCopyResult, missing func(blobRef)) error {
	if read.err != nil {
		return read.err
	}
	if c.store == nil {
		missing(c.ref)
		return nil
	}
	for i, obj := range read.objects {
		name := c.dir + obj.key
		switch {
		case obj.shared || written[name]:
			continue
		case obj.data == nil && obj.found:
			found, err := copyBlobAs(ctx, tw, c.store, name, obj.key, written, result)
			if err != nil {
				return err
			}
			obj.found = found
		case obj.found:
			header := &tar.Header{Name: name, Mode: 0o644, Size: obj.info.Size, ModTime: obj.info.ModTime, Typeflag: tar.TypeReg, Format: tar.FormatPAX}
			if err := tw.WriteHeader(header); err != nil {
				return err
			}
			if _, err := tw.Write(obj.data); err != nil {
				return err
			}
			written[name] = true
			result.count++
			result.bytes += obj.info.Size
		}
		if !obj.found && i == 0 {
			// The ref's own object is gone. Variants read before it went are
			// still written: another ladder may share them and has left them
			// to this one.
			missing(c.ref)
		}
	}
	return nil
}

// copyBlobAs writes one object as the tar entry name. found is false when
// the object no longer exists.
func copyBlobAs(ctx context.Context, tw *tar.Writer, store blobstore.Store, name, key string, written map[string]bool, result *blobCopyResult) (bool, error) {
	if written[name] {
		return true, nil
	}
	body, info, err := store.Get(ctx, key)
	if errors.Is(err, blobstore.ErrNotFound) {
		return false, nil
	}
	if err != nil {
		return false, fmt.Errorf("reading blob %s: %w", name, err)
	}
	defer func() { _ = body.Close() }()
	header := &tar.Header{Name: name, Mode: 0o644, Size: info.Size, ModTime: info.ModTime, Typeflag: tar.TypeReg, Format: tar.FormatPAX}
	if err := tw.WriteHeader(header); err != nil {
		return false, err
	}
	n, err := io.Copy(tw, body)
	if err != nil {
		return false, fmt.Errorf("copying blob %s: %w", name, err)
	}
	if n != info.Size {
		return false, fmt.Errorf("copying blob %s: read %d of %d bytes", name, n, info.Size)
	}
	written[name] = true
	result.count++
	result.bytes += n
	return true, nil
}

// ladderSiblings lists the variants stored beside an artwork original: the
// keys in its image-type directory that belong to the same revision (or, for
// a legacy unrevisioned original, the other unrevisioned keys). A key that is
// not an original has no ladder.
func ladderSiblings(ctx context.Context, store blobstore.Store, original string) ([]string, error) {
	if !strings.HasPrefix(path.Base(original), artworkkey.OriginalVariant+".") {
		return nil, nil
	}
	dir := artworkkey.Directory(original)
	if dir == "" {
		return nil, nil
	}
	objects, _, err := store.List(ctx, dir, "", 0)
	if err != nil {
		return nil, fmt.Errorf("listing variants of %s: %w", original, err)
	}
	var keys []string
	for _, obj := range objects {
		if ladderSibling(original, obj.Key) {
			keys = append(keys, obj.Key)
		}
	}
	return keys, nil
}

// ladderSibling reports whether key is a variant stored beside the artwork
// original: in its directory, of its revision, or both without one.
func ladderSibling(original, key string) bool {
	dir := artworkkey.Directory(original)
	if key == original || dir == "" || path.Dir(key)+"/" != dir {
		return false
	}
	if revision := artworkkey.Revision(original); revision != "" {
		return artworkkey.OriginalOf(key) == original
	}
	return artworkkey.Revision(key) == ""
}

// legacyImageExts are the image formats artwork was stored in before keys
// carried a revision.
var legacyImageExts = map[string]bool{".jpg": true, ".jpeg": true, ".png": true, ".webp": true}

// legacyOriginalName reports whether key is a legacy artwork original as
// the writer names one: original.<ext>, with no revision.
func legacyOriginalName(key string) bool {
	base := path.Base(key)
	ext := path.Ext(base)
	return legacyImageExts[ext] && base == artworkkey.OriginalVariant+ext
}

// legacyVariantName reports whether key is a legacy ladder variant as the
// writer names one: w<width>.<ext>, with no revision.
func legacyVariantName(key string) bool {
	base := path.Base(key)
	ext := path.Ext(base)
	width := strings.TrimSuffix(strings.TrimPrefix(base, "w"), ext)
	if !legacyImageExts[ext] || !strings.HasPrefix(base, "w") || width == "" {
		return false
	}
	return strings.Trim(width, "0123456789") == ""
}

// maxLadderVariants bounds the variants a restore set may carry beside one
// original: the ladder has at most five, and older ladders a few more.
const maxLadderVariants = 16

// blobEntry is one parsed blobs.tar entry.
type blobEntry struct {
	store string
	key   string
}

// parseBlobEntry validates a blobs.tar header. Only regular files under a
// known store with a valid key are accepted.
func parseBlobEntry(h *tar.Header) (blobEntry, error) {
	if h.Typeflag != tar.TypeReg {
		return blobEntry{}, fmt.Errorf("blobs.tar: %q is not a regular file", h.Name)
	}
	store, key, ok := strings.Cut(h.Name, "/")
	if !ok || (store != storeAssets && store != storeOperational) {
		return blobEntry{}, fmt.Errorf("blobs.tar: %q is outside a known store", h.Name)
	}
	if !allowedBlobKey(store, key) {
		return blobEntry{}, fmt.Errorf("blobs.tar: %q is not a key a backup carries", h.Name)
	}
	if h.Size < 0 {
		return blobEntry{}, fmt.Errorf("blobs.tar: %q has a negative size", h.Name)
	}
	return blobEntry{store: store, key: key}, nil
}

// validateBlobArchive reads blobs.tar through before anything changes: every
// entry must be a regular file in its store's backup namespaces, and no two
// entries may land on the same object. physical names where a store's
// objects live, so two store names sharing one root count as one place, and
// reports false for a store the target does not have; nil compares by store
// name. When supplied, subtitleKeys records which tracks will be restored.
func validateBlobArchive(ctx context.Context, path string, physical func(store string) (string, bool), subtitleKeys map[string]bool) (int, error) {
	f, err := os.Open(path) //nolint:gosec // G304: an object of the backup folder the operator named
	if err != nil {
		return 0, err
	}
	defer func() { _ = f.Close() }()
	if physical == nil {
		physical = func(store string) (string, bool) { return store, true }
	}
	seen := map[string]string{}
	guard := newTarGuard(f)
	tr := tar.NewReader(guard)
	for count := 0; ; count++ {
		if err := ctx.Err(); err != nil {
			return count, err
		}
		h, err := tr.Next()
		if errors.Is(err, io.EOF) {
			return count, nil
		}
		if err != nil {
			return count, fmt.Errorf("reading blobs.tar: %w", err)
		}
		if err := guard.checkEntry(h.Size); err != nil {
			return count, fmt.Errorf("reading blobs.tar: %w", err)
		}
		entry, err := parseBlobEntry(h)
		if err != nil {
			return count, err
		}
		where, ok := physical(entry.store)
		if !ok {
			return count, fmt.Errorf("blobs.tar holds %s files, and the target has no %s store", entry.store, entry.store)
		}
		destination := where + "\x00" + entry.key
		if first, dup := seen[destination]; dup {
			return count, fmt.Errorf("blobs.tar: %q and %q write the same object", first, h.Name)
		}
		seen[destination] = h.Name
		if subtitleKeys != nil && entry.store == storeAssets && strings.HasPrefix(entry.key, "subtitles/") {
			subtitleKeys[entry.key] = true
		}
		if _, err := io.CopyN(io.Discard, tr, h.Size); err != nil {
			return count, fmt.Errorf("reading blobs.tar: %w", err)
		}
	}
}

// blobsFor copies the referenced blobs into blobs.tar, except for a
// database-only kind, which has none.
func (s *Service) blobsFor(ctx context.Context, t target, kind Kind, key string, refs []blobRef, progress func(float64, string)) ([]ObjectEntry, blobCopyResult, error) {
	if kind.databaseOnly() {
		return nil, blobCopyResult{}, nil
	}
	progress(70, fmt.Sprintf("Copying %d referenced files", len(refs)))
	entry, copied, err := s.writeBlobs(ctx, t, key, refs)
	if err != nil {
		return nil, copied, err
	}
	return []ObjectEntry{entry}, copied, nil
}
