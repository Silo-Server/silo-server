package backup

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/Silo-Server/silo-server/internal/blobstore"
	"github.com/Silo-Server/silo-server/internal/config"
	"github.com/Silo-Server/silo-server/internal/ctxerr"
	"github.com/Silo-Server/silo-server/internal/s3client/s3test"
)

// mapSettings is a SettingsReader and SettingsWriter over a map.
type mapSettings struct {
	mu     sync.Mutex
	values map[string]string
}

func (m *mapSettings) Get(_ context.Context, key string) (string, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.values[key], nil
}

func (m *mapSettings) Set(_ context.Context, key, value string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.values[key] = value
	return nil
}

const testBucket = "backups"

func s3TestConfig(srv *s3test.Server) S3Config {
	return S3Config{Endpoint: srv.URL, Region: "us-east-1", Bucket: testBucket, KeyPrefix: "silo", AccessKey: "a", SecretKey: "s", PathStyle: true}
}

// s3Settings points backup.destination at the fake bucket.
func s3Settings(srv *s3test.Server, acknowledged string) *mapSettings {
	c := s3TestConfig(srv)
	return &mapSettings{values: map[string]string{
		config.BackupDestinationSettingKey: DestinationS3,
		config.BackupS3EndpointSettingKey:  c.Endpoint, config.BackupS3RegionSettingKey: c.Region,
		config.BackupS3BucketSettingKey: c.Bucket, config.BackupS3KeyPrefixSettingKey: c.KeyPrefix,
		config.BackupS3AccessKeySettingKey: c.AccessKey, config.BackupS3SecretKeySettingKey: c.SecretKey,
		config.BackupS3PathStyleSettingKey:       "true",
		config.BackupS3KeyAcknowledgedSettingKey: acknowledged,
	}}
}

// putEncryptedBackup stores a complete encrypted backup at the fake bucket,
// as a backup with key would have written it, and returns its manifest.
func putEncryptedBackup(t *testing.T, srv *s3test.Server, seed, serverID, id string, restoreSet []byte) *Manifest {
	t.Helper()
	key := testArchiveKey(t, seed)
	m := validTestManifest()
	m.ID, m.ServerID, m.Encrypted, m.KeyCheck = id, serverID, true, key.Check
	_, kind, _ := ParseFolderName(id)
	m.Kind = kind
	m.Objects = nil
	for name, plain := range map[string][]byte{DumpName: []byte("dump"), BlobsName: {}, RestoreSetName: restoreSet} {
		stored := encryptBytes(t, key, plain)
		srv.Put(testBucket, "silo/"+objectKey(serverID, id, name+EncryptedSuffix), stored)
		s := newSum()
		_, _ = s.Write(stored)
		m.Objects = append(m.Objects, s.entry(name+EncryptedSuffix))
	}
	m.RestoreSet = &RestoreSetSummary{FormatVersion: restoreSetVersion, Sections: map[string]int{}}
	if err := m.sign(seedManifestKey(t, seed)); err != nil {
		t.Fatal(err)
	}
	data, err := json.Marshal(m)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := ParseManifest(data); err != nil {
		t.Fatalf("the test manifest is not valid: %v", err)
	}
	srv.Put(testBucket, "silo/"+objectKey(serverID, id, ManifestName), data)
	return &m
}

// failingPrefixDelete deletes single objects but fails every folder delete,
// as a delete that stops partway does.
type failingPrefixDelete struct{ Destination }

func (failingPrefixDelete) DeletePrefix(context.Context, string) error {
	return errors.New("the connection dropped")
}

