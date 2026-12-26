package backup

import (
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"strings"
	"time"

	"golang.org/x/sys/unix"

	"github.com/Silo-Server/silo-server/internal/blobstore"
)

// DestinationDefault is the operational blob store blobstore.Open returns:
// the local root, or the private bucket when one is configured. Backups there
// are encrypted when it is a bucket, as at DestinationS3.
const DestinationDefault = "default"

// Destination is where backup objects are written, listed, and deleted. Keys
// are full keys under RootPrefix. A dedicated S3 bucket and an encrypting
// wrapper are further implementations; nothing above this interface knows
// which one it has.
type Destination interface {
	Name() string
	// Put streams r to key. Nothing is spooled locally first.
	Put(ctx context.Context, key string, r io.Reader) error
	Open(ctx context.Context, key string) (io.ReadCloser, int64, error)
	// ListPage lists at most limit (1 to listPageSize) objects under prefix
	// whose keys sort after after, in key order, and the after of the next
	// page: empty at the end. Callers list through listing.go's bounded
	// readers, never everything at once.
	ListPage(ctx context.Context, prefix, after string, limit int) ([]blobstore.ObjectInfo, string, error)
	// DeletePrefix deletes every object under prefix, a page at a time. A
	// backup folder is deleted through deleteBackupFolder, which removes
	// its manifest first.
	DeletePrefix(ctx context.Context, prefix string) error
	// Delete removes objects under RootPrefix; absent keys count as deleted.
	Delete(ctx context.Context, keys ...string) error
	Probe(ctx context.Context) error
	// FreeBytes reports the bytes available on a local filesystem
	// destination. ok is false for any other destination.
	FreeBytes(ctx context.Context) (free uint64, ok bool, err error)
	// DownloadURL presigns a read of key that needs no session. ok is false
	// when the destination cannot presign; the caller then streams the bytes.
	DownloadURL(ctx context.Context, key string, ttl time.Duration) (url string, expires time.Time, ok bool, err error)
	// Location names where key is, for an operator: a filesystem path on a
	// local store, or s3://bucket/key in a bucket.
	Location(key string) string
	// Encrypted reports whether backups written here are encrypted: every
	// destination but this server's local filesystem, which already holds
	// the database's data with the same protection.
	Encrypted() bool
}

// partSizedPutter is a blob store that streams an object in parts of a
// chosen size, several at once (blobstore.S3). A store wrapper that does
// not forward it leaves Put on PutStream and the store's default part size.
type partSizedPutter interface {
	PutStreamParts(ctx context.Context, key string, r io.Reader, contentType string, partSize int64, concurrency int) error
}

// partSizer is a destination whose uploads take a multipart part size. A
// backup sizes the parts from the previous backup (partSizeFor).
type partSizer interface {
	withPartSize(size int64) Destination
}

// StoreDestination writes backups into a blob store.
type StoreDestination struct {
	Store blobstore.Store
	// PartSize is the multipart part size of the objects Put writes to a
	// bucket; zero is the store's default.
	PartSize int64
}

// NewStoreDestination is the default destination over the operational store.
// It returns nil when there is no operational store: an S3 artwork backend
// with no private bucket.
//
// It returns the interface so a missing store is a nil Destination, never a
// non-nil one wrapping nothing.
func NewStoreDestination(store blobstore.Store) Destination { //nolint:iface // see above
	if store == nil {
		return nil
	}
	return StoreDestination{Store: store}
}

func (d StoreDestination) Name() string { return DestinationDefault }

// RecordIdentity records the store's identity before a backup writes while
// it holds the snapshot connection (blobstore.RecordIdentity).
func (d StoreDestination) RecordIdentity(ctx context.Context) error {
	return blobstore.RecordIdentity(ctx, d.Store)
}

