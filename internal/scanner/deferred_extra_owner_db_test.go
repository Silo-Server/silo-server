package scanner

import (
	"context"
	"fmt"
	"path/filepath"
	"testing"

	"github.com/Silo-Server/silo-server/internal/models"
)

// Versions share a trailer while an unlinked late version keeps its owner
// unknown. The version that matches first must not fail its job while
// another version's pending job carries the path. When both have matched,
// exactly one of them keeps retrying, and no job whose file is gone counts.
func TestSharedExtraWaitsForPendingVersionDB(t *testing.T) {
	pool := newScannerTestPool(t)
	ctx := t.Context()
	l := newBatchedScanLibrary(t, pool, "movies", []string{
		"Film (2026)/Film (2026) - 1080p.mkv",
		"Film (2026)/Film (2026) - 2160p.mkv",
		"Film (2026)/Trailers/Teaser.mkv",
	}, 1)
	if _, err := pool.Exec(ctx, `INSERT INTO media_folder_paths (media_folder_id, path) VALUES ($1, $2)`, l.folder.ID, l.root); err != nil {
		t.Fatal(err)
	}
	movie := fmt.Sprintf("movie-shared-extra-%d", l.folder.ID)
	t.Cleanup(func() {
		cleanup := context.WithoutCancel(ctx)
		_, _ = pool.Exec(cleanup, `DELETE FROM movie_match_queue WHERE media_folder_id = $1`, l.folder.ID)
		_, _ = pool.Exec(cleanup, `DELETE FROM media_items WHERE content_id = $1`, movie)
	})
	if _, err := pool.Exec(ctx, `INSERT INTO media_items (content_id, type, title, status, genres)
		VALUES ($1, 'movie', 'Film', 'matched', '{}'::text[])`, movie); err != nil {
		t.Fatal(err)
	}
	matched := filepath.Join(l.root, "Film (2026)/Film (2026) - 1080p.mkv")
	pending := filepath.Join(l.root, "Film (2026)/Film (2026) - 2160p.mkv")
	late := filepath.Join(l.root, "Film (2026)/Film (2026) - 720p.mkv")
	for _, file := range []models.MediaFile{
		{MediaFolderID: l.folder.ID, FilePath: matched, ContentID: movie, FileSize: 1},
		{MediaFolderID: l.folder.ID, FilePath: pending, FileSize: 1},
		{MediaFolderID: l.folder.ID, FilePath: late, FileSize: 1},
	} {
		if _, err := l.scanner.fileRepo.Upsert(ctx, file); err != nil {
			t.Fatal(err)
		}
	}
	// The late version still waits for its match.
	if _, err := pool.Exec(ctx, `INSERT INTO movie_match_queue (media_file_id, media_folder_id)
		SELECT id, media_folder_id FROM media_files WHERE file_path = $1`, late); err != nil {
		t.Fatal(err)
	}

	path := filepath.Join(l.root, "Film (2026)/Trailers/Teaser.mkv")
	batch := models.MovieExtraBatch{FolderID: l.folder.ID, Paths: []string{path}, LeaseToken: "first"}
	if err := pool.QueryRow(ctx, `INSERT INTO movie_match_queue (media_file_id, media_folder_id, lease_token, deferred_extra_paths)
		SELECT id, media_folder_id, $2, $3 FROM media_files WHERE file_path = $1
		RETURNING media_file_id`, matched, batch.LeaseToken, batch.Paths).Scan(&batch.FileID); err != nil {
		t.Fatal(err)
	}
	other := models.MovieExtraBatch{FolderID: l.folder.ID, Paths: batch.Paths, LeaseToken: "second"}
	if err := pool.QueryRow(ctx, `INSERT INTO movie_match_queue (media_file_id, media_folder_id, lease_token)
		SELECT id, media_folder_id, $2 FROM media_files WHERE file_path = $1
		RETURNING media_file_id`, pending, other.LeaseToken).Scan(&other.FileID); err != nil {
		t.Fatal(err)
	}
	if other.FileID < batch.FileID {
		t.Fatal("the fixture needs the first version to have the lower file ID")
	}

	if _, err := l.scanner.AttachMovieExtras(ctx, batch); err == nil {
		t.Fatal("unresolved trailer that no other job carries did not request a retry")
	}
	if _, err := pool.Exec(ctx, `UPDATE movie_match_queue q SET deferred_extra_paths = $2
		FROM media_files mf WHERE mf.id = q.media_file_id AND mf.file_path = $1`, pending, batch.Paths); err != nil {
		t.Fatal(err)
	}
	if _, err := l.scanner.AttachMovieExtras(ctx, batch); err != nil {
		t.Fatalf("attachment failed although the pending version carries the trailer: %v", err)
	}
	// Both versions have matched and finish at the same time.
	if _, err := pool.Exec(ctx, `UPDATE media_files SET content_id = $2 WHERE file_path = $1`, pending, movie); err != nil {
		t.Fatal(err)
	}
	if _, err := l.scanner.AttachMovieExtras(ctx, batch); err != nil {
		t.Fatalf("the lower file ID did not leave the trailer to its matched sibling: %v", err)
	}
	if _, err := l.scanner.AttachMovieExtras(ctx, other); err == nil {
		t.Fatal("both matched versions left the trailer to each other")
	}
	if _, err := pool.Exec(ctx, `UPDATE media_files SET missing_since = now() WHERE file_path = $1`, pending); err != nil {
		t.Fatal(err)
	}
	if _, err := l.scanner.AttachMovieExtras(ctx, batch); err == nil {
		t.Fatal("a pending job whose file is gone was trusted to attach the trailer")
	}
	var attached bool
	if err := pool.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM media_files WHERE file_path = $1 AND extra_id IS NOT NULL)`, path).Scan(&attached); err != nil {
		t.Fatal(err)
	}
	if attached {
		t.Fatal("trailer attached before the other version matched")
	}
}

// A movie library queues each movie file as it writes it, so an unlinked file
// without a match job is one the matcher has finished with. A mixed library
// queues movie files only when the walk ends, so there an unlinked movie still
// counts as a possible owner of a folder extra.
func TestUnqueuedMovieOwnsFolderExtraOnlyInMixedLibraryDB(t *testing.T) {
	pool := newScannerTestPool(t)
	for _, kind := range []string{"movies", "mixed"} {
		t.Run(kind, func(t *testing.T) {
			ctx := t.Context()
			l := newBatchedScanLibrary(t, pool, kind, nil, 1)
			movie := fmt.Sprintf("movie-unqueued-owner-%d", l.folder.ID)
			t.Cleanup(func() {
				_, _ = pool.Exec(context.WithoutCancel(ctx), `DELETE FROM media_items WHERE content_id = $1`, movie)
			})
			if _, err := pool.Exec(ctx, `INSERT INTO media_items (content_id, type, title, status, genres)
				VALUES ($1, 'movie', 'A', 'matched', '{}'::text[])`, movie); err != nil {
				t.Fatal(err)
			}
			dir := filepath.Join(l.root, "Collection")
			for _, file := range []models.MediaFile{
				{MediaFolderID: l.folder.ID, FilePath: filepath.Join(dir, "A (2020).mkv"), ContentID: movie, FileSize: 1},
				{MediaFolderID: l.folder.ID, FilePath: filepath.Join(dir, "B (2021).mkv"), FileSize: 1},
			} {
				if _, err := l.scanner.fileRepo.Upsert(ctx, file); err != nil {
					t.Fatal(err)
				}
			}
			parent, err := findExtraParentForDir(ctx, pool, l.folder.ID, dir, filepath.Join(dir, "Trailers", "Teaser.mkv"), nil)
			want := extraParent{}
			if kind == "movies" {
				want.id = movie
			}
			if err != nil || parent != want {
				t.Fatalf("owner = %+v, %v; want %+v", parent, err, want)
			}
		})
	}
}
