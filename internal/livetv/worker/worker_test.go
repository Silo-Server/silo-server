package worker

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Silo-Server/silo-server/internal/config"
	"github.com/Silo-Server/silo-server/internal/livetv"
	"github.com/Silo-Server/silo-server/internal/livetv/hls"
	"github.com/Silo-Server/silo-server/internal/livetv/hub"
	"github.com/Silo-Server/silo-server/internal/livetv/livetvfake"
	"github.com/Silo-Server/silo-server/internal/nodeauth/nodeauthtest"
	"github.com/Silo-Server/silo-server/internal/nodepool"
	"github.com/Silo-Server/silo-server/internal/tv"
)

// testNode is a transcode node as far as a rendition's feed goes: it takes
// batches in order, each once.
type testNode struct {
	*httptest.Server
	mu   sync.Mutex
	next uint64
	fed  []byte
	// breaks, when set, is asked before a batch is taken and after, and reports
	// that the connection breaks there.
	breaks func(seq uint64, taken bool) bool
	// begins, when set, is called before a start is answered.
	begins func()
	// lost is set once the node has no job any more.
	lost  atomic.Bool
	state Progress
}

func newTestNode(t *testing.T) *testNode {
	t.Helper()
	n := &testNode{state: Progress{Ready: true, Epoch: 1}}
	mux := http.NewServeMux()
	mux.HandleFunc("POST /live/start", func(w http.ResponseWriter, _ *http.Request) {
		n.mu.Lock()
		n.next = 0
		begins := n.begins
		n.mu.Unlock()
		if begins != nil {
			begins()
		}
		n.lost.Store(false)
		_ = json.NewEncoder(w).Encode(Started{ID: "job", HEVC: true})
	})
	mux.HandleFunc("DELETE /live/job", func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusNoContent) })
	mux.HandleFunc("POST /live/job/feed", func(w http.ResponseWriter, r *http.Request) {
		seq, _ := strconv.ParseUint(r.URL.Query().Get("seq"), 10, 64)
		batch, _ := io.ReadAll(r.Body)
		if n.lost.Load() {
			w.WriteHeader(http.StatusGone)
			return
		}
		n.mu.Lock()
		defer n.mu.Unlock()
		if n.breaks != nil && n.breaks(seq, false) {
			panic(http.ErrAbortHandler)
		}
		if seq != n.next {
			w.WriteHeader(http.StatusConflict)
			return
		}
		n.next++
		n.fed = append(n.fed, batch...)
		if n.breaks != nil && n.breaks(seq, true) {
			panic(http.ErrAbortHandler)
		}
		_ = json.NewEncoder(w).Encode(n.state)
	})
	n.Server = httptest.NewServer(mux)
	t.Cleanup(n.Close)
	return n
}

func (n *testNode) got() string {
	n.mu.Lock()
	defer n.mu.Unlock()
	return string(n.fed)
}

// router sends every conversion to the node.
func (n *testNode) router(record nodepool.Node) (*Router, *nodepool.TranscodePool) {
	record.ID, record.URL, record.Enabled, record.Healthy, record.KeyIssued = 1, n.URL, true, true, true
	pool := nodepool.NewTranscodePool()
	pool.SetNodes([]*nodepool.Node{&record})
	cfg := config.PlaybackConfig{TranscodeEnabled: true}
	cfg.Routing.VideoTranscodeExecution = config.PlaybackExecutionWorkerOnly
	return &Router{Planner: hls.NewPlanner(), Nodes: nodepool.NewPlanner(nil, pool), Keys: nodeauthtest.NodeKey("a secret for the test's node"),
		Playback: func() config.PlaybackConfig { return cfg }, Budget: func(context.Context) int64 { return 1 << 30 }}, pool
}

var conversion = livetv.PackageRequest{IngestID: "ingest1", Plan: livetv.RenditionPlan{VideoCodec: "h264"}, Info: livetv.StreamInfo{VideoCodec: "mpeg2video"}}

