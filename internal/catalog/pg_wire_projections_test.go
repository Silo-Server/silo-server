package catalog

import (
	"context"
	"errors"
	"fmt"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/Silo-Server/silo-server/internal/models"
)

type stubPGXRow struct {
	values []any
	err    error
}

func (r stubPGXRow) Scan(dest ...any) error {
	if r.err != nil {
		return r.err
	}
	if len(dest) != len(r.values) {
		return fmt.Errorf("scan dest count = %d, want %d", len(dest), len(r.values))
	}
	for i, val := range r.values {
		dstVal := reflect.ValueOf(dest[i])
		if dstVal.Kind() != reflect.Pointer {
			return fmt.Errorf("dest[%d] is not a pointer: %T", i, dest[i])
		}
		if val == nil {
			dstVal.Elem().SetZero()
			continue
		}
		dstVal.Elem().Set(reflect.ValueOf(val))
	}
	return nil
}

func TestPreviewCursorIDsSQLMatchesCursorSQLPredicates(t *testing.T) {
	afterTitle := &QueryCursor{
		Keys: []QueryCursorValue{
			{Kind: cursorKindText, Value: new("dune")},
			{Kind: cursorKindText, Value: new("movie-1")},
		},
	}
	afterRelevance := &QueryCursor{
		Keys: []QueryCursorValue{
			{Kind: cursorKindNumber, Value: new("42")},
			{Kind: cursorKindText, Value: new("movie-42")},
		},
	}

	cases := []struct {
		name     string
		executor *QueryExecutor
		def      QueryDefinition
		access   AccessFilter
		after    *QueryCursor
	}{
		{
			name: "meilisearch relevance ranking window",
			executor: &QueryExecutor{
				SourceWhere: "mi.content_id IN (SELECT unnest($1::text[]))",
				SourceArgs:  []any{[]string{"m1", "m2", "m3"}},
				SourceOrder: []queryCursorTerm{
					{expression: "array_position($1::text[],mi.content_id)", kind: cursorKindNumber, nullsLast: true},
					{expression: cursorContentIDExpression, kind: cursorKindText, nullsLast: true},
				},
			},
			def:    QueryDefinition{Sort: QuerySort{Field: querySortTitle, Order: querySortAsc}},
			access: AccessFilter{AllowedLibraryIDs: []int{1, 2}},
			after:  afterRelevance,
		},
		{
			name: "grouped by literary work",
			executor: &QueryExecutor{
				GroupByWork: true,
				SourceWhere: "mi.content_id IN (SELECT unnest($1::text[]))",
				SourceArgs:  []any{[]string{"b1", "b2"}},
			},
			def:    QueryDefinition{Sort: QuerySort{Field: querySortTitle, Order: querySortAsc}},
			access: AccessFilter{AllowedLibraryIDs: []int{3}},
			after:  afterTitle,
		},
		{
			name:     "multi-type scope with typeWheres",
			executor: &QueryExecutor{Scope: "video"},
			def:      QueryDefinition{MediaScope: "video", Sort: QuerySort{Field: querySortTitle, Order: querySortAsc}},
			access:   AccessFilter{AllowedLibraryIDs: []int{1}},
			after:    afterTitle,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			plan, err := tc.executor.buildPreviewPagePlan(tc.def, tc.access, 200, 0)
			if err != nil {
				t.Fatalf("buildPreviewPagePlan: %v", err)
			}
			fullSQL, fullArgs, err := plan.cursorSQL(tc.after)
			if err != nil {
				t.Fatalf("cursorSQL: %v", err)
			}
			idsSQL, idsArgs, err := plan.cursorIDsSQL(tc.after)
			if err != nil {
				t.Fatalf("cursorIDsSQL: %v", err)
			}
			if !reflect.DeepEqual(idsArgs, fullArgs) {
				t.Fatalf("args mismatch:\nids:  %#v\nfull: %#v", idsArgs, fullArgs)
			}

			withPrefix := plan.withClause()
			if !strings.HasPrefix(idsSQL, withPrefix) || !strings.HasPrefix(fullSQL, withPrefix) {
				t.Fatalf("missing expected CTE prefix")
			}
			outerIDs := strings.TrimPrefix(idsSQL, withPrefix)
			outerFull := strings.TrimPrefix(fullSQL, withPrefix)

			// Outer SELECT in cursorIDsSQL has no correlated FROM subqueries, so
			// its first " FROM " marks the exact start of FROM/WHERE/ORDER/LIMIT.
			idsFromIdx := strings.Index(outerIDs, " FROM ")
			if idsFromIdx < 0 {
				t.Fatalf("missing FROM clause in cursorIDsSQL: %s", outerIDs)
			}
			outerSelect := outerIDs[:idsFromIdx]
			idsTail := outerIDs[idsFromIdx:]
			if !strings.HasSuffix(outerFull, idsTail) {
				t.Fatalf("FROM/WHERE/ORDER/LIMIT tail diverged:\nids tail: %s\nfull sql: %s", idsTail, outerFull)
			}
			if !strings.HasPrefix(outerSelect, "SELECT mi.content_id, ") {
				t.Fatalf("unexpected outer SELECT: %s", outerSelect)
			}
			for _, forbidden := range []string{"mi.overview", "mi.tagline", "mi.genres", "mi.studios", "mi.poster_thumbhash", "literary_work_items"} {
				if strings.Contains(outerSelect, forbidden) {
					t.Errorf("cursorIDsSQL outer SELECT unexpectedly contains %q: %s", forbidden, outerSelect)
				}
			}
		})
	}
}

