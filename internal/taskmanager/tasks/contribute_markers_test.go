package tasks

import (
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"os"
	"slices"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/Silo-Server/silo-server/internal/markers"
	"github.com/Silo-Server/silo-server/internal/models"
	"github.com/Silo-Server/silo-server/internal/scanner"
)

type sharingProgress struct{ data json.RawMessage }

func (p *sharingProgress) Report(float64, string)          {}
func (p *sharingProgress) SetResultData(d json.RawMessage) { p.data = d }

// quotaProvider takes quota markers a day, except the one for refused, which
// it answers with a five-minute wait every time.
type quotaProvider struct {
	id      string
	refused string
	quota   int
	taken   []string // TMDB IDs taken today
}

func (p *quotaProvider) ID() string { return p.id }
func (p *quotaProvider) FetchMarkers(context.Context, markers.Request) (markers.Result, error) {
	return markers.Result{}, nil
}
func (p *quotaProvider) FetchUserStats(context.Context) (markers.UserStats, error) {
	return markers.UserStats{}, nil
}
func (p *quotaProvider) SubmitMarker(_ context.Context, req markers.SubmissionRequest) (markers.SubmissionResult, error) {
	id := req.ExternalIDs[markers.ExternalIDKeyTMDB]
	switch {
	case id == p.refused:
		return markers.SubmissionResult{}, &markers.RetryAfterError{Provider: p.id, RetryAfter: 5 * time.Minute}
	case len(p.taken) == p.quota:
		return markers.SubmissionResult{}, &markers.RetryAfterError{Provider: p.id, RetryAfter: 12 * time.Hour}
	}
	p.taken = append(p.taken, id)
	return markers.SubmissionResult{ID: "sub-" + id, Status: markers.SubmissionStatusPending}, nil
}

type sharingConfig map[string]markers.ProviderConfig

func (c sharingConfig) Load(context.Context) (map[string]markers.ProviderConfig, error) {
	return c, nil
}

// ownFiles loads only the files the test seeded, so markers other tests leave
// in the shared database never reach its provider.
type ownFiles struct {
	files *scanner.FileRepository
	ids   []int
}

func (l ownFiles) GetByIDs(ctx context.Context, ids []int) ([]*models.MediaFile, error) {
	own := slices.DeleteFunc(slices.Clone(ids), func(id int) bool { return !slices.Contains(l.ids, id) })
	if len(own) == 0 {
		return nil, nil
	}
	return l.files.GetByIDs(ctx, own)
}

// A provider that refuses one marker with a wait on every run, while it takes
// the others, must not keep the markers after it from ever being offered. The
// provider's daily limit still ends each run.
func TestContributeMarkersGetsPastARefusedMarkerDB(t *testing.T) {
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

	tag := fmt.Sprintf("refused-marker-%d", time.Now().UnixNano())
	provider := &quotaProvider{id: tag, refused: "2", quota: 3}
	var folderID int
	if err := pool.QueryRow(ctx, `INSERT INTO media_folders (type, name) VALUES ('movies', $1) RETURNING id`, tag).Scan(&folderID); err != nil {
		t.Fatalf("seed media folder: %v", err)
	}
	t.Cleanup(func() {
		_, _ = pool.Exec(ctx, `DELETE FROM marker_contributions WHERE provider = $1`, tag)
		_, _ = pool.Exec(ctx, `DELETE FROM media_files WHERE media_folder_id = $1`, folderID)
		_, _ = pool.Exec(ctx, `DELETE FROM media_items WHERE content_id LIKE $1`, tag+"-%")
		_, _ = pool.Exec(ctx, `DELETE FROM media_folders WHERE id = $1`, folderID)
	})
	// Twelve movies with TMDB IDs 1 to 12. Their credits tie on confidence, so
	// a run offers them in that order.
	files := ownFiles{files: scanner.NewFileRepository(pool)}
	for i := 1; i <= 12; i++ {
		contentID := fmt.Sprintf("%s-%d", tag, i)
		if _, err := pool.Exec(ctx, `
			INSERT INTO media_items (content_id, type, title, status, genres, tmdb_id)
			VALUES ($1, 'movie', $1, 'matched', '{}'::text[], $2)`, contentID, fmt.Sprint(i)); err != nil {
			t.Fatalf("seed movie: %v", err)
		}
		var id int
		if err := pool.QueryRow(ctx, `
			INSERT INTO media_files (media_folder_id, file_path, file_size, content_id, duration, credits_start, credits_end,
			                         credits_markers_source, credits_markers_confidence, credits_markers_algorithm)
			VALUES ($1, $2, 1, $3, 6000, 5700, 6000, 'scanner', 0.95, 'credits-audio:video:v2')
			RETURNING id`, folderID, "/"+contentID+".mkv", contentID).Scan(&id); err != nil {
			t.Fatalf("seed media file: %v", err)
		}
		files.ids = append(files.ids, id)
	}

	registry := markers.NewRegistry(nil)
	if err := registry.Register(provider); err != nil {
		t.Fatalf("register provider: %v", err)
	}
	config := sharingConfig{tag: {Provider: tag, ContributeEnabled: true, ContributeAutoLocal: true, ContributeMinConfidence: 0.9}}
	store := markers.NewContributionStore(pool)
	service := markers.NewContributionService(registry, markers.NewDBExternalIDResolver(pool), config, store, slog.New(slog.DiscardHandler))

	for day, want := range [][]string{{"1", "3", "4"}, {"5", "6", "7"}, {"8", "9", "10"}, {"11", "12"}, nil} {
		provider.taken = nil
		task := NewContributeMarkersTask(service, store, files)
		task.wait = func(context.Context, time.Duration) error { return nil }
		progress := &sharingProgress{}
		err := task.Execute(ctx, progress)
		t.Logf("run %d: provider took %v, result %s, error %v", day+1, provider.taken, progress.data, err)
		if !slices.Equal(provider.taken, want) {
			t.Errorf("run %d: provider took %v, want %v", day+1, provider.taken, want)
		}
		// The last run has only the refused marker left to offer.
		if (err != nil) != (want == nil) {
			t.Errorf("run %d: Execute = %v", day+1, err)
		}
	}
}