// reads is a ring's input: each reader gives what its script says, an empty
// block for a lap, and then nothing more.
func reads(scripts ...[]string) func() livetv.RingReader {
	return func() livetv.RingReader {
		r := &scriptedReader{}
		if len(scripts) > 0 {
			r.blocks, scripts = scripts[0], scripts[1:]
		}
		return r
	}
}

type scriptedReader struct{ blocks []string }

func (r *scriptedReader) Next(ctx context.Context) ([]byte, error) {
	if len(r.blocks) == 0 {
		<-ctx.Done()
		return nil, ctx.Err()
	}
	block := r.blocks[0]
	r.blocks = r.blocks[1:]
	if block == "" {
		return nil, livetv.ErrRingLapped
	}
	return []byte(block), nil
}

func (r *scriptedReader) Close() {}

func (n *testNode) start(t *testing.T, input func() livetv.RingReader) livetv.Rendition {
	t.Helper()
	router, _ := n.router(nodepool.Node{})
	return startOn(t, router, input)
}

func startOn(t *testing.T, router *Router, input func() livetv.RingReader) livetv.Rendition {
	t.Helper()
	req := conversion
	req.Input = input
	r, err := router.Start(t.Context(), req)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = r.Stop(context.Background()) })
	return r
}

// takes waits until the node has taken so many batches, while the rendition
// runs.
func (n *testNode) takes(t *testing.T, r livetv.Rendition, batches uint64) {
	t.Helper()
	for deadline := time.Now().Add(10 * time.Second); ; {
		n.mu.Lock()
		next := n.next
		n.mu.Unlock()
		if next >= batches {
			return
		}
		select {
		case <-r.Done():
			t.Fatalf("it ended with %v after %d batches", r.Err(), next)
		case <-time.After(5 * time.Millisecond):
		}
		if time.Now().After(deadline) {
			t.Fatalf("%d batches in ten seconds, want %d", next, batches)
		}
	}
}

func ended(t *testing.T, r livetv.Rendition, want error) {
	t.Helper()
	select {
	case <-r.Done():
	case <-time.After(10 * time.Second):
		t.Fatal("it did not end")
	}
	if !errors.Is(r.Err(), want) {
		t.Fatalf("ended with %v, want %v", r.Err(), want)
	}
}

// A node that takes the stream more slowly than it comes, or a link that is gone
// for a moment, falls out of the ring. That ends nothing, as it does not for a
// packager on this server.
func TestALapEndsNothing(t *testing.T) {
	n := newTestNode(t)
	r := n.start(t, reads([]string{"before ", ""}, []string{"after"}))
	n.takes(t, r, 1)
	if got := n.got(); got != "before after" {
		t.Fatalf("the node got %q", got)
	}
}

// A batch that did not reach the node, or whose answer was lost, is sent again,
// and the node has it once.
func TestABatchIsSentUntilTheNodeHasIt(t *testing.T) {
	for name, taken := range map[string]bool{"the call fails": false, "the answer is lost": true} {
		t.Run(name, func(t *testing.T) {
			n := newTestNode(t)
			broken := false
			n.breaks = func(seq uint64, after bool) bool {
				if seq != 0 || after != taken || broken {
					return false
				}
				broken = true
				return true
			}
			r := n.start(t, reads([]string{"one"}))
			n.takes(t, r, 2)
			if got := n.got(); got != "one" || !broken {
				t.Fatalf("the node got %q, broken %v", got, broken)
			}
		})
	}
}

// A node that went away took its jobs with it: its viewers do not wait out the
// time a job is kept for before they start again elsewhere.
func TestANodeThatIsGoneEndsItsRenditions(t *testing.T) {
	n := newTestNode(t)
	r := n.start(t, reads())
	n.takes(t, r, 1)
	gone := time.Now()
	n.CloseClientConnections()
	n.Close()
	ended(t, r, livetv.ErrNotAvailable)
	if after := time.Since(gone); after > inputLease/2 {
		t.Fatalf("it ended after %v", after)
	}
}

