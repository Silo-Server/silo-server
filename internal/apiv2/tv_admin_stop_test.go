package apiv2

import (
	"context"
	"fmt"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/Silo-Server/silo-server/internal/livetv"
)

// stoppableStreams is a stream list with one stream running and one channel
// resting after its source sent a repeating clip.
type stoppableStreams struct {
	stopped []string
}

func (s *stoppableStreams) Streams(context.Context) ([]livetv.IngestStatus, []livetv.Session, livetv.ScratchUsage, error) {
	return []livetv.IngestStatus{{IngestID: "in-1", ChannelID: "ch-a", SourceID: "src-1", State: livetv.IngestStarting, Viewers: 2,
			StartedAt: time.Date(2026, 12, 10, 8, 0, 0, 0, time.UTC)}},
		[]livetv.Session{{ID: "s-1", ChannelID: "ch-a", IngestID: "in-1", State: livetv.SessionStarting, ChannelName: "News", CreatedAt: time.Date(2026, 12, 10, 8, 0, 0, 0, time.UTC),
			Viewer: livetv.Viewer{Client: livetv.ClientInfo{Name: "Player"}}}}, livetv.ScratchUsage{BudgetBytes: 4096}, nil
}

func (s *stoppableStreams) StopStream(_ context.Context, ingestID string) (livetv.IngestStatus, error) {
	if ingestID != "in-1" {
		return livetv.IngestStatus{}, livetv.ErrNotFound
	}
	s.stopped = append(s.stopped, ingestID)
	return livetv.IngestStatus{IngestID: ingestID, ChannelID: "ch-a", Viewers: 2}, nil
}

func (s *stoppableStreams) Resting(context.Context) []livetv.RestingChannel {
	since := time.Date(2026, 12, 10, 9, 0, 0, 0, time.UTC)
	return []livetv.RestingChannel{{ChannelID: "ch-b", SourceID: "src-1", Reason: livetv.RestRepeatingClip, Failures: 2,
		Since: since, Until: since.Add(time.Minute)}}
}

func (s *stoppableStreams) Standings(context.Context) livetv.Standings {
	return livetv.Standings{First: []livetv.FirstToStop{{SourceID: "src-1", Standing: livetv.Standing{Priority: 10}, Tied: []string{"in-1", "in-2"},
		FewestViewers: "in-2", Oldest: "in-1", Now: "in-1"}}}
}

// An administrator stops a stream by its id: 204, and the stream list is
// asked to stop it; one not running answers 404. The stream list names the
// channels that rest, and why.
func TestAnAdministratorStopsAStream(t *testing.T) {
	streams := &stoppableStreams{}
	deps := fixtureDeps()
	deps.AdminTVStreams = streams
	h := newTestHandler(t, deps)

	rec := do(t, h, http.MethodPost, adminTV+"/streams/in-1/stop", "", actingRequestAdmin)
	if rec.Code != http.StatusNoContent || len(streams.stopped) != 1 {
		t.Fatalf("stop: %d %s, stopped %v", rec.Code, rec.Body, streams.stopped)
	}
	rec = do(t, h, http.MethodPost, adminTV+"/streams/in-9/stop", "", actingRequestAdmin)
	requireProblem(t, rec, TypeNotFound)
	rec = do(t, h, http.MethodPost, adminTV+"/streams/in-1/stop", "", tvTestViewer)
	if rec.Code != http.StatusForbidden && rec.Code != http.StatusUnauthorized {
		t.Fatalf("a viewer stopped a stream: %d", rec.Code)
	}

	var list AdminTVStreams
	rec = do(t, h, http.MethodGet, adminTV+"/streams", "", actingRequestAdmin)
	decodeBody(t, rec.Body, &list)
	if len(list.Ingests) != 1 || list.Ingests[0].Transcoding {
		t.Fatalf("a stream waiting on its plan holds no transcode slot: %+v", list.Ingests)
	}
	if len(list.Resting) != 1 || list.Resting[0].ChannelID != "ch-b" || list.Resting[0].Reason != "repeating_clip" ||
		list.Resting[0].Failures != 2 {
		t.Fatalf("resting %+v", list.Resting)
	}
	if !list.Ingests[0].StopsFirst || len(list.FirstToStop) != 1 || list.FirstToStop[0].StreamKind != "conditional" ||
		list.FirstToStop[0].StreamPriority != 10 || len(list.FirstToStop[0].TiedIngestIDs) != 2 ||
		list.FirstToStop[0].FewestViewersIngestID != "in-2" || list.FirstToStop[0].OldestIngestID != "in-1" {
		t.Fatalf("first to stop %+v, stops first %v", list.FirstToStop, list.Ingests[0].StopsFirst)
	}
}

// What a start is answered: a stream an administrator stopped is final for
// that start, and a source sending a repeating clip says so, with when to
// try again.
func TestAStoppedStartAndARepeatingClipSayWhy(t *testing.T) {
	p := liveProblem(fmt.Errorf("start: %w", livetv.ErrStreamStopped), "TV channel")
	if p.Status != http.StatusConflict || !strings.HasSuffix(p.Type, "/"+TypeTVStreamStopped.ID) || p.headers.Get("Retry-After") != "" {
		t.Errorf("a stopped start: %d %s, Retry-After %q", p.Status, p.Type, p.headers.Get("Retry-After"))
	}
	for _, err := range []error{livetv.ErrRepeatingClip, retryingError{err: livetv.ErrRepeatingClip, wait: 40 * time.Second}} {
		p = liveProblem(fmt.Errorf("start: %w", err), "TV channel")
		if p.Status != http.StatusServiceUnavailable || len(p.Errors) != 1 || p.Errors[0].Code != "repeating_clip" ||
			p.headers.Get("Retry-After") == "" {
			t.Errorf("%v: %d %+v, Retry-After %q", err, p.Status, p.Errors, p.headers.Get("Retry-After"))
		}
	}
}

// A channel resting after a repeating clip may rest ten minutes: the
// answer says so, not five.
func TestARepeatingClipSaysTheWholeRest(t *testing.T) {
	p := liveProblem(fmt.Errorf("start: %w", retryingError{err: livetv.ErrRepeatingClip, wait: 10 * time.Minute}), "TV channel")
	if got := p.headers.Get("Retry-After"); got != "600" {
		t.Fatalf("Retry-After %q, want 600", got)
	}
}
