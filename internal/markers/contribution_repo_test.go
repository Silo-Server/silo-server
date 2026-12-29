package markers

import (
	"context"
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

// exec runs a statement and fails the test if it errors.
func (f contributionStoreFixture) exec(t *testing.T, query string, args ...any) {
	t.Helper()
	if _, err := f.pool.Exec(context.Background(), query, args...); err != nil {
		t.Fatalf("%s: %v", query, err)
	}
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

// A split episode's other part can be scanned after the first was analyzed as a
// whole episode, or an admin can mark one part. Those times are the part's, not
// the episode's, so no caller may send them and no nightly pass may offer them.
func TestContributionStoreLeavesOutPartsOfASplitEpisode(t *testing.T) {
	fixture := newContributionStoreFixture(t)
	ctx := context.Background()
	file := fixture.seedEpisodeFile(t, "split-episode", 1, 9)
	fixture.exec(t, `
		UPDATE media_files SET credits_start = 1700, credits_end = 1790, credits_markers_source = 'scanner',
		       credits_markers_confidence = 0.95, credits_markers_algorithm = 'credits-chapter:v1',
		       intro_start = 10, intro_end = 70, intro_markers_source = 'manual', intro_markers_algorithm = 'manual:v1'
		WHERE id = $1`, file.ID)
	// The intro's save reached no provider, so the daily task owes it a resend.
	fixture.exec(t, `
		INSERT INTO marker_contributions (media_file_id, provider, segment_kind, source, content_hash, target_key, status, claim_active)
		VALUES ($1, $2, 'intro', 'manual', 'failed', 'failed', 'error', false)`, file.ID, fixture.provider)
	setParts := func(total, start, end any) {
		t.Helper()
		fixture.exec(t, `UPDATE media_files SET presentation_part_total = $2, multi_episode_start = $3, multi_episode_end = $4 WHERE id = $1`, file.ID, total, start, end)
	}
	passes := map[string]func() ([]ContributionCandidate, error){
		"detected": func() ([]ContributionCandidate, error) {
			return fixture.store.CandidateLocalMarkerFiles(ctx, MarkerKindCredits, []AutoContributor{{Provider: fixture.provider, MinConfidence: 0.9}}, nil, 10_000)
		},
		"correction": func() ([]ContributionCandidate, error) {
			return fixture.store.CandidateManualCorrections(ctx, []AmendContributor{{Provider: fixture.provider}}, nil, 10_000)
		},
		"resend": func() ([]ContributionCandidate, error) {
			return fixture.store.CandidateFailedManualSubmissions(ctx, []FailedSubmissionContributor{{Provider: fixture.provider}}, nil, 10_000)
		},
	}
	for _, tc := range []struct {
		partTotal, start, end any
		want                  bool
	}{{nil, nil, nil, true}, {2, nil, nil, false}, {nil, 9, 10, false}} {
		setParts(tc.partTotal, tc.start, tc.end)
		for name, pass := range passes {
			page, err := pass()
			if err != nil {
				t.Fatalf("%s candidates: %v", name, err)
			}
			offered := slices.ContainsFunc(page, func(c ContributionCandidate) bool { return c.FileID == file.ID })
			if offered != tc.want {
				t.Errorf("scope %+v: %s offered = %t, want %t", tc, name, offered, tc.want)
			}
		}
	}

	// The file was read before the scan updated its range. The claim must
	// check the current row even for manual submissions.
	file.Duration, file.SeasonNumber, file.EpisodeNumber = 1800, 1, 9
	file.CreditsStart, file.CreditsEnd = floatPtr(1700), floatPtr(1790)
	file.CreditsMarkersSource, file.CreditsMarkersAlgorithm = strPtr(models.MarkerSourceScanner), strPtr("credits-chapter:v1")
	file.CreditsMarkersConfidence = floatPtr(0.95)
	sub := &fakeSubmitter{id: fixture.provider}
	reg := NewRegistry(nil)
	_ = reg.Register(sub)
	svc := NewContributionService(reg, NewDBExternalIDResolver(fixture.pool),
		fakeConfig{sub.id: {Provider: sub.id, ContributeEnabled: true}}, fixture.store, nil)
	share := func(status string) {
		t.Helper()
		outcomes, err := svc.ContributeFile(ctx, file, ContributeOptions{Segments: []MarkerKind{MarkerKindCredits}})
		if err != nil {
			t.Fatalf("ContributeFile: %v", err)
		}
		if len(outcomes) != 1 || outcomes[0].Status != status || (status == OutcomeStatusSkipped && outcomes[0].Reason == "") {
			t.Errorf("outcomes = %+v, want one %s", outcomes, status)
		}
	}
	share(OutcomeStatusSkipped)
	setParts(2, nil, nil)
	share(OutcomeStatusSkipped)
	setParts(nil, nil, nil)
	share(SubmissionStatusPending)
}
