package intromarkers

import (
	"reflect"
	"testing"
	"time"

	"github.com/Silo-Server/silo-server/internal/markers"
	"github.com/Silo-Server/silo-server/internal/models"
)

// setSubtitles gives c the subtitle inventory of the stored track and sidecar
// lists, as scanning its row does.
func setSubtitles(tb testing.TB, c *Candidate, tracks, external string) {
	tb.Helper()
	row := candidateRow{subtitles: []byte(tracks), sidecars: []byte(external)}
	if err := row.decode(); err != nil {
		tb.Fatal(err)
	}
	c.SubtitleInventory = row.candidate.SubtitleInventory
}

// signatureSeason is a season whose files take every branch of the season
// signatures: subtitles stored out of order and with separators in their
// fields, IDs that sort differently as text, titles that need quoting, a file
// without audio, an unusable tail, invalidated markers, a recap offset, a
// displaced correction, a provider pair, and a manual anchor.
func signatureSeason(tb testing.TB) []Candidate {
	tb.Helper()
	scanner, online, manual := models.MarkerSourceScanner, models.MarkerSourceOnline, models.MarkerSourceManual
	file := func(id int, episode string) Candidate {
		return Candidate{FileID: id, EpisodeID: episode, SeasonID: "season-1", MediaFolderID: 7, FileHash: "hash-" + episode,
			FileSize: 1<<33 + int64(id), DurationSeconds: 1422, CodecVideo: "hevc", CodecAudio: "aac"}
	}
	intro := func(c *Candidate, start, end float64, source, algorithm string) {
		c.IntroStart, c.IntroEnd, c.IntroMarkersSource, c.IntroMarkersAlgorithm = &start, &end, &source, &algorithm
	}

	plain := file(9, "ep1")
	plain.Chapters = []models.MediaChapter{chapter("Chapter 1", 0, 90.0005), chapter("03 – OP", 90.0005, 180.25), chapter("", 180.25, 1422)}

	subtitled := file(10, "ep2")
	invalidated := time.Date(2026, 3, 4, 5, 6, 7, 891234567, time.FixedZone("", 3600))
	subtitled.MarkersInvalidatedAt = &invalidated
	subtitled.DurationSeconds = 1421.9996
	subtitled.Chapters = []models.MediaChapter{chapter("Say \"hi\"\t\u00e9\u200b", 0, 700), chapter("\xffbad utf8", 700, 1421.9996)}
	setSubtitles(tb, &subtitled,
		`[{"index":12,"language":"en","codec":"subrip","title":"SDH","forced":false,"default":true,"hearing_impaired":true,"external":false},
		  {"index":3,"language":"pt-BR","codec":"ass","forced":true,"default":false,"hearing_impaired":false,"external":false}]`,
		`[{"path":"/media/Show, The/ep2:b.en.srt","language":"en","format":"srt","forced":false,"default":false,"hearing_impaired":false},
		  {"path":"/media/Show, The/ep2.de.ass","language":"de","format":"ass","title":"x","forced":true,"default":true,"hearing_impaired":true}]`)

	silent := file(100, "ep3")
	silent.CodecAudio, silent.CodecVideo, silent.FileHash = "", "ProRes", ""

	recap := file(11, "ep4")
	recap.Chapters = []models.MediaChapter{chapter("Recap", 0, 60), chapter("Intro", 60, 150), chapter("Part A", 150, 1422)}

	displaced := file(12, "ep5")
	intro(&displaced, 30.5, 120.5, scanner, markers.ChromaprintDisplacedAlgorithm)

	chaptered := file(13, "ep6")
	intro(&chaptered, 10, 100, scanner, ChapterAlgorithm)

	provider := file(14, "ep7")
	intro(&provider, 20, 80, online, "online:v1")
	provider.ProviderIntros = []models.MarkerSegment{
		{Kind: models.MarkerSegmentIntro, StartSeconds: 20, EndSeconds: 80},
		{Kind: models.MarkerSegmentIntro, StartSeconds: 100, EndSeconds: 160.4},
	}

	anchor := file(2, "ep8")
	intro(&anchor, 1.0004, 61.0006, manual, "manual:v1")

	heldOut := file(15, "ep9")
	intro(&heldOut, 5, 65, online, "online:v1")
	heldOut.Chapters = []models.MediaChapter{chapter("Part A", 0, 1422)}

	return []Candidate{plain, subtitled, silent, recap, displaced, chaptered, provider, anchor, heldOut}
}