// sharingScript is a run's contribution service, candidates and files, on a
// clock that only the task's waits move. Like the service, it stops a file at
// the first provider that answers with a wait.
type sharingScript struct {
	t         *testing.T
	providers []string
	resends   []int
	credits   []int
	// answer is the wait provider answers file with, or 0 when it takes it.
	answer func(provider string, file int) time.Duration

	now   time.Duration
	until map[string]time.Duration
	held  map[string]map[int]bool // files each provider has
	sent  map[string][]int
}

func (s *sharingScript) wait(_ context.Context, d time.Duration) error {
	s.now += d
	return nil
}

func (s *sharingScript) AutoContributors(context.Context) ([]markers.AutoContributor, error) {
	var out []markers.AutoContributor
	for _, p := range s.providers {
		out = append(out, markers.AutoContributor{Provider: p})
	}
	return out, nil
}

func (s *sharingScript) AmendContributors(context.Context) ([]markers.AmendContributor, error) {
	return nil, nil
}

func (s *sharingScript) FailedSubmissionContributors(context.Context) ([]markers.FailedSubmissionContributor, error) {
	return []markers.FailedSubmissionContributor{{Provider: s.providers[0]}}, nil
}

func (s *sharingScript) ContributeFile(_ context.Context, file *models.MediaFile, opts markers.ContributeOptions) ([]markers.ContributionOutcome, error) {
	var out []markers.ContributionOutcome
	for _, p := range s.providers {
		if opts.Provider != "" && opts.Provider != p {
			continue
		}
		o := markers.ContributionOutcome{Provider: p, Segment: markers.MarkerKindCredits, Status: markers.OutcomeStatusSkipped}
		if s.held[p][file.ID] {
			out = append(out, o)
			continue
		}
		if s.now < s.until[p] {
			s.t.Errorf("file %d sent to %s %s before its wait was over", file.ID, p, s.until[p]-s.now)
		}
		s.sent[p] = append(s.sent[p], file.ID)
		if o.RetryAfter = s.answer(p, file.ID); o.RetryAfter > 0 {
			s.until[p] = s.now + o.RetryAfter
			o.Status = markers.OutcomeStatusRateLimited
			return append(out, o), nil
		}
		s.held[p][file.ID] = true
		o.Status = markers.SubmissionStatusPending
		out = append(out, o)
	}
	return out, nil
}

