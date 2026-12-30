package handlers

import (
	"context"
	"errors"
	"slices"
	"sync"
	"testing"
	"time"

	"github.com/Silo-Server/silo-server/internal/livetv"
)

type streamHub struct {
	livetv.Hub
	ingests []livetv.IngestStatus
}

func (h streamHub) Ingests() []livetv.IngestStatus { return h.ingests }

func (h streamHub) IngestReport(string) (livetv.PlaybackReport, bool) {
	return livetv.PlaybackReport{}, false
}
func (h streamHub) SessionReport(string) (livetv.PlaybackReport, bool) {
	return livetv.PlaybackReport{}, false
}
func (h streamHub) OutputReports(string) []livetv.PlaybackReport { return nil }

type streamSessions struct {
	livetv.Sessions
	sessions []livetv.Session
	err      error
}

func (s streamSessions) List(context.Context) ([]livetv.Session, error) { return s.sessions, s.err }

type streamScratch struct {
	livetv.Scratch
	usage livetv.ScratchUsage
}

func (s streamScratch) Usage() livetv.ScratchUsage { return s.usage }

func TestLiveStreamsListsIngestsViewersAndScratch(t *testing.T) {
	start := time.Date(2026, 1, 2, 9, 0, 0, 0, time.UTC)
	hub := streamHub{ingests: []livetv.IngestStatus{
		{IngestID: "i2", ChannelID: "b", StartedAt: start.Add(time.Minute)},
		{IngestID: "i1", ChannelID: "a", StartedAt: start, Viewers: 2},
		{IngestID: "over", ChannelID: "c", StartedAt: start, State: livetv.IngestEnded},
	}}
	sessions := streamSessions{sessions: []livetv.Session{
		{ID: "s2", ChannelID: "b", State: livetv.SessionStarting, CreatedAt: start.Add(2 * time.Minute)},
		{ID: "gone", ChannelID: "a", IngestID: "i1", State: livetv.SessionEnded, CreatedAt: start},
		{ID: "s1", ChannelID: "a", IngestID: "i1", State: livetv.SessionReady, CreatedAt: start.Add(time.Minute)},
	}}
	list := &LiveStreams{
		Hub:      func() livetv.Hub { return hub },
		Sessions: func() livetv.Sessions { return sessions },
		Scratch:  func() livetv.Scratch { return streamScratch{usage: livetv.ScratchUsage{Bytes: 5, BudgetBytes: 9}} },
	}

	ingests, viewers, usage, err := list.Streams(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	if len(ingests) != 2 || ingests[0].IngestID != "i1" || ingests[1].IngestID != "i2" {
		t.Fatalf("ingests %+v, want oldest first", ingests)
	}
	if ingests[0].Viewers != 1 || ingests[1].Viewers != 1 {
		t.Fatalf("each ingest has one active viewer, got %+v", ingests)
	}
	// A session that ended is kept for its player to learn why; it is not a viewer.
	if len(viewers) != 2 || viewers[0].ID != "s1" || viewers[1].ID != "s2" {
		t.Fatalf("viewers %+v, want the two that are watching, oldest first", viewers)
	}
	if usage.Bytes != 5 || usage.BudgetBytes != 9 {
		t.Fatalf("usage %+v", usage)
	}
}

func TestLiveStreamsWithoutNeighbors(t *testing.T) {
	none := &LiveStreams{
		Hub:      func() livetv.Hub { return nil },
		Sessions: func() livetv.Sessions { return nil },
		Scratch:  func() livetv.Scratch { return nil },
	}
	if _, _, _, err := none.Streams(t.Context()); !errors.Is(err, livetv.ErrNotAvailable) {
		t.Fatalf("no hub and no sessions: %v, want ErrNotAvailable", err)
	}

	// A build with a hub and no session part still lists what is ingested.
	hubOnly := &LiveStreams{
		Hub:      func() livetv.Hub { return streamHub{ingests: []livetv.IngestStatus{{IngestID: "i1"}}} },
		Sessions: func() livetv.Sessions { return nil },
		Scratch:  func() livetv.Scratch { return nil },
	}
	ingests, viewers, usage, err := hubOnly.Streams(t.Context())
	if err != nil || len(ingests) != 1 || len(viewers) != 0 || usage != (livetv.ScratchUsage{}) {
		t.Fatalf("hub only: %v %v %v %v", ingests, viewers, usage, err)
	}
}

func TestLiveStreamsReportsASessionListFailure(t *testing.T) {
	boom := errors.New("store down")
	list := &LiveStreams{
		Hub:      func() livetv.Hub { return streamHub{} },
		Sessions: func() livetv.Sessions { return streamSessions{err: boom} },
		Scratch:  func() livetv.Scratch { return nil },
	}
	if _, _, _, err := list.Streams(t.Context()); !errors.Is(err, boom) {
		t.Fatalf("err %v, want the store's", err)
	}
}

// shrinkingHub lists its ingests as they were the first time, then without
// the first: another stream ended between two reads.
type shrinkingHub struct {
	livetv.Hub
	listed []livetv.IngestStatus
	reads  int
}

func (h *shrinkingHub) Ingests() []livetv.IngestStatus {
	h.reads++
	if h.reads == 1 {
		return h.listed
	}
	return h.listed[1:]
}

func (h *shrinkingHub) StopIngest(_ context.Context, ingestID string) (livetv.IngestStatus, error) {
	for _, in := range h.listed {
		if in.IngestID == ingestID {
			return in, nil
		}
	}
	return livetv.IngestStatus{}, livetv.ErrNotFound
}

// A stream is stopped by what one read of the list says of it, whatever
// else starts or ends meanwhile.
func TestAStopReadsTheStreamListOnce(t *testing.T) {
	hub := &shrinkingHub{listed: []livetv.IngestStatus{
		{IngestID: "in-a", ChannelID: "ch-a", State: livetv.IngestReady},
		{IngestID: "in-b", ChannelID: "ch-b", State: livetv.IngestReady},
	}}
	list := &LiveStreams{Hub: func() livetv.Hub { return hub }, Sessions: func() livetv.Sessions { return nil },
		Scratch: func() livetv.Scratch { return nil }}
	stopped, err := list.StopStream(context.Background(), "in-b")
	if err != nil || stopped.ChannelID != "ch-b" || hub.reads != 1 {
		t.Fatalf("stop: %+v, %v after %d reads", stopped, err, hub.reads)
	}
}

// heldHub stops a stream only once its hold is let go, and lists it no
// longer after.
type heldHub struct {
	livetv.Hub
	mu      sync.Mutex
	ingests []livetv.IngestStatus
	hold    map[string]chan struct{}
	asked   chan string
}

func (h *heldHub) Ingests() []livetv.IngestStatus {
	h.mu.Lock()
	defer h.mu.Unlock()
	return slices.Clone(h.ingests)
}

func (h *heldHub) StopIngest(ctx context.Context, ingestID string) (livetv.IngestStatus, error) {
	h.asked <- ingestID
	if hold := h.hold[ingestID]; hold != nil {
		select {
		case <-hold:
		case <-ctx.Done():
			return livetv.IngestStatus{}, ctx.Err()
		}
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	i := slices.IndexFunc(h.ingests, func(in livetv.IngestStatus) bool { return in.IngestID == ingestID })
	if i < 0 {
		return livetv.IngestStatus{}, livetv.ErrNotFound
	}
	stopped := h.ingests[i]
	h.ingests = slices.Delete(h.ingests, i, i+1)
	return stopped, nil
}

// Stops are made one at a time per stream only. A stream slow to stop
// holds up no stop of another; a second stop of the same stream waits for
// the first, finds it gone, and is no second stop; and one that gives up
// waiting (its request ended) says so.
func TestAStopWaitsOnlyForAStopOfItsOwnStream(t *testing.T) {
	slow := make(chan struct{})
	hub := &heldHub{
		ingests: []livetv.IngestStatus{
			{IngestID: "in-slow", ChannelID: "ch-slow", State: livetv.IngestReady},
			{IngestID: "in-fast", ChannelID: "ch-fast", State: livetv.IngestReady},
		},
		hold:  map[string]chan struct{}{"in-slow": slow},
		asked: make(chan string, 4),
	}
	list := &LiveStreams{Hub: func() livetv.Hub { return hub }, Sessions: func() livetv.Sessions { return nil },
		Scratch: func() livetv.Scratch { return nil }}
	first := make(chan error, 1)
	go func() { _, err := list.StopStream(context.Background(), "in-slow"); first <- err }()
	if got := <-hub.asked; got != "in-slow" {
		t.Fatalf("asked to stop %s", got)
	}
	fast := make(chan error, 1)
	go func() { _, err := list.StopStream(context.Background(), "in-fast"); fast <- err }()
	select {
	case err := <-fast:
		if err != nil {
			t.Fatalf("the other stream's stop: %v", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("a stop of another stream waited for the slow one")
	}
	<-hub.asked
	waiting, giveUp := context.WithCancel(context.Background())
	gaveUp := make(chan error, 1)
	go func() { _, err := list.StopStream(waiting, "in-slow"); gaveUp <- err }()
	second := make(chan error, 1)
	go func() { _, err := list.StopStream(context.Background(), "in-slow"); second <- err }()
	giveUp()
	select {
	case err := <-gaveUp:
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("a stop whose request ended answered %v", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("a stop whose request ended kept waiting")
	}
	close(slow)
	if err := <-first; err != nil {
		t.Fatalf("the first stop: %v", err)
	}
	if err := <-second; !errors.Is(err, livetv.ErrNotFound) {
		t.Fatalf("a second stop of the same stream answered %v, want it gone", err)
	}
	select {
	case got := <-hub.asked:
		t.Fatalf("the hub was asked again to stop %s", got)
	default:
	}
}
