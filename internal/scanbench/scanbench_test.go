package scanbench_test

import (
	"testing"

	"github.com/Silo-Server/silo-server/internal/scanbench"
)

func TestDefaultMatchCorpusLoadsAndEvaluates(t *testing.T) {
	corpus, err := scanbench.LoadDefaultMatchCorpus()
	if err != nil {
		t.Fatalf("LoadDefaultMatchCorpus: %v", err)
	}
	if len(corpus.Cases) < 30 {
		t.Fatalf("expected rich default corpus, got %d cases", len(corpus.Cases))
	}
	seenIDs := make(map[string]struct{}, len(corpus.Cases))
	for _, mc := range corpus.Cases {
		if mc.ID == "" {
			t.Fatal("match case has empty id")
		}
		if _, dup := seenIDs[mc.ID]; dup {
			t.Fatalf("duplicate match case id %q", mc.ID)
		}
		seenIDs[mc.ID] = struct{}{}
	}

	res, err := scanbench.RunMatchSuite(corpus, 2)
	if err != nil {
		t.Fatalf("RunMatchSuite: %v", err)
	}
	if res.RuntimeUnavailable == 0 {
		for _, mc := range corpus.Cases {
			if mc.DurationSeconds <= 0 || mc.ExpectMatch.Outcome != "matched" {
				continue
			}
			winner, matched := runtimeSelection(mc)
			if !matched || winner != mc.ExpectMatch.ID {
				t.Errorf("%s: runtime selected %q, want %q", mc.ID, winner, mc.ExpectMatch.ID)
			}
		}
	}
	if res.TotalCases != len(corpus.Cases) {
		t.Fatalf("TotalCases=%d, want %d", res.TotalCases, len(corpus.Cases))
	}
	if res.ParseFailed != 0 {
		t.Fatalf("expected 0 parse failures on default corpus, got %d: %+v", res.ParseFailed, res.Misses)
	}
	if res.FalsePositives != 0 {
		t.Fatalf("expected 0 false positives on negative guardrail cases, got %d: %+v", res.FalsePositives, res.Misses)
	}
	if res.Wrong != 0 {
		t.Fatalf("expected 0 wrong matches on default corpus, got %d: %+v", res.Wrong, res.Misses)
	}
}

func runtimeSelection(mc scanbench.MatchCase) (string, bool) {
	_, _, _, winner, matched, _, _ := scanbench.EvaluateMatchCase(mc)
	if winner == nil {
		return "", false
	}
	return winner.ProviderIDs[mc.ExpectMatch.Provider], matched
}
