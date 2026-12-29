package tasks

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"slices"
	"strconv"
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

// filmProvider answers markers by their film's number, which is its TMDB ID.
// It takes quota markers a day and answers the refused ones with a five-minute
// wait every time.
type filmProvider struct {
	id      string
	refuses func(film int) bool
	quota   int
	amend   bool
	down    bool

	asked, taken []int // today
	refuseIntro  bool
}

func (p *filmProvider) ID() string { return p.id }
func (p *filmProvider) FetchMarkers(context.Context, markers.Request) (markers.Result, error) {
	return markers.Result{}, nil
}
func (p *filmProvider) FetchUserStats(context.Context) (markers.UserStats, error) {
	return markers.UserStats{}, nil
}
func (p *filmProvider) SubmissionRequirements() markers.SubmissionRequirements {
	return markers.SubmissionRequirements{SupportsAmend: p.amend}
}
func (p *filmProvider) SubmitMarker(_ context.Context, req markers.SubmissionRequest) (markers.SubmissionResult, error) {
	film, err := strconv.Atoi(req.ExternalIDs[markers.ExternalIDKeyTMDB])
	if err != nil {
		return markers.SubmissionResult{}, err
	}
	if p.down {
		return markers.SubmissionResult{}, errors.New("HTTP 503")
	}
	p.asked = append(p.asked, film)
	switch {
	case (p.refuseIntro && req.Segment == markers.MarkerKindIntro) || p.refuses(film):
		return markers.SubmissionResult{}, &markers.RetryAfterError{Provider: p.id, RetryAfter: 5 * time.Minute}
	case len(p.taken) == p.quota:
		return markers.SubmissionResult{}, &markers.RetryAfterError{Provider: p.id, RetryAfter: 12 * time.Hour}
	}
	p.taken = append(p.taken, film)
	return markers.SubmissionResult{ID: fmt.Sprint("sub-", film), Status: markers.SubmissionStatusPending}, nil
}

type sharingConfig map[string]markers.ProviderConfig

func (c sharingConfig) Load(context.Context) (map[string]markers.ProviderConfig, error) {
	return c, nil
}

// sharingFilms is a database of films numbered from 1, each with one file. It
// loads only its own files, so markers other tests leave in the shared database
// never reach its providers.
type sharingFilms struct {
	pool     *pgxpool.Pool
	files    *scanner.FileRepository
	tag      string
	folderID int
	ids      []int
}

func newSharingFilms(t *testing.T) *sharingFilms {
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
	f := &sharingFilms{pool: pool, files: scanner.NewFileRepository(pool), tag: fmt.Sprintf("sharing-%d", time.Now().UnixNano())}
	if err := pool.QueryRow(ctx, `INSERT INTO media_folders (type, name) VALUES ('movies', $1) RETURNING id`, f.tag).Scan(&f.folderID); err != nil {
		t.Fatalf("seed media folder: %v", err)
	}
	t.Cleanup(func() {
		_, _ = pool.Exec(ctx, `DELETE FROM media_files WHERE media_folder_id = $1`, f.folderID)
		_, _ = pool.Exec(ctx, `DELETE FROM media_items WHERE content_id LIKE $1`, f.tag+"-%")
		_, _ = pool.Exec(ctx, `DELETE FROM media_folders WHERE id = $1`, f.folderID)
	})
	return f
}

// add seeds the next film with credits from source. They tie on confidence with
// every other film's, so untried ones are offered by film number.
func (f *sharingFilms) add(t *testing.T, source, algorithm string) {
	t.Helper()
	ctx := context.Background()
	film := len(f.ids) + 1
	contentID := fmt.Sprintf("%s-%d", f.tag, film)
	if _, err := f.pool.Exec(ctx, `
		INSERT INTO media_items (content_id, type, title, status, genres, tmdb_id)
		VALUES ($1, 'movie', $1, 'matched', '{}'::text[], $2)`, contentID, strconv.Itoa(film)); err != nil {
		t.Fatalf("seed film: %v", err)
	}
	var id int
	if err := f.pool.QueryRow(ctx, `
		INSERT INTO media_files (media_folder_id, file_path, file_size, content_id, duration, credits_start, credits_end,
		                         credits_markers_source, credits_markers_confidence, credits_markers_algorithm)
		VALUES ($1, $2, 1, $3, 6000, 5700, 6000, $4, 0.95, $5)
		RETURNING id`, f.folderID, "/"+contentID+".mkv", contentID, source, algorithm).Scan(&id); err != nil {
		t.Fatalf("seed media file: %v", err)
	}
	f.ids = append(f.ids, id)
}

