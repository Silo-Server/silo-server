package companion

import (
	"fmt"
	"slices"
	"testing"
	"time"

	"github.com/Silo-Server/silo-server/internal/catalog"
	"github.com/Silo-Server/silo-server/internal/dialogue"
	"github.com/Silo-Server/silo-server/internal/models"
)

// fixtureInput is a fixed series: episodes 1-4 of season 1 come before the
// playing episode 5. Episode n's file has ID 10+n. Episode 3 has no subtitle
// text, so it reads from its synopsis. Each call builds fresh values.
func fixtureInput() PlanInput {
	in := PlanInput{Kind: KindPreviously, Serves: map[int][]string{}, Languages: map[int][]string{}}
	for n := 1; n <= 5; n++ {
		id := fmt.Sprintf("e%d", n)
		in.Seasons.Current = append(in.Seasons.Current, catalog.RecapEpisode{
			ContentID: id, SeasonID: "season-1", Season: 1, Number: n, Synopsis: fmt.Sprintf("Synopsis %d.", n),
		})
		file := &models.MediaFile{ID: 10 + n, Duration: 1500}
		in.Files = append(in.Files, catalog.DialogueFile{File: file, EpisodeID: id, Season: 1, Episode: n})
		in.Serves[file.ID] = []string{id}
		if n != 3 {
			in.Languages[file.ID] = []string{"en"}
		}
	}
	in.Playing = in.Files[4]
	return in
}

// twoEpisodeInput is fixtureInput with episodes 2 and 3 in one file, 12, which
// the catalog lists once, under episode 2.
func twoEpisodeInput() PlanInput {
	in := fixtureInput()
	in.Files = slices.Delete(in.Files, 2, 3)
	in.Serves[12] = []string{"e2", "e3"}
	return in
}

// fixtureDescriptors are the transcript descriptors of the text sources.
func fixtureDescriptors() map[int]dialogue.Source {
	out := map[int]dialogue.Source{}
	for _, id := range []int{11, 12, 14} {
		out[id] = dialogue.Source{Chosen: &dialogue.SourceRef{Kind: dialogue.KindEmbedded, StreamIndex: id, ContentHash: "sha"}}
	}
	return out
}

func fixturePlan(t testing.TB) RecapPlan {
	t.Helper()
	plan, err := BuildPlan(fixtureInput())
	if err != nil || len(plan.Sources()) != 4 {
		t.Fatalf("BuildPlan = %d sources, %v; want 4", len(plan.Sources()), err)
	}
	return plan
}

func mustFingerprint(t *testing.T, in PlanInput, descriptors map[int]dialogue.Source) string {
	t.Helper()
	plan, err := BuildPlan(in)
	if err != nil {
		t.Fatalf("BuildPlan: %v", err)
	}
	fp, err := plan.Fingerprint(descriptors)
	if err != nil {
		t.Fatalf("Fingerprint: %v", err)
	}
	return fp
}

