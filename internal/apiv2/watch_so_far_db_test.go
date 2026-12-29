package apiv2

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/Silo-Server/silo-server/internal/dialogue"
	"github.com/Silo-Server/silo-server/internal/playback"
)

// soFarWorld is a recap world with one episode whose file holds cues as its
// stored transcript. sidecar is the text of the file's sidecar, when its source
// is one.
func soFarWorld(t *testing.T, cues []dialogue.Cue, sidecar ...string) (*recapWorld, recapSeries) {
	t.Helper()
	pool := viewerAccessTestPool(t)
	file := plain
	if len(sidecar) > 0 {
		file = []recapFile{{resolution: "1080p", sidecar: sidecar[0]}}
	}
	s := seedRecapSeries(t, pool, "PG", 10, file)
	w := newRecapWorld(t, pool, recapViewers(s.library), newRecapProvider(t))
	w.readyCues(s, 0, 0, cues, sidecar...)
	return w, s
}

// readyCues stores the complete transcript of file j of episode i of s, holding
// cues. sidecar is the text of the file's sidecar, when its source is one.
func (w *recapWorld) readyCues(s recapSeries, i, j int, cues []dialogue.Cue, sidecar ...string) {
	w.t.Helper()
	var text []byte
	if len(sidecar) > 0 {
		text = []byte(sidecar[0])
	}
	dialogueFixture{pool: w.pool}.seedTranscript(w.t, s.episodes[i], s.files[i][j], cues, text)
}

// attemptAt stores a live playback attempt of profile at file whose last
// accepted progress sample is at position seconds.
func (w *recapWorld) attemptAt(profile string, file int, position float64) string {
	return w.attempt(profile, file, func(r *playback.AttemptRecordV3) {
		r.LastSample = &playback.ProgressSampleV3{Position: position}
	})
}

// postSoFar asks for the "So far" recap at, a JSON number; "" leaves the member out.
func (w *recapWorld) postSoFar(profile, episode string, file int, attempt, at string) *httptest.ResponseRecorder {
	w.t.Helper()
	body := fmt.Sprintf(`{"file_id":%q,"kind":"so_far","playback_attempt_id":%q`, strconv.Itoa(file), attempt)
	if at != "" {
		body += `,"at_seconds":` + at
	}
	return do(w.t, w.h, http.MethodPost, "/api/v2/watch/"+episode+"/companion/recaps", body+"}", with(bearer(memberToken), "X-Profile-Id", profile))
}

// soFarCompanion reads the companion of the playing file with its So far
// section at at seconds.
func (w *recapWorld) soFarCompanion(profile, episode string, file int, at string) *httptest.ResponseRecorder {
	return w.get(profile, fmt.Sprintf("%s/companion?file_id=%d&at=%s", episode, file, at))
}

// soFarPoints lists the points of the So far recaps stored for file, with the
// status of each.
func (w *recapWorld) soFarPoints(file int) map[int]string {
	w.t.Helper()
	rows, err := w.pool.Query(context.Background(), `SELECT point_seconds, status FROM dialogue_recaps WHERE kind = 'so_far' AND media_file_id = $1`, file)
	if err != nil {
		w.t.Fatalf("read so far rows: %v", err)
	}
	defer rows.Close()
	out := map[int]string{}
	for rows.Next() {
		var (
			point  int
			status string
		)
		if err := rows.Scan(&point, &status); err != nil {
			w.t.Fatalf("scan so far row: %v", err)
		}
		out[point] = status
	}
	if err := rows.Err(); err != nil {
		w.t.Fatalf("read so far rows: %v", err)
	}
	return out
}

// awaitSoFar waits until the So far recap of file at point is complete.
func (w *recapWorld) awaitSoFar(file, point int) {
	w.t.Helper()
	recapWait(w.t, "the So far recap to complete", func() bool { return w.soFarPoints(file)[point] == "complete" })
}

type soFarSectionJSON struct {
	State       string `json:"state"`
	UpToSeconds *int   `json:"up_to_seconds"`
	Exact       *bool  `json:"exact"`
	Events      []struct {
		Text string `json:"text"`
		Line *struct {
			Text         string  `json:"text"`
			StartSeconds float64 `json:"start_seconds"`
		} `json:"line"`
	} `json:"events"`
}

type soFarCompanionJSON struct {
	SoFar *soFarSectionJSON `json:"so_far"`
}