// Epochs only go up: an address of an earlier one must stay retired.
func TestEpochsThatGoBackEndTheRendition(t *testing.T) {
	n := newTestNode(t)
	n.breaks = func(seq uint64, _ bool) bool {
		if seq == 1 {
			n.state.Epoch = 1
		}
		return false
	}
	n.state.Epoch = 2
	ended(t, n.start(t, reads()), livetv.ErrPackagerFailed)
}

// The budget is a setting. When the database does not answer, the input goes on:
// the node drops a job that gets none for a quarter of a minute. The read is
// given up after two seconds, which this test waits for.
func TestAHungBudgetReadHoldsNoInput(t *testing.T) {
	n := newTestNode(t)
	router, _ := n.router(nodepool.Node{})
	var asked int
	router.Budget = func(ctx context.Context) int64 {
		if asked++; asked == 3 { // the start's and the first batch's went well
			<-ctx.Done()
		}
		return 1 << 30
	}
	r := startOn(t, router, reads())
	n.takes(t, r, 3)
}

// A place a conversion left is free at once, though the pool counts the
// conversion until the node's next health report: the hub ends one to make room
// for another.
func TestAPlaceThatWasLeftIsFreeAtOnce(t *testing.T) {
	n := newTestNode(t)
	record := nodepool.Node{MaxJobs: new(1)}
	router, pool := n.router(record)
	first := startOn(t, router, reads())
	n.takes(t, first, 1)
	n.reports(pool, 1, nil)

	full := func(when string) {
		t.Helper()
		req := conversion
		req.IngestID, req.Input = "ingest2", reads()
		_, err := router.Start(t.Context(), req)
		if limit, ok := errors.AsType[*livetv.LimitError](err); !ok || limit.Scope != livetv.LimitConversions {
			t.Fatalf("a start %s: %v, want the conversion limit", when, err)
		}
	}
	full("on a full node")
	if err := first.Stop(t.Context()); err != nil {
		t.Fatal(err)
	}
	n.takes(t, startOn(t, router, reads()), 1)
	full("once the place is taken again")
}

// reports has the node tell of so many jobs, and be as becomes makes it.
func (n *testNode) reports(pool *nodepool.TranscodePool, jobs int, becomes func(*nodepool.Node)) {
	node := *pool.FindByURL(n.URL)
	node.ActiveJobs, node.LastHealthCheck = jobs, new(time.Now())
	if becomes != nil {
		becomes(&node)
	}
	pool.SetNodes([]*nodepool.Node{&node})
}

// viewer is a hub whose channels all need converting, and how to join one of
// them, each of a source of its own, in place of a session.
func viewer(t *testing.T, router *Router) (*hub.Hub, func(session, channel, replaces string) error) {
	t.Helper()
	store := livetvfake.NewSourceStore()
	parts := &livetv.Parts{Sources: store, Packager: router, Planner: livetvfake.Planner{},
		Feeder: &livetvfake.Feeder{Blocks: make([]byte, 188), Info: livetv.StreamInfo{VideoCodec: "mpeg2video"}}}
	h := hub.New(hub.Config{Parts: parts, Owners: hub.NewOwners(), NewRing: func() livetv.Ring { return livetvfake.NewRing() },
		Settings: func(context.Context) (tv.Settings, error) { return tv.DefaultSettings(), nil }})
	t.Cleanup(func() { _ = h.Close(context.Background()) })
	return h, func(session, channel, replaces string) error {
		source, err := store.CreateSource(t.Context(), tv.SourceKindPlaylist, livetv.SourceEdit{Enabled: new(true), StreamLimit: new(1)})
		if err != nil {
			t.Fatal(err)
		}
		_, err = h.Join(t.Context(), livetv.JoinRequest{SessionID: session, ChannelID: channel, SourceID: source.ID, ReplaceSessionID: replaces})
		return err
	}
}