func (f *sharingFilms) GetByIDs(ctx context.Context, ids []int) ([]*models.MediaFile, error) {
	own := slices.DeleteFunc(slices.Clone(ids), func(id int) bool { return !slices.Contains(f.ids, id) })
	if len(own) == 0 {
		return nil, nil
	}
	return f.files.GetByIDs(ctx, own)
}

// sharing is the contribution service over providers, and a function that runs
// the task for a new day.
func (f *sharingFilms) sharing(t *testing.T, providers ...*filmProvider) (*markers.ContributionService, func()) {
	t.Helper()
	registry, config := markers.NewRegistry(nil), sharingConfig{}
	for _, p := range providers {
		if err := registry.Register(p); err != nil {
			t.Fatalf("register provider: %v", err)
		}
		config[p.id] = markers.ProviderConfig{Provider: p.id, ContributeEnabled: true, ContributeAutoLocal: true, ContributeMinConfidence: 0.9}
	}
	store := markers.NewContributionStore(f.pool)
	service := markers.NewContributionService(registry, markers.NewDBExternalIDResolver(f.pool), config, store, slog.New(slog.DiscardHandler))
	day := 0
	return service, func() {
		t.Helper()
		day++
		for _, p := range providers {
			p.asked, p.taken = nil, nil
		}
		task := NewContributeMarkersTask(service, store, f)
		task.wait = func(context.Context, time.Duration) error { return nil }
		progress := &sharingProgress{}
		// A day on which nothing is taken ends in an error.
		_ = task.Execute(context.Background(), progress)
		for i, p := range providers {
			t.Logf("day %d: provider %d was asked %v and took %v, result %s", day, i+1, p.asked, p.taken, progress.data)
			// A marker that fails is offered again by a later page.
			if films := slices.Sorted(slices.Values(p.asked)); len(slices.Compact(films)) != len(p.asked) {
				t.Errorf("day %d: provider %d was asked twice about a film: %v", day, i+1, p.asked)
			}
		}
	}
}

// Markers a provider refuses on every run must not collect at the front of the
// queue and end each run before the markers after them, and a provider that
// refuses everything must not hold back another one.
func TestContributeMarkersSharesAroundRefusedMarkersDB(t *testing.T) {
	films := newSharingFilms(t)
	for range 24 {
		films.add(t, models.MarkerSourceScanner, "credits-audio:video:v2")
	}
	refused := func(film int) bool { return film <= 20 && film%2 == 0 }
	blocked := &filmProvider{id: films.tag + "-blocked", refuses: func(int) bool { return true }}
	picky := &filmProvider{id: films.tag + "-picky", refuses: refused, quota: 3}
	_, runDay := films.sharing(t, blocked, picky)

	// 14 films are left to share at three a day.
	shared := map[int]bool{}
	for day, want := range []int{3, 3, 3, 3, 2} {
		runDay()
		if len(picky.taken) != want {
			t.Errorf("day %d: provider took %v, want %d films", day+1, picky.taken, want)
		}
		for _, film := range picky.taken {
			shared[film] = true
		}
		if len(blocked.asked) != 9 {
			t.Errorf("day %d: blocked provider was asked %d times, want 9", day+1, len(blocked.asked))
		}
	}
	for film := 1; film <= 24; film++ {
		if shared[film] == refused(film) {
			t.Errorf("film %d shared = %t", film, shared[film])
		}
	}

	// The ten refused ones take turns, though a run gives up after nine.
	asked := map[int]bool{}
	for range 2 {
		runDay()
		for _, film := range picky.asked {
			asked[film] = true
		}
	}
	if len(asked) != 10 {
		t.Errorf("two days later the provider was asked again about %d films, want all 10 refused ones", len(asked))
	}
}

