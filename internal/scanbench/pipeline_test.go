package scanbench

import "testing"

func TestScorePipelineMatches(t *testing.T) {
	want := map[string]expectedFile{
		"/m/A/a.mkv":       {title: "A", provider: "1"},
		"/m/B/b.mkv":       {title: "B", provider: "2"},
		"/m/B/b 2160p.mkv": {title: "B", provider: "2"},
		"/m/U/u.mkv":       {title: "U"},
		"/t/S/s1e1.mkv":    {title: "S", provider: "3", season: 1, episode: 1},
	}
	correct := []pipelineFileMatch{
		{path: "/m/A/a.mkv", status: statusMatched, provider: "1"},
		{path: "/m/B/b.mkv", status: statusMatched, provider: "2"},
		{path: "/m/B/b 2160p.mkv", status: statusMatched, provider: "2"},
		{path: "/m/U/u.mkv", status: "unmatched"},
		{path: "/t/S/s1e1.mkv", status: statusMatched, provider: "3", season: 1, episode: 1},
	}
	right := PipelineAccuracy{ExpectedItems: 3, MatchedItems: 3, MatchPct: 100, ExpectedEpFiles: 1, LinkedEpFiles: 1}
	if got := *scorePipelineMatches(want, correct); got != right {
		t.Fatalf("correct catalog scored %+v, want %+v", got, right)
	}

	// A and B swapped, B's second version missing, the unknown title matched
	// and the episode on the wrong number.
	broken := []pipelineFileMatch{
		{path: "/m/A/a.mkv", status: statusMatched, provider: "2"},
		{path: "/m/B/b.mkv", status: statusMatched, provider: "1"},
		{path: "/m/U/u.mkv", status: statusMatched, provider: "9"},
		{path: "/t/S/s1e1.mkv", status: statusMatched, provider: "3", season: 1, episode: 2},
	}
	wrong := PipelineAccuracy{ExpectedItems: 3, WrongItems: 3, ExpectedEpFiles: 1, WrongEpFiles: 1, MissingFiles: 1, UnexpectedMatches: 1,
		Problems: "missing: b 2160p.mkv; unexpected: u.mkv; wrong: a.mkv; wrong: b.mkv; wrong: s1e1.mkv"}
	if got := *scorePipelineMatches(want, broken); got != wrong {
		t.Fatalf("broken catalog scored %+v, want %+v", got, wrong)
	}
}