// Put writes key and leaves it readable by this account only: a backup holds
// password hashes and settings, and the store's own modes (0755 folders,
// 0644 files) would let any account on the host that can reach the store
// root read it. The backups folder is made private before the write, so the
// object is never readable by others, even while it is written.
func (d StoreDestination) Put(ctx context.Context, key string, r io.Reader) error {
	dir, local := d.localRoot()
	if !local {
		if sized, ok := d.Store.(partSizedPutter); ok && d.PartSize > 0 {
			return sized.PutStreamParts(ctx, key, r, "application/octet-stream", d.PartSize, uploadConcurrency(d.PartSize))
		}
		return d.Store.PutStream(ctx, key, r, "application/octet-stream")
	}
	root, err := os.OpenRoot(dir)
	if err != nil {
		return err
	}
	defer func() { _ = root.Close() }()
	top := strings.TrimSuffix(RootPrefix, "/")
	if err := root.Mkdir(top, privateDirMode); err != nil && !errors.Is(err, fs.ErrExist) {
		return fmt.Errorf("creating the backups folder: %w", err)
	}
	if err := chmodInRoot(root, top, privateDirMode); err != nil {
		return fmt.Errorf("restricting the backups folder: %w", err)
	}
	// The dump is the first write. If it fails, an empty directory would
	// never show up in the object listing the sweep uses.
	folder := path.Dir(key)
	newDumpFolder := false
	if path.Base(key) == DumpName {
		_, statErr := root.Lstat(folder)
		newDumpFolder = errors.Is(statErr, fs.ErrNotExist)
	}
	if err := d.Store.PutStream(ctx, key, r, "application/octet-stream"); err != nil {
		if newDumpFolder {
			// Remove only an empty directory, never a file or a symlink.
			if parent, openErr := root.Open(path.Dir(folder)); openErr == nil {
				_ = unix.Unlinkat(int(parent.Fd()), path.Base(folder), unix.AT_REMOVEDIR)
				_ = parent.Close()
			}
		}
		return err
	}
	if err := chmodInRoot(root, key, privateFileMode); err != nil {
		return fmt.Errorf("restricting %s: %w", key, err)
	}
	for folder := path.Dir(key); folder != top && folder != "." && folder != "/"; folder = path.Dir(folder) {
		if err := chmodInRoot(root, folder, privateDirMode); err != nil {
			return fmt.Errorf("restricting %s: %w", folder, err)
		}
	}
	return nil
}

// chmodInRoot sets the mode of name, under root, through an open handle.
// It avoids os.Root.Chmod, which on Linux tries the fchmodat2 syscall first
// and falls back only when the kernel answers ENOSYS: some vendor kernels
// without fchmodat2 (QNAP's 5.10) answer EFAULT instead, which failed every
// local backup there. Opening through root keeps the path confined
// to it and follows a symlink inside it, as Root.Chmod does.
func chmodInRoot(root *os.Root, name string, mode fs.FileMode) error {
	f, err := root.Open(name)
	if err != nil {
		return err
	}
	err = f.Chmod(mode)
	if closeErr := f.Close(); err == nil {
		err = closeErr
	}
	return err
}

// Modes of a local destination's backup folders and objects.
const (
	privateDirMode  fs.FileMode = 0o700
	privateFileMode fs.FileMode = 0o600
)

// localRoot is the directory a local store writes to.
func (d StoreDestination) localRoot() (string, bool) {
	root, ok := strings.CutPrefix(blobstore.Location(d.Store), blobstore.BackendLocal+"|")
	return root, ok && root != ""
}

func (d StoreDestination) withPartSize(size int64) Destination {
	d.PartSize = size
	return d
}

// Encrypted is true unless the store is this server's local filesystem: the
// operational store is a bucket when a private one is configured.
func (d StoreDestination) Encrypted() bool {
	return !strings.HasPrefix(blobstore.Location(d.Store), blobstore.BackendLocal+"|")
}

func (d StoreDestination) Open(ctx context.Context, key string) (io.ReadCloser, int64, error) {
	body, info, err := d.Store.Get(ctx, key)
	if errors.Is(err, blobstore.ErrNotFound) {
		return nil, 0, ErrNotFound
	}
	if err != nil {
		return nil, 0, err
	}
	return body, info.Size, nil
}

func (d StoreDestination) ListPage(ctx context.Context, prefix, after string, limit int) ([]blobstore.ObjectInfo, string, error) {
	if err := checkPageLimit(limit); err != nil {
		return nil, "", err
	}
	return d.Store.List(ctx, prefix, after, limit)
}

func (d StoreDestination) DeletePrefix(ctx context.Context, prefix string) error {
	if err := checkDeletePrefix(prefix); err != nil {
		return err
	}
	_, err := d.Store.DeletePrefix(ctx, prefix)
	return refusedDelete(ctx, err)
}

