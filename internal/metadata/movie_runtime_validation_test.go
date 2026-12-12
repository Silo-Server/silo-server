package metadata

import (
	"context"
	"errors"
	"maps"
	"slices"
	"testing"

	"github.com/Silo-Server/silo-server/internal/models"
)

type stubRuntimeMetadataProvider struct {
	slug          string
	searchResults []SearchResult
	metadata      map[string]*MetadataResult
	errs          map[string]error
}

func (p *stubRuntimeMetadataProvider) Slug() string       { return p.slug }
func (p *stubRuntimeMetadataProvider) Name() string       { return p.slug }
func (p *stubRuntimeMetadataProvider) ForTypes() []string { return []string{"movie", "series"} }

func (p *stubRuntimeMetadataProvider) Search(context.Context, SearchQuery) ([]SearchResult, error) {
	return p.searchResults, nil
}

func (p *stubRuntimeMetadataProvider) GetMetadata(_ context.Context, req MetadataRequest) (*MetadataResult, error) {
	id := req.ProviderIDs[p.slug]
	if id == "" {
		return nil, nil
	}
	if err, ok := p.errs[id]; ok {
		return nil, err
	}
	if res, ok := p.metadata[id]; ok {
		result := *res
		result.ProviderIDs = maps.Clone(res.ProviderIDs)
		return &result, nil
	}
	return nil, errors.New("404 not found")
}

func TestValidateMovieMatchByRuntime(t *testing.T) {
	t.Parallel()

	cand := func(title string, year int, id string) MatchCandidate {
		return NormalizeCandidatesForLanguage([]SearchResult{{
			Name: title, Year: year, Provider: testTMDBProvider,
			ProviderIDs: map[string]string{testTMDBProvider: id},
			Overview:    "Overview " + id, ImageURL: "https://image.example/" + id + ".jpg",
		}}, "movie", "en")[0]
	}

	t.Run("picks second candidate whose runtime matches the file", func(t *testing.T) {
		t.Parallel()
		hints := &MatchHints{Title: "Signal", Year: 2022, Type: "movie", DurationSeconds: 71 * 60}
		candidates := []MatchCandidate{
			cand("Signal", 2022, "810001"),
			cand("Signal", 2022, "810002"),
		}
		provider := &stubRuntimeMetadataProvider{
			slug: testTMDBProvider,
			metadata: map[string]*MetadataResult{
				"810001": {HasMetadata: true, Title: "Signal", Year: 2022, Runtime: 97},
				"810002": {HasMetadata: true, Title: "Signal", Year: 2022, Runtime: 76},
			},
		}

		winner, errs := ValidateMovieMatchByRuntime(context.Background(), hints, candidates, []Provider{provider}, "en")
		if len(errs) != 0 {
			t.Fatalf("unexpected errs: %v", errs)
		}
		if winner == nil || winner.ProviderIDs[testTMDBProvider] != "810002" {
			t.Fatalf("winner = %+v, want tmdb 810002", winner)
		}
		if !slices.Contains(winner.MatchReasons, "movie_runtime_corroboration") {
			t.Fatalf("match reasons = %v, want movie_runtime_corroboration", winner.MatchReasons)
		}
	})

	t.Run("distinguishes feature film and short film in both directions", func(t *testing.T) {
		t.Parallel()
		candidates := []MatchCandidate{
			cand("Arrival", 2016, "329865"),
			cand("Arrival", 2016, "472349"),
		}
		provider := &stubRuntimeMetadataProvider{
			slug: testTMDBProvider,
			metadata: map[string]*MetadataResult{
				"329865": {HasMetadata: true, Title: "Arrival", Year: 2016, Runtime: 116},
				"472349": {HasMetadata: true, Title: "Arrival", Year: 2016, Runtime: 14},
			},
		}

		feature, _ := ValidateMovieMatchByRuntime(context.Background(),
			&MatchHints{Title: "Arrival", Year: 2016, Type: "movie", DurationSeconds: 116 * 60},
			candidates, []Provider{provider}, "en")
		if feature == nil || feature.ProviderIDs[testTMDBProvider] != "329865" {
			t.Fatalf("feature winner = %+v, want 329865", feature)
		}

		shortFilm, _ := ValidateMovieMatchByRuntime(context.Background(),
			&MatchHints{Title: "Arrival", Year: 2016, Type: "movie", DurationSeconds: 14 * 60},
			candidates, []Provider{provider}, "en")
		if shortFilm == nil || shortFilm.ProviderIDs[testTMDBProvider] != "472349" {
			t.Fatalf("short film winner = %+v, want 472349", shortFilm)
		}
	})
}