func (s *sharingScript) page(ids []int, after *markers.ContributionCandidate) []markers.ContributionCandidate {
	if after != nil {
		return nil
	}
	var out []markers.ContributionCandidate
	for _, id := range ids {
		out = append(out, markers.ContributionCandidate{FileID: id, Provider: s.providers[0], Segment: markers.MarkerKindCredits})
	}
	return out
}

func (s *sharingScript) CandidateLocalMarkerFiles(_ context.Context, kind markers.MarkerKind, _ []markers.AutoContributor, after *markers.ContributionCandidate, _ int) ([]markers.ContributionCandidate, error) {
	if kind != markers.MarkerKindCredits {
		return nil, nil
	}
	return s.page(s.credits, after), nil
}

func (s *sharingScript) CandidateManualCorrections(context.Context, []markers.AmendContributor, *markers.ContributionCandidate, int) ([]markers.ContributionCandidate, error) {
	return nil, nil
}

func (s *sharingScript) CandidateFailedManualSubmissions(_ context.Context, _ []markers.FailedSubmissionContributor, after *markers.ContributionCandidate, _ int) ([]markers.ContributionCandidate, error) {
	return s.page(s.resends, after), nil
}

func (s *sharingScript) GetByIDs(_ context.Context, ids []int) ([]*models.MediaFile, error) {
	var out []*models.MediaFile
	for _, id := range ids {
		out = append(out, &models.MediaFile{ID: id})
	}
	return out, nil
}

// A run that goes on after a provider asked it to wait must send that provider
// nothing until the wait is over, and must still end when the provider answers
// every marker that way.
func TestContributeMarkersKeepsToProviderWaits(t *testing.T) {
	files := func(from, to int) []int {
		var out []int
		for id := from; id <= to; id++ {
			out = append(out, id)
		}
		return out
	}
	always := func(string, int) time.Duration { return 5 * time.Minute }
	shortForFile1 := func(_ string, file int) time.Duration {
		if file == 1 {
			return time.Minute
		}
		return 0
	}
	tests := []struct {
		name   string
		script sharingScript
		want   map[string][]int
	}{
		{
			name:   "a provider that blocks the server ends the run at the ninth marker",
			script: sharingScript{providers: []string{"a"}, credits: files(1, 20), answer: always},
			want:   map[string][]int{"a": files(1, 9)},
		},
		{
			// b has every second file already, so a's answers are never nine
			// files in a row without another provider's.
			name: "another provider's answers neither shorten the wait nor keep the run going",
			script: sharingScript{
				providers: []string{"a", "b"}, credits: files(1, 40),
				held: map[string]map[int]bool{"b": {2: true, 4: true, 6: true, 8: true, 10: true, 12: true, 14: true, 16: true, 18: true}},
				answer: func(provider string, _ int) time.Duration {
					if provider == "b" {
						return 5 * time.Minute
					}
					return 0
				},
			},
			want: map[string][]int{"a": files(1, 17), "b": {1, 3, 5, 7, 9, 11, 13, 15, 17}},
		},
		{
			name: "a wait stays due after a resend pass ends on it",
			script: sharingScript{
				providers: []string{"a"}, resends: files(1, 10), credits: files(11, 13),
				answer: func(_ string, file int) time.Duration {
					if file <= 10 {
						return 5 * time.Minute
					}
					return 0
				},
			},
			want: map[string][]int{"a": append(files(1, 9), 11, 12, 13)},
		},
		{
			name:   "a marker always answered with a short wait does not end the run",
			script: sharingScript{providers: []string{"a"}, credits: files(1, 3), answer: shortForFile1},
			want:   map[string][]int{"a": append(slices.Repeat([]int{1}, contributionMaxRateLimitWaits+1), 2, 3)},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			s := &tt.script
			s.t, s.until, s.sent = t, map[string]time.Duration{}, map[string][]int{}
			if s.held == nil {
				s.held = map[string]map[int]bool{}
			}
			for _, p := range s.providers {
				if s.held[p] == nil {
					s.held[p] = map[int]bool{}
				}
			}
			task := NewContributeMarkersTask(s, s, s)
			task.wait = s.wait
			// A run nobody took a marker from ends in an error, which is not
			// what this test is about.
			_ = task.Execute(context.Background(), &sharingProgress{})
			for _, p := range s.providers {
				if !slices.Equal(s.sent[p], tt.want[p]) {
					t.Errorf("sent %s files %v, want %v", p, s.sent[p], tt.want[p])
				}
			}
		})
	}
}
