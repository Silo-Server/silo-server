package markers

import (
	"context"
	"errors"
	"fmt"
	"os"
	"slices"
	"sync"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/Silo-Server/silo-server/internal/models"
)

type contributionStoreFixture struct {
	store    *ContributionStore
	pool     *pgxpool.Pool
	provider string
	folderID int
	suffix   int64
	fileIDs  [2]int
}

func newContributionStoreFixture(t *testing.T) contributionStoreFixture {
	t.Helper()
	dsn := os.Getenv("SILO_TEST_DATABASE_URL")
	if dsn == "" {
		t.Skip("SILO_TEST_DATABASE_URL is not set")
	}
	ctx := context.Background()
	pool, err := pgxpool.New(ctx, dsn)
	if err != nil {
		t.Fatalf("connect test database: %v", err)
	}
	t.Cleanup(pool.Close)

	var migrated bool
	if err := pool.QueryRow(ctx, `
		SELECT to_regclass('public.marker_contributions_provider_target_active_uidx') IS NOT NULL
		   AND EXISTS (
			SELECT 1 FROM information_schema.columns
			WHERE table_schema = 'public' AND table_name = 'marker_contributions'
			  AND column_name = 'target_key'
		)`).Scan(&migrated); err != nil {
		t.Fatalf("check contribution claim migration: %v", err)
	}
	if !migrated {
		t.Skip("marker contribution claim migration has not been applied")
	}

	suffix := time.Now().UnixNano()
	provider := fmt.Sprintf("claim-test-%d", suffix)
	var folderID int
	if err := pool.QueryRow(ctx, `
		INSERT INTO media_folders (type, name)
		VALUES ('shows', $1)
		RETURNING id`, provider).Scan(&folderID); err != nil {
		t.Fatalf("seed media folder: %v", err)
	}
	var fileIDs [2]int
	for i := range fileIDs {
		if err := pool.QueryRow(ctx, `
			INSERT INTO media_files (media_folder_id, file_path)
			VALUES ($1, $2)
			RETURNING id`, folderID, fmt.Sprintf("/claim-test/%d-%d.mkv", suffix, i)).Scan(&fileIDs[i]); err != nil {
			t.Fatalf("seed media file: %v", err)
		}
	}
	t.Cleanup(func() {
		_, _ = pool.Exec(ctx, `DELETE FROM marker_contributions WHERE provider = $1`, provider)
		_, _ = pool.Exec(ctx, `DELETE FROM media_files WHERE id = ANY($1)`, fileIDs[:])
		_, _ = pool.Exec(ctx, `DELETE FROM media_folders WHERE id = $1`, folderID)
	})

	return contributionStoreFixture{
		store:    NewContributionStore(pool),
		pool:     pool,
		provider: provider,
		folderID: folderID,
		suffix:   suffix,
		fileIDs:  fileIDs,
	}
}

func (f contributionStoreFixture) row(fileID int, hash string) ContributionRow {
	start, end, duration := int64(0), int64(60_000), int64(1_800_000)
	return ContributionRow{
		MediaFileID:      fileID,
		Provider:         f.provider,
		SegmentKind:      "intro",
		Source:           models.MarkerSourceScanner,
		SubmittedStartMs: &start,
		SubmittedEndMs:   &end,
		VideoDurationMs:  &duration,
		ContentHash:      hash,
		TargetKey:        "episode|tmdb:1|1|" + hash,
		Status:           contributionStatusClaim,
	}
}

// seedEpisodeFile seeds a series with TMDB 1396, IMDb and TVDB IDs, its
// episode season-episode, and a 30-minute file of it without markers.
func (f contributionStoreFixture) seedEpisodeFile(t *testing.T, name string, season, episode int) *models.MediaFile {
	t.Helper()
	ctx := context.Background()
	seriesID := fmt.Sprintf("claim-test-%s-%d", name, f.suffix)
	file := &models.MediaFile{EpisodeID: seriesID + "-e1", Duration: 1800}
	if _, err := f.pool.Exec(ctx, `
		INSERT INTO media_items (content_id, type, title, status, genres, tmdb_id, imdb_id, tvdb_id)
		VALUES ($1, 'series', $1, 'matched', '{}'::text[], '1396', 'tt0903747', '81189')`, seriesID); err != nil {
		t.Fatalf("seed series: %v", err)
	}
	if _, err := f.pool.Exec(ctx, `
		INSERT INTO episodes (content_id, series_id, season_number, episode_number, title)
		VALUES ($1, $2, $3, $4, 'Ep')`, file.EpisodeID, seriesID, season, episode); err != nil {
		t.Fatalf("seed episode: %v", err)
	}
	if err := f.pool.QueryRow(ctx, `
		INSERT INTO media_files (media_folder_id, file_path, episode_id, duration)
		VALUES ($1, $2, $3, 1800)
		RETURNING id`, f.folderID, fmt.Sprintf("/claim-test/%d-%s.mkv", f.suffix, name), file.EpisodeID).Scan(&file.ID); err != nil {
		t.Fatalf("seed file: %v", err)
	}
	t.Cleanup(func() {
		_, _ = f.pool.Exec(ctx, `DELETE FROM media_files WHERE id = $1`, file.ID)
		_, _ = f.pool.Exec(ctx, `DELETE FROM episodes WHERE series_id = $1`, seriesID)
		_, _ = f.pool.Exec(ctx, `DELETE FROM media_items WHERE content_id = $1`, seriesID)
	})
	return file
}

// exec runs a statement and fails the test if it errors.
func (f contributionStoreFixture) exec(t *testing.T, query string, args ...any) {
	t.Helper()
	if _, err := f.pool.Exec(context.Background(), query, args...); err != nil {
		t.Fatalf("%s: %v", query, err)
	}
}

// seedMovieFile seeds a movie with TMDB 1396, IMDb and TVDB IDs and a
// 30-minute file of it without markers.
func (f contributionStoreFixture) seedMovieFile(t *testing.T, name string) *models.MediaFile {
	t.Helper()
	ctx := context.Background()
	file := &models.MediaFile{ContentID: fmt.Sprintf("claim-test-%s-%d", name, f.suffix), Duration: 1800}
	if _, err := f.pool.Exec(ctx, `
		INSERT INTO media_items (content_id, type, title, status, genres, tmdb_id, imdb_id, tvdb_id)
		VALUES ($1, 'movie', $1, 'matched', '{}'::text[], '1396', 'tt0903747', '81189')`, file.ContentID); err != nil {
		t.Fatalf("seed movie: %v", err)
	}
	if err := f.pool.QueryRow(ctx, `
		INSERT INTO media_files (media_folder_id, file_path, content_id, duration)
		VALUES ($1, $2, $3, 1800)
		RETURNING id`, f.folderID, fmt.Sprintf("/claim-test/%d-%s.mkv", f.suffix, name), file.ContentID).Scan(&file.ID); err != nil {
		t.Fatalf("seed file: %v", err)
	}
	t.Cleanup(func() {
		_, _ = f.pool.Exec(ctx, `DELETE FROM media_files WHERE id = $1`, file.ID)
		_, _ = f.pool.Exec(ctx, `DELETE FROM media_items WHERE content_id = $1`, file.ContentID)
	})
	return file
}

func expireContributionClaim(t *testing.T, fixture contributionStoreFixture, id string) {
	t.Helper()
	if _, err := fixture.pool.Exec(context.Background(), `
		UPDATE marker_contributions
		SET updated_at = now() - interval '1 hour'
		WHERE id = $1`, id); err != nil {
		t.Fatalf("expire contribution claim: %v", err)
	}
}

func TestContributionStoreAllowsOnlyOneConcurrentStaleTakeover(t *testing.T) {
	fixture := newContributionStoreFixture(t)
	ctx := context.Background()
	row := fixture.row(fixture.fileIDs[0], "concurrent-stale")
	first, claimed, err := fixture.store.Claim(ctx, row, contributionClaimLease)
	if err != nil || !claimed {
		t.Fatalf("first Claim = (%+v, %v, %v), want claimed", first, claimed, err)
	}
	expireContributionClaim(t, fixture, first.ID)

	const workers = 12
	results := make(chan bool, workers)
	errs := make(chan error, workers)
	var ready sync.WaitGroup
	ready.Add(workers)
	start := make(chan struct{})
	for range workers {
		go func() {
			ready.Done()
			<-start
			_, claimed, err := fixture.store.Claim(ctx, row, contributionClaimLease)
			results <- claimed
			errs <- err
		}()
	}
	ready.Wait()
	close(start)

	claimedCount := 0
	for range workers {
		if err := <-errs; err != nil {
			t.Fatalf("concurrent Claim: %v", err)
		}
		if <-results {
			claimedCount++
		}
	}
	if claimedCount != 1 {
		t.Fatalf("concurrent stale claims won = %d, want 1", claimedCount)
	}
}