func TestValidateMovieMatchByRuntime_ConservativeAmbiguity(t *testing.T) {
	t.Parallel()

	cand := func(title string, year int, id string) MatchCandidate {
		return NormalizeCandidatesForLanguage([]SearchResult{{
			Name: title, Year: year, Provider: testTMDBProvider,
			ProviderIDs: map[string]string{testTMDBProvider: id},
			Overview:    "Overview " + id, ImageURL: "https://image.example/" + id + ".jpg",
		}}, "movie", "en")[0]
	}

	t.Run("leaves tie ambiguous when both candidates fit the file runtime", func(t *testing.T) {
		t.Parallel()
		hints := &MatchHints{Title: "Harbor", Year: 2016, Type: "movie", DurationSeconds: 80*60 + 36}
		candidates := []MatchCandidate{
			cand("Harbor", 2016, "820001"),
			cand("Harbor", 2016, "820002"),
		}
		provider := &stubRuntimeMetadataProvider{
			slug: testTMDBProvider,
			metadata: map[string]*MetadataResult{
				"820001": {HasMetadata: true, Title: "Harbor", Year: 2016, Runtime: 80},
				"820002": {HasMetadata: true, Title: "Harbor", Year: 2016, Runtime: 83},
			},
		}

		winner, errs := ValidateMovieMatchByRuntime(context.Background(), hints, candidates, []Provider{provider}, "en")
		if len(errs) != 0 || winner != nil {
			t.Fatalf("got winner=%+v errs=%v, want ambiguous nil", winner, errs)
		}
	})

	t.Run("leaves tie ambiguous when a rival has unknown runtime", func(t *testing.T) {
		t.Parallel()
		hints := &MatchHints{Title: "Arrival", Year: 2016, Type: "movie", DurationSeconds: 116 * 60}
		candidates := []MatchCandidate{
			cand("Arrival", 2016, "329865"),
			cand("Arrival", 2016, "472349"),
		}
		provider := &stubRuntimeMetadataProvider{
			slug: testTMDBProvider,
			metadata: map[string]*MetadataResult{
				"329865": {HasMetadata: true, Title: "Arrival", Year: 2016, Runtime: 116},
				"472349": {HasMetadata: true, Title: "Arrival", Year: 2016, Runtime: 0},
			},
		}

		winner, errs := ValidateMovieMatchByRuntime(context.Background(), hints, candidates, []Provider{provider}, "en")
		if len(errs) != 0 || winner != nil {
			t.Fatalf("got winner=%+v errs=%v, want ambiguous nil", winner, errs)
		}
	})

	t.Run("leaves tie ambiguous on transient provider error", func(t *testing.T) {
		t.Parallel()
		hints := &MatchHints{Title: "Arrival", Year: 2016, Type: "movie", DurationSeconds: 116 * 60}
		candidates := []MatchCandidate{
			cand("Arrival", 2016, "329865"),
			cand("Arrival", 2016, "472349"),
		}
		provider := &stubRuntimeMetadataProvider{
			slug: testTMDBProvider,
			metadata: map[string]*MetadataResult{
				"329865": {HasMetadata: true, Title: "Arrival", Year: 2016, Runtime: 116},
			},
			errs: map[string]error{
				"472349": errors.New("timeout"),
			},
		}

		winner, errs := ValidateMovieMatchByRuntime(context.Background(), hints, candidates, []Provider{provider}, "en")
		if winner != nil || len(errs) == 0 {
			t.Fatalf("got winner=%+v errs=%v, want nil winner and error", winner, errs)
		}
	})
}

func TestMovieRuntimeGuards(t *testing.T) {
	t.Parallel()

	if !movieAliasRuntimeIncompatible(58*60+42, 96) {
		t.Fatal("expected 58.7m file vs 96m alias candidate to be rejected")
	}
	if movieAliasRuntimeIncompatible(178*60, 228) {
		t.Fatal("expected extended cut (+28%) to stay compatible")
	}
	if movieAliasRuntimeIncompatible(100*60, 135) || !movieAliasRuntimeIncompatible(100*60, 136) {
		t.Fatal("expected the +35% boundary to stay compatible and +36% to be incompatible")
	}
	if movieAliasRuntimeIncompatible(0, 96) || movieAliasRuntimeIncompatible(90*60, 0) {
		t.Fatal("unknown duration or runtime must not reject")
	}

	if !movieFeatureShortMismatch(97*60+24, 26) {
		t.Fatal("expected 97.4m feature vs 26m short to be rejected")
	}
	if !movieFeatureShortMismatch(20*60, 95) {
		t.Fatal("expected 20m short vs 95m feature to be rejected")
	}
	if movieFeatureShortMismatch(178*60, 228) || movieFeatureShortMismatch(144*60, 194) {
		t.Fatal("expected feature extended cuts not to trigger feature/short mismatch")
	}
}