// TestBackupFoldersAreDeletedManifestFirst: at the dedicated bucket and at
// the default destination on a private bucket, a bucket that refuses
// deletes leaves the backup whole, and a delete that stops partway leaves
// a folder without its manifest, which lists as incomplete, never a
// manifest whose objects are gone.
func TestBackupFoldersAreDeletedManifestFirst(t *testing.T) {
	key := testArchiveKey(t, "server-a")
	for name, open := range map[string]func(*s3test.Server) Destination{
		"dedicated bucket": func(srv *s3test.Server) Destination { return NewS3Destination(s3TestConfig(srv)) },
		"private bucket": func(srv *s3test.Server) Destination {
			return NewStoreDestination(blobstore.NewS3(s3TestConfig(srv).Client()))
		},
	} {
		t.Run(name, func(t *testing.T) {
			srv := s3test.New(t, testBucket)
			ctx := t.Context()
			dest := open(srv)
			svc := New(Options{Destination: dest, ArchiveKey: key, KeyCheck: key.Check, ManifestKey: seedManifestKey(t, "server-a")})
			id := putEncryptedBackup(t, srv, "server-a", "server", "20261031T040000Z-manual", []byte("set")).ID
			prefix := folderPrefix("server", id)
			srv.RefuseDeletes(true)
			if err := deleteBackupFolder(ctx, dest, prefix); !errors.Is(err, ErrDeleteRefused) || len(srv.Keys(testBucket, "silo/"+prefix)) != 4 {
				t.Fatalf("a refused delete = %v, left %v; want ErrDeleteRefused and the backup whole", err, srv.Keys(testBucket, "silo/"+prefix))
			}
			srv.RefuseDeletes(false)
			if err := deleteBackupFolder(ctx, failingPrefixDelete{dest}, prefix); err == nil {
				t.Fatal("a delete that stopped partway succeeded")
			}
			folders, err := svc.folders(ctx, target{Destination: dest}, "server")
			if err != nil || len(folders) != 1 || folders[0].manifest != nil || !folders[0].noManifest || len(srv.Keys(testBucket, "silo/"+prefix)) != 3 {
				t.Fatalf("after a partial delete: folders %+v, %v; want one incomplete folder of 3 objects", folders, err)
			}
		})
	}
}

// dumpTools are shell scripts standing in for pg_dump and pg_restore.
func dumpTools(t *testing.T, pgDump, pgRestore string) Tools {
	t.Helper()
	dir := t.TempDir()
	script := func(name, body string) string {
		path := filepath.Join(dir, name)
		// No process may fork while the script is open for writing: the child
		// would hold it open, and running it would fail with "text file busy".
		syscall.ForkLock.Lock()
		err := os.WriteFile(path, []byte("#!/bin/sh\n"+body+"\n"), 0o700)
		syscall.ForkLock.Unlock()
		if err != nil {
			t.Fatal(err)
		}
		return path
	}
	return Tools{PgDump: script("pg_dump", pgDump), PgRestore: script("pg_restore", pgRestore)}
}

// refusedUpload reads what it is sent until pg_restore signals, then fails the
// write as a bucket that refuses it would.
type refusedUpload struct {
	Destination
	reading string
}

var errUploadRefused = errors.New("access denied")

func (d refusedUpload) Put(ctx context.Context, _ string, r io.Reader) error {
	go func() { _, _ = io.Copy(io.Discard, r) }()
	if err := waitForRestore(ctx, d.reading); err != nil {
		return err
	}
	return errUploadRefused
}

// Open both ends so even a pg_restore that never starts cannot block the
// open. Wait for one byte, with a deadline in case the script exits early.
func waitForRestore(ctx context.Context, path string) error {
	pipe, err := os.OpenFile(path, os.O_RDWR|syscall.O_NONBLOCK, 0)
	if err != nil {
		return err
	}
	defer func() { _ = pipe.Close() }()
	if err := pipe.SetReadDeadline(time.Now().Add(5 * time.Second)); err != nil {
		return err
	}
	stop := context.AfterFunc(ctx, func() { _ = pipe.Close() })
	defer stop()
	var signal [1]byte
	if _, err := io.ReadFull(pipe, signal[:]); err != nil {
		return fmt.Errorf("waiting for pg_restore to read the dump: %w", err)
	}
	return nil
}

