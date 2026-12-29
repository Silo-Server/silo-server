package scanner

import (
	"context"
	"encoding/json"
	"fmt"
	"reflect"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/Silo-Server/silo-server/internal/catalog"
	"github.com/Silo-Server/silo-server/internal/models"
)

// fullFileRead hides ListDetailFilesByContentIDs, so a detail service built
// on it reads every media_files column through ListByContentIDs.
type fullFileRead struct{ repo *FileRepository }

func (f fullFileRead) GetByContentID(ctx context.Context, id string) ([]*models.MediaFile, error) {
	return f.repo.GetByContentID(ctx, id)
}

func (f fullFileRead) GetByEpisodeID(ctx context.Context, id string) ([]*models.MediaFile, error) {
	return f.repo.GetByEpisodeID(ctx, id)
}

func (f fullFileRead) ListByContentIDs(ctx context.Context, ids []string) (map[string][]*models.MediaFile, error) {
	return f.repo.ListByContentIDs(ctx, ids)
}

// TestDetailFilesMatchFullReadDB keeps the narrowed media_files read behind
// batched item details (ListDetailFilesByContentIDs) in step with the full row
// read. Under each projection the item details match the ones built from the
// full read, and a file whose chapters were never probed, stored as SQL NULL
// or as a JSONB null, still needs a probe repair.
func TestDetailFilesMatchFullReadDB(t *testing.T) {
	pool := newScannerTestPool(t)
	ctx := t.Context()
	ids, wantRepair, unreadable := seedDetailFileMovies(t, pool)
	repo := NewFileRepository(pool)
	fullFiles, err := repo.ListByContentIDs(ctx, ids)
	if err != nil {
		t.Fatalf("full file read: %v", err)
	}
	// A saved marker thumbnail shows only under its segment's identity, which
	// hashes the stored file (file_hash included), so it is written once the
	// file exists.
	for _, id := range ids {
		file := fullFiles[id][0]
		intro := models.EffectiveMarkerSegments(file)[0]
		thumbnails, err := json.Marshal([]models.MarkerThumbnail{{
			Kind: intro.Kind, Identity: models.MarkerThumbnailIdentity(file, intro),
			MediaChapter: models.MediaChapter{ThumbnailPath: "https://img.example.test/intro.webp"},
		}})
		if err != nil {
			t.Fatal(err)
		}
		if _, err := pool.Exec(ctx, `UPDATE media_files SET marker_thumbnails = $1 WHERE id = $2`, thumbnails, file.ID); err != nil {
			t.Fatalf("seed marker thumbnail: %v", err)
		}
	}
	detailService := func(fetcher catalog.FileVersionFetcher) *catalog.DetailService {
		return catalog.NewDetailService(catalog.NewItemRepository(pool), catalog.NewEpisodeRepository(pool), catalog.NewSeasonRepository(pool), nil, fetcher)
	}
	full, narrow := detailService(fullFileRead{repo}), detailService(repo)
	for _, tc := range []struct {
		name string
		opts catalog.ItemDetailBatchOptions
		proj catalog.DetailFileProjection
	}{
		{"every column", catalog.ItemDetailBatchOptions{}, catalog.DetailFileProjection{}},
		{"without marker previews", catalog.ItemDetailBatchOptions{SkipPlaybackPreviews: true}, catalog.DetailFileProjection{SkipMarkerThumbnails: true}},
		{"without chapters or markers",
			catalog.ItemDetailBatchOptions{SkipChapters: true, SkipMarkers: true, SkipPlaybackPreviews: true},
			catalog.DetailFileProjection{SkipChapters: true, SkipMarkers: true, SkipMarkerThumbnails: true}},
	} {
		want, err := full.GetItemDetailsByIDsWithOptions(ctx, ids, catalog.AccessFilter{}, tc.opts)
		if err != nil {
			t.Fatalf("%s: details from the full read: %v", tc.name, err)
		}
		got, err := narrow.GetItemDetailsByIDsWithOptions(ctx, ids, catalog.AccessFilter{}, tc.opts)
		if err != nil {
			t.Fatalf("%s: details from the narrowed read: %v", tc.name, err)
		}
		narrowFiles, err := repo.ListDetailFilesByContentIDs(ctx, ids, tc.proj)
		if err != nil {
			t.Fatalf("%s: narrowed file read: %v", tc.name, err)
		}
		for _, id := range ids {
			if want[id] == nil || len(want[id].Versions) != 1 {
				t.Fatalf("%s: %s has no single-version detail in the full read", tc.name, id)
			}
			if !tc.opts.SkipPlaybackPreviews && len(want[id].Versions[0].MarkerPreviews) == 0 {
				t.Fatalf("%s: %s shows no marker preview, so the fixture cannot catch a lost marker_thumbnails or file_hash column", tc.name, id)
			}
			if want[id].Versions[0].Unreadable != (id == unreadable) {
				t.Fatalf("%s: %s unreadable = %v in the full read, so the fixture cannot catch a lost probe_failed_at column", tc.name, id, want[id].Versions[0].Unreadable)
			}
			if !reflect.DeepEqual(got[id], want[id]) {
				gotJSON, _ := json.Marshal(got[id])
				wantJSON, _ := json.Marshal(want[id])
				t.Errorf("%s: %s detail differs from the full read\n got: %s\nwant: %s", tc.name, id, gotJSON, wantJSON)
			}
			if repair := NeedsCriticalProbeRepair(fullFiles[id][0]); repair != wantRepair[id] {
				t.Fatalf("%s: full read of %s needs probe repair = %v, want %v", tc.name, id, repair, wantRepair[id])
			}
			if repair := NeedsCriticalProbeRepair(narrowFiles[id][0]); repair != wantRepair[id] {
				t.Errorf("%s: narrowed read of %s needs probe repair = %v, want %v", tc.name, id, repair, wantRepair[id])
			}
		}
	}
}