// A viewer goes from channel to channel on a full worker faster than it reports
// its jobs.
func TestAViewerSwitchesOnAndOnBetweenTwoReports(t *testing.T) {
	n := newTestNode(t)
	router, pool := n.router(nodepool.Node{MaxJobs: new(1)})
	h, join := viewer(t, router)
	if err := join("c1", "c1", ""); err != nil {
		t.Fatal(err)
	}
	n.reports(pool, 1, nil)
	for _, to := range [][2]string{{"c1", "c2"}, {"c2", "c3"}, {"c3", "c4"}} {
		if err := join(to[1], to[1], to[0]); err != nil {
			t.Fatalf("from %s to %s: %v", to[0], to[1], err)
		}
	}
	n.reports(pool, 1, nil)
	if err := join("c5", "c5", "c4"); err != nil || !h.IsAttached("c5") {
		t.Fatalf("after another report: %v", err)
	}
}

// Every place that was left since a worker's last report is free, and no other.
func TestEachPlaceThatWasLeftIsFreeOnce(t *testing.T) {
	n := newTestNode(t)
	router, pool := n.router(nodepool.Node{MaxJobs: new(3)})
	var running []livetv.Rendition
	for _, id := range []string{"one", "two"} {
		r, err := begin(t, router, id)
		if err != nil {
			t.Fatal(err)
		}
		running = append(running, r)
	}
	// The third is somebody else's.
	n.reports(pool, 3, nil)
	for _, r := range running {
		if err := r.Stop(t.Context()); err != nil {
			t.Fatal(err)
		}
	}
	for _, id := range []string{"three", "four"} {
		if _, err := begin(t, router, id); err != nil {
			t.Fatalf("a place that was left: %v", err)
		}
	}
	if _, err := begin(t, router, "five"); !livetv.ConversionRefused(err) {
		t.Fatalf("a start on the full worker: %v, want the conversion limit", err)
	}
}

// begin starts a conversion of its own on the node.
func begin(t *testing.T, router *Router, id string) (livetv.Rendition, error) {
	t.Helper()
	req := conversion
	req.IngestID, req.Input = id, reads()
	r, err := router.Start(t.Context(), req)
	if err == nil {
		t.Cleanup(func() { _ = r.Stop(context.Background()) })
	}
	return r, err
}

// The place a film took on a worker since its last report is not free, though a
// channel left one.
func TestAPlaceTakenByAFilmIsNotFree(t *testing.T) {
	n := newTestNode(t)
	router, pool := n.router(nodepool.Node{MaxJobs: new(2)})
	first, err := begin(t, router, "one")
	if err != nil {
		t.Fatal(err)
	}
	n.reports(pool, 1, nil)
	if node, _ := router.Nodes.ReserveTranscodeWork("film", nodepool.JobKindVideoTranscode); node == nil {
		t.Fatal("no place for the film")
	}
	if err := first.Stop(t.Context()); err != nil {
		t.Fatal(err)
	}
	if _, err := begin(t, router, "two"); err != nil {
		t.Fatalf("the place that was left: %v", err)
	}
	if _, err := begin(t, router, "three"); !livetv.ConversionRefused(err) {
		t.Fatalf("a third job on a worker for two: %v, want the conversion limit", err)
	}
}

// A job the worker lost before its last report leaves no second place.
func TestALostJobLeavesNoSecondPlace(t *testing.T) {
	n := newTestNode(t)
	router, pool := n.router(nodepool.Node{MaxJobs: new(2)})
	first, err := begin(t, router, "one")
	if err != nil {
		t.Fatal(err)
	}
	n.takes(t, first, 1)
	n.lost.Store(true)
	// The other job is somebody else's.
	n.reports(pool, 1, nil)
	ended(t, first, livetv.ErrNotAvailable)
	if _, err := begin(t, router, "two"); err != nil {
		t.Fatalf("the place that is free: %v", err)
	}
	if _, err := begin(t, router, "three"); !livetv.ConversionRefused(err) {
		t.Fatalf("a third job on a worker for two: %v, want the conversion limit", err)
	}
}