func secondsAt(s int) time.Duration { return time.Duration(s) * time.Second }

// TestASoFarRequestMustBeNearTheLastSampleDB: a So far request whose position
// lies more than 30 seconds from the playback attempt's last progress report,
// either way, one before the first two minutes and one with no position each
// answer 422 at body.at_seconds, with nothing read, claimed, queued or sent; a
// position inside the binding is accepted.
func TestASoFarRequestMustBeNearTheLastSampleDB(t *testing.T) {
	cues := []dialogue.Cue{{Start: secondsAt(100), End: secondsAt(102), Text: "Early line."}}
	for _, tc := range []struct {
		name   string
		sample float64
		at     string
		code   string
	}{
		{"31 seconds past the last progress report", 600, "631", codeInvalid},
		{"31 seconds before the last progress report", 600, "569", codeInvalid},
		{"a point before the first two minutes", 100, "100", codeOutOfRange},
		{"no position", 600, "", codeRequired},
	} {
		t.Run(tc.name, func(t *testing.T) {
			w, s := soFarWorld(t, cues)
			file := s.files[0][0]
			doc := requireProblem(t, w.postSoFar(dialogueOwner, s.episodes[0], file, w.attemptAt(dialogueOwner, file, tc.sample), tc.at), TypeValidationFailed)
			requireProblemAt(t, doc, locationBodyAtSeconds, tc.code)
			w.requireUntouched(s)
		})
	}

	t.Run("a position inside the binding", func(t *testing.T) {
		w, s := soFarWorld(t, cues)
		file := s.files[0][0]
		requireAccepted(t, w.postSoFar(dialogueOwner, s.episodes[0], file, w.attemptAt(dialogueOwner, file, 590), "600"))
		w.awaitSoFar(file, 600)
	})
}

// TestASoFarRecapIsWrittenOnceAndSharedDB: a pause is written with one call
// over the lines that ended by its point, rounded down to 30 seconds, and
// another profile asking for a position in the same 30 seconds is answered from
// the stored row, with no second call.
func TestASoFarRecapIsWrittenOnceAndSharedDB(t *testing.T) {
	cues := []dialogue.Cue{
		{Start: secondsAt(100), End: secondsAt(102), Text: "Early line."},
		{Start: secondsAt(440), End: secondsAt(445), Text: "Line just before the point."},
		{Start: secondsAt(455), End: secondsAt(460), Text: "Line after the point."},
	}
	w, s := soFarWorld(t, cues)
	file := s.files[0][0]

	requireAccepted(t, w.postSoFar(dialogueOwner, s.episodes[0], file, w.attemptAt(dialogueOwner, file, 457), "457"))
	w.awaitSoFar(file, 450)
	if got := w.provider.count(); got != 1 {
		t.Fatalf("provider received %d requests for one pause, want 1", got)
	}
	w.provider.mu.Lock()
	prompt := w.provider.prompts[0]
	w.provider.mu.Unlock()
	if !strings.Contains(prompt, "Line just before the point.") || strings.Contains(prompt, "Line after the point.") {
		t.Fatalf("the prompt offers a line that ended after the point, or leaves out one before it: %q", prompt)
	}

	got := decodeAs[soFarSectionJSON](t, w.postSoFar(dialogueP2, s.episodes[0], file, w.attemptAt(dialogueP2, file, 462), "462"), http.StatusOK)
	if got.State != "ready" || got.UpToSeconds == nil || *got.UpToSeconds != 450 || got.Exact == nil || !*got.Exact || len(got.Events) != 1 {
		t.Fatalf("the other profile is answered %+v, want the stored point 450, exact, with its event", got)
	}
	if got := w.provider.count(); got != 1 {
		t.Fatalf("provider received %d requests after a second profile's, want 1", got)
	}
	if points := w.soFarPoints(file); len(points) != 1 {
		t.Fatalf("So far rows = %v, want one", points)
	}
}