func TestMovieRuntimeValidationPreservesLaterErrors(t *testing.T) {
	t.Parallel()
	const title = "Signal"
	const year = 2022
	hints := &MatchHints{Title: title, Year: year, Type: matchContentTypeMovie, DurationSeconds: 80 * 60}
	candidates := NormalizeCandidates([]SearchResult{
		{Name: title, Year: year, Provider: testTVDBProvider, ProviderIDs: map[string]string{testTVDBProvider: "820001"}},
		{Name: title, Year: year, Provider: testTMDBProvider, ProviderIDs: map[string]string{testTMDBProvider: "820002"}},
		{Name: title, Year: year, Provider: testTMDBProvider, ProviderIDs: map[string]string{testTMDBProvider: "820003"}},
	}, matchContentTypeMovie)
	permanent := errors.New("invalid detail response")
	provider := &stubRuntimeMetadataProvider{slug: testTMDBProvider, errs: map[string]error{
		"820002": permanent,
		"820003": context.DeadlineExceeded,
	}}
	winner, errs := ValidateMovieMatchByRuntime(t.Context(), hints, candidates, []Provider{provider}, "en")
	if winner != nil || len(errs) != 2 || !errors.Is(errs[0], permanent) || !errors.Is(errs[1], context.DeadlineExceeded) {
		t.Fatalf("winner = %+v, errors = %v, want both errors and no winner", winner, errs)
	}
	if decision := buildMatchDecision(hints, candidates, winner, false, errs); decision.Outcome != MatchOutcomeProviderTransient {
		t.Fatalf("outcome = %s, want provider transient", decision.Outcome)
	}
}

func TestMovieRuntimeValidationRequiresAgreementAcrossProviders(t *testing.T) {
	t.Parallel()
	const title = "Signal"
	const year = 2022
	hints := &MatchHints{Title: title, Year: year, Type: matchContentTypeMovie, DurationSeconds: 80 * 60}
	firstIDs := map[string]string{testTMDBProvider: "820001", testTVDBProvider: "820011"}
	secondIDs := map[string]string{testTMDBProvider: "820002", testTVDBProvider: "820012"}
	candidates := NormalizeCandidates([]SearchResult{
		{Name: title, Year: year, Provider: testTMDBProvider, ProviderIDs: firstIDs},
		{Name: title, Year: year, Provider: testTVDBProvider, ProviderIDs: firstIDs},
		{Name: title, Year: year, Provider: testTMDBProvider, ProviderIDs: secondIDs},
		{Name: title, Year: year, Provider: testTVDBProvider, ProviderIDs: secondIDs},
	}, matchContentTypeMovie)

	for _, tc := range []struct {
		name    string
		runtime int
		matched bool
	}{
		{name: "another provider corroborates the rival", runtime: 80},
		{name: "another provider has no runtime"},
		{name: "both providers rule out the rival", runtime: 110, matched: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			tmdb := &stubRuntimeMetadataProvider{slug: testTMDBProvider, metadata: map[string]*MetadataResult{
				firstIDs[testTMDBProvider]:  {HasMetadata: true, Runtime: 80},
				secondIDs[testTMDBProvider]: {HasMetadata: true, Runtime: 110},
			}}
			tvdb := &stubRuntimeMetadataProvider{slug: testTVDBProvider, metadata: map[string]*MetadataResult{
				firstIDs[testTVDBProvider]:  {HasMetadata: true, Runtime: 80},
				secondIDs[testTVDBProvider]: {HasMetadata: true, Runtime: tc.runtime},
			}}
			for _, providers := range [][]Provider{{tmdb, tvdb}, {tvdb, tmdb}} {
				winner, errs := ValidateMovieMatchByRuntime(t.Context(), hints, candidates, providers, "en")
				if len(errs) != 0 || (winner != nil) != tc.matched || (winner != nil && winner.ProviderIDs[testTMDBProvider] != firstIDs[testTMDBProvider]) {
					t.Fatalf("%s first: winner = %+v, errors = %v, want match = %v", providers[0].Slug(), winner, errs, tc.matched)
				}
			}
		})
	}
}

