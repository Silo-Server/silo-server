package backup

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"io"
	"os"
	"path/filepath"
	"strconv"
	"testing"

	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/Silo-Server/silo-server/internal/artworkkey"
	"github.com/Silo-Server/silo-server/internal/blobstore"
	"github.com/Silo-Server/silo-server/internal/catalog"
)

// versionedPosters is two libraries whose posters are versioned keys. The first
// is named by the SHA-256 of its bytes, as an upload names it. The second is
// named by the SHA-256 of other bytes, as an archive built by hand could name
// it.
type versionedPosters struct {
	named, mismatched libraryWithPoster
}

type libraryWithPoster struct {
	id   int
	data []byte
}

func digestHex(data []byte) string {
	sum := sha256.Sum256(data)
	return hex.EncodeToString(sum[:])
}

func seedVersionedPosters(t *testing.T, pool *pgxpool.Pool, store blobstore.Store) versionedPosters {
	t.Helper()
	ctx := t.Context()
	suffix := randomHex(t, 4)
	folders := catalog.NewFolderRepository(pool)
	seed := func(name string, nameBytes []byte) libraryWithPoster {
		t.Helper()
		dir := filepath.Join(t.TempDir(), name+"-"+suffix)
		if err := os.MkdirAll(dir, 0o755); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() {
			_, _ = pool.Exec(context.Background(), `DELETE FROM media_folders WHERE id IN (SELECT media_folder_id FROM media_folder_paths WHERE path = $1)`, dir)
		})
		folder, err := folders.Create(ctx, catalog.CreateFolderInput{Paths: []string{dir}, Type: "movies", Name: "Poster " + name + " " + suffix})
		if err != nil {
			t.Fatal(err)
		}
		data := testImage(t, "versioned library poster "+name+" "+suffix)
		if nameBytes == nil {
			nameBytes = data
		}
		key := artworkkey.LibraryPosterKey(folder.ID, digestHex(nameBytes), ".jpg")
		if err := store.Put(ctx, key, data); err != nil {
			t.Fatal(err)
		}
		if _, err := pool.Exec(ctx, `UPDATE media_folders SET poster_path = $2 WHERE id = $1`, folder.ID, key); err != nil {
			t.Fatal(err)
		}
		return libraryWithPoster{id: folder.ID, data: data}
	}
	return versionedPosters{
		named:      seed("named", nil),
		mismatched: seed("mismatched", testImage(t, "other bytes "+suffix)),
	}
}

// checkVersionedPostersRestored loses both libraries and restores them. Each
// poster comes back under the new library's directory, named by the SHA-256
// of the bytes the restore wrote, never by the sum the archive's file name
// carried.
func (f *selectiveFixture) checkVersionedPostersRestored(t *testing.T, backupID, digest string, posters versionedPosters) {
	t.Helper()
	ctx := t.Context()
	libraries := []libraryWithPoster{posters.named, posters.mismatched}
	ids := make([]int, 0, len(libraries))
	selected := make([]string, 0, len(libraries))
	for _, l := range libraries {
		ids = append(ids, l.id)
		selected = append(selected, strconv.Itoa(l.id))
	}
	if _, err := f.pool.Exec(ctx, `DELETE FROM media_folders WHERE id = ANY($1)`, ids); err != nil {
		t.Fatal(err)
	}
	report, err := f.restore(t, backupID, digest, map[string][]string{SectionLibraries: selected}, &testFence{pool: f.pool})
	if err != nil {
		t.Fatalf("restoring the libraries with versioned posters: %v", err)
	}
	for name, l := range map[string]libraryWithPoster{"named by its bytes": posters.named, "named by other bytes": posters.mismatched} {
		newID := report.LibraryMap[strconv.Itoa(l.id)]
		if newID == 0 {
			t.Errorf("%s: library %d was not restored (%+v)", name, l.id, report.Items)
			continue
		}
		want := artworkkey.LibraryPosterKey(newID, digestHex(l.data), ".jpg")
		var got string
		if err := f.pool.QueryRow(ctx, `SELECT poster_path FROM media_folders WHERE id = $1`, newID).Scan(&got); err != nil {
			t.Errorf("%s: %v", name, err)
			continue
		}
		if got != want {
			t.Errorf("%s: restored poster path = %q, want %q", name, got, want)
		}
		body, _, err := f.store.Get(ctx, want)
		if err != nil {
			t.Errorf("%s: the object at %s: %v", name, want, err)
			continue
		}
		written, _ := io.ReadAll(body)
		_ = body.Close()
		if !bytes.Equal(written, l.data) {
			t.Errorf("%s: the object at %s holds other bytes than the backup's", name, want)
		}
	}
}