// TestASoFarPointPastTheEndIsStoredAtTheEndDB: a pause reported past the end of
// the file is stored at the file's duration rounded down to 30 seconds.
func TestASoFarPointPastTheEndIsStoredAtTheEndDB(t *testing.T) {
	w, s := soFarWorld(t, []dialogue.Cue{{Start: secondsAt(1000), End: secondsAt(1002), Text: "Late line."}})
	file := s.files[0][0]
	requireAccepted(t, w.postSoFar(dialogueOwner, s.episodes[0], file, w.attemptAt(dialogueOwner, file, 1620), "1620"))
	recapWait(t, "a So far recap to complete", func() bool {
		for _, status := range w.soFarPoints(file) {
			if status == "complete" {
				return true
			}
		}
		return false
	})
	if points := w.soFarPoints(file); len(points) != 1 || points[1500] != "complete" {
		t.Fatalf("So far rows = %v, want one at 1500, the file's duration", points)
	}
}

// TestSoFarReadsTheNearestEarlierPointDB: a read at a point that is not stored
// shows the nearest earlier stored point, not exact, under the state of the
// point asked for; after a same-length edit of the subtitles it shows nothing,
// and a read before the first two minutes answers 422 at query.at.
func TestSoFarReadsTheNearestEarlierPointDB(t *testing.T) {
	before := "1\n00:00:01,000 --> 00:00:03,000\nTake in the line!\n"
	after := "1\n00:00:01,000 --> 00:00:03,000\nTake in the lane!\n"
	cues := []dialogue.Cue{{Start: secondsAt(100), End: secondsAt(102), Text: "Take in the line!"}}
	w, s := soFarWorld(t, cues, before)
	file := s.files[0][0]
	read := func(at string) soFarSectionJSON {
		t.Helper()
		got := decodeAs[soFarCompanionJSON](t, w.soFarCompanion(dialogueOwner, s.episodes[0], file, at), http.StatusOK)
		if got.SoFar == nil {
			t.Fatalf("the read at %s has no so_far section", at)
		}
		return *got.SoFar
	}

	requireAccepted(t, w.postSoFar(dialogueOwner, s.episodes[0], file, w.attemptAt(dialogueOwner, file, 455), "450"))
	w.awaitSoFar(file, 450)

	if got := read("450"); got.State != "ready" || got.UpToSeconds == nil || *got.UpToSeconds != 450 || got.Exact == nil || !*got.Exact || len(got.Events) != 1 {
		t.Fatalf("the read at the stored point = %+v, want ready, exact, at 450 with its event", got)
	}
	got := read("600")
	if got.State != "not_started" || got.UpToSeconds == nil || *got.UpToSeconds != 450 || got.Exact == nil || *got.Exact || len(got.Events) != 1 {
		t.Fatalf("the read at 600 = %+v, want not_started showing the earlier point 450, not exact, with its event", got)
	}
	if got := w.provider.count(); got != 1 {
		t.Fatalf("provider received %d requests, want the one that wrote the stored point", got)
	}
	doc := requireProblem(t, w.soFarCompanion(dialogueOwner, s.episodes[0], file, "100"), TypeValidationFailed)
	requireProblemAt(t, doc, "query.at", codeOutOfRange)

	path := s.sidecars[file]
	if len(after) != len(before) {
		t.Fatal("the edit is not the same length")
	}
	if err := os.WriteFile(path, []byte(after), 0o600); err != nil {
		t.Fatal(err)
	}
	later := time.Now().Add(time.Hour)
	if err := os.Chtimes(path, later, later); err != nil {
		t.Fatal(err)
	}
	mustExec(t, w.pool, `DELETE FROM dialogue_transcripts WHERE media_file_id = $1`, file)
	w.readyCues(s, 0, 0, cues, after)

	if got := read("600"); got.State != "not_started" || got.UpToSeconds != nil || len(got.Events) != 0 {
		t.Fatalf("the read at 600 after a same-length edit = %+v, want not_started with no point and no events", got)
	}

	// Losing access to a listed sidecar can be temporary. Only a catalog
	// change confirms that the file no longer has any text subtitles.
	if err := os.Remove(path); err != nil {
		t.Fatal(err)
	}
	if got := read("450"); got.State != "not_started" {
		t.Fatalf("listed sidecar unavailable: got %s, want a retryable recap", got.State)
	}
	mustExec(t, w.pool, `UPDATE media_files SET external_subtitles = '[]' WHERE id = $1`, file)
	if got := read("450"); got.State != "empty" || got.UpToSeconds != nil || got.Exact != nil || len(got.Events) != 0 {
		t.Fatalf("after removing the last track, got %+v, want empty without the stored point", got)
	}
}