func TestInitialMatchWithIncompleteRuntimeSearch(t *testing.T) {
	t.Parallel()
	const title = "Signal"
	const year = 2022
	for _, tc := range []struct {
		name    string
		partial bool
		outcome MatchOutcome
	}{
		{name: "complete search corroborates the match", outcome: MatchOutcomeMatched},
		{name: "remote search timeout defers the match", partial: true, outcome: MatchOutcomeProviderTransient},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			h := newTestHarness()
			const firstID, secondID = "820001", "820002"
			tmdb := &stubRuntimeMetadataProvider{
				slug: testTMDBProvider,
				searchResults: []SearchResult{
					{Name: title, Year: year, Provider: testTMDBProvider, ProviderIDs: map[string]string{testTMDBProvider: firstID}},
					{Name: title, Year: year, Provider: testTMDBProvider, ProviderIDs: map[string]string{testTMDBProvider: secondID}},
				},
				metadata: map[string]*MetadataResult{
					firstID:  {HasMetadata: true, Title: title, Year: year, Runtime: 80, ProviderIDs: map[string]string{testTMDBProvider: firstID}},
					secondID: {HasMetadata: true, Title: title, Year: year, Runtime: 110},
				},
			}
			providers := []Provider{tmdb}
			if tc.partial {
				providers = append(providers, transientRemote{slug: testTVDBProvider})
			}
			result, err := h.service.ProcessWithProviders(t.Context(), ProcessRequest{
				Hints: &MatchHints{Title: title, Year: year, Type: matchContentTypeMovie, DurationSeconds: 80 * 60},
				Mode:  ModeInitialMatch,
			}, providers)
			if err != nil || result == nil || result.Decision == nil || result.Decision.Outcome != tc.outcome || result.Updated == tc.partial {
				t.Fatalf("result = %+v, err = %v, want %s with updated = %v", result, err, tc.outcome, !tc.partial)
			}
		})
	}
}

func TestInitialMatchFeatureShortRuntimeGuard(t *testing.T) {
	t.Parallel()
	const title, year = "The Thing", 1982
	const tmdbID, tvdbID = "1091", "820012"
	for _, tc := range []struct {
		name         string
		presentation string
		nfo          bool
		stale        bool
		outcome      MatchOutcome
	}{
		{name: "one part does not supply the movie runtime", presentation: "multipart_movie", outcome: MatchOutcomeMatched},
		{name: "confirmed NFO identity takes precedence", nfo: true, outcome: MatchOutcomeMatched},
		{name: "title match is rejected on runtime", outcome: MatchOutcomeCandidateRejected},
		{name: "runtime rejection still records a provider 404", stale: true, outcome: MatchOutcomeCandidateRejected},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			h := newTestHarness()
			staleRepo := newFakeStaleIDRepo()
			h.service.staleIDRepo = staleRepo
			const contentID = "movie-Fixture"
			seedMovieItem(t, h, contentID, title, year)
			worker := &MatchWorker{service: h.service}
			req := worker.buildProcessRequestForGroup(t.Context(), &models.MediaFile{
				FilePath: "The Thing (1982).mkv", Duration: 20 * 60, PresentationKind: tc.presentation,
			}, &skeletonResult{ContentID: contentID, Title: title, Year: year, Type: matchContentTypeMovie}, nil)
			ids := map[string]string{testTMDBProvider: tmdbID, testTVDBProvider: tvdbID}
			remote := &remoteStubProvider{
				slug:          testTVDBProvider,
				searchResults: []SearchResult{{Name: title, Year: year, Provider: testTVDBProvider, ProviderIDs: ids}},
				metadata:      &MetadataResult{HasMetadata: true, Title: title, Year: year, Runtime: 95, ProviderIDs: ids},
			}
			var providers []Provider
			if tc.stale {
				providers = append(providers, verifiesThen404s{})
			}
			if tc.nfo {
				providers = append(providers, &localHintStubProvider{hints: map[string]string{testTVDBProvider: tvdbID}})
			}
			providers = append(providers, remote)
			result, err := h.service.ProcessWithProviders(t.Context(), req, providers)
			if err != nil || result == nil || result.Decision == nil || result.Decision.Outcome != tc.outcome {
				t.Fatalf("result = %+v, err = %v, want %s", result, err, tc.outcome)
			}
			if tc.outcome == MatchOutcomeCandidateRejected && (result.Updated || result.Decision.Rejection != MatchRejectionRuntimeMismatch || result.Decision.RequiredScore != 0) {
				t.Fatalf("result updated = %v, decision = %+v, want a runtime rejection without a score bar", result.Updated, result.Decision)
			}
			if tc.stale {
				stale, err := staleRepo.GetByContentID(t.Context(), contentID)
				if err != nil || len(stale) != 1 || stale[0].ProviderID != tmdbID {
					t.Fatalf("stale IDs = %v, err = %v, want rejected TMDB ID %s", stale, err, tmdbID)
				}
			}
		})
	}
}