// TestFailedDumpIsNotStored: pg_dump that dies partway ends its output like
// one that finished. The cut-off dump is never stored, at a local destination
// or, encrypted, in a bucket. The error is pg_dump's when it failed, and
// otherwise what killed it: the server stopping, a lost lock, or a destination
// that refused the write.
func TestFailedDumpIsNotStored(t *testing.T) {
	dir := t.TempDir()
	local, err := blobstore.NewFilesystem(dir)
	if err != nil {
		t.Fatal(err)
	}
	prefix := folderPrefix("server", "20261031T040000.000Z-nightly")
	for name, tgt := range map[string]target{
		"local":  {Destination: NewStoreDestination(local)},
		"bucket": {Destination: NewS3Destination(s3TestConfig(s3test.New(t, testBucket))), key: testArchiveKey(t, "server-a")},
	} {
		dump := func(t *testing.T, ctx context.Context, tools Tools) error {
			t.Helper()
			svc := New(Options{DatabaseURL: "postgres://silo@db/silo"})
			_, _, err := svc.dump(ctx, tgt, tools, "snapshot", nil, prefix+tgt.name(DumpName))
			if stored, listErr := hasObjects(t.Context(), tgt, prefix); listErr != nil || stored {
				t.Fatalf("the cut-off dump was stored: %v, %v", stored, listErr)
			}
			if name == "local" {
				if _, statErr := os.Stat(filepath.Join(dir, prefix)); !os.IsNotExist(statErr) {
					t.Fatalf("failed dump left a directory behind: %v", statErr)
				}
			}
			return err
		}
		t.Run(name+" pg_dump fails", func(t *testing.T) {
			err := dump(t, t.Context(), dumpTools(t, "echo partial; echo 'invalid page in block 7' >&2; exit 1", "exec cat"))
			if err == nil || !strings.HasPrefix(err.Error(), "pg_dump failed") || !strings.Contains(err.Error(), "invalid page in block 7") {
				t.Fatalf("dump = %v, want pg_dump's failure", err)
			}
		})
		// waiting returns a pg_dump that waits after its first output, and a
		// pipe pg_restore signals once it has been fed that output.
		waiting := func(t *testing.T) (Tools, string) {
			t.Helper()
			reading := filepath.Join(t.TempDir(), "reading")
			if err := syscall.Mkfifo(reading, 0o600); err != nil {
				t.Fatal(err)
			}
			return dumpTools(t, "echo partial; exec sleep 60", "read -r line && echo y >'"+reading+"'; exec cat"), reading
		}
		t.Run(name+" upload refused", func(t *testing.T) {
			tools, reading := waiting(t)
			// A checker that opens the FIFO after the read deadline can
			// block waiting for a reader. Bound the subprocesses too.
			ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
			defer cancel()
			refused := target{Destination: refusedUpload{tgt.Destination, reading}, key: tgt.key}
			_, _, err := New(Options{DatabaseURL: "postgres://silo@db/silo"}).dump(ctx, refused, tools, "snapshot", nil, prefix+tgt.name(DumpName))
			if !errors.Is(err, errUploadRefused) {
				t.Fatalf("dump = %v, want %v", err, errUploadRefused)
			}
		})
		// stopped ends the context with cause while the dump waits for more
		// output, and returns the context and the dump's error.
		stopped := func(t *testing.T, cause error) (context.Context, error) {
			t.Helper()
			ctx, cancel := context.WithCancelCause(t.Context())
			defer cancel(nil)
			tools, reading := waiting(t)
			go func() {
				if err := waitForRestore(ctx, reading); err != nil {
					cancel(err)
					return
				}
				cancel(cause)
			}()
			return ctx, dump(t, ctx, tools)
		}
		t.Run(name+" server stops", func(t *testing.T) {
			if ctx, err := stopped(t, nil); !ctxerr.Abandoned(ctx, err) {
				t.Fatalf("dump = %v, want only the cancellation", err)
			}
		})
		t.Run(name+" lock lost", func(t *testing.T) {
			if _, err := stopped(t, errLockLost); !errors.Is(err, errLockLost) {
				t.Fatalf("dump = %v, want %v", err, errLockLost)
			}
		})
	}
}

// An S3 listing can omit LastModified on one object in an otherwise old folder.
type missingObjectTime struct{ Destination }

func (missingObjectTime) ListPage(_ context.Context, prefix, _ string, _ int) ([]blobstore.ObjectInfo, string, error) {
	old := time.Date(2026, 10, 1, 4, 0, 0, 0, time.UTC)
	folder := prefix + FolderName(old, KindNightly) + "/"
	return []blobstore.ObjectInfo{
		{Key: folder + BlobsName},
		{Key: folder + DumpName, ModTime: old},
	}, "", nil
}

func TestSweepKeepsFolderWithUnknownObjectAge(t *testing.T) {
	folders, err := New(Options{}).folders(t.Context(), target{Destination: missingObjectTime{}}, "server")
	if err != nil {
		t.Fatal(err)
	}
	if swept := planSweep(folders, time.Date(2026, 10, 3, 4, 0, 0, 0, time.UTC)); len(swept) != 0 {
		t.Fatalf("sweeping folders with no modification time on one object: %v", swept)
	}
}

// cappedListing answers every listing as one that reached its cap.
type cappedListing struct{ Destination }

func (cappedListing) ListPage(context.Context, string, string, int) ([]blobstore.ObjectInfo, string, error) {
	return nil, "", ErrTooManyObjects
}

// TestRotationActsOnlyOnACompleteListing: a listing that reaches its cap
// (or fails) skips rotation that run with a warning.
func TestRotationActsOnlyOnACompleteListing(t *testing.T) {
	srv := s3test.New(t, testBucket)
	key := testArchiveKey(t, "server-a")
	dest := NewS3Destination(s3TestConfig(srv))
	svc := New(Options{Destination: dest, ArchiveKey: key, KeyCheck: key.Check, ManifestKey: seedManifestKey(t, "server-a"),
		ActiveRestore: func(context.Context) (*RestoreRequest, error) { return nil, nil }})
	_, _, warnings := svc.rotate(t.Context(), nil, target{Destination: cappedListing{dest}, key: key}, "server", nil, false)
	if len(warnings) == 0 {
		t.Fatalf("rotation on a capped listing = warnings %v", warnings)
	}
}