func TestContributionStoreBlocksSameTargetWithDifferentTimes(t *testing.T) {
	fixture := newContributionStoreFixture(t)
	ctx := context.Background()
	firstRow := fixture.row(fixture.fileIDs[0], "target-first-payload")
	firstRow.TargetKey = "episode|tmdb:77|2|5"
	first, claimed, err := fixture.store.Claim(ctx, firstRow, contributionClaimLease)
	if err != nil || !claimed {
		t.Fatalf("first Claim = (%+v, %v, %v), want claimed", first, claimed, err)
	}
	firstRow.ID, firstRow.ClaimToken, firstRow.Status = first.ID, first.Token, SubmissionStatusPending
	if err := fixture.store.Record(ctx, firstRow); err != nil {
		t.Fatalf("record pending: %v", err)
	}

	secondRow := fixture.row(fixture.fileIDs[1], "target-second-payload")
	secondRow.TargetKey = firstRow.TargetKey
	if _, claimed, err := fixture.store.Claim(ctx, secondRow, contributionClaimLease); err != nil || claimed {
		t.Fatalf("second payload for the same target = (claimed=%v, %v), want blocked", claimed, err)
	}

	otherTarget := fixture.row(fixture.fileIDs[1], "target-other-payload")
	otherTarget.TargetKey = "episode|tmdb:77|2|6"
	if _, claimed, err := fixture.store.Claim(ctx, otherTarget, contributionClaimLease); err != nil || !claimed {
		t.Fatalf("other target Claim = (claimed=%v, %v), want claimed", claimed, err)
	}
}

// Each provider is checked against its own minimum confidence, required
// external IDs, and claim target, so a file every provider declines is not a
// candidate even though none of them holds a claim on it.
func TestContributionStoreCandidatesApplyEachProvidersRules(t *testing.T) {
	fixture := newContributionStoreFixture(t)
	ctx := context.Background()
	prefix := fmt.Sprintf("claim-test-rules-%d", fixture.suffix)
	type seed struct {
		name, tmdb, tvdb string
		confidence       float64
	}
	seeds := []seed{
		{"tvdb-only", "", "81189", 0.98},
		{"both", "1396", "81190", 0.93},
		{"unmatched", "", "", 0.99},
	}
	fileIDs := make([]int, len(seeds))
	for i, sd := range seeds {
		seriesID := prefix + "-" + sd.name
		if _, err := fixture.pool.Exec(ctx, `
			INSERT INTO media_items (content_id, type, title, status, genres, tmdb_id, tvdb_id)
			VALUES ($1, 'series', 'Rules Series', 'matched', '{}'::text[], $2, $3)`,
			seriesID, sd.tmdb, sd.tvdb); err != nil {
			t.Fatalf("seed series: %v", err)
		}
		if _, err := fixture.pool.Exec(ctx, `
			INSERT INTO episodes (content_id, series_id, season_number, episode_number, title)
			VALUES ($1, $2, 1, 1, 'Ep')`, seriesID+"-e1", seriesID); err != nil {
			t.Fatalf("seed episode: %v", err)
		}
		if err := fixture.pool.QueryRow(ctx, `
			INSERT INTO media_files (media_folder_id, file_path, episode_id, intro_start, intro_end,
			                         intro_markers_source, intro_markers_confidence, intro_markers_algorithm)
			VALUES ($1, $2, $3, 0, 60, 'scanner', $4, 'chromaprint:v5')
			RETURNING id`, fixture.folderID, fmt.Sprintf("/claim-test/%d-rules-%d.mkv", fixture.suffix, i),
			seriesID+"-e1", sd.confidence).Scan(&fileIDs[i]); err != nil {
			t.Fatalf("seed candidate file: %v", err)
		}
	}
	t.Cleanup(func() {
		_, _ = fixture.pool.Exec(ctx, `DELETE FROM marker_contributions WHERE media_file_id = ANY($1)`, fileIDs)
		_, _ = fixture.pool.Exec(ctx, `DELETE FROM media_files WHERE id = ANY($1)`, fileIDs)
		_, _ = fixture.pool.Exec(ctx, `DELETE FROM episodes WHERE series_id LIKE $1`, prefix+"-%")
		_, _ = fixture.pool.Exec(ctx, `DELETE FROM media_items WHERE content_id LIKE $1`, prefix+"-%")
	})

	needsTMDB := AutoContributor{Provider: fixture.provider, MinConfidence: 0.9, RequiredExternalIDs: []string{ExternalIDKeyTMDB}}
	strictTVDB := AutoContributor{Provider: fixture.provider + "-tvdb", MinConfidence: 0.97, RequiredExternalIDs: []string{ExternalIDKeyTVDB}}
	t.Cleanup(func() {
		_, _ = fixture.pool.Exec(ctx, `DELETE FROM marker_contributions WHERE provider = $1`, strictTVDB.Provider)
	})
	candidates := func(providers ...AutoContributor) []int {
		t.Helper()
		page, err := fixture.store.CandidateLocalMarkerFiles(ctx, MarkerKindIntro, providers, nil, 10_000)
		if err != nil {
			t.Fatalf("CandidateLocalMarkerFiles: %v", err)
		}
		var got []int
		for _, c := range page {
			if slices.Contains(fileIDs, c.FileID) {
				got = append(got, c.FileID)
			}
		}
		return got
	}

	// The unmatched series has no ID any provider could key it by.
	if got, want := candidates(needsTMDB), []int{fileIDs[1]}; !slices.Equal(got, want) {
		t.Fatalf("candidates for the TMDB provider = %v, want %v (the TVDB-only series lacks a TMDB ID)", got, want)
	}
	if got, want := candidates(strictTVDB), []int{fileIDs[0]}; !slices.Equal(got, want) {
		t.Fatalf("candidates for the strict provider = %v, want %v (0.93 is below its minimum)", got, want)
	}
	if got, want := candidates(needsTMDB, strictTVDB), []int{fileIDs[0], fileIDs[1]}; !slices.Equal(got, want) {
		t.Fatalf("candidates for both providers = %v, want %v", got, want)
	}

	// Each provider claims the file it accepts, on the target keyed by its
	// required ID. Neither file is a candidate afterwards.
	claim := func(provider string, fileID int, targetKey string) {
		t.Helper()
		row := fixture.row(fileID, "rules-"+provider)
		row.Provider, row.TargetKey = provider, targetKey
		if _, ok, err := fixture.store.Claim(ctx, row, contributionClaimLease); err != nil || !ok {
			t.Fatalf("seed claim = (%v, %v)", ok, err)
		}
	}
	claim(needsTMDB.Provider, fileIDs[1], "episode|tmdb:1396|1|1|chromaprint:v5")
	claim(strictTVDB.Provider, fileIDs[0], "episode|tvdb:81189|1|1|chromaprint:v5")
	if got := candidates(needsTMDB, strictTVDB); len(got) != 0 {
		t.Fatalf("candidates after both claims = %v, want none", got)
	}

	// The strict provider keys by TVDB, so a TMDB ID added later leaves its
	// claim current; the TMDB provider can now take the file.
	if _, err := fixture.pool.Exec(ctx, `UPDATE media_items SET tmdb_id = '1399' WHERE content_id = $1`, prefix+"-tvdb-only"); err != nil {
		t.Fatalf("add tmdb id: %v", err)
	}
	if got, want := candidates(strictTVDB), []int(nil); !slices.Equal(got, want) {
		t.Fatalf("candidates for the strict provider after a TMDB ID was added = %v, want none", got)
	}
	if got, want := candidates(needsTMDB, strictTVDB), []int{fileIDs[0]}; !slices.Equal(got, want) {
		t.Fatalf("candidates after a TMDB ID was added = %v, want %v", got, want)
	}

	// A stale chapter and a copy with no record of its source are unsafe
	// even for a provider that accepts low confidence. A recap that ends
	// after the intro is not a leading recap.
	fixture.exec(t, `
		UPDATE media_files SET intro_start = 100, intro_end = 180,
			intro_markers_algorithm = 'chapter:silence:v2',
			chapters = '[{"title":" 02 - Recap ","start_seconds":10,"end_seconds":300},{"title":"Scene","start_seconds":90}]'
		WHERE id = $1`, fileIDs[0])
	fixture.exec(t, `UPDATE media_files SET intro_markers_algorithm = 'episode-version-copy:v1' WHERE id = $1`, fileIDs[1])
	if got := candidates(needsTMDB); len(got) != 0 {
		t.Fatalf("unverified chapter candidates = %v, want none", got)
	}
	fixture.exec(t, `UPDATE media_files SET chapters = '[{"title":"Recap","start_seconds":10,"end_seconds":120}]' WHERE id = $1`, fileIDs[0])
	if got, want := candidates(needsTMDB), []int{fileIDs[0]}; !slices.Equal(got, want) {
		t.Fatalf("chapter without preceding recap = %v, want %v", got, want)
	}
}

