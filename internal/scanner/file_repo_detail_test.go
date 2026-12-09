package scanner

import (
	"fmt"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/Silo-Server/silo-server/internal/catalog"
	"github.com/Silo-Server/silo-server/internal/models"
)

type stubFilePGXRow struct {
	values []any
}

func (r stubFilePGXRow) Scan(dest ...any) error {
	if len(dest) != len(r.values) {
		return fmt.Errorf("scan dest count = %d, want %d", len(dest), len(r.values))
	}
	for i, val := range r.values {
		dstVal := reflect.ValueOf(dest[i])
		if val == nil {
			dstVal.Elem().SetZero()
			continue
		}
		dstVal.Elem().Set(reflect.ValueOf(val))
	}
	return nil
}

func selectListColumns(query string) []string {
	afterSelect := strings.TrimPrefix(query, "SELECT ")
	selectPart, _, _ := strings.Cut(afterSelect, " FROM ")
	raw := strings.Split(selectPart, ",")
	cols := make([]string, 0, len(raw))
	for _, c := range raw {
		if trimmed := strings.TrimSpace(c); trimmed != "" {
			cols = append(cols, trimmed)
		}
	}
	return cols
}

func sampleDetailFileRowValues(now time.Time, proj catalog.DetailFileProjection, probedChapters bool) []any {
	strPtr := func(s string) *string { return &s }
	intPtr := func(v int) *int { return &v }
	f64Ptr := func(v float64) *float64 { return &v }
	boolPtr := func(v bool) *bool { return &v }

	videoTracksJSON := []byte(`[{"index":0,"codec":"hevc","width":3840,"height":2160,"color_range":"tv"}]`)
	audioTracksJSON := []byte(`[{"index":1,"codec":"eac3","channels":6,"language":"eng"}]`)
	subtitleTracksJSON := []byte(`[{"index":2,"codec":"subrip","language":"eng"}]`)
	chaptersJSON := []byte(`[{"index":0,"title":"Intro","start_seconds":0,"end_seconds":120}]`)

	vals := []any{
		42, strPtr("movie-1"), (*string)(nil), (*string)(nil),
		1, strPtr("movie"),
		"/media/movie.mkv", int64(12_000_000_000), &now, strPtr("hash"),
		strPtr("hevc"), strPtr("eac3"), strPtr("2160p"), intPtr(6), boolPtr(true), strPtr("mkv"),
		intPtr(7200), f64Ptr(7200.5), intPtr(15_000_000),
		videoTracksJSON, audioTracksJSON, subtitleTracksJSON, ([]byte)(nil),
		strPtr("Director's Cut"), strPtr("directors_cut"),
		(*string)(nil), (*string)(nil), (*int)(nil), (*int)(nil),
		(*int)(nil), (*int)(nil),
		strPtr("ffprobe"), &now, (*time.Time)(nil), now,
	}
	if proj.SkipChapters {
		vals = append(vals, probedChapters)
	} else if probedChapters {
		vals = append(vals, chaptersJSON)
	} else {
		vals = append(vals, ([]byte)(nil))
	}
	if !proj.SkipMarkers {
		vals = append(vals,
			(*int)(nil), (*int)(nil),
			f64Ptr(10), f64Ptr(90), (*float64)(nil), (*float64)(nil),
			(*float64)(nil), (*float64)(nil), (*float64)(nil), (*float64)(nil),
			[]models.MarkerSegment{{Kind: models.MarkerSegmentIntro, StartSeconds: 10, EndSeconds: 90}},
			strPtr("chapters"), f64Ptr(0.95),
			strPtr("chapters"), strPtr("ffprobe"), f64Ptr(0.95), strPtr("title"),
			(*string)(nil), (*string)(nil), (*float64)(nil), (*string)(nil),
			(*string)(nil), (*string)(nil), (*float64)(nil), (*string)(nil),
			(*string)(nil), (*string)(nil), (*float64)(nil), (*string)(nil),
		)
		if !proj.SkipMarkerThumbnails {
			vals = append(vals, []models.MarkerThumbnail{{
				Kind:         "intro",
				MediaChapter: models.MediaChapter{ThumbnailPath: "thumb.webp"},
			}})
		}
	}
	return vals
}

func TestDetailFilesByContentIDsProjectionAndScan(t *testing.T) {
	fullCols := selectListColumns("SELECT " + fileColumns + " FROM media_files")
	if len(fullCols) != 91 {
		t.Fatalf("baseline fileColumns count = %d, want 91", len(fullCols))
	}

	now := time.Now().UTC().Truncate(time.Second)
	for _, skipChapters := range []bool{false, true} {
		for _, skipMarkers := range []bool{false, true} {
			for _, skipThumbs := range []bool{false, true} {
				proj := catalog.DetailFileProjection{
					SkipChapters:         skipChapters,
					SkipMarkers:          skipMarkers,
					SkipMarkerThumbnails: skipThumbs,
				}
				query := detailFilesByContentIDsSQL(proj)
				cols := selectListColumns(query)

				var f models.MediaFile
				var s mediaFileRowScan
				var hasChapters bool
				dests := s.detailDests(&f, proj, &hasChapters)
				if len(cols) != len(dests) {
					t.Fatalf("proj %+v: SELECT columns (%d) != scan dests (%d)", proj, len(cols), len(dests))
				}

				for _, forbidden := range []string{"identity_json", "audio_details", "canonical_root_path", "observed_root_path", "multiple_pps", "chapter_thumbnail_last_error"} {
					if strings.Contains(query, forbidden) {
						t.Errorf("proj %+v unexpectedly selects %q", proj, forbidden)
					}
				}
				if skipChapters && strings.Contains(query, ", chapters,") {
					t.Errorf("proj %+v still selects full chapters JSONB", proj)
				}
				if skipMarkers && (strings.Contains(query, "marker_segments") || strings.Contains(query, "marker_thumbnails")) {
					t.Errorf("proj %+v still selects marker blobs", proj)
				}
				if skipThumbs && strings.Contains(query, "marker_thumbnails") {
					t.Errorf("proj %+v still selects marker_thumbnails", proj)
				}

				for _, probedChapters := range []bool{true, false} {
					scanned, err := scanDetailMediaFileRow(stubFilePGXRow{values: sampleDetailFileRowValues(now, proj, probedChapters)}, proj)
					if err != nil {
						t.Fatalf("proj %+v probed=%v scan failed: %v", proj, probedChapters, err)
					}
					if got := NeedsCriticalProbeRepair(scanned); got != !probedChapters {
						t.Fatalf("proj %+v probed=%v: NeedsCriticalProbeRepair = %v, want %v", proj, probedChapters, got, !probedChapters)
					}
					if skipChapters && probedChapters && len(scanned.Chapters) != 0 {
						t.Fatalf("skipChapters returned %d chapters, want empty non-nil slice", len(scanned.Chapters))
					}
					if !skipChapters && probedChapters && len(scanned.Chapters) != 1 {
						t.Fatalf("full chapters returned %d chapters, want 1", len(scanned.Chapters))
					}
				}
			}
		}
	}
}