// Refused manual markers must leave detected ones their turn in the same run,
// and take turns themselves, whether the provider supports amend or not.
func TestContributeMarkersRotatesManualMarkersDB(t *testing.T) {
	t.Run("refused intro does not block credits on the same file", func(t *testing.T) {
		films := newSharingFilms(t)
		films.add(t, models.MarkerSourceManual, markers.ManualAlgorithm)
		ctx := t.Context()
		if _, err := films.pool.Exec(ctx, `
			UPDATE media_files SET intro_start = 10, intro_end = 70,
				intro_markers_source = 'manual', intro_markers_algorithm = 'manual:v1'
			WHERE id = $1`, films.ids[0]); err != nil {
			t.Fatal(err)
		}
		p := &filmProvider{id: films.tag, refuses: func(int) bool { return false }, quota: 10, amend: true, down: true}
		service, _ := films.sharing(t, p)
		files, err := films.GetByIDs(ctx, films.ids)
		if err != nil || len(files) != 1 {
			t.Fatalf("load film: %v, %v", files, err)
		}
		if _, err := service.ContributeFile(ctx, files[0], markers.ContributeOptions{}); err != nil {
			t.Fatal(err)
		}
		p.down, p.refuseIntro = false, true
		task := NewContributeMarkersTask(service, markers.NewContributionStore(films.pool), films)
		task.wait = func(context.Context, time.Duration) error { return nil }
		_ = task.Execute(ctx, &sharingProgress{})
		if len(p.asked) != 2 || !slices.Equal(p.taken, []int{1}) {
			t.Fatalf("asked %v, took %v, want both segments offered and credits accepted", p.asked, p.taken)
		}
	})
	for _, amend := range []bool{false, true} {
		t.Run(fmt.Sprintf("amend=%t", amend), func(t *testing.T) {
			films := newSharingFilms(t)
			for range 10 {
				films.add(t, models.MarkerSourceManual, markers.ManualAlgorithm)
			}
			films.add(t, models.MarkerSourceScanner, "credits-audio:video:v2")
			provider := &filmProvider{id: films.tag, refuses: func(film int) bool { return film <= 9 }, quota: 100, amend: amend, down: true}
			service, runDay := films.sharing(t, provider)
			// The provider was down when films 1 to 10 were saved.
			for _, id := range films.ids[:10] {
				files, err := films.GetByIDs(context.Background(), []int{id})
				if err != nil || len(files) != 1 {
					t.Fatalf("load file: %d files, %v", len(files), err)
				}
				if _, err := service.ContributeFile(context.Background(), files[0], markers.ContributeOptions{}); err != nil {
					t.Fatalf("save marker: %v", err)
				}
			}
			provider.down = false

			runDay()
			if want := []int{1, 2, 3, 4, 5, 6, 7, 11}; !slices.Equal(provider.asked, want) {
				t.Errorf("day 1: provider was asked %v, want %v", provider.asked, want)
			}
			runDay()
			if want := []int{10}; !slices.Equal(provider.taken, want) {
				t.Errorf("day 2: provider took %v, want %v", provider.taken, want)
			}
		})
	}
}

// taken is the answer of a provider that takes the marker.
const taken time.Duration = -1

// sharingScript is a run's contribution service, candidates and files, on a
// clock that only the task's waits move. Like the service, it stops a file at
// the first provider that answers with a wait.
type sharingScript struct {
	t         *testing.T
	providers []string
	resends   map[string][]int
	credits   []int
	// answer is the wait provider answers its nth submission of file with, or
	// taken.
	answer func(provider string, file, n int) time.Duration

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
	var out []markers.FailedSubmissionContributor
	for _, p := range s.providers {
		out = append(out, markers.FailedSubmissionContributor{Provider: p})
	}
	return out, nil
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
		n := 0
		for _, id := range s.sent[p] {
			if id == file.ID {
				n++
			}
		}
		if answer := s.answer(p, file.ID, n); answer != taken {
			s.until[p] = s.now + answer
			o.Status, o.RetryAfter = markers.OutcomeStatusRateLimited, answer
			return append(out, o), nil
		}
		if s.held[p] == nil {
			s.held[p] = map[int]bool{}
		}
		s.held[p][file.ID] = true
		o.Status = markers.SubmissionStatusPending
		out = append(out, o)
	}
	return out, nil
}

func (s *sharingScript) CandidateLocalMarkerFiles(_ context.Context, kind markers.MarkerKind, _ []markers.AutoContributor, after *markers.ContributionCandidate, _ int) ([]markers.ContributionCandidate, error) {
	if kind != markers.MarkerKindCredits || after != nil {
		return nil, nil
	}
	var out []markers.ContributionCandidate
	for _, id := range s.credits {
		out = append(out, markers.ContributionCandidate{FileID: id})
	}
	return out, nil
}

func (s *sharingScript) CandidateManualCorrections(context.Context, []markers.AmendContributor, *markers.ContributionCandidate, int) ([]markers.ContributionCandidate, error) {
	return nil, nil
}

func (s *sharingScript) CandidateFailedManualSubmissions(_ context.Context, providers []markers.FailedSubmissionContributor, after *markers.ContributionCandidate, _ int) ([]markers.ContributionCandidate, error) {
	if after != nil {
		return nil, nil
	}
	var out []markers.ContributionCandidate
	for _, p := range providers {
		for _, id := range s.resends[p.Provider] {
			out = append(out, markers.ContributionCandidate{FileID: id, Provider: p.Provider, Segment: markers.MarkerKindCredits})
		}
	}
	return out, nil
}