// A provider that supports amend is offered a file again when its marker's
// hash changes, here through a new detection version, even past a conflict.
// The unchanged marker stays claimed, and a provider without amend keeps its
// one submission. The candidate query must derive the hash and file target
// exactly as contributeSegment does.
func TestContributionStoreAmendResubmitsChangedMarkers(t *testing.T) {
	fixture := newContributionStoreFixture(t)
	ctx := context.Background()
	// 1.005 s is 1004.999… ms in floating point; both sides must truncate.
	file := fixture.seedEpisodeFile(t, "amend", 2, 4)
	file.IntroStart, file.IntroEnd = floatPtr(1.005), floatPtr(72.5)
	file.IntroMarkersSource, file.IntroMarkersConfidence = strPtr(models.MarkerSourceScanner), floatPtr(0.95)
	file.IntroMarkersAlgorithm = strPtr("chapter:silence:v1")
	detectIntro := func() {
		t.Helper()
		fixture.exec(t, `
			UPDATE media_files SET intro_start = 1.005, intro_end = 72.5, intro_markers_source = 'scanner',
			       intro_markers_confidence = 0.95, intro_markers_algorithm = $2
			WHERE id = $1`, file.ID, *file.IntroMarkersAlgorithm)
	}
	detectIntro()
	amend := &fakeSubmitter{id: fixture.provider, amend: true, err: &SubmissionConflictError{Provider: fixture.provider, HTTPStatus: 409}}
	once := &fakeSubmitter{id: fixture.provider + "-once"}
	t.Cleanup(func() {
		_, _ = fixture.pool.Exec(ctx, `DELETE FROM marker_contributions WHERE provider = $1`, once.id)
	})
	reg := NewRegistry(nil)
	_ = reg.Register(amend)
	_ = reg.Register(once)
	cfg := fakeConfig{}
	for _, id := range []string{amend.id, once.id} {
		cfg[id] = ProviderConfig{Provider: id, ContributeEnabled: true, ContributeAutoLocal: true, ContributeMinConfidence: 0.9}
	}
	svc := NewContributionService(reg, NewDBExternalIDResolver(fixture.pool), cfg, fixture.store, nil)
	contributors, err := svc.AutoContributors(ctx)
	if err != nil {
		t.Fatalf("AutoContributors: %v", err)
	}
	if len(contributors) != 2 || contributors[0].Provider != amend.id {
		t.Fatalf("AutoContributors = %+v, want the amend provider, then the other", contributors)
	}
	candidate := func(provider string) bool {
		t.Helper()
		c := contributors[slices.IndexFunc(contributors, func(c AutoContributor) bool { return c.Provider == provider })]
		page, err := fixture.store.CandidateLocalMarkerFiles(ctx, MarkerKindIntro, []AutoContributor{c}, nil, 10_000)
		if err != nil {
			t.Fatalf("CandidateLocalMarkerFiles: %v", err)
		}
		return slices.ContainsFunc(page, func(c ContributionCandidate) bool { return c.FileID == file.ID })
	}
	contribute := func() {
		t.Helper()
		if _, err := svc.ContributeFile(ctx, file, ContributeOptions{Auto: true}); err != nil {
			t.Fatalf("ContributeFile: %v", err)
		}
	}

	if !candidate(amend.id) || !candidate(once.id) {
		t.Fatal("the unsubmitted file is not a candidate for both providers")
	}
	contribute()
	contribute()
	if len(amend.submitted) != 1 || len(once.submitted) != 1 {
		t.Fatalf("submissions after two runs: amend %d, once %d; want one each", len(amend.submitted), len(once.submitted))
	}
	if candidate(amend.id) || candidate(once.id) {
		t.Fatal("an unchanged marker is still a candidate after both providers took it")
	}

	// resent applies change and checks that the amend provider alone is
	// offered the file again and receives it, as sent describes, and that the
	// resent marker is settled.
	resent := func(what string, change func(), sent func(SubmissionRequest) bool) {
		t.Helper()
		change()
		if !candidate(amend.id) || candidate(once.id) {
			t.Fatalf("after %s, want a candidate for the amend provider only", what)
		}
		n, unchanged := len(amend.submitted), len(once.submitted)
		contribute()
		if len(amend.submitted) != n+1 || !sent(amend.submitted[n]) || len(once.submitted) != unchanged {
			t.Fatalf("submissions after %s: amend %d, once %d; want %d with the change sent, and the provider without amend untouched",
				what, len(amend.submitted), len(once.submitted), n+1)
		}
		if candidate(amend.id) {
			t.Fatalf("after %s, the resent marker is still a candidate", what)
		}
	}
	// A new detection version carries new timings, so both providers are owed
	// it: the amend provider as a correction, and the one without amend as a
	// submission it has not seen.
	stale := *file
	file.IntroMarkersAlgorithm = strPtr("chapter:silence:v2")
	detectIntro()
	if !candidate(amend.id) || !candidate(once.id) {
		t.Fatal("after a new detection version, want both providers offered the file")
	}
	// A payload with the same times but a version the file no longer holds, as
	// from a run that read the file earlier, must take neither target.
	stale.IntroMarkersAlgorithm = strPtr("chapter:silence:v0")
	if outcomes, err := svc.ContributeFile(ctx, &stale, ContributeOptions{Auto: true}); err != nil ||
		len(outcomes) != 2 || outcomes[0].Reason != contributionSupersededReason ||
		outcomes[1].Reason != contributionSupersededReason ||
		len(amend.submitted) != 1 || len(once.submitted) != 1 {
		t.Fatalf("stale detection version: outcomes %+v, err %v; want a superseded skip from both", outcomes, err)
	}
	contribute()
	if len(amend.submitted) != 2 || amend.submitted[1].Algorithm != "chapter:silence:v2" ||
		len(once.submitted) != 2 || once.submitted[1].Algorithm != "chapter:silence:v2" {
		t.Fatalf("submissions after a new detection version: amend %d, once %d; want the new version from both",
			len(amend.submitted), len(once.submitted))
	}
	if candidate(amend.id) || candidate(once.id) {
		t.Fatal("the new detection version is still a candidate after both providers took it")
	}

	// A corrected episode ID can name another episode at the provider.
	resent("an episode ID correction", func() {
		fixture.exec(t, `UPDATE episodes SET tvdb_id = '349232' WHERE content_id = $1`, file.EpisodeID)
	}, func(req SubmissionRequest) bool { return req.EpisodeExternalIDs[ExternalIDKeyTVDB] == "349232" })
	// A file replaced at the same path keeps its row, and detection can find
	// the same intro in the new bytes. The provider keys its submissions by
	// the file hash.
	resent("a new file hash", func() {
		file.FileHash, file.FileSize = "8e245d9679d31e12", 734003200
		fixture.exec(t, `UPDATE media_files SET file_hash = $2, file_size = $3 WHERE id = $1`, file.ID, file.FileHash, file.FileSize)
		detectIntro()
	}, func(req SubmissionRequest) bool { return req.FileHash == file.FileHash })
	// A rescore of the same bounds changes what the provider weighs the
	// marker by.
	resent("a rescore", func() {
		file.IntroMarkersConfidence = floatPtr(0.92)
		fixture.exec(t, `UPDATE media_files SET intro_markers_confidence = $2 WHERE id = $1`, file.ID, *file.IntroMarkersConfidence)
	}, func(req SubmissionRequest) bool { return req.Confidence == 0.92 })
	wantOneActiveClaim(t, fixture, amend.id, amendTargetKey(file.ID))
}

// wantOneActiveClaim checks that provider holds exactly one active claim, on
// targetKey.
func wantOneActiveClaim(t *testing.T, fixture contributionStoreFixture, provider, targetKey string) {
	t.Helper()
	var active int
	var got string
	if err := fixture.pool.QueryRow(context.Background(), `
		SELECT count(*) FILTER (WHERE claim_active), COALESCE(max(target_key) FILTER (WHERE claim_active), '')
		FROM marker_contributions WHERE provider = $1`, provider).Scan(&active, &got); err != nil {
		t.Fatalf("read active claims: %v", err)
	}
	if active != 1 || got != targetKey {
		t.Fatalf("active claims = %d on %q, want 1 on %q", active, got, targetKey)
	}
}