// TestFingerprintProperty checks what moves a fingerprint: any change to a
// source descriptor, a cut span, a synopsis or the prompt or transcript
// version, and nothing else.
func TestFingerprintProperty(t *testing.T) {
	base := mustFingerprint(t, fixtureInput(), fixtureDescriptors())
	differs := func(t *testing.T, what, got string) {
		t.Helper()
		if got == base {
			t.Fatalf("a changed %s leaves the fingerprint %s", what, base)
		}
	}

	t.Run("the same inputs give the same fingerprint", func(t *testing.T) {
		if got := mustFingerprint(t, fixtureInput(), fixtureDescriptors()); got != base {
			t.Fatalf("fingerprint = %s, want %s", got, base)
		}
	})

	t.Run("a changed source descriptor", func(t *testing.T) {
		descriptors := fixtureDescriptors()
		descriptors[12].Chosen.ContentHash = "edited"
		differs(t, "sidecar content hash", mustFingerprint(t, fixtureInput(), descriptors))

		descriptors = fixtureDescriptors()
		skipped := descriptors[11]
		skipped.Skipped = []dialogue.SourceRef{{Kind: dialogue.KindEmbedded, StreamIndex: 3}}
		descriptors[11] = skipped
		differs(t, "list of skipped sources", mustFingerprint(t, fixtureInput(), descriptors))
	})

	t.Run("a file replaced in place under the same track and time", func(t *testing.T) {
		in := fixtureInput()
		in.Files[1].File.FileHash = "another file"
		differs(t, "file hash", mustFingerprint(t, in, fixtureDescriptors()))
		replaced, err := BuildPlan(in)
		if err != nil {
			t.Fatalf("BuildPlan: %v", err)
		}
		descriptor := fixtureDescriptors()[12]
		before, _ := fixturePlan(t).DigestFingerprint(12, descriptor)
		if after, _ := replaced.DigestFingerprint(12, descriptor); after == before {
			t.Fatalf("a changed file hash leaves the digest fingerprint %s", before)
		}
	})

	t.Run("a changed cut span", func(t *testing.T) {
		in := fixtureInput()
		in.Files[1].File.MarkerSegments = []models.MarkerSegment{{Kind: models.MarkerSegmentPreview, StartSeconds: 1400, EndSeconds: 1500}}
		differs(t, "preview occurrence", mustFingerprint(t, in, fixtureDescriptors()))
	})

	t.Run("a changed synopsis", func(t *testing.T) {
		in := fixtureInput()
		in.Seasons.Current[2].Synopsis = "A different synopsis."
		differs(t, "synopsis", mustFingerprint(t, in, fixtureDescriptors()))
	})

	t.Run("a changed synopsis moves the digest of its own episode only", func(t *testing.T) {
		in := fixtureInput()
		in.Seasons.Current[1].Synopsis = "A different synopsis."
		changed, err := BuildPlan(in)
		if err != nil {
			t.Fatalf("BuildPlan: %v", err)
		}
		for id, wantMoved := range map[int]bool{11: false, 12: true} {
			before, _ := fixturePlan(t).DigestFingerprint(id, fixtureDescriptors()[id])
			if after, _ := changed.DigestFingerprint(id, fixtureDescriptors()[id]); (after != before) != wantMoved {
				t.Fatalf("digest fingerprint of file %d moved: %v, want %v", id, after != before, wantMoved)
			}
		}
	})

	t.Run("a changed synopsis of the second episode a file holds", func(t *testing.T) {
		digestOf := func(second string) string {
			in := twoEpisodeInput()
			in.Seasons.Current[2].Synopsis = second
			plan, err := BuildPlan(in)
			if err != nil {
				t.Fatalf("BuildPlan: %v", err)
			}
			fp, err := plan.DigestFingerprint(12, fixtureDescriptors()[12])
			if err != nil {
				t.Fatalf("DigestFingerprint: %v", err)
			}
			return fp
		}
		if before, after := digestOf("Synopsis 3."), digestOf("Another synopsis."); before == after {
			t.Fatalf("the digest fingerprint stays %s", before)
		}
	})

	t.Run("a changed prompt version", func(t *testing.T) {
		plan := fixturePlan(t)
		got, err := plan.fingerprint(fingerprintEnv{prompt: "another prompt", payload: liveEnv.payload}, fixtureDescriptors())
		if err != nil {
			t.Fatalf("fingerprint: %v", err)
		}
		differs(t, "prompt version", got)
	})

	t.Run("a changed transcript layout version", func(t *testing.T) {
		plan := fixturePlan(t)
		got, err := plan.fingerprint(fingerprintEnv{prompt: liveEnv.prompt, payload: liveEnv.payload + 1}, fixtureDescriptors())
		if err != nil {
			t.Fatalf("fingerprint: %v", err)
		}
		differs(t, "transcript layout version", got)
	})

	t.Run("every point of one file shares one fingerprint and every span counts", func(t *testing.T) {
		soFar := func(at time.Duration, spans ...models.MarkerSegment) string {
			file := &models.MediaFile{ID: 21, Duration: 3000, MarkerSegments: spans}
			in := PlanInput{
				Kind:      KindSoFar,
				Playing:   catalog.DialogueFile{File: file, EpisodeID: "e1", Season: 1, Episode: 1},
				At:        at,
				Languages: map[int][]string{file.ID: {"en"}},
			}
			return mustFingerprint(t, in, map[int]dialogue.Source{21: fixtureDescriptors()[11]})
		}
		later := models.MarkerSegment{Kind: models.MarkerSegmentRecap, StartSeconds: 900, EndSeconds: 1000}
		early, afterBoth := soFar(600*time.Second, later), soFar(1800*time.Second, later)
		if early != afterBoth {
			t.Fatalf("two points of one file have fingerprints %s and %s, want one", early, afterBoth)
		}
		if none := soFar(600 * time.Second); none == early {
			t.Fatalf("a recap occurrence after the point leaves the fingerprint %s; every occurrence of the file counts", none)
		}
	})

	t.Run("a digest follows the descriptor and cuts of its own file", func(t *testing.T) {
		plan := fixturePlan(t)
		descriptor := fixtureDescriptors()[12]
		got, err := plan.DigestFingerprint(12, descriptor)
		if err != nil {
			t.Fatalf("DigestFingerprint: %v", err)
		}
		edited := dialogue.Source{Chosen: &dialogue.SourceRef{Kind: dialogue.KindEmbedded, StreamIndex: 12, ContentHash: "edited"}}
		if other, _ := plan.DigestFingerprint(12, edited); other == got {
			t.Fatalf("a changed descriptor leaves the digest fingerprint %s", got)
		}
		in := fixtureInput()
		in.Files[1].File.MarkerSegments = []models.MarkerSegment{{Kind: models.MarkerSegmentRecap, StartSeconds: 10, EndSeconds: 90}}
		cut, err := BuildPlan(in)
		if err != nil {
			t.Fatalf("BuildPlan: %v", err)
		}
		if other, _ := cut.DigestFingerprint(12, descriptor); other == got {
			t.Fatalf("a recap occurrence leaves the digest fingerprint %s", got)
		}
		if _, err := plan.DigestFingerprint(13, descriptor); err == nil {
			t.Fatalf("a synopsis-only source has a digest fingerprint")
		}
	})
}