func TestFilterAccessibleSearchIDsSQLMatchesHydratePredicates(t *testing.T) {
	filter := AccessFilter{
		AllowedLibraryIDs:  []int{10, 20},
		DisabledLibraryIDs: []int{99},
		ExcludedMediaTypes: []string{"audiobook"},
	}
	ids := []string{"movie-1", "episode-2"}

	fullSQL, fullArgs := buildSearchItemsByIDsWithAccessSQL(ids, filter, qualifiedItemColumns("hydrated_mi"), qualifiedItemColumns("mi"))
	narrowSQL, narrowArgs := buildSearchItemsByIDsWithAccessSQL(ids, filter, "hydrated_mi.content_id", "mi.content_id")

	if !reflect.DeepEqual(narrowArgs, fullArgs) {
		t.Fatalf("args mismatch:\nnarrow: %#v\nfull:   %#v", narrowArgs, fullArgs)
	}
	if !strings.Contains(narrowSQL, "SELECT hydrated_mi.content_id\n\t\tFROM media_items hydrated_mi") {
		t.Fatalf("missing narrow media_items projection: %s", narrowSQL)
	}
	if !strings.Contains(narrowSQL, "UNION ALL\n\t\tSELECT mi.content_id\n\t\tFROM ") {
		t.Fatalf("missing narrow episode projection: %s", narrowSQL)
	}
	for _, forbidden := range []string{"hydrated_mi.overview", "hydrated_mi.genres", "hydrated_mi.studios", "hydrated_mi.poster_thumbhash"} {
		if strings.Contains(narrowSQL, forbidden) {
			t.Errorf("narrow search ID query unexpectedly selects %q", forbidden)
		}
	}
	// Verify every WHERE clause matches verbatim by comparing slices after FROM.
	fullParts := strings.Split(fullSQL, "UNION ALL")
	narrowParts := strings.Split(narrowSQL, "UNION ALL")
	if len(fullParts) != 2 || len(narrowParts) != 2 {
		t.Fatalf("expected 2 UNION ALL branches")
	}
	for i := range 2 {
		_, fTail, fOK := strings.Cut(fullParts[i], "FROM ")
		_, nTail, nOK := strings.Cut(narrowParts[i], "FROM ")
		if !fOK || !nOK || nTail != fTail {
			t.Fatalf("branch %d FROM/WHERE mismatch:\nnarrow: %s\nfull:   %s", i, nTail, fTail)
		}
	}
}