// A manual clear goes to an amend provider that accepts absent submissions:
// its missing times hash the same in SQL as in Go, so the clear matches the
// file's stored tombstone under the claim lock. When the save's own run is
// lost, the daily task sends the clear to a provider holding an earlier
// range; a provider without absent support is never offered it.
func TestContributionStoreAmendSendsManualClears(t *testing.T) {
	fixture := newContributionStoreFixture(t)
	ctx := context.Background()
	file := fixture.seedEpisodeFile(t, "clear", 2, 4)
	absent := &fakeSubmitter{id: fixture.provider, amend: true, absent: true}
	plain := &fakeSubmitter{id: fixture.provider + "-plain", amend: true}
	t.Cleanup(func() {
		_, _ = fixture.pool.Exec(ctx, `DELETE FROM marker_contributions WHERE provider = $1`, plain.id)
	})
	reg := NewRegistry(nil)
	cfg := fakeConfig{}
	for _, sub := range []*fakeSubmitter{absent, plain} {
		_ = reg.Register(sub)
		cfg[sub.id] = ProviderConfig{Provider: sub.id, ContributeEnabled: true}
	}
	svc := NewContributionService(reg, NewDBExternalIDResolver(fixture.pool), cfg, fixture.store, nil)
	save := func(start, end *float64) *models.MediaFile {
		t.Helper()
		if _, err := fixture.pool.Exec(ctx, `
			UPDATE media_files SET intro_start = $2, intro_end = $3, intro_markers_source = 'manual',
			       intro_markers_confidence = 1, intro_markers_algorithm = $4
			WHERE id = $1`, file.ID, start, end, ManualAlgorithm); err != nil {
			t.Fatalf("save intro: %v", err)
		}
		saved := *file
		saved.IntroStart, saved.IntroEnd = start, end
		saved.IntroMarkersSource, saved.IntroMarkersAlgorithm, saved.IntroMarkersConfidence = strPtr(models.MarkerSourceManual), strPtr(ManualAlgorithm), floatPtr(1)
		return &saved
	}
	candidate := func(providers []AmendContributor) bool {
		t.Helper()
		page, err := fixture.store.CandidateManualCorrections(ctx, providers, nil, 10_000)
		if err != nil {
			t.Fatalf("CandidateManualCorrections: %v", err)
		}
		return slices.ContainsFunc(page, func(c ContributionCandidate) bool { return c.FileID == file.ID })
	}
	amenders := func() []AmendContributor {
		t.Helper()
		providers, err := svc.AmendContributors(ctx)
		if err != nil {
			t.Fatalf("AmendContributors: %v", err)
		}
		return providers
	}

	if _, err := svc.ContributeFile(ctx, save(floatPtr(10), floatPtr(60)), ContributeOptions{Segments: []MarkerKind{MarkerKindIntro}}); err != nil {
		t.Fatalf("ContributeFile: %v", err)
	}
	if len(absent.submitted) != 1 || len(plain.submitted) != 1 {
		t.Fatalf("submissions: absent %d, plain %d; want the range sent to both", len(absent.submitted), len(plain.submitted))
	}

	// The clear's own run is lost, as when its server stops.
	cleared := save(nil, nil)
	if candidate([]AmendContributor{{Provider: plain.id}}) {
		t.Fatal("a provider without absent support is offered the clear")
	}
	if !candidate(amenders()) {
		t.Fatal("the unsent clear is not a correction candidate")
	}
	outcomes, err := svc.ContributeFile(ctx, cleared, ContributeOptions{Corrections: true})
	if err != nil {
		t.Fatalf("ContributeFile: %v", err)
	}
	if len(absent.submitted) != 2 || !absent.submitted[1].Absent || len(plain.submitted) != 1 {
		t.Fatalf("submissions = %+v, outcomes = %+v; want one absent intro, to the absent provider only", absent.submitted, outcomes)
	}
	if candidate(amenders()) {
		t.Fatal("the sent clear is still a candidate")
	}
}

// manualCorrections drives one amend provider, with automatic sharing off,
// and a seeded episode or movie file whose marker of kind a test saves by
// hand.
type manualCorrections struct {
	t        *testing.T
	fixture  contributionStoreFixture
	sub      *fakeSubmitter
	svc      *ContributionService
	resolver *DBExternalIDResolver
	kind     MarkerKind
	file     models.MediaFile // identity only: ID, EpisodeID or ContentID
	item     string           // the series or movie whose IDs the file resolves to
}

func newManualCorrections(t *testing.T, kind MarkerKind, movie bool) *manualCorrections {
	fixture := newContributionStoreFixture(t)
	var file *models.MediaFile
	var item string
	if movie {
		file = fixture.seedMovieFile(t, "manual")
		item = file.ContentID
	} else {
		file = fixture.seedEpisodeFile(t, "manual", 1, 3)
		item = fmt.Sprintf("claim-test-manual-%d", fixture.suffix)
	}
	sub := &fakeSubmitter{id: fixture.provider, amend: true}
	reg := NewRegistry(nil)
	_ = reg.Register(sub)
	cfg := fakeConfig{sub.id: {Provider: sub.id, ContributeEnabled: true}}
	resolver := NewDBExternalIDResolver(fixture.pool)
	svc := NewContributionService(reg, resolver, cfg, fixture.store, nil)
	return &manualCorrections{t: t, fixture: fixture, sub: sub, svc: svc, resolver: resolver, kind: kind,
		file: models.MediaFile{ID: file.ID, EpisodeID: file.EpisodeID, ContentID: file.ContentID}, item: item}
}

// ids resolves the file's external IDs as they are now.
func (m *manualCorrections) ids() ExternalIDs {
	m.t.Helper()
	ids, err := m.resolver.ResolveForFile(context.Background(), &m.file)
	if err != nil || !ids.HasAnyID() {
		m.t.Fatalf("resolve the file's IDs: %+v, %v", ids, err)
	}
	return ids
}

func (m *manualCorrections) setDuration(seconds int) {
	m.t.Helper()
	if _, err := m.fixture.pool.Exec(context.Background(), `UPDATE media_files SET duration = $2 WHERE id = $1`, m.file.ID, seconds); err != nil {
		m.t.Fatalf("set the file's duration: %v", err)
	}
}

// exec runs a statement whose first parameter is the file's item.
func (m *manualCorrections) exec(query string) {
	m.t.Helper()
	if _, err := m.fixture.pool.Exec(context.Background(), query, m.item); err != nil {
		m.t.Fatalf("%s: %v", query, err)
	}
}

// save stores a manual marker from start to 60 s with algorithm and returns
// the file read then.
func (m *manualCorrections) save(start float64, algorithm string) *models.MediaFile {
	m.t.Helper()
	name := markerKindName(m.kind)
	if _, err := m.fixture.pool.Exec(context.Background(), fmt.Sprintf(`
		UPDATE media_files SET %[1]s_start = $2, %[1]s_end = 60, %[1]s_markers_source = 'manual',
		       %[1]s_markers_confidence = 1, %[1]s_markers_algorithm = $3
		WHERE id = $1`, name), m.file.ID, start, algorithm); err != nil {
		m.t.Fatalf("save %s: %v", name, err)
	}
	file := m.file
	file.Duration = 1800
	source := models.MarkerSourceManual
	for _, seg := range []struct {
		kind              MarkerKind
		start, end        **float64
		source, algorithm **string
		confidence        **float64
	}{
		{MarkerKindIntro, &file.IntroStart, &file.IntroEnd, &file.IntroMarkersSource, &file.IntroMarkersAlgorithm, &file.IntroMarkersConfidence},
		{MarkerKindRecap, &file.RecapStart, &file.RecapEnd, &file.RecapMarkersSource, &file.RecapMarkersAlgorithm, &file.RecapMarkersConfidence},
	} {
		if seg.kind == m.kind {
			*seg.start, *seg.end, *seg.source, *seg.algorithm, *seg.confidence = floatPtr(start), floatPtr(60), &source, &algorithm, floatPtr(1)
		}
	}
	return &file
}

func (m *manualCorrections) candidate() bool {
	m.t.Helper()
	amenders, err := m.svc.AmendContributors(context.Background())
	if err != nil {
		m.t.Fatalf("AmendContributors: %v", err)
	}
	page, err := m.fixture.store.CandidateManualCorrections(context.Background(), amenders, nil, 10_000)
	if err != nil {
		m.t.Fatalf("CandidateManualCorrections: %v", err)
	}
	return slices.ContainsFunc(page, func(c ContributionCandidate) bool { return c.FileID == m.file.ID })
}

// contribute runs file with opts and returns the outcome, or a zero one when
// not attempted.
func (m *manualCorrections) contribute(file *models.MediaFile, opts ContributeOptions) ContributionOutcome {
	m.t.Helper()
	outcomes, err := m.svc.ContributeFile(context.Background(), file, opts)
	if err != nil || len(outcomes) > 1 {
		m.t.Fatalf("ContributeFile: outcomes %+v, err %v; want at most one", outcomes, err)
	}
	if len(outcomes) == 0 {
		return ContributionOutcome{}
	}
	return outcomes[0]
}

func (m *manualCorrections) submitted(want ...float64) {
	m.t.Helper()
	var got []float64
	for _, req := range m.sub.submitted {
		got = append(got, req.Start.Seconds())
	}
	if !slices.Equal(got, want) {
		m.t.Fatalf("submitted starts %v, want %v", got, want)
	}
}