func (d StoreDestination) Delete(ctx context.Context, keys ...string) error {
	if err := checkDeleteKeys(keys); err != nil {
		return err
	}
	if len(keys) == 0 {
		return nil
	}
	_, err := d.Store.Delete(ctx, keys)
	return refusedDelete(ctx, err)
}

// deleteBackupFolder deletes the backup folder at prefix with its manifest
// first, at every destination: a destination that refuses deletes (object
// lock, a deny policy) then leaves the backup whole, and a delete that
// stops partway leaves an incomplete folder the sweep finishes, never a
// manifest that lists objects that are gone. A manifest that is already
// gone counts as deleted.
func deleteBackupFolder(ctx context.Context, d Destination, prefix string) error {
	if err := checkDeletePrefix(prefix); err != nil {
		return err
	}
	if err := d.Delete(ctx, prefix+ManifestName); err != nil {
		return err
	}
	return d.DeletePrefix(ctx, prefix)
}

func (d StoreDestination) Probe(ctx context.Context) error { return d.Store.Probe(ctx) }

// FreeBytes is the space a local destination can take, as the preflights
// that add freeSpaceMargin to their need see it: free space less the part of
// the store's free-space reserve that margin does not already cover. A
// backup that fits then also fits above the reserve, where its writes stop.
func (d StoreDestination) FreeBytes(context.Context) (uint64, bool, error) {
	root, ok := d.localRoot()
	if !ok {
		return 0, false, nil
	}
	available, reserve, sized, err := blobstore.FreeSpace(root)
	if err != nil {
		return 0, true, fmt.Errorf("reading free space at the backup destination: %w", err)
	}
	if !sized {
		return 0, false, nil
	}
	uncovered := max(reserve-freeSpaceMargin, 0)
	return uint64(max(available-uncovered, 0)), true, nil
}

// blockBytes is blocks times a Statfs block size, whose type differs by
// platform (int64 on Linux, uint32 on macOS).
func blockBytes[S ~int32 | ~int64 | ~uint32 | ~uint64](blocks uint64, size S) uint64 {
	if size <= 0 {
		return 0
	}
	return blocks * uint64(size)
}

func (d StoreDestination) DownloadURL(ctx context.Context, key string, ttl time.Duration) (string, time.Time, bool, error) {
	direct, ok := d.Store.(blobstore.DirectURLer)
	if !ok {
		return "", time.Time{}, false, nil
	}
	url, expires, err := direct.DirectURL(ctx, key, ttl, 0)
	if err != nil {
		return "", time.Time{}, true, err
	}
	return url, expires, true, nil
}

func (d StoreDestination) Location(key string) string {
	where := blobstore.Location(d.Store)
	if root, ok := strings.CutPrefix(where, blobstore.BackendLocal+"|"); ok {
		path := filepath.Join(root, filepath.FromSlash(key))
		if strings.HasSuffix(key, "/") {
			path += string(filepath.Separator)
		}
		return path
	}
	if parts := strings.Split(where, "|"); len(parts) == 4 && parts[0] == blobstore.BackendS3 {
		prefix := strings.Trim(parts[3], "/")
		if prefix != "" {
			key = prefix + "/" + key
		}
		return "s3://" + parts[2] + "/" + key
	}
	return key
}

// checkDeletePrefix refuses a prefix that is not a folder under RootPrefix.
func checkDeletePrefix(prefix string) error {
	if !strings.HasPrefix(prefix, RootPrefix) || !strings.HasSuffix(prefix, "/") {
		return fmt.Errorf("backup: refusing to delete %q outside a backup folder", prefix)
	}
	return nil
}

// checkPageLimit refuses a page size ListPage does not take.
func checkPageLimit(limit int) error {
	if limit < 1 || limit > listPageSize {
		return fmt.Errorf("backup: a listing page holds 1 to %d objects, not %d", listPageSize, limit)
	}
	return nil
}

// checkDeleteKeys refuses any key outside RootPrefix.
func checkDeleteKeys(keys []string) error {
	for _, key := range keys {
		if !strings.HasPrefix(key, RootPrefix) {
			return fmt.Errorf("backup: refusing to delete %q outside the backups folder", key)
		}
	}
	return nil
}