// seedDetailFileMovies stores four probed movies of one hashed file each whose
// chapters are present, empty, SQL NULL, and JSONB null, plus one whose file
// ffprobe rejected. It returns their ids, whether each file needs a probe
// repair, and the id of the movie with the rejected file.
func seedDetailFileMovies(t *testing.T, pool *pgxpool.Pool) ([]string, map[string]bool, string) {
	t.Helper()
	ctx := t.Context()
	prefix := fmt.Sprintf("detail-files-%d", time.Now().UnixNano())
	var folder int
	if err := pool.QueryRow(ctx, `INSERT INTO media_folders (type, name, enabled) VALUES ('movie', $1, true) RETURNING id`, prefix).Scan(&folder); err != nil {
		t.Fatalf("seed folder: %v", err)
	}
	t.Cleanup(func() {
		_, _ = pool.Exec(context.Background(), `DELETE FROM media_files WHERE content_id LIKE $1`, prefix+"%")
		_, _ = pool.Exec(context.Background(), `DELETE FROM media_items WHERE content_id LIKE $1`, prefix+"%")
		_, _ = pool.Exec(context.Background(), `DELETE FROM media_folders WHERE id = $1`, folder)
	})

	const probedChapters = `[{"index":0,"title":"Opening","start_seconds":0,"end_seconds":300,"source":"embedded"},
		{"index":1,"title":"Finale","start_seconds":300,"end_seconds":7200,"source":"embedded"}]`
	files := []struct {
		name, chapters string
		wantRepair     bool
	}{
		{"chapters", probedChapters, false},
		{"empty-chapters", `[]`, false},
		{"sql-null-chapters", "", true},
		{"json-null-chapters", `null`, true},
		{"probe-rejected", "", true},
	}
	unreadable := prefix + "-probe-rejected"
	ids := make([]string, 0, len(files))
	wantRepair := map[string]bool{}
	for i, f := range files {
		id := prefix + "-" + f.name
		ids = append(ids, id)
		wantRepair[id] = f.wantRepair
		var chapters *string
		if f.chapters != "" {
			chapters = &f.chapters
		}
		if _, err := pool.Exec(ctx, `INSERT INTO media_items (content_id, type, title, year) VALUES ($1, 'movie', $1, 2010)`, id); err != nil {
			t.Fatalf("seed item: %v", err)
		}
		if _, err := pool.Exec(ctx, `INSERT INTO media_item_libraries (content_id, media_folder_id) VALUES ($1, $2)`, id, folder); err != nil {
			t.Fatalf("seed membership: %v", err)
		}
		if _, err := pool.Exec(ctx, `INSERT INTO media_files (content_id, media_folder_id, file_path, file_size, file_hash, base_type,
			codec_video, codec_audio, resolution, audio_channels, hdr, container, duration, precise_duration, bitrate,
			video_tracks, audio_tracks, subtitle_tracks, external_subtitles, chapters,
			edition_raw, edition_key, marker_segments,
			intro_start, intro_end, credits_start, credits_end, markers_source, probe_source, probe_updated_at)
			VALUES ($1, $2, $3, 60000000000, $5, 'movie', 'hevc', 'eac3', '2160p', 6, true, 'matroska', 7200, 7200.5, 66000000,
			'[{"codec":"hevc","width":3840,"height":2160,"color_range":"tv","color_transfer":"smpte2084","bit_depth":10}]',
			'[{"index":1,"codec":"eac3","channels":6,"language":"eng"}]',
			'[{"index":2,"codec":"subrip","language":"eng","title":"English"}]', '[]', $4::jsonb,
			'Director''s Cut', 'directors-cut',
			'[{"kind":"intro","start_seconds":30.5,"end_seconds":95.25},{"kind":"credits","start_seconds":6000,"end_seconds":6100},{"kind":"credits","start_seconds":6900,"end_seconds":7200}]',
			30.5, 95.25, 6900, 7200, 'chromaprint', 'local', now())`,
			id, folder, fmt.Sprintf("/media/movies/%s/movie-%d.mkv", prefix, i), chapters, fmt.Sprintf("%016x", i+1)); err != nil {
			t.Fatalf("seed file: %v", err)
		}
	}
	// ffprobe rejected this file and no earlier probe described its streams,
	// so its version shows as Unreadable.
	if _, err := pool.Exec(ctx, `UPDATE media_files SET codec_video = NULL, codec_audio = NULL, video_tracks = '[]',
		audio_tracks = '[]', probe_source = NULL, probe_updated_at = NULL, probe_failed_at = now() WHERE content_id = $1`, unreadable); err != nil {
		t.Fatalf("seed rejected probe: %v", err)
	}
	return ids, wantRepair, unreadable
}