// sendsTheFilesCurrentState checks, after the file's correction at 4 s was
// sent, that a run that read the file before its duration or IDs changed
// cannot claim, that new series or episode IDs send the correction again, and
// that a submission in flight under the earlier IDs holds back one under the
// new IDs until it settles.
func (m *manualCorrections) sendsTheFilesCurrentState(save, daily ContributeOptions) {
	m.t.Helper()
	ctx := context.Background()
	sent := []float64{2, 3, 4}
	// A run that read the file before a re-probe changed its duration
	// cannot claim; the file's current state is sent instead.
	held := m.save(5, ManualAlgorithm)
	m.setDuration(1900)
	if got := m.contribute(held, save); got.Reason != contributionSupersededReason {
		m.t.Fatalf("correction read before a duration change: %+v, want a superseded skip", got)
	}
	m.setDuration(1800)
	m.contribute(held, daily)
	sent = append(sent, 5)
	m.submitted(sent...)

	// New IDs send the correction again, and a payload built from the
	// earlier IDs can no longer take the target. An episode's own IDs count:
	// the provider resolves the episode by them first.
	changes := []string{`UPDATE media_items SET imdb_id = 'tt9999999' WHERE content_id = $1`}
	if m.file.EpisodeID != "" {
		changes = append(changes, `UPDATE episodes SET tvdb_id = '349232' WHERE series_id = $1`)
	}
	row := func(file *models.MediaFile, ids ExternalIDs) ContributionRow {
		segs := fileSegments(file)
		seg := segs[slices.IndexFunc(segs, func(s segmentData) bool { return s.kind == m.kind })]
		return newContributionRow(m.sub, file, ids, seg, models.MarkerSourceManual)
	}
	for _, change := range changes {
		before := m.ids()
		m.exec(change)
		if !m.candidate() {
			m.t.Fatalf("a correction is not offered after %s", change)
		}
		m.contribute(held, daily)
		sent = append(sent, 5)
		m.submitted(sent...)
		if _, _, err := m.fixture.store.Claim(ctx, row(held, before), time.Minute); !errors.Is(err, errContributionSuperseded) {
			m.t.Fatalf("claim with the IDs before %s: %v, want errContributionSuperseded", change, err)
		}
	}

	// A submission still in flight when the IDs change holds the file's
	// target: a save under the new IDs waits for it, then the daily task
	// sends the save.
	inFlight := m.save(7, ManualAlgorithm)
	pending := row(inFlight, m.ids())
	claim, claimed, err := m.fixture.store.Claim(ctx, pending, time.Minute)
	if err != nil || !claimed {
		m.t.Fatalf("claim the submission in flight: claimed=%v err=%v", claimed, err)
	}
	m.exec(`UPDATE media_items SET tmdb_id = '1397' WHERE content_id = $1`)
	latest := m.save(6, ManualAlgorithm)
	if got := m.contribute(latest, save); got.Reason != contributionInFlightReason {
		m.t.Fatalf("save under new IDs behind a submission in flight: %+v, want an in-flight skip", got)
	}
	if m.candidate() {
		m.t.Fatal("a correction is offered while a submission under the earlier IDs is in flight")
	}
	pending.ID, pending.ClaimToken, pending.Status = claim.ID, claim.Token, SubmissionStatusPending
	if err := m.fixture.store.Record(ctx, pending); err != nil {
		m.t.Fatalf("settle the submission in flight: %v", err)
	}
	if !m.candidate() {
		m.t.Fatal("the save under new IDs is not offered after the earlier submission settled")
	}
	m.contribute(latest, daily)
	m.submitted(append(sent, 6)...)
}

// An amend provider that holds an earlier submission for a file gets the
// file's manual correction of any kind from the daily task when the save's
// own attempt did not send it, whichever server saved it and with automatic
// sharing off: one skipped behind another submission in flight once that one
// settles, one whose submit was rate limited, and one whose server stopped
// before claiming. A manual marker the provider never had anything for is not
// offered, and an older correction, or one read before the file's duration or
// IDs changed, never replaces a newer one. A change to the IDs sends the
// correction again, and a submission in flight under the earlier IDs holds
// back one under the new IDs. A save that kept a provider's marker is never offered
// nor sent by any path, even after the item's IDs change.
func TestContributionStoreAmendSendsAnUnsentManualCorrection(t *testing.T) {
	daily := ContributeOptions{Corrections: true}
	for _, tc := range []struct {
		name  string
		kind  MarkerKind
		movie bool
	}{
		{"episode intro", MarkerKindIntro, false},
		{"episode recap", MarkerKindRecap, false},
		{"movie intro", MarkerKindIntro, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			kind := tc.kind
			m := newManualCorrections(t, kind, tc.movie)
			ctx := context.Background()
			save := ContributeOptions{Segments: []MarkerKind{kind}}

			// Nothing was ever submitted for the file, so nothing is corrected.
			if first := m.save(1, ManualAlgorithm); m.candidate() || m.contribute(first, daily).Provider != "" {
				t.Fatal("a manual marker is offered to a provider that holds nothing for the file")
			}

			// Behind a submission in flight: skipped now, offered once it settles.
			earlier := ContributionRow{
				MediaFileID: m.file.ID, Provider: m.sub.id, SegmentKind: markerKindName(kind), Source: models.MarkerSourceScanner,
				SubmittedStartMs: new(int64(9000)), SubmittedEndMs: new(int64(60000)),
				ContentHash: "earlier", TargetKey: amendTargetKey(m.file.ID),
				Status: contributionStatusClaim,
			}
			claim, claimed, err := m.fixture.store.Claim(ctx, earlier, time.Minute)
			if err != nil || !claimed {
				t.Fatalf("claim the earlier submission: claimed=%v err=%v", claimed, err)
			}
			older := m.save(2, ManualAlgorithm)
			if got := m.contribute(older, save); got.Reason != contributionInFlightReason {
				t.Fatalf("correction behind a submission in flight: %+v, want an in-flight skip", got)
			}
			if m.candidate() {
				t.Fatal("a correction is offered while the earlier submission is still in flight")
			}
			earlier.ID, earlier.ClaimToken, earlier.Status = claim.ID, claim.Token, SubmissionStatusPending
			if err := m.fixture.store.Record(ctx, earlier); err != nil {
				t.Fatalf("settle the earlier submission: %v", err)
			}
			if !m.candidate() {
				t.Fatal("the correction is not offered after the earlier submission settled")
			}
			m.contribute(older, daily)
			m.submitted(2)
			if m.candidate() {
				t.Fatal("the sent correction is still a candidate")
			}

			// A rate-limited submit is offered again; so is a newer save whose
			// server stopped before claiming, and the older payload can no
			// longer take the target.
			m.sub.err = &RetryAfterError{Provider: m.sub.id, RetryAfter: time.Minute, Message: "usage limited"}
			limited := m.save(3, ManualAlgorithm)
			if got := m.contribute(limited, save); got.Status != OutcomeStatusRateLimited {
				t.Fatalf("rate-limited correction: %+v", got)
			}
			m.sub.err = nil
			if !m.candidate() {
				t.Fatal("a correction whose submit was rate limited is not offered")
			}
			newer := m.save(4, ManualAlgorithm)
			if !m.candidate() {
				t.Fatal("a correction never attempted after its save is not offered")
			}
			if got := m.contribute(limited, save); got.Reason != contributionSupersededReason {
				t.Fatalf("older correction after a newer save: %+v, want a superseded skip", got)
			}
			m.contribute(newer, daily)
			m.submitted(2, 3, 4) // 3 was the attempt the rate limit refused

			m.sendsTheFilesCurrentState(save, daily)

			// A save that kept a provider's marker is withheld from every path,
			// and a change to the series' IDs does not release it.
			withheld := m.save(5, ManualWithheldAlgorithm)
			sent := len(m.sub.submitted)
			for range 2 {
				if m.candidate() {
					t.Fatal("a withheld save is offered as a correction")
				}
				for _, opts := range []ContributeOptions{save, daily, {Auto: true}, {Provider: m.sub.id}} {
					if got := m.contribute(withheld, opts); got.Provider != "" {
						t.Fatalf("a withheld save was attempted with %+v: %+v", opts, got)
					}
				}
				m.exec(`UPDATE media_items SET imdb_id = 'tt7777777' WHERE content_id = $1`)
			}
			if len(m.sub.submitted) != sent {
				t.Fatalf("a withheld save was submitted: %d submissions, want %d", len(m.sub.submitted), sent)
			}
		})
	}
}

// failedManual drives one provider that takes manual markers and supports no
// amend, over the files a test seeds and the resend pass's candidates.
type failedManual struct {
	t       *testing.T
	fixture contributionStoreFixture
	sub     *fakeSubmitter
	svc     *ContributionService
}

func newFailedManual(t *testing.T) *failedManual {
	t.Helper()
	fixture := newContributionStoreFixture(t)
	sub := &fakeSubmitter{id: fixture.provider}
	reg := NewRegistry(nil)
	_ = reg.Register(sub)
	svc := NewContributionService(reg, NewDBExternalIDResolver(fixture.pool),
		fakeConfig{sub.id: {Provider: sub.id, ContributeEnabled: true}}, fixture.store, nil)
	return &failedManual{t: t, fixture: fixture, sub: sub, svc: svc}
}

