package scanner

import (
	"context"
	"fmt"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/Silo-Server/silo-server/internal/models"
	"github.com/Silo-Server/silo-server/internal/naming"
)

// variantContractMovie is a movies folder with one matched movie, for the
// variant finalization contracts.
type variantContractMovie struct {
	pool     *pgxpool.Pool
	folderID int
	movieID  string
	root     string
	suffix   int64
}

func seedVariantContractMovie(t *testing.T, name string) variantContractMovie {
	t.Helper()
	ctx := context.Background()
	pool := newScannerTestPool(t)

	suffix := time.Now().UnixNano()
	fx := variantContractMovie{
		pool:    pool,
		movieID: fmt.Sprintf("variant-finalize-%s-%d", name, suffix),
		root:    fmt.Sprintf("/variant-finalize-%s-%d", name, suffix),
		suffix:  suffix,
	}
	if err := pool.QueryRow(ctx, `INSERT INTO media_folders (type, name, enabled) VALUES ('movies', $1, true) RETURNING id`, fx.movieID).Scan(&fx.folderID); err != nil {
		t.Fatalf("seed folder: %v", err)
	}
	t.Cleanup(func() {
		_, _ = pool.Exec(context.Background(), `DELETE FROM media_folders WHERE id = $1`, fx.folderID)
		_, _ = pool.Exec(context.Background(), `DELETE FROM media_items WHERE content_id = $1`, fx.movieID)
	})
	if _, err := pool.Exec(ctx, `
		INSERT INTO media_items (content_id, type, title, status, genres)
		VALUES ($1, 'movie', 'Variant Contract', 'matched', '{}'::text[])`, fx.movieID); err != nil {
		t.Fatalf("seed movie: %v", err)
	}
	return fx
}

func (fx variantContractMovie) finalize(t *testing.T, scope string) {
	t.Helper()
	folder := &models.MediaFolder{ID: fx.folderID, Type: "movies", Paths: []string{fx.root}}
	scan := &Scanner{fileRepo: NewFileRepository(fx.pool)}
	if err := scan.FinalizeVariantsByPathPrefix(context.Background(), folder, scope); err != nil {
		t.Fatalf("finalize %s: %v", scope, err)
	}
}

// Variant finalization writes the edition, presentation and multi-episode
// columns and nothing else. A file the backlog suppressed while it was
// unmatched keeps match_suppressed_at after the matcher links it, and that
// suppression, the file's probe and chapter data and a missing sibling's
// missing_since all survive a finalization that rewrites its edition.
func TestFinalizeVariantsKeepsMatchSuppressionDB(t *testing.T) {
	fx := seedVariantContractMovie(t, "columns")
	ctx := context.Background()
	pool, folderID, movieID, root, suffix := fx.pool, fx.folderID, fx.movieID, fx.root, fx.suffix

	// The cut's file has an id past the int4 range and no stored edition yet.
	cutID := int(3_000_000_000 + suffix%100_000_000)
	cutPath := root + "/Columns (2010)/Columns.2010.Directors.Cut.1080p.mkv"
	if _, err := pool.Exec(ctx, `
		INSERT INTO media_files (id, media_folder_id, file_path, file_size, file_hash, video_tracks, chapters, updated_at)
		VALUES ($1, $2, $3, 1024, 'hash-cut',
			'[{"codec": "hevc", "width": 3840}]'::jsonb, '[{"start": 0, "title": "Opening"}]'::jsonb,
			NOW() - interval '1 day')`, cutID, folderID, cutPath); err != nil {
		t.Fatalf("seed cut: %v", err)
	}
	// A missing file of the same movie with a stale edition stays as it is.
	var missingID int
	if err := pool.QueryRow(ctx, `
		INSERT INTO media_files (content_id, media_folder_id, file_path, file_size, edition_key, edition_source, missing_since, updated_at)
		VALUES ($1, $2, $3, 1024, 'stale', 'heuristic_file', NOW(), NOW() - interval '1 day')
		RETURNING id`, movieID, folderID, root+"/Columns (2010)/Columns.2010.Old.mkv").Scan(&missingID); err != nil {
		t.Fatalf("seed missing file: %v", err)
	}

	repo := NewFileRepository(pool)
	if suppressed, err := repo.SuppressUnmatchedMatchBacklogByFolder(ctx, folderID, RawMatchBacklogGeneric); err != nil || suppressed != 1 {
		t.Fatalf("suppress unmatched backlog = %d, %v; want 1", suppressed, err)
	}
	if err := repo.UpdateContentID(ctx, cutID, cutPath, movieID); err != nil {
		t.Fatalf("link cut: %v", err)
	}

	type fileRow struct {
		editionKey, chapters, videoTracks, fileHash string
		suppressed, missing                         bool
		updatedAt                                   time.Time
	}
	load := func(id int) fileRow {
		t.Helper()
		var row fileRow
		if err := pool.QueryRow(ctx, `
			SELECT COALESCE(edition_key, ''), COALESCE(chapters::text, ''), COALESCE(video_tracks::text, ''), COALESCE(file_hash, ''),
				match_suppressed_at IS NOT NULL, missing_since IS NOT NULL, updated_at
			FROM media_files WHERE id = $1`, id).Scan(
			&row.editionKey, &row.chapters, &row.videoTracks, &row.fileHash,
			&row.suppressed, &row.missing, &row.updatedAt,
		); err != nil {
			t.Fatalf("load file %d: %v", id, err)
		}
		return row
	}
	cutBefore, missingBefore := load(cutID), load(missingID)
	if !cutBefore.suppressed {
		t.Fatalf("fixture: linking the cut cleared match_suppressed_at")
	}

	fx.finalize(t, root+"/Columns (2010)")

	cut := load(cutID)
	wantEdition := naming.ParseVariantHints(cutPath, "movies", root).EditionKey
	if wantEdition == "" {
		t.Fatalf("fixture: %s parses no edition", cutPath)
	}
	if cut.editionKey != wantEdition {
		t.Fatalf("cut edition = %q, want %q", cut.editionKey, wantEdition)
	}
	if !cut.updatedAt.After(cutBefore.updatedAt) {
		t.Fatalf("cut updated_at not bumped")
	}
	if !cut.suppressed {
		t.Fatalf("finalize cleared match_suppressed_at on the cut")
	}
	if cut.chapters != cutBefore.chapters || cut.videoTracks != cutBefore.videoTracks || cut.fileHash != cutBefore.fileHash {
		t.Fatalf("finalize rewrote the cut's probe columns: before %+v after %+v", cutBefore, cut)
	}
	if got := load(missingID); got != missingBefore {
		t.Fatalf("missing file changed: before %+v after %+v", missingBefore, got)
	}
}