func TestArtworkLookupProjectionsAndScan(t *testing.T) {
	if len(itemArtworkColumnNames) != 12 {
		t.Fatalf("itemArtworkColumnNames len = %d, want 12", len(itemArtworkColumnNames))
	}
	if len(itemArtworkColumnNames) >= len(itemColumnNames) {
		t.Fatalf("expected narrow artwork projection (< %d cols), got %d", len(itemColumnNames), len(itemArtworkColumnNames))
	}
	for _, forbidden := range []string{"overview", "tagline", "genres", "studios", "networks", "countries", "keywords", "thumbhash"} {
		if strings.Contains(itemArtworkColumns, forbidden) {
			t.Errorf("itemArtworkColumns unexpectedly selects %q: %s", forbidden, itemArtworkColumns)
		}
	}

	item, err := scanItemArtwork(stubPGXRow{values: []any{
		"movie-1", "movie", "en",
		"local/movie-1/aa/poster/original.r1.webp", "file:///media/poster.jpg",
		"local/movie-1/bb/backdrop/original.r1.webp", "local/movie-1/cc/logo/original.r1.webp",
		"local/movie-1/dd/banner/original.r1.webp", "local/movie-1/ee/thumb/original.r1.webp",
		"local/movie-1/ff/clearart/original.r1.webp", "local/movie-1/gg/disc/original.r1.webp",
		[]int{fieldPosterLocked},
	}})
	if err != nil {
		t.Fatalf("scanItemArtwork: %v", err)
	}
	base := LocalizedSlotBase{Item: item}
	if got := base.BasePath(ImageSlot{Owner: SlotSelf, Field: SlotPoster}); got != item.PosterPath {
		t.Fatalf("poster slot = %q, want %q", got, item.PosterPath)
	}
	if got := base.BasePath(ImageSlot{Owner: SlotSelf, Field: SlotDisc}); got != item.DiscPath {
		t.Fatalf("disc slot = %q, want %q", got, item.DiscPath)
	}
	if !libraryPoster(item) {
		t.Fatal("expected libraryPoster(item) = true for local sidecar poster_source_path")
	}
	if _, err := scanItemArtwork(stubPGXRow{err: pgx.ErrNoRows}); !errors.Is(err, ErrItemNotFound) {
		t.Fatalf("scanItemArtwork ErrNoRows = %v, want ErrItemNotFound", err)
	}

	ep, err := scanEpisodeArtwork(stubPGXRow{values: []any{"ep-1", "series-1", "local/ep-1/still.webp"}})
	if err != nil || ep.ContentID != "ep-1" || ep.SeriesID != "series-1" || ep.StillPath != "local/ep-1/still.webp" {
		t.Fatalf("scanEpisodeArtwork = %+v, %v", ep, err)
	}
	if _, err := scanEpisodeArtwork(stubPGXRow{err: pgx.ErrNoRows}); !errors.Is(err, ErrEpisodeNotFound) {
		t.Fatalf("scanEpisodeArtwork ErrNoRows = %v, want ErrEpisodeNotFound", err)
	}

	season, err := scanSeasonArtwork(stubPGXRow{values: []any{"season-1", "series-1", "ja", "local/s1/poster.webp", "local/s1/backdrop.webp", []int{fieldBackdropLocked}}})
	if err != nil || season.SeriesID != "series-1" || season.DefaultMetadataLanguage != "ja" || season.PosterPath != "local/s1/poster.webp" || season.BackdropPath != "local/s1/backdrop.webp" {
		t.Fatalf("scanSeasonArtwork = %+v, %v", season, err)
	}
	if _, err := scanSeasonArtwork(stubPGXRow{err: pgx.ErrNoRows}); !errors.Is(err, ErrSeasonNotFound) {
		t.Fatalf("scanSeasonArtwork ErrNoRows = %v, want ErrSeasonNotFound", err)
	}

	extra, err := scanExtraArtwork(stubPGXRow{values: []any{"extra-1", "movie-1", "local/extra-1/still.webp"}})
	if err != nil || extra.ParentID != "movie-1" || extra.StillPath != "local/extra-1/still.webp" {
		t.Fatalf("scanExtraArtwork = %+v, %v", extra, err)
	}
	if _, err := scanExtraArtwork(stubPGXRow{err: pgx.ErrNoRows}); !errors.Is(err, ErrExtraNotFound) {
		t.Fatalf("scanExtraArtwork ErrNoRows = %v, want ErrExtraNotFound", err)
	}
}