// save stores a manual marker of kind and returns the file as a run that read
// it now would hold it.
func (m *failedManual) save(file *models.MediaFile, kind MarkerKind, start, end float64) *models.MediaFile {
	m.t.Helper()
	ctx := context.Background()
	name := markerKindName(kind)
	if _, err := m.fixture.pool.Exec(ctx, fmt.Sprintf(`
		UPDATE media_files SET %[1]s_start = $2, %[1]s_end = $3, %[1]s_markers_source = 'manual',
		       %[1]s_markers_confidence = 1, %[1]s_markers_algorithm = $4
		WHERE id = $1`, name), file.ID, start, end, ManualAlgorithm); err != nil {
		m.t.Fatalf("save %s: %v", name, err)
	}
	saved := *file
	saved.Duration = 1800
	source, algorithm, confidence := models.MarkerSourceManual, ManualAlgorithm, 1.0
	for _, seg := range []struct {
		kind              MarkerKind
		start, end        **float64
		source, algorithm **string
		confidence        **float64
	}{
		{MarkerKindIntro, &saved.IntroStart, &saved.IntroEnd, &saved.IntroMarkersSource, &saved.IntroMarkersAlgorithm, &saved.IntroMarkersConfidence},
		{MarkerKindCredits, &saved.CreditsStart, &saved.CreditsEnd, &saved.CreditsMarkersSource, &saved.CreditsMarkersAlgorithm, &saved.CreditsMarkersConfidence},
		{MarkerKindRecap, &saved.RecapStart, &saved.RecapEnd, &saved.RecapMarkersSource, &saved.RecapMarkersAlgorithm, &saved.RecapMarkersConfidence},
		{MarkerKindPreview, &saved.PreviewStart, &saved.PreviewEnd, &saved.PreviewMarkersSource, &saved.PreviewMarkersAlgorithm, &saved.PreviewMarkersConfidence},
	} {
		if seg.kind == kind {
			*seg.start, *seg.end, *seg.source, *seg.algorithm, *seg.confidence = floatPtr(start), floatPtr(end), &source, &algorithm, floatPtr(confidence)
		}
	}
	return &saved
}

// down makes the provider refuse a submission retryably.
func (m *failedManual) down() {
	m.sub.err = errors.New("introdb: submit HTTP 503: submission unavailable")
}

func (m *failedManual) up() {
	m.sub.err = nil
}

func (m *failedManual) contribute(file *models.MediaFile, opts ContributeOptions) []ContributionOutcome {
	m.t.Helper()
	outcomes, err := m.svc.ContributeFile(context.Background(), file, opts)
	if err != nil {
		m.t.Fatalf("ContributeFile: %v", err)
	}
	return outcomes
}

// provider is the one provider the resend pass asks about.
func (m *failedManual) provider() FailedSubmissionContributor {
	m.t.Helper()
	providers, err := m.svc.FailedSubmissionContributors(context.Background())
	if err != nil || len(providers) != 1 {
		m.t.Fatalf("FailedSubmissionContributors = %+v, %v; want one provider", providers, err)
	}
	return providers[0]
}

// owed reports whether the resend pass offers fileID for kind to the one
// provider.
func (m *failedManual) owed(fileID int, kind MarkerKind) bool {
	m.t.Helper()
	page, err := m.fixture.store.CandidateFailedManualSubmissions(context.Background(), []FailedSubmissionContributor{m.provider()}, nil, 10_000)
	if err != nil {
		m.t.Fatalf("CandidateFailedManualSubmissions: %v", err)
	}
	return slices.ContainsFunc(page, func(c ContributionCandidate) bool { return c.FileID == fileID && c.Segment == kind })
}

// A save sends a manual marker to each contributing provider once, so a
// provider that supports no amend has no corrections pass to carry a failed
// submission: the resend pass repeats it until the provider holds one.
func TestContributionStoreResendsFailedManualSubmissions(t *testing.T) {
	m := newFailedManual(t)
	ctx := context.Background()
	// An episode and a movie, because the pass lists files rather than the
	// provider's episode target.
	episode := m.fixture.seedEpisodeFile(t, "resend", 2, 5)
	movie := m.fixture.seedMovieFile(t, "resend-movie")

	for _, file := range []*models.MediaFile{episode, movie} {
		if m.owed(file.ID, MarkerKindIntro) {
			t.Fatalf("file %d is offered before any submission", file.ID)
		}
	}
	m.down()
	for _, file := range []*models.MediaFile{episode, movie} {
		outcomes := m.contribute(m.save(file, MarkerKindIntro, 10, 60), ContributeOptions{})
		if len(outcomes) != 1 || outcomes[0].Status != OutcomeStatusError {
			t.Fatalf("file %d failed submission = %+v; want one retryable error", file.ID, outcomes)
		}
	}
	if !m.owed(episode.ID, MarkerKindIntro) || !m.owed(movie.ID, MarkerKindIntro) {
		t.Fatal("a failed manual submission is not offered again")
	}
	// The gap this pass fills: a provider that supports no amend is not an
	// amend contributor, so the corrections pass has no provider to run for.
	if amenders, err := m.svc.AmendContributors(ctx); err != nil || len(amenders) != 0 {
		t.Fatalf("AmendContributors = %+v, %v; want none", amenders, err)
	}

	m.up()
	for _, file := range []*models.MediaFile{episode, movie} {
		outcomes := m.contribute(m.save(file, MarkerKindIntro, 10, 60), ContributeOptions{Manual: true})
		if len(outcomes) != 1 || outcomes[0].Status != SubmissionStatusPending {
			t.Fatalf("file %d resend = %+v; want one pending submission", file.ID, outcomes)
		}
	}
	if m.owed(episode.ID, MarkerKindIntro) || m.owed(movie.ID, MarkerKindIntro) {
		t.Fatal("a settled submission is still offered")
	}
}

// The pass carries one kind at a time: a file whose intro failed is not offered
// for its credits, which the provider was never missing.
func TestContributionStoreResendCarriesOnlyTheKindItIsOwed(t *testing.T) {
	m := newFailedManual(t)
	file := m.fixture.seedEpisodeFile(t, "resend-kinds", 6, 1)
	m.down()
	outcomes := m.contribute(m.save(file, MarkerKindIntro, 16, 60), ContributeOptions{Segments: []MarkerKind{MarkerKindIntro}})
	if len(outcomes) != 1 || outcomes[0].Status != OutcomeStatusError {
		t.Fatalf("failed intro submission = %+v; want one retryable error", outcomes)
	}
	m.up()
	if !m.owed(file.ID, MarkerKindIntro) {
		t.Fatal("the owed intro is not offered")
	}
	if m.owed(file.ID, MarkerKindCredits) {
		t.Fatal("a kind the provider was never missing is offered")
	}
}

// A manual marker edited after the candidate query is not resent with the
// bounds the run read: the claim compares them with the file's own.
func TestContributionStoreResendRefusesAnEditedMarker(t *testing.T) {
	m := newFailedManual(t)
	file := m.fixture.seedEpisodeFile(t, "resend-edited", 5, 1)
	m.down()
	stale := m.save(file, MarkerKindIntro, 14, 60)
	if outcomes := m.contribute(stale, ContributeOptions{}); len(outcomes) != 1 || outcomes[0].Status != OutcomeStatusError {
		t.Fatalf("failed submission = %+v; want one retryable error", outcomes)
	}
	m.up()
	if !m.owed(file.ID, MarkerKindIntro) {
		t.Fatal("the failed marker is not offered")
	}
	// The user moves the marker before the run reads the file again.
	m.save(file, MarkerKindIntro, 20, 60)
	outcomes := m.contribute(stale, ContributeOptions{Manual: true})
	if len(outcomes) != 1 || outcomes[0].Reason != contributionSupersededReason {
		t.Fatalf("stale resend = %+v; want a superseded skip", outcomes)
	}
}

// A manual marker saved before markers carried a detector is checked the same
// way: an edit after the run read it is not resent with the old bounds.
func TestContributionStoreResendRefusesAnEditedLegacyMarker(t *testing.T) {
	m := newFailedManual(t)
	file := m.fixture.seedEpisodeFile(t, "resend-edited-legacy", 5, 2)
	stale := m.save(file, MarkerKindIntro, 14, 60)
	m.fixture.exec(t, `UPDATE media_files SET intro_markers_algorithm = NULL WHERE id = $1`, file.ID)
	stale.IntroMarkersAlgorithm = nil
	m.down()
	if outcomes := m.contribute(stale, ContributeOptions{}); len(outcomes) != 1 || outcomes[0].Status != OutcomeStatusError {
		t.Fatalf("failed submission = %+v; want one retryable error", outcomes)
	}
	m.up()
	if !m.owed(file.ID, MarkerKindIntro) {
		t.Fatal("the failed legacy marker is not offered")
	}
	m.save(file, MarkerKindIntro, 20, 60)
	outcomes := m.contribute(stale, ContributeOptions{Manual: true})
	if len(outcomes) != 1 || outcomes[0].Reason != contributionSupersededReason {
		t.Fatalf("stale resend = %+v; want a superseded skip", outcomes)
	}
}