// A scope is finalized a page at a time. Every page is visited, and a
// multipart group whose parts land on different pages still gets its full
// total. The second movie's files all sort after the first's, so they are
// settled only if the pages after the first movie's discs are read; its two
// discs straddle a page boundary at page size 2.
func TestFinalizeVariantsPagesTheScopeDB(t *testing.T) {
	for _, pageSize := range []int{1, 2, 3} {
		t.Run(fmt.Sprintf("page size %d", pageSize), func(t *testing.T) {
			fx := seedVariantContractMovie(t, fmt.Sprintf("paged-%d", pageSize))
			previous := variantFinalizePageSize
			variantFinalizePageSize = pageSize
			t.Cleanup(func() { variantFinalizePageSize = previous })

			ctx := context.Background()
			laterID := fx.movieID + "-later"
			t.Cleanup(func() {
				_, _ = fx.pool.Exec(context.Background(), `DELETE FROM media_items WHERE content_id = $1`, laterID)
			})
			if _, err := fx.pool.Exec(ctx, `
				INSERT INTO media_items (content_id, type, title, status, genres)
				VALUES ($1, 'movie', 'Later', 'matched', '{}'::text[])`, laterID); err != nil {
				t.Fatalf("seed second movie: %v", err)
			}

			// In path order: the first movie's plain file, its three discs
			// and a plain file stored with a stale edition, then the second
			// movie's two discs and its stale plain file.
			files := []struct {
				path, owner string
				total       int
				stale       bool
			}{
				{"Discs (2010)/Discs.2010.1080p.mkv", fx.movieID, 0, false},
				{"Discs (2010)/Discs.2010.CD1.mkv", fx.movieID, 3, false},
				{"Discs (2010)/Discs.2010.CD2.mkv", fx.movieID, 3, false},
				{"Discs (2010)/Discs.2010.CD3.mkv", fx.movieID, 3, false},
				{"Discs (2010)/Discs.2010.mkv", fx.movieID, 0, true},
				{"Later (2011)/Later.2011.CD1.mkv", laterID, 2, false},
				{"Later (2011)/Later.2011.CD2.mkv", laterID, 2, false},
				{"Later (2011)/Later.2011.mkv", laterID, 0, true},
			}
			ids := make([]int, len(files))
			for i, file := range files {
				if err := fx.pool.QueryRow(ctx, `
					INSERT INTO media_files (content_id, media_folder_id, file_path, file_size)
					VALUES ($1, $2, $3, 1024) RETURNING id`, file.owner, fx.folderID, fx.root+"/"+file.path).Scan(&ids[i]); err != nil {
					t.Fatalf("seed %s: %v", file.path, err)
				}
				if file.stale {
					if _, err := fx.pool.Exec(ctx, `
						UPDATE media_files SET edition_key = 'stale', edition_source = 'heuristic_file'
						WHERE id = $1`, ids[i]); err != nil {
						t.Fatalf("seed stale edition: %v", err)
					}
				}
			}
			check := func(t *testing.T, i int) {
				t.Helper()
				var editionKey string
				var total int
				if err := fx.pool.QueryRow(ctx, `
					SELECT COALESCE(edition_key, ''), COALESCE(presentation_part_total, 0)
					FROM media_files WHERE id = $1`, ids[i]).Scan(&editionKey, &total); err != nil {
					t.Fatalf("load %s: %v", files[i].path, err)
				}
				if total != files[i].total || editionKey != "" {
					t.Fatalf("%s: part total = %d, edition = %q, want total %d and no edition", files[i].path, total, editionKey, files[i].total)
				}
			}

			// A scope that is one file takes the same paged path.
			fx.finalize(t, fx.root+"/"+files[3].path)
			check(t, 3)

			fx.finalize(t, fx.root)
			for i := range files {
				check(t, i)
			}
		})
	}
}