// Season state stores these signatures, so a change to any of them analyzes
// every season of every library again on upgrade. Never update a value here:
// a signature that has to change needs AnalysisBehaviorVersion or
// CreditsBehaviorVersion and a decision to spend that work.
func TestStoredSeasonSignaturesDoNotChange(t *testing.T) {
	season := signatureSeason(t)
	intro := newCandidateGroup(season, kindIntro)
	credits := newCandidateGroup(season, kindCredits)
	for name, signature := range map[string]struct{ got, want string }{
		"files":               {InputSignature(season), "7d3bc30a8353b8e7200d7282ce3ca61979d07d9069e97389e9dce3de22e04c8d"},
		"no files":            {InputSignature(nil), "e3b0c44298fc1c149afbf4c8996fb92427ae41e4649b934ca495991b7852b855"},
		"intro group":         {groupInputSignature(intro), "bde645ad448875042ad6b6f63669feabf3919bde34a53eae7ece055da2d91773:held-out:no-audio=100:chapters=3d1db5d688982629:review=359dd11573237c97:opening-named:chapters-held-out:anchors=93aa331109b5494efea42ad70af62a450cb2d186b9449cfbf0e2ba0a8a5fe9e9:2:1.000:61.001"},
		"corrected intro":     {groupInputSignatureAfter(intro, map[int]bool{9: true, 13: true}), "bde645ad448875042ad6b6f63669feabf3919bde34a53eae7ece055da2d91773:held-out:no-audio=100:chapters=3d1db5d688982629:review=85f4266419d7f73d:opening-named:chapters-held-out:anchors=93aa331109b5494efea42ad70af62a450cb2d186b9449cfbf0e2ba0a8a5fe9e9:2:1.000:61.001"},
		"intro without extra": {groupInputSignature(newCandidateGroup(season[1:2], kindIntro)), "75fb68f990e74420381d121c6096acd45a95a39d7b3e910ad750790d23c77dd6:chapters=a55e052c4cd4551f"},
		"credits group":       {creditsInputSignature(credits.Candidates), "d72fbafe3a57d93984865bccc0a60acf94e1ea81bea4322d0a0c1316f1bfa65f:chapters=f29063aa29debea9"},
		"credits files":       {creditsFileSignature(credits.Candidates), "d72fbafe3a57d93984865bccc0a60acf94e1ea81bea4322d0a0c1316f1bfa65f"},
	} {
		if signature.got != signature.want {
			t.Errorf("%s signature = %q, want the stored %q", name, signature.got, signature.want)
		}
	}
}

// Rows decode their JSON into memory the page reuses. A track, sidecar, or
// chapter that leaves a field out, as older probes and omitted defaults do,
// must not take the value the row before it had there: that would change the
// file's season group and its stored signature.
func TestCandidateRowsDoNotLeakIntoTheNext(t *testing.T) {
	full := candidateRow{
		audio:     []byte(`[{"language":"en","default":false},{"language":"ja","default":true}]`),
		subtitles: []byte(`[{"index":3,"language":"en","codec":"ass","forced":true,"default":true,"hearing_impaired":true}]`),
		sidecars:  []byte(`[{"path":"/a.srt","language":"en","format":"srt","forced":true,"default":true,"hearing_impaired":true}]`),
		chapters:  []byte(`[{"title":"OP","start_seconds":30,"end_seconds":120}]`),
	}
	sparse := candidateRow{
		audio:     []byte(`[{"language":"de"},{"language":"fr"}]`),
		subtitles: []byte(`[{"index":4}]`),
		sidecars:  []byte(`[{"path":"/b.srt"}]`),
		chapters:  []byte(`[{"end_seconds":1500}]`),
	}
	if err := full.decode(); err != nil {
		t.Fatal(err)
	}
	reused := full
	reused.candidate = Candidate{}
	reused.audio, reused.subtitles, reused.sidecars, reused.chapters = sparse.audio, sparse.subtitles, sparse.sidecars, sparse.chapters
	if err := reused.decode(); err != nil {
		t.Fatal(err)
	}
	if err := sparse.decode(); err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(reused.candidate, sparse.candidate) {
		t.Fatalf("file read after another = %+v, want it as read alone %+v", reused.candidate, sparse.candidate)
	}
}