// The place of a film that ends is the node pool's to give, not a second one in
// place of the channel that left.
func TestAPlaceThatWasLeftIsGivenOnce(t *testing.T) {
	n := newTestNode(t)
	router, pool := n.router(nodepool.Node{MaxJobs: new(2)})
	first, err := begin(t, router, "one")
	if err != nil {
		t.Fatal(err)
	}
	n.reports(pool, 1, nil)
	_, end := router.Nodes.ReserveTranscodeWork("film", nodepool.JobKindVideoTranscode)
	if err := first.Stop(t.Context()); err != nil {
		t.Fatal(err)
	}
	if _, err := begin(t, router, "two"); err != nil {
		t.Fatalf("the place that was left: %v", err)
	}
	end()
	if router.vacated(nil) != nil {
		t.Error("the place that was left is given again")
	}
}

// Of two channels that start at once, one gets the place that was left.
func TestOnePlaceIsGivenToOneStart(t *testing.T) {
	n := newTestNode(t)
	router, pool := n.router(nodepool.Node{MaxJobs: new(1)})
	first, err := begin(t, router, "one")
	if err != nil {
		t.Fatal(err)
	}
	n.reports(pool, 1, nil)
	if err := first.Stop(t.Context()); err != nil {
		t.Fatal(err)
	}
	asked, answer := make(chan struct{}, 2), make(chan struct{})
	n.mu.Lock()
	n.begins = func() { asked <- struct{}{}; <-answer }
	n.mu.Unlock()
	started := make(chan error, 1)
	go func() {
		_, err := begin(t, router, "two")
		started <- err
	}()
	<-asked
	refused := make(chan error, 1)
	go func() {
		_, err := begin(t, router, "three")
		refused <- err
	}()
	select {
	case err := <-refused:
		if !livetv.ConversionRefused(err) {
			t.Errorf("the second start: %v, want the conversion limit", err)
		}
	case <-asked:
		t.Error("the worker was asked for two jobs in one place")
	}
	close(answer)
	if err := <-started; err != nil {
		t.Errorf("the first start: %v", err)
	}
}

// A viewer who switches from one converted channel to another gives the first up
// when the second can have its place, and only then.
func TestASwitchKeepsAChannelWhosePlaceIsNoUse(t *testing.T) {
	for _, tc := range []struct {
		name     string
		becomes  func(*nodepool.Node)
		switches bool
	}{
		{"a full worker", func(*nodepool.Node) {}, true},
		{"a draining worker", func(n *nodepool.Node) { n.DrainRequested = true }, false},
		{"an unhealthy worker", func(n *nodepool.Node) { n.Healthy = false }, false},
		{"a worker past its cap", func(n *nodepool.Node) { n.ActiveJobs = 2 }, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			n := newTestNode(t)
			router, pool := n.router(nodepool.Node{MaxJobs: new(1)})
			h, join := viewer(t, router)
			if err := join("first", "c1", ""); err != nil {
				t.Fatal(err)
			}
			n.reports(pool, 1, tc.becomes)

			err := join("second", "c2", "first")
			if tc.switches {
				if err != nil || h.IsAttached("first") {
					t.Fatalf("the switch: %v; on the first channel still: %v", err, h.IsAttached("first"))
				}
				return
			}
			if limit, ok := errors.AsType[*livetv.LimitError](err); !ok || limit.Scope != livetv.LimitConversions {
				t.Errorf("the switch: %v, want the conversion limit", err)
			}
			if !h.IsAttached("first") {
				t.Error("the viewer lost the channel they had")
			}
		})
	}
}

// A channel too large for this server waits for a worker that has other work.
// What this server converts itself is in nobody's way.
func TestAConversionOnThisServerHoldsNoWorkersPlace(t *testing.T) {
	n := newTestNode(t)
	router, _ := n.router(nodepool.Node{MaxJobs: new(1), ActiveJobs: 1})
	req := conversion
	req.Input = reads()
	_, err := router.Start(t.Context(), req)
	full, ok := errors.AsType[*livetv.FullError](err)
	if !ok {
		t.Fatalf("a full worker: %v", err)
	}
	if full.Frees(livetvfake.NewRendition("local")) {
		t.Error("a conversion on this server would be ended for the worker's place")
	}
}