type recordingDetailFileFetcher struct {
	fullCalls   int
	detailCalls int
	perItem     int
	lastProj    DetailFileProjection
	files       map[string][]*models.MediaFile
}

func (f *recordingDetailFileFetcher) GetByContentID(_ context.Context, contentID string) ([]*models.MediaFile, error) {
	f.perItem++
	return f.files[contentID], nil
}

func (f *recordingDetailFileFetcher) GetByEpisodeID(_ context.Context, _ string) ([]*models.MediaFile, error) {
	return nil, nil
}

func (f *recordingDetailFileFetcher) ListByContentIDs(_ context.Context, contentIDs []string) (map[string][]*models.MediaFile, error) {
	f.fullCalls++
	out := make(map[string][]*models.MediaFile, len(contentIDs))
	for _, id := range contentIDs {
		out[id] = f.files[id]
	}
	return out, nil
}

func (f *recordingDetailFileFetcher) ListDetailFilesByContentIDs(_ context.Context, contentIDs []string, proj DetailFileProjection) (map[string][]*models.MediaFile, error) {
	f.detailCalls++
	f.lastProj = proj
	out := make(map[string][]*models.MediaFile, len(contentIDs))
	for _, id := range contentIDs {
		out[id] = f.files[id]
	}
	return out, nil
}

