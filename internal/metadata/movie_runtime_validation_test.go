package metadata

import (
	"context"
	"errors"
	"slices"
	"testing"
)

type stubRuntimeMetadataProvider struct {
	slug     string
	metadata map[string]*MetadataResult
	errs     map[string]error
}

func (p *stubRuntimeMetadataProvider) Slug() string       { return p.slug }
func (p *stubRuntimeMetadataProvider) Name() string       { return p.slug }
func (p *stubRuntimeMetadataProvider) ForTypes() []string { return []string{"movie", "series"} }

func (p *stubRuntimeMetadataProvider) GetMetadata(_ context.Context, req MetadataRequest) (*MetadataResult, error) {
	id := req.ProviderIDs[p.slug]
	if err, ok := p.errs[id]; ok {
		return nil, err
	}
	if res, ok := p.metadata[id]; ok {
		return res, nil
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