// What a worker says of its rendition's end decides whether the hub plans again,
// rests the channel or marks it for everyone.
func TestAWorkersEndIsWhatAPackagersWouldBe(t *testing.T) {
	info := livetv.StreamInfo{ChannelID: "c1", VideoCodec: "h264", Width: 1280, Height: 720, BitDepth: 8, Chroma: livetv.Chroma420}
	other := livetv.StreamInfo{VideoCodec: "mpeg2video"}
	for _, tc := range []struct {
		name  string
		state Progress
		is    []error
		// change is set when the hub learns what the stream became, and unsafe
		// when the planner does not copy it from then on.
		change, unsafe bool
	}{
		{name: "another stream", state: Progress{End: Changed, Change: &other}, is: []error{livetv.ErrStreamChanged}, change: true},
		{name: "a copy that is unsafe", state: Progress{End: Changed, UnsafeReason: livetv.CopyUnsafeOpenGOP}, is: []error{livetv.ErrStreamChanged}, unsafe: true},
		{name: "a stream nobody can play", state: Progress{End: Unsupported, Change: &other}, is: []error{livetv.ErrUnsupportedSource}, change: true},
		{name: "unsupported from the start", state: Progress{End: Unsupported}, is: []error{livetv.ErrUnsupportedSource}},
		{name: "a full disk", state: Progress{End: Full}, is: []error{livetv.ErrScratchFull}},
		{name: "a repeating clip", state: Progress{End: Repeating}, is: []error{livetv.ErrRepeatingClip, livetv.ErrPackagerFailed}},
		{name: "too slow", state: Progress{End: TooSlow}, is: []error{livetv.ErrConversionTooSlow}},
		{name: "room made for another", state: Progress{End: TooSlow, MadeRoom: true}, is: []error{livetv.ErrConversionTooSlow, livetv.ErrConversionMadeRoom}},
		{name: "a failure", state: Progress{End: Failed}, is: []error{livetv.ErrPackagerFailed}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			planner := hls.NewPlanner()
			err := tc.state.reason(planner, info)
			for _, want := range tc.is {
				if !errors.Is(err, want) {
					t.Errorf("ended with %v, want %v", err, want)
				}
			}
			change, told := errors.AsType[*livetv.StreamChangeError](err)
			if told != tc.change || (told && (change.Info.VideoCodec != other.VideoCodec || change.Info.ChannelID != info.ChannelID)) {
				t.Errorf("the hub is told of %+v", change)
			}
			if plan, _ := planner.Plan(info); plan.VideoCopy == tc.unsafe {
				t.Errorf("copied afterwards: %v", plan.VideoCopy)
			}
		})
	}
}

// A player asks for the end of a segment, or for a part of it again. The rest is
// asked of the worker anew, and a segment that is another by then is no part of
// this one.
func TestASegmentIsReadFromAnywhere(t *testing.T) {
	content := "0123456789"
	mux := http.NewServeMux()
	mux.HandleFunc("GET /live/job/segment", func(w http.ResponseWriter, r *http.Request) {
		http.ServeContent(w, r, "", time.Time{}, strings.NewReader(content))
	})
	node := httptest.NewServer(mux)
	defer node.Close()
	r := &remote{path: "/live/job", link: endpoint{url: node.URL, keys: nodeauthtest.NodeKey("a secret for the test's node")}}
	seg, err := r.OpenSegment(t.Context(), 1, "seg_000001.ts")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = seg.Close() }()
	for _, from := range []int64{6, 2, 0} {
		if _, err := seg.Seek(from, io.SeekStart); err != nil {
			t.Fatal(err)
		}
		if got, err := io.ReadAll(seg); err != nil || string(got) != content[from:] {
			t.Fatalf("from %d: %q, %v", from, got, err)
		}
	}
	content = "another"
	if _, err := seg.Seek(3, io.SeekStart); err != nil {
		t.Fatal(err)
	}
	if got, err := io.ReadAll(seg); err == nil {
		t.Fatalf("read %q of another segment", got)
	}
}