func TestMovieRuntimeBeforeLiteralSpelling(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		title, other string
		alias        bool
	}{
		{"Signal", "El Mensaje", true}, {"Nine", "9", false},
	} {
		t.Run(tc.title, func(t *testing.T) {
			a := SearchResult{Name: tc.title, Year: 2022, Provider: testTMDBProvider, ProviderIDs: map[string]string{testTMDBProvider: "810001"}}
			b := SearchResult{Name: tc.other, Year: 2022, Provider: testTMDBProvider, ProviderIDs: map[string]string{testTMDBProvider: "810002"}}
			if tc.alias {
				b.TitleLanguage = "es"
				b.TitleAliases = []TitleAlias{{Title: tc.title, Language: "en"}}
			}
			tmdb := &stubRuntimeMetadataProvider{slug: testTMDBProvider, searchResults: []SearchResult{a, b},
				metadata: map[string]*MetadataResult{
					"810001": {HasMetadata: true, Title: a.Name, Year: 2022, Runtime: 145, ProviderIDs: a.ProviderIDs},
					"810002": {HasMetadata: true, Title: b.Name, Year: 2022, Runtime: 85, ProviderIDs: b.ProviderIDs, TitleAliases: b.TitleAliases},
				},
			}
			req := ProcessRequest{Mode: ModeInitialMatch, Language: "en", Hints: &MatchHints{Title: tc.title, Year: 2022, Type: "movie", DurationSeconds: 85 * 60}}
			result, err := newTestHarness().service.ProcessWithProviders(t.Context(), req, []Provider{tmdb})
			if err != nil || result == nil || !result.Updated || result.ContentID != "movie-tmdb-810002" {
				t.Fatalf("expected the 85 minute film, got %+v, %v", result, err)
			}
		})
	}
}

func TestMovieRuntimePreservesDurableIdentity(t *testing.T) {
	t.Parallel()
	const id, title, year = "movie-tmdb-810001", "Lake City", 2011
	const kept, rival = "810001", "810002"
	keptRow := []string{testTMDBProvider, kept}
	deadRow := []string{testTMDBProvider, rival}
	for _, tc := range []struct {
		name           string
		mode           RefreshMode
		status, column string
		durable, stale []string
	}{
		{name: "matched movie with no path ID", mode: ModeInitialMatch, status: "matched", durable: keptRow},
		{name: "matched movie with a conflicting column", mode: ModeInitialMatch, status: "matched", durable: keptRow, column: rival},
		{name: "retry with a conflicting column", mode: ModeScheduledRefresh, status: "unmatched", durable: keptRow, column: rival},
		{name: "ordinary refresh with a conflicting column", mode: ModeManualRefresh, status: "matched", durable: keptRow, column: rival},
		{name: "retry with a stale column", mode: ModeScheduledRefresh, status: "unmatched", durable: keptRow, column: "810003", stale: []string{testTMDBProvider, "810003"}},
		{name: "retry with a malformed column", mode: ModeScheduledRefresh, status: "unmatched", durable: keptRow, column: "0"},
		{name: "column only", mode: ModeScheduledRefresh, status: "matched", durable: []string{}, column: kept},
		{name: "column replaces a dead row", mode: ModeScheduledRefresh, status: "unmatched", durable: deadRow, stale: deadRow, column: kept},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			h := newTestHarness()
			repo, _ := seedProviderIdentity(t, h, &models.MediaItem{
				ContentID: id, Type: matchContentTypeMovie, Title: title, Year: year, Status: tc.status, TmdbID: tc.column,
			}, tc.durable, tc.stale)
			req := ProcessRequest{Mode: tc.mode, ContentID: id}
			if tc.mode == ModeInitialMatch {
				req.Hints = &MatchHints{Title: title, Year: year, Type: matchContentTypeMovie, DurationSeconds: 90 * 60}
			} else {
				h.fileRepo.setGroupFiles(1, 1, "lake", &models.MediaFile{ID: 1, MediaFolderID: 1, FilePath: "Lake City (2011).mkv", Duration: 90 * 60})
				h.fileRepo.contentIDs[1] = id
			}

			keptIDs, rivalIDs := map[string]string{testTMDBProvider: kept}, map[string]string{testTMDBProvider: rival}
			tmdb := &stubRuntimeMetadataProvider{
				slug: testTMDBProvider,
				searchResults: []SearchResult{
					{Name: title, Year: year, Provider: testTMDBProvider, ProviderIDs: keptIDs},
					{Name: title, Year: year, Provider: testTMDBProvider, ProviderIDs: rivalIDs},
				},
				metadata: map[string]*MetadataResult{
					kept:  {HasMetadata: true, Title: title, Year: year, Runtime: 14, ProviderIDs: keptIDs},
					rival: {HasMetadata: true, Title: title, Year: year, Runtime: 90, ProviderIDs: rivalIDs},
				},
			}
			result, err := h.service.ProcessWithProviders(t.Context(), req, []Provider{tmdb})
			if err != nil || result == nil || !result.Updated {
				t.Fatalf("matching existing movie: %+v, %v", result, err)
			}
			item, err := h.itemRepo.GetByID(t.Context(), id)
			if err != nil || item.TmdbID != kept || item.Runtime != 14 || repo.lastReplace[id][testTMDBProvider] != kept {
				t.Fatalf("expected the stored short film, got item %+v, IDs %v, err %v", item, repo.lastReplace[id], err)
			}
		})
	}
}