func (s *sharingScript) GetByIDs(_ context.Context, ids []int) ([]*models.MediaFile, error) {
	var out []*models.MediaFile
	for _, id := range ids {
		out = append(out, &models.MediaFile{ID: id})
	}
	return out, nil
}

// A run that goes on after a provider asked it to wait must send that provider
// nothing until the wait is over, give up on it after nine failures in a row
// over all its passes, and leave every other provider's markers alone.
func TestContributeMarkersKeepsToProviderWaits(t *testing.T) {
	files := func(from, to int) []int {
		var out []int
		for id := from; id <= to; id++ {
			out = append(out, id)
		}
		return out
	}
	tests := []struct {
		name   string
		script sharingScript
		want   map[string][]int
	}{
		{
			name: "a provider that refuses everything is asked nine times in all",
			script: sharingScript{
				providers: []string{"a", "b"},
				resends:   map[string][]int{"a": files(1, 10), "b": files(11, 13)},
				credits:   files(21, 40),
				answer: func(provider string, _, _ int) time.Duration {
					if provider == "a" {
						return 5 * time.Minute
					}
					return taken
				},
			},
			want: map[string][]int{"a": append(files(1, 7), 21, 22), "b": append(files(11, 13), files(21, 40)...)},
		},
		{
			name: "refused resends cost neither the detected markers nor the next provider's resends",
			script: sharingScript{
				providers: []string{"a", "b"},
				resends:   map[string][]int{"a": files(1, 9), "b": files(11, 14)},
				credits:   files(21, 23),
				answer: func(_ string, file, _ int) time.Duration {
					if file <= 9 || file == 11 {
						return 5 * time.Minute
					}
					return taken
				},
			},
			want: map[string][]int{"a": append(files(1, 7), 21, 22, 23), "b": append(files(11, 14), 21, 22, 23)},
		},
		{
			// File 1 is always answered with a short wait, and each other file
			// once.
			name: "a marker that uses up the short waits leaves the next ones theirs",
			script: sharingScript{
				providers: []string{"a", "b"}, credits: files(1, 3),
				answer: func(provider string, file, n int) time.Duration {
					switch {
					case provider == "a" && file == 1:
						return time.Minute
					case n == 1:
						return 5 * time.Second
					}
					return taken
				},
			},
			want: map[string][]int{
				"a": append(slices.Repeat([]int{1}, contributionMaxRateLimitWaits+1), 2, 2, 3, 3),
				"b": {1, 1, 2, 2, 3, 3},
			},
		},
		{
			name: "short waits without end are bounded over the files",
			script: sharingScript{
				providers: []string{"a"}, credits: files(1, 20),
				answer: func(string, int, int) time.Duration { return 2 * time.Minute },
			},
			want: map[string][]int{"a": append(slices.Repeat([]int{1}, contributionMaxRateLimitWaits+1),
				2, 2, 3, 3, 4, 4, 5, 5, 6, 6, 7, 7, 8, 8, 9, 9)},
		},
		{
			// The limits of 2 and 10 minutes are the longest of their kind. A
			// longer one, or one without a time, is that provider's usage limit.
			name: "a usage limit ends only that provider's markers",
			script: sharingScript{
				providers: []string{"a", "b", "c"}, credits: files(1, 4),
				answer: func(provider string, file, n int) time.Duration {
					switch {
					case file == 1 && n == 1:
						return 2 * time.Minute
					case file == 2:
						return 10 * time.Minute
					case file == 3 && provider == "a":
						return 10*time.Minute + time.Second
					case file == 3 && provider == "b":
						return 0
					}
					return taken
				},
			},
			want: map[string][]int{"a": {1, 1, 2, 3}, "b": {1, 1, 2, 3}, "c": {1, 1, 2, 3, 4}},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			s := &tt.script
			s.t, s.until, s.held, s.sent = t, map[string]time.Duration{}, map[string]map[int]bool{}, map[string][]int{}
			task := NewContributeMarkersTask(s, s, s)
			task.wait = s.wait
			if err := task.Execute(context.Background(), &sharingProgress{}); err != nil && len(s.held) > 0 {
				t.Errorf("Execute = %v, though a provider took markers", err)
			}
			for _, p := range s.providers {
				if !slices.Equal(s.sent[p], tt.want[p]) {
					t.Errorf("sent %s files %v, want %v", p, s.sent[p], tt.want[p])
				}
			}
			t.Logf("waited %s", s.now)
		})
	}
}