// A local detection is the auto pass's, not the resend pass's.
func TestContributionStoreResendSkipsADetection(t *testing.T) {
	m := newFailedManual(t)
	file := m.fixture.seedEpisodeFile(t, "resend-detected", 4, 1)
	m.fixture.exec(t, `
		UPDATE media_files SET intro_start = 10, intro_end = 60, intro_markers_source = 'scanner',
		       intro_markers_confidence = 1, intro_markers_algorithm = 'chromaprint:v5'
		WHERE id = $1`, file.ID)
	m.fixture.exec(t, `
		INSERT INTO marker_contributions (media_file_id, provider, segment_kind, source,
		       content_hash, target_key, status, claim_active, updated_at)
		VALUES ($1, $2, 'intro', 'scanner', $3, $4, $5, false, now() - interval '1 hour')`,
		file.ID, m.fixture.provider, fmt.Sprintf("detected-%d", file.ID),
		fmt.Sprintf("episode|tmdb:1|4|1-%d", file.ID), OutcomeStatusError)
	if m.owed(file.ID, MarkerKindIntro) {
		t.Fatal("a local detection is offered by the resend pass")
	}
}

// A detection the provider already holds names its own detector in its target,
// so it does not block a manual marker saved over it: when that save's
// submission fails, the resend pass still offers it.
func TestContributionStoreResendIsNotHeldByADetectionsClaim(t *testing.T) {
	m := newFailedManual(t)
	file := m.fixture.seedEpisodeFile(t, "resend-over-detection", 7, 1)
	m.fixture.exec(t, `
		INSERT INTO marker_contributions (media_file_id, provider, segment_kind, source,
		       content_hash, target_key, status, claim_active, claim_token, updated_at)
		VALUES ($1, $2, 'intro', 'scanner', $3, $4, $5, true, gen_random_uuid(), now() - interval '1 day')`,
		file.ID, m.fixture.provider, fmt.Sprintf("detected-%d", file.ID),
		"episode|tmdb:1|7|1|chromaprint:v5", SubmissionStatusPending)
	m.down()
	saved := m.save(file, MarkerKindIntro, 15, 60)
	if outcomes := m.contribute(saved, ContributeOptions{}); len(outcomes) != 1 || outcomes[0].Status != OutcomeStatusError {
		t.Fatalf("failed manual submission = %+v; want one retryable error", outcomes)
	}
	if !m.owed(file.ID, MarkerKindIntro) {
		t.Fatal("a failed manual marker is held back by the detection's claim")
	}
	m.up()
	if outcomes := m.contribute(saved, ContributeOptions{Manual: true}); len(outcomes) != 1 || outcomes[0].Status != SubmissionStatusPending {
		t.Fatalf("resend = %+v; want one pending submission", outcomes)
	}
}

// An attempt that never recorded its outcome leaves a claim in flight: it is
// offered again once the claim lease is over, and not before.
func TestContributionStoreResendWaitsOutAnInFlightAttempt(t *testing.T) {
	m := newFailedManual(t)
	file := m.fixture.seedEpisodeFile(t, "resend-interrupted", 3, 1)
	m.save(file, MarkerKindIntro, 12, 60)
	m.fixture.exec(t, `
		INSERT INTO marker_contributions (media_file_id, provider, segment_kind, source,
		       content_hash, target_key, status, claim_active, claim_token, updated_at)
		VALUES ($1, $2, 'intro', 'manual', $3, $4, $5, true, gen_random_uuid(), now())`,
		file.ID, m.fixture.provider, fmt.Sprintf("interrupted-%d", file.ID),
		fmt.Sprintf("episode|tmdb:1|3|1-%d", file.ID), contributionStatusClaim)
	if m.owed(file.ID, MarkerKindIntro) {
		t.Fatal("a submission still in flight is offered again")
	}
	m.fixture.exec(t, `UPDATE marker_contributions SET updated_at = now() - interval '1 hour' WHERE media_file_id = $1`, file.ID)
	if !m.owed(file.ID, MarkerKindIntro) {
		t.Fatal("a submission that never recorded its outcome is not offered again")
	}
}

// A detected marker is submitted once per detector. Re-analysis that lands on a
// new detector carries new timings, so the provider has not seen that submission
// and it goes out; re-analysis that only re-scores the same detector does not.
func TestContributionStoreResubmitsADetectionWhenTheDetectorChanges(t *testing.T) {
	fixture := newContributionStoreFixture(t)
	ctx := context.Background()
	file := fixture.seedEpisodeFile(t, "detector-change", 1, 7)
	setMarker := func(algorithm string, confidence float64) {
		t.Helper()
		fixture.exec(t, `
			UPDATE media_files SET intro_start = 10, intro_end = 60, intro_markers_source = 'scanner',
			       intro_markers_confidence = $2, intro_markers_algorithm = $3
			WHERE id = $1`, file.ID, confidence, algorithm)
	}

	sub := &fakeSubmitter{id: fixture.provider}
	reg := NewRegistry(nil)
	_ = reg.Register(sub)
	cfg := fakeConfig{sub.id: {Provider: sub.id, ContributeEnabled: true, ContributeAutoLocal: true}}
	svc := NewContributionService(reg, NewDBExternalIDResolver(fixture.pool), cfg, fixture.store, nil)
	provider := AutoContributor{Provider: sub.id, MinConfidence: 0.9, RequiredExternalIDs: []string{ExternalIDKeyTMDB}}
	offered := func() bool {
		t.Helper()
		page, err := fixture.store.CandidateLocalMarkerFiles(ctx, MarkerKindIntro, []AutoContributor{provider}, nil, 10_000)
		if err != nil {
			t.Fatalf("CandidateLocalMarkerFiles: %v", err)
		}
		return slices.ContainsFunc(page, func(c ContributionCandidate) bool { return c.FileID == file.ID })
	}
	share := func(algorithm string) {
		t.Helper()
		saved := &models.MediaFile{
			ID: file.ID, EpisodeID: file.EpisodeID, Duration: 1800,
			SeasonNumber: 1, EpisodeNumber: 7,
			IntroStart: floatPtr(10), IntroEnd: floatPtr(60),
			IntroMarkersSource:     strPtr(models.MarkerSourceScanner),
			IntroMarkersAlgorithm:  strPtr(algorithm),
			IntroMarkersConfidence: floatPtr(0.95),
		}
		outcomes, err := svc.ContributeFile(ctx, saved, ContributeOptions{Segments: []MarkerKind{MarkerKindIntro}, Auto: true})
		if err != nil {
			t.Fatalf("ContributeFile: %v", err)
		}
		if len(outcomes) != 1 || outcomes[0].Status != SubmissionStatusPending {
			t.Fatalf("outcomes = %+v, want one pending submission", outcomes)
		}
	}

	setMarker("chromaprint:v4", 0.95)
	if !offered() {
		t.Fatal("a detected marker is not offered before it is submitted")
	}
	share("chromaprint:v4")
	if offered() {
		t.Fatal("a submitted detection is offered again for the same detector")
	}
	// Re-scoring the same detector is not a new submission: the timings it
	// would carry are the ones the provider already has.
	setMarker("chromaprint:v4", 0.99)
	if offered() {
		t.Fatal("a confidence change is offered as a new submission")
	}

	setMarker("chromaprint:v5", 0.95)
	if !offered() {
		t.Fatal("a marker found by a new detector is not offered")
	}
	share("chromaprint:v5")
	if len(sub.submitted) != 2 {
		t.Fatalf("submissions = %d, want the second detector's marker too", len(sub.submitted))
	}
	if offered() {
		t.Fatal("the new detector's marker is offered after it was submitted")
	}
}

// A clear saved before clears carried provenance stores no detector. A failed
// submission of one is still owed, and the claim accepts it while the file's
// tombstone is unchanged.
func TestContributionStoreResendsALegacyManualClear(t *testing.T) {
	m := newFailedManual(t)
	file := m.fixture.seedEpisodeFile(t, "resend-legacy-clear", 7, 1)
	m.fixture.exec(t, `
		UPDATE media_files SET intro_start = NULL, intro_end = NULL, intro_markers_source = 'manual',
		       intro_markers_confidence = 1, intro_markers_algorithm = NULL
		WHERE id = $1`, file.ID)
	cleared := &models.MediaFile{
		ID: file.ID, EpisodeID: file.EpisodeID, Duration: 1800,
		IntroMarkersSource: strPtr(models.MarkerSourceManual),
	}
	sub := &fakeSubmitter{id: m.fixture.provider, absent: true,
		err: errors.New("introdb: submit HTTP 503: submission unavailable")}
	reg := NewRegistry(nil)
	_ = reg.Register(sub)
	cfg := fakeConfig{sub.id: {Provider: sub.id, ContributeEnabled: true}}
	svc := NewContributionService(reg, NewDBExternalIDResolver(m.fixture.pool), cfg, m.fixture.store, nil)
	outcomes, err := svc.ContributeFile(context.Background(), cleared, ContributeOptions{})
	if err != nil || len(outcomes) != 1 || outcomes[0].Status != OutcomeStatusError {
		t.Fatalf("failed clear = %+v, %v; want one retryable error", outcomes, err)
	}
	providers, err := svc.FailedSubmissionContributors(context.Background())
	if err != nil || len(providers) != 1 {
		t.Fatalf("FailedSubmissionContributors = %+v, %v", providers, err)
	}
	page, err := m.fixture.store.CandidateFailedManualSubmissions(context.Background(), providers, nil, 10_000)
	if err != nil {
		t.Fatalf("CandidateFailedManualSubmissions: %v", err)
	}
	if !slices.ContainsFunc(page, func(c ContributionCandidate) bool { return c.FileID == file.ID && c.Segment == MarkerKindIntro }) {
		t.Fatal("a failed legacy clear is not offered again")
	}
	sub.err = nil
	if outcomes, err := svc.ContributeFile(context.Background(), cleared, ContributeOptions{Manual: true}); err != nil ||
		len(outcomes) != 1 || outcomes[0].Status != SubmissionStatusPending {
		t.Fatalf("clear resend = %+v, %v; want one pending submission", outcomes, err)
	}
}