func TestScheduledRetryKeepsMovieRuntimeRejection(t *testing.T) {
	t.Parallel()
	h := newTestHarness()
	const id = "movie-runtime-retry"
	if err := h.itemRepo.Upsert(t.Context(), &models.MediaItem{ContentID: id, Type: "movie", Status: "unmatched", Title: "Lake City", Year: 2011}); err != nil {
		t.Fatal(err)
	}
	h.fileRepo.setGroupFiles(1, 1, "lake", &models.MediaFile{ID: 1, MediaFolderID: 1, FilePath: "Lake City (2011).mkv", Duration: 90 * 60})
	h.fileRepo.contentIDs[1] = id
	ids := map[string]string{testTMDBProvider: "810001"}
	provider := &remoteStubProvider{slug: testTMDBProvider,
		searchResults: []SearchResult{{Name: "Lake City", Year: 2011, Provider: testTMDBProvider, ProviderIDs: ids}},
		metadata:      &MetadataResult{HasMetadata: true, Title: "Lake City", Year: 2011, Runtime: 14, ProviderIDs: ids},
	}
	result, err := h.service.ProcessWithProviders(t.Context(), ProcessRequest{Mode: ModeScheduledRefresh, ContentID: id}, []Provider{provider})
	if err != nil || result == nil || result.Updated || result.Decision == nil || result.Decision.Rejection != MatchRejectionRuntimeMismatch {
		t.Fatalf("scheduled retry accepted a short for a feature: %+v, %v", result, err)
	}

	req := ProcessRequest{Mode: ModeScheduledRefresh, ContentID: id}
	result, err = h.service.ProcessWithProviders(t.Context(), req, []Provider{provider, transientRemote{slug: testTVDBProvider}})
	if err != nil || result == nil || result.Updated || result.Decision == nil || result.Decision.Outcome != MatchOutcomeProviderTransient {
		t.Fatalf("runtime mismatch during a provider outage: %+v, %v", result, err)
	}

	featureIDs := map[string]string{testTMDBProvider: "810002"}
	recovered := &stubRuntimeMetadataProvider{
		slug:          testTMDBProvider,
		searchResults: append(provider.searchResults, SearchResult{Name: "Lake City", Year: 2011, Provider: testTMDBProvider, ProviderIDs: featureIDs}),
		metadata:      map[string]*MetadataResult{"810001": provider.metadata, "810002": {HasMetadata: true, Title: "Lake City", Year: 2011, Runtime: 90, ProviderIDs: featureIDs}},
	}
	result, err = h.service.ProcessWithProviders(t.Context(), req, []Provider{recovered})
	if err != nil || result == nil || !result.Updated {
		t.Fatalf("scheduled retry did not resolve the runtime tie: %+v, %v", result, err)
	}
	item, err := h.itemRepo.GetByID(t.Context(), result.ContentID)
	if err != nil || item.TmdbID != "810002" {
		t.Fatalf("expected the ninety minute film, got %+v, %v", item, err)
	}
}