func TestBatchDetailOptionsSkipFilesSideTablesAndProjections(t *testing.T) {
	ctx := t.Context()
	now := time.Now().UTC()
	introStart, introEnd := 10.0, 90.0
	fetcher := &recordingDetailFileFetcher{
		files: map[string][]*models.MediaFile{
			"movie-1": {{
				ID: 7, ContentID: "movie-1", MediaFolderID: 1, FilePath: "/media/movie.mkv",
				Container: "mkv", CodecVideo: "hevc", CodecAudio: "aac", Duration: 5400,
				CreatedAt:  now,
				IntroStart: &introStart, IntroEnd: &introEnd,
				Chapters: []models.MediaChapter{{Index: 0, Title: "Opening", StartSeconds: 0, EndSeconds: 300}},
			}},
		},
	}

	// Non-nil zero-pool repos would panic if queried, proving skipped side
	// tables issue zero SQL statements.
	svc := &DetailService{
		fileFetcher:      fetcher,
		videoRepo:        &VideoRepository{},
		ratingSourceRepo: &RatingSourceRepository{},
		extraRepo:        &ExtraRepository{},
	}

	// 1. SkipFiles avoids both ListDetailFilesByContentIDs and ListByContentIDs.
	files, haveBatch, err := svc.loadBatchDetailFiles(ctx, []string{"movie-1"}, ItemDetailBatchOptions{SkipFiles: true})
	if err != nil || !haveBatch || files != nil {
		t.Fatalf("loadBatchDetailFiles(SkipFiles) = %v, %v, %v", files, haveBatch, err)
	}
	if fetcher.detailCalls != 0 || fetcher.fullCalls != 0 || fetcher.perItem != 0 {
		t.Fatalf("SkipFiles still called fetcher: detail=%d full=%d perItem=%d", fetcher.detailCalls, fetcher.fullCalls, fetcher.perItem)
	}

	// 2. Narrow projection forwards SkipChapters / SkipMarkers / SkipMarkerThumbnails.
	opts := ItemDetailBatchOptions{
		SkipChapters:         true,
		SkipMarkers:          true,
		SkipPlaybackPreviews: true,
		SkipVideos:           true,
		SkipRatingSources:    true,
		SkipExtras:           true,
		SkipAudioPreferences: true,
	}
	files, haveBatch, err = svc.loadBatchDetailFiles(ctx, []string{"movie-1"}, opts)
	if err != nil || !haveBatch || len(files["movie-1"]) != 1 {
		t.Fatalf("loadBatchDetailFiles(narrow) = %d, %v, %v", len(files["movie-1"]), haveBatch, err)
	}
	if fetcher.detailCalls != 1 || fetcher.fullCalls != 0 {
		t.Fatalf("expected 1 detail batch call and 0 full calls, got detail=%d full=%d", fetcher.detailCalls, fetcher.fullCalls)
	}
	wantProj := DetailFileProjection{SkipChapters: true, SkipMarkers: true, SkipMarkerThumbnails: true}
	if fetcher.lastProj != wantProj {
		t.Fatalf("projection = %+v, want %+v", fetcher.lastProj, wantProj)
	}

	// 3. Skipped side tables mark have* = true and touch none of the nil-pool repos.
	movie := &models.MediaItem{ContentID: "movie-1", Type: "movie", Title: "Movie"}
	tables, err := svc.prefetchItemSideTables(ctx, []*models.MediaItem{movie}, opts)
	if err != nil {
		t.Fatalf("prefetchItemSideTables: %v", err)
	}
	if !tables.haveVideos || !tables.haveRatingSources || !tables.haveExtras {
		t.Fatalf("skipped side tables not marked prefetched: %+v", tables)
	}

	// 4. buildMediaItemDetail honors skipFiles, skipChapters, skipMarkers, and skipAudioPreferences.
	pf := &itemDetailPrefetch{
		haveLocalization:     true,
		localizedItem:        movie,
		haveCredits:          true,
		haveFiles:            true,
		files:                files["movie-1"],
		skipChapters:         true,
		skipMarkers:          true,
		skipMarkerPreviews:   true,
		skipAudioPreferences: true,
		skipSubtitleDefaults: true,
	}
	tables.apply(pf, movie)
	detail, err := svc.buildMediaItemDetail(ctx, movie, movie.ContentID, AccessFilter{}, pf)
	if err != nil {
		t.Fatalf("buildMediaItemDetail(narrow): %v", err)
	}
	if len(detail.Versions) != 1 || len(detail.Versions[0].Chapters) != 0 || detail.Intro != nil || detail.Versions[0].Intro != nil || detail.Versions[0].EffectiveAudioTrackIndex != nil {
		t.Fatalf("expected chapters/markers/audio-pref omitted: %+v", detail.Versions)
	}

	pfSkipFiles := &itemDetailPrefetch{
		haveLocalization: true,
		localizedItem:    movie,
		haveCredits:      true,
		skipFiles:        true,
	}
	tables.apply(pfSkipFiles, movie)
	detailNoFiles, err := svc.buildMediaItemDetail(ctx, movie, movie.ContentID, AccessFilter{}, pfSkipFiles)
	if err != nil {
		t.Fatalf("buildMediaItemDetail(skipFiles): %v", err)
	}
	if len(detailNoFiles.Versions) != 0 || fetcher.perItem != 0 {
		t.Fatalf("skipFiles built %d versions or fell back perItem=%d", len(detailNoFiles.Versions), fetcher.perItem)
	}
}

func TestLoadCatalogSearchVectorsUsesHalfvec(t *testing.T) {
	if !strings.Contains(loadCatalogSearchVectorsSQL, "embedding::halfvec ") ||
		strings.Contains(loadCatalogSearchVectorsSQL, "halfvec(3072)") {
		t.Fatalf("loadCatalogSearchVectorsSQL should cast embedding to untyped halfvec: %s", loadCatalogSearchVectorsSQL)
	}
}