// A save that keeps a provider's marker withholds it, at the same bounds. A
// resend read before that save must not send it.
func TestContributionStoreResendRefusesAWithheldMarker(t *testing.T) {
	m := newFailedManual(t)
	file := m.fixture.seedEpisodeFile(t, "resend-withheld", 8, 1)
	m.down()
	stale := m.save(file, MarkerKindIntro, 18, 60)
	if outcomes := m.contribute(stale, ContributeOptions{}); len(outcomes) != 1 || outcomes[0].Status != OutcomeStatusError {
		t.Fatalf("failed submission = %+v; want one retryable error", outcomes)
	}
	m.up()
	if !m.owed(file.ID, MarkerKindIntro) {
		t.Fatal("the failed marker is not offered")
	}
	// The user saves the same bounds again, which keeps the provider's marker:
	// the file's algorithm becomes the withheld one.
	m.fixture.exec(t, `UPDATE media_files SET intro_markers_algorithm = $2 WHERE id = $1`, file.ID, ManualWithheldAlgorithm)
	outcomes := m.contribute(stale, ContributeOptions{Manual: true})
	if len(outcomes) != 1 || outcomes[0].Reason != contributionSupersededReason {
		t.Fatalf("withheld resend = %+v; want a superseded skip", outcomes)
	}
}

// A split episode's other part can be scanned after the first was analyzed as a
// whole episode. The marker found then is timed to that part, not the episode.
func TestContributionStoreLeavesOutPartsOfASplitEpisode(t *testing.T) {
	fixture := newContributionStoreFixture(t)
	file := fixture.seedEpisodeFile(t, "split-episode", 1, 9)
	fixture.exec(t, `
		UPDATE media_files SET credits_start = 1700, credits_end = 1790, credits_markers_source = 'scanner',
		       credits_markers_confidence = 0.95, credits_markers_algorithm = 'credits-chapter:v1'
		WHERE id = $1`, file.ID)
	provider := AutoContributor{Provider: fixture.provider, MinConfidence: 0.9, RequiredExternalIDs: []string{ExternalIDKeyTMDB}}
	for _, tc := range []struct {
		partTotal any
		want      bool
	}{{nil, true}, {1, true}, {2, false}} {
		fixture.exec(t, `UPDATE media_files SET presentation_part_total = $2 WHERE id = $1`, file.ID, tc.partTotal)
		page, err := fixture.store.CandidateLocalMarkerFiles(context.Background(), MarkerKindCredits, []AutoContributor{provider}, nil, 10_000)
		if err != nil {
			t.Fatalf("CandidateLocalMarkerFiles: %v", err)
		}
		offered := slices.ContainsFunc(page, func(c ContributionCandidate) bool { return c.FileID == file.ID })
		if offered != tc.want {
			t.Errorf("part total %v: offered = %t, want %t", tc.partTotal, offered, tc.want)
		}
	}

	// The part total is now 2. The task holds a file it loaded before that,
	// and a scan can record the split while it waits to send.
	file.Duration, file.SeasonNumber, file.EpisodeNumber = 1800, 1, 9
	file.CreditsStart, file.CreditsEnd = floatPtr(1700), floatPtr(1790)
	file.CreditsMarkersSource, file.CreditsMarkersAlgorithm = strPtr(models.MarkerSourceScanner), strPtr("credits-chapter:v1")
	file.CreditsMarkersConfidence = floatPtr(0.95)
	sub := &fakeSubmitter{id: fixture.provider}
	reg := NewRegistry(nil)
	_ = reg.Register(sub)
	svc := NewContributionService(reg, NewDBExternalIDResolver(fixture.pool),
		fakeConfig{sub.id: {Provider: sub.id, ContributeEnabled: true, ContributeAutoLocal: true}}, fixture.store, nil)
	share := func(auto bool, want string) {
		t.Helper()
		outcomes, err := svc.ContributeFile(context.Background(), file, ContributeOptions{Segments: []MarkerKind{MarkerKindCredits}, Auto: auto})
		if err != nil {
			t.Fatalf("ContributeFile: %v", err)
		}
		if len(outcomes) != 1 || outcomes[0].Status != want {
			t.Errorf("auto %t: outcomes = %+v, want one %s", auto, outcomes, want)
		}
	}
	share(true, OutcomeStatusSkipped)
	share(false, SubmissionStatusPending)
}

// A movie is contributed the way an episode is: detected credits on a movie
// file are listed for a provider that has every ID it requires, claimed on a
// target with no coordinates, and submitted as a movie.
func TestContributionStoreContributesDetectedMovieMarkers(t *testing.T) {
	fixture := newContributionStoreFixture(t)
	ctx := context.Background()
	file := fixture.seedMovieFile(t, "movie-auto")
	fixture.exec(t, `UPDATE media_items SET tvdb_id = '' WHERE content_id = $1`, file.ContentID)
	fixture.exec(t, `
		UPDATE media_files SET credits_start = 1700, credits_end = 1790, credits_markers_source = 'scanner',
		       credits_markers_confidence = 0.95, credits_markers_algorithm = 'credits-chapter:v1'
		WHERE id = $1`, file.ID)

	offered := func(required string) bool {
		t.Helper()
		provider := AutoContributor{Provider: fixture.provider, MinConfidence: 0.9, RequiredExternalIDs: []string{required}}
		page, err := fixture.store.CandidateLocalMarkerFiles(ctx, MarkerKindCredits, []AutoContributor{provider}, nil, 10_000)
		if err != nil {
			t.Fatalf("CandidateLocalMarkerFiles: %v", err)
		}
		return slices.ContainsFunc(page, func(c ContributionCandidate) bool { return c.FileID == file.ID })
	}
	if offered(ExternalIDKeyTVDB) {
		t.Fatal("a movie missing a required ID is offered")
	}
	fixture.exec(t, `UPDATE media_files SET presentation_part_total = 2 WHERE id = $1`, file.ID)
	if offered(ExternalIDKeyTMDB) {
		t.Fatal("one part of a multi-part movie is offered")
	}
	fixture.exec(t, `UPDATE media_files SET presentation_part_total = NULL WHERE id = $1`, file.ID)
	if !offered(ExternalIDKeyTMDB) {
		t.Fatal("a detected movie marker is not offered")
	}

	sub := &fakeSubmitter{id: fixture.provider}
	reg := NewRegistry(nil)
	_ = reg.Register(sub)
	svc := NewContributionService(reg, NewDBExternalIDResolver(fixture.pool),
		fakeConfig{sub.id: {Provider: sub.id, ContributeEnabled: true, ContributeAutoLocal: true}}, fixture.store, nil)
	file.CreditsStart, file.CreditsEnd = floatPtr(1700), floatPtr(1790)
	file.CreditsMarkersSource, file.CreditsMarkersConfidence = strPtr(models.MarkerSourceScanner), floatPtr(0.95)
	file.CreditsMarkersAlgorithm = strPtr("credits-chapter:v1")
	if outcomes, err := svc.ContributeFile(ctx, file, ContributeOptions{Segments: []MarkerKind{MarkerKindCredits}, Auto: true}); err != nil ||
		len(outcomes) != 1 || outcomes[0].Status != SubmissionStatusPending {
		t.Fatalf("movie contribution = %+v, %v; want one pending submission", outcomes, err)
	}
	if len(sub.submitted) != 1 || sub.submitted[0].Kind != ItemKindMovie {
		t.Fatalf("submissions = %+v, want one movie submission", sub.submitted)
	}
	var targetKey string
	if err := fixture.pool.QueryRow(ctx, `SELECT target_key FROM marker_contributions WHERE media_file_id = $1 AND provider = $2`,
		file.ID, sub.id).Scan(&targetKey); err != nil {
		t.Fatalf("read claim: %v", err)
	}
	if targetKey != "movie|tmdb:1396|0|0|credits-chapter:v1" {
		t.Fatalf("target key = %q, want the movie's own target", targetKey)
	}
	// The claim settles the movie, so the next run does not offer it again.
	if offered(ExternalIDKeyTMDB) {
		t.Fatal("a claimed movie marker is offered again")
	}
}