// TestDefaultDestinationOnAPrivateBucketIsEncrypted: the default
// destination is the operational store, which is the private bucket when one
// is configured. Backups there are encrypted like the dedicated bucket's:
// they need the confirmed key (the before-upgrade backup skips without it),
// and uploads take the adaptive part size. A local
// filesystem default stays plaintext and needs no confirmation.
func TestDefaultDestinationOnAPrivateBucketIsEncrypted(t *testing.T) {
	ctx := t.Context()
	srv := s3test.New(t, testBucket)
	key := testArchiveKey(t, "server-a")
	settings := &mapSettings{values: map[string]string{}}
	private := NewStoreDestination(blobstore.NewS3(s3TestConfig(srv).Client()))
	serverID := func(context.Context) (string, error) { return "server", nil }
	svc := New(Options{Settings: settings, SettingsWriter: settings, Destination: private, ArchiveKey: key, ServerID: serverID})

	if !private.Encrypted() || !svc.Configured() {
		t.Fatalf("private bucket: encrypted %v, configured %v", private.Encrypted(), svc.Configured())
	}
	if _, err := svc.preflight(ctx); !errors.Is(err, ErrKeyNotConfirmed) {
		t.Fatalf("preflight before confirming = %v, want ErrKeyNotConfirmed", err)
	}
	if reason, warn, err := svc.skipBeforeUpgrade(ctx, false); err != nil || !warn || reason == "" {
		t.Fatalf("before-upgrade skip = %q, %v, %v", reason, warn, err)
	}
	if err := svc.AcknowledgeKey(ctx, key.Check); err != nil {
		t.Fatal(err)
	}
	tgt, err := svc.preflight(ctx)
	if err != nil || tgt.key != key {
		t.Fatalf("preflight after confirming = %+v, %v", tgt, err)
	}

	// The parts are sized from the previous backup on a copy; the shared
	// default destination keeps its own.
	const partSize = 16 << 20
	sized, err := prepareTarget(ctx, tgt, []folder{{id: "a", at: time.Now(), verified: true, manifest: &Manifest{Objects: []ObjectEntry{{Size: 9_000 * partSize / 2}}}}})
	if err != nil {
		t.Fatal(err)
	}
	if got := sized.Destination.(StoreDestination).PartSize; got != partSize {
		t.Fatalf("part size = %d, want %d", got, partSize)
	}
	if svc.opts.Destination.(StoreDestination).PartSize != 0 {
		t.Fatal("sizing the parts changed the shared default destination")
	}
	objectKey := RootPrefix + "server/x/" + sized.name(DumpName)
	if _, err := sized.put(ctx, objectKey, bytes.NewReader(make([]byte, partSize+1<<20))); err != nil {
		t.Fatal(err)
	}
	if _, largest := srv.Parts(); largest != partSize {
		t.Fatalf("largest part = %d, want %d", largest, partSize)
	}
	if data, _ := srv.Object(testBucket, "silo/"+objectKey); !strings.HasSuffix(objectKey, EncryptedSuffix) || !isAgeHeader(data) {
		t.Fatalf("%s is stored unencrypted", objectKey)
	}

	// Without the archive key the bucket is refused, never written in
	// plaintext.
	noKey := New(Options{Settings: settings, Destination: private, ServerID: serverID})
	if _, err := noKey.target(ctx); !errors.Is(err, ErrNoArchiveKey) || noKey.Configured() {
		t.Fatalf("target without a key = %v, configured %v", err, noKey.Configured())
	}

	store, err := blobstore.NewFilesystem(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	local := New(Options{Settings: &mapSettings{values: map[string]string{}}, Destination: NewStoreDestination(blobstore.WithMutationFence(store)), ArchiveKey: key, ServerID: serverID})
	if tgt, err := local.preflight(ctx); err != nil || tgt.key != nil {
		t.Fatalf("local default: target %+v, %v; want plaintext without confirmation", tgt, err)
	}
}

// TestEncryptedBackupReadsWithThisServersKeyOnly: this server previews,
// lists, and downloads its own encrypted backup decrypted, never a
// substituted object; a backup taken with another key is listed as such and
// refused before anything is read.
func TestEncryptedBackupReadsWithThisServersKeyOnly(t *testing.T) {
	srv := s3test.New(t, testBucket)
	key := testArchiveKey(t, "server-a")
	settings := s3Settings(srv, key.Check)
	serverID := "server"
	svc := New(Options{Settings: settings, ArchiveKey: key, KeyCheck: key.Check, ManifestKey: seedManifestKey(t, "server-a"),
		ServerID: func(context.Context) (string, error) { return serverID, nil }})
	ctx := t.Context()
	mine := putEncryptedBackup(t, srv, "server-a", serverID, "20261031T040000Z-manual", []byte("restore set bytes"))
	other := putEncryptedBackup(t, srv, "server-b", serverID, "20261030T040000Z-manual", []byte("other"))

	listing, err := svc.List(ctx)
	if err != nil || len(listing.Backups) != 2 {
		t.Fatalf("listing = %+v, %v", listing.Backups, err)
	}
	for _, b := range listing.Backups {
		if !b.Encrypted || b.KeyMatches != (b.ID == mine.ID) {
			t.Fatalf("summary %s: encrypted %v, key matches %v", b.ID, b.Encrypted, b.KeyMatches)
		}
	}

	body, size, err := svc.OpenObject(ctx, mine.ID, RestoreSetName)
	if err != nil || size != int64(len("restore set bytes")) {
		t.Fatalf("open the restore set = %d, %v", size, err)
	}
	plain, _ := io.ReadAll(body)
	_ = body.Close()
	if string(plain) != "restore set bytes" {
		t.Fatalf("decrypted restore set = %q", plain)
	}
	// An object replaced under the same key decrypts fine, but its stored
	// bytes are not the manifest's: nothing of it is released.
	setKey := "silo/" + objectKey(serverID, mine.ID, RestoreSetName+EncryptedSuffix)
	original, _ := srv.Object(testBucket, setKey)
	srv.Put(testBucket, setKey, encryptBytes(t, key, []byte("substituted restore set")))
	if body, _, err := svc.OpenObject(ctx, mine.ID, RestoreSetName); !errors.Is(err, ErrStoredMismatch) || body != nil {
		t.Fatalf("open a substituted restore set = %v, want ErrStoredMismatch and no body", err)
	}
	srv.Put(testBucket, setKey, original)
	links, err := svc.DownloadLinks(ctx, mine.ID, ScopeRestoreSet, time.Minute)
	if err != nil || len(links) != 1 || links[0].Name != RestoreSetName || links[0].URL != "" {
		t.Fatalf("restore set links = %+v, %v; want one unsigned link this server streams", links, err)
	}
	located, err := svc.locate(ctx, restoreSource{backupID: mine.ID})
	if err != nil {
		t.Fatal(err)
	}
	digest := located.digest
	if entry, _ := mine.object(RestoreSetName); digest != entry.SHA256 {
		t.Fatalf("restore set digest %s, want the stored one %s", digest, entry.SHA256)
	}
	r, err := located.open(ctx)
	if err != nil {
		t.Fatal(err)
	}
	_, _ = io.ReadAll(r)
	if stored, err := r.storedEntry(RestoreSetName); err != nil || stored.SHA256 != digest {
		t.Fatalf("read digest = %+v, %v", stored, err)
	}

	var wrong *WrongKeyError
	if _, err := svc.locate(ctx, restoreSource{backupID: other.ID}); !errors.As(err, &wrong) || wrong.Backup != other.KeyCheck {
		t.Fatalf("preview of another key's backup = %v, want WrongKeyError", err)
	}
	if _, _, err := svc.OpenObject(ctx, other.ID, RestoreSetName); !errors.Is(err, ErrWrongKey) {
		t.Fatalf("download of another key's restore set = %v", err)
	}
}

// TestS3ConnectionTestKeepsTheStoredSecretAtItsEndpoint: a test that leaves
// the secret key empty uses the stored one only for the stored endpoint and
// access key, so it cannot send the secret elsewhere.
func TestS3ConnectionTestKeepsTheStoredSecretAtItsEndpoint(t *testing.T) {
	stored := S3Config{Endpoint: "https://s3.example.com", AccessKey: "a", SecretKey: "secret"}
	for _, c := range []struct {
		cfg  S3Config
		same bool
	}{
		{S3Config{Endpoint: "https://s3.example.com/", AccessKey: "a"}, true},
		{S3Config{Endpoint: "https://attacker.example", AccessKey: "a"}, false},
		{S3Config{Endpoint: "https://s3.example.com", AccessKey: "b"}, false},
	} {
		if got := sameS3Account(stored, c.cfg); got != c.same {
			t.Errorf("sameS3Account(%+v) = %v", c.cfg, got)
		}
	}
}
