package tunerfixture_test

import (
	"context"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Silo-Server/silo-server/internal/livetv"
	"github.com/Silo-Server/silo-server/internal/livetv/epg"
	"github.com/Silo-Server/silo-server/internal/livetv/ingest"
	"github.com/Silo-Server/silo-server/internal/livetv/livetvtest"
	"github.com/Silo-Server/silo-server/internal/livetv/tunerfixture"
)

// fakeSource stands in for FFmpeg: packets that start with the sync byte,
// one every few milliseconds, until its context ends.
type fakeSource struct{ opened, closed atomic.Int32 }

func (f *fakeSource) source(ctx context.Context, _ tunerfixture.Channel) (io.ReadCloser, error) {
	f.opened.Add(1)
	r, w := io.Pipe()
	go func() {
		packet := make([]byte, 188)
		packet[0] = 0x47
		tick := time.NewTicker(2 * time.Millisecond)
		defer tick.Stop()
		for {
			select {
			case <-ctx.Done():
				_ = w.CloseWithError(ctx.Err())
				return
			case <-tick.C:
				if _, err := w.Write(packet); err != nil {
					return
				}
			}
		}
	}()
	return closer{ReadCloser: r, after: func() { f.closed.Add(1) }}, nil
}

type closer struct {
	io.ReadCloser
	after func()
}

func (c closer) Close() error {
	err := c.ReadCloser.Close()
	c.after()
	return err
}

// start runs a fixture behind a test server the guarded clients may reach.
func start(t *testing.T, cfg tunerfixture.Config) (*tunerfixture.Server, *httptest.Server) {
	t.Helper()
	if cfg.Source == nil {
		cfg.Source = (&fakeSource{}).source
	}
	cfg.Log = slog.New(slog.DiscardHandler)
	fx, err := tunerfixture.New(cfg)
	if err != nil {
		t.Fatal(err)
	}
	srv := httptest.NewServer(fx.Handler())
	t.Cleanup(func() {
		fx.Close()
		srv.Close()
	})
	livetvtest.AllowServers(t, srv)
	return fx, srv
}

func tunerConfig(srv *httptest.Server) livetv.SourceConfig {
	return livetv.SourceConfig{Tuner: &livetv.TunerConfig{BaseURL: livetv.NewSecret(srv.URL)}}
}

func playlistConfig(srv *httptest.Server) livetv.SourceConfig {
	return livetv.SourceConfig{Playlist: &livetv.PlaylistConfig{Location: livetv.Location{URL: livetv.NewSecret(srv.URL + "/playlist")}, AllowPrivate: true}}
}

var ref = livetv.SourceRef{ID: "fixture", ConfigGeneration: 1}

// TestTunerAdapterReadsTheDevice points the server's tuner adapter at the
// fixture: its lineup is every channel, with the device's tuner count and
// id, the codecs named as FFmpeg names them, and the copy-protected channel
// kept but marked unplayable.
func TestTunerAdapterReadsTheDevice(t *testing.T) {
	_, srv := start(t, tunerfixture.Config{Channels: 640, Tuners: 3, DRMChannels: 1})
	lineup, err := ingest.NewTuner().Lineup(context.Background(), ref, tunerConfig(srv))
	if err != nil {
		t.Fatal(err)
	}
	if len(lineup.Channels) != 641 || lineup.Capacity != 3 || lineup.DeviceID != "1F1C0001" || len(lineup.Rejected) != 0 {
		t.Fatalf("lineup: %d channels, capacity %d, device %q, rejected %v", len(lineup.Channels), lineup.Capacity, lineup.DeviceID, lineup.Rejected)
	}
	first, second, drm := lineup.Channels[0], lineup.Channels[1], lineup.Channels[640]
	if first.Number != "1.1" || first.VideoCodec != "h264" || first.AudioCodec != "aac" || first.Unsupported != "" ||
		second.VideoCodec != "mpeg2video" || second.AudioCodec != "ac3" || drm.Unsupported != "unsupported_source" {
		t.Errorf("channels: %+v / %+v / %+v", first, second, drm)
	}
	result, err := ingest.NewTuner().Test(context.Background(), livetv.SourceRef{}, tunerConfig(srv))
	if err != nil || !result.OK || result.Model != tunerfixture.Model || result.Capacity != 3 {
		t.Errorf("test: %+v, %v", result, err)
	}
}

// TestPlaylistAdapterReadsThePlaylist points the server's playlist adapter
// at the fixture: every channel is kept, the three entries meant to be
// rejected are, a new account changes no channel's key, guide ids are
// shared and missing where the fixture says, and every channel's address
// leads back to a stream.
func TestPlaylistAdapterReadsThePlaylist(t *testing.T) {
	const channels = 640
	_, srv := start(t, tunerfixture.Config{Channels: channels})
	_, other := start(t, tunerfixture.Config{Channels: channels, Account: "another-account", Password: "another-secret"})
	adapter := ingest.NewPlaylist("")
	lineup, err := adapter.Lineup(context.Background(), ref, playlistConfig(srv))
	if err != nil {
		t.Fatal(err)
	}
	wantRejected := map[livetv.RejectReason]int{livetv.RejectDuplicate: 1, livetv.RejectScheme: 1, livetv.RejectNotStream: 1}
	if len(lineup.Channels) != channels || len(lineup.Rejected) != len(wantRejected) {
		t.Fatalf("%d channels, rejected %v", len(lineup.Channels), lineup.Rejected)
	}
	for reason, n := range wantRejected {
		if lineup.Rejected[reason] != n {
			t.Errorf("rejected %s: %d, want %d", reason, lineup.Rejected[reason], n)
		}
	}
	again, err := adapter.Lineup(context.Background(), ref, playlistConfig(other))
	if err != nil {
		t.Fatal(err)
	}
	for i, ch := range lineup.Channels {
		if again.Channels[i].Key != ch.Key {
			t.Errorf("channel %s changed key with the account", ch.Name)
		}
		if want := tunerfixture.GuideID(i + 1); ch.GuideID != want {
			t.Errorf("channel %d guide id %q, want %q", i+1, ch.GuideID, want)
		}
	}
	if lineup.Channels[1].GuideID != lineup.Channels[2].GuideID || lineup.Channels[6].GuideID != "" {
		t.Errorf("channels 2 and 3 share a guide id and 7 has none: %q %q %q", lineup.Channels[1].GuideID, lineup.Channels[2].GuideID, lineup.Channels[6].GuideID)
	}
	// Each address shape once, and the last channel: each leads to a
	// stream of the fixture (a HEAD, which starts no encoder; an address
	// that is not a stream is 404).
	for _, i := range []int{0, 1, 2, 3, 4, 5, channels - 1} {
		if res := open(t, http.MethodHead, lineup.Channels[i].Locator.Reveal()); res.status != http.StatusOK {
			t.Errorf("channel %d's address: %d", i+1, res.status)
		}
	}
	if res := open(t, http.MethodHead, srv.URL+"/live/1/index.mpd"); res.status != http.StatusNotFound {
		t.Errorf("an address that is no stream: %d", res.status)
	}
}

type guideCount struct{ channels, programs int }

func (g *guideCount) Channel(livetv.GuideChannel) error { g.channels++; return nil }
func (g *guideCount) Program(livetv.GuideProgram) error { g.programs++; return nil }

// TestGuideParses reads the fixture's guide file with the server's parser:
// a channel for every guide id of the playlist and the two it does not
// name, each with its programs and none skipped.
func TestGuideParses(t *testing.T) {
	_, srv := start(t, tunerfixture.Config{Channels: 20, GuideHours: 6})
	res, err := http.Get(srv.URL + "/guide")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = res.Body.Close() }()
	var sink guideCount
	stats, _, err := (&epg.Parser{}).ParseCounted(context.Background(), res.Body, &sink)
	if err != nil {
		t.Fatal(err)
	}
	ids := map[string]bool{}
	for i := 1; i <= 20; i++ {
		if id := tunerfixture.GuideID(i); id != "" {
			ids[id] = true
		}
	}
	slots := 6*2 + 4
	if stats.Skipped != 0 || sink.channels != len(ids)+2 || sink.programs != (len(ids)+2)*slots {
		t.Errorf("guide: %+v, %d channels, %d programs; want %d channels", stats, sink.channels, sink.programs, len(ids)+2)
	}
}

// tuned is a tuner stream's answer; its body is closed when the test ends.
type tuned struct {
	status int
	body   io.ReadCloser
}

// tune opens a channel's tuner stream with a plain client.
func tune(t *testing.T, srv *httptest.Server, number string) tuned {
	t.Helper()
	res, err := http.Get(srv.URL + "/auto/v" + number)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = res.Body.Close() })
	return tuned{status: res.StatusCode, body: res.Body}
}

// waitFor polls the fixture's state until ok, for a few seconds.
func waitFor(t *testing.T, fx *tunerfixture.Server, what string, ok func(tunerfixture.State) bool) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for !ok(fx.State()) {
		if time.Now().After(deadline) {
			t.Fatalf("%s: state %+v", what, fx.State())
		}
		time.Sleep(10 * time.Millisecond) //nolint:forbidigo // the poll interval of a wait on observable state.
	}
}

// TestTunerLimitAndSharedEncoder pins the tuner count: a tune past it is
// answered 503, which the server's adapter reads as the source's limit,
// while two readers of one channel share one encoder, which stops when the
// last of them leaves.
func TestTunerLimitAndSharedEncoder(t *testing.T) {
	source := &fakeSource{}
	fx, srv := start(t, tunerfixture.Config{Channels: 4, Tuners: 2, Source: source.source})
	a, b := tune(t, srv, "1.1"), tune(t, srv, "1.1")
	if a.status != http.StatusOK || b.status != http.StatusOK || source.opened.Load() != 1 {
		t.Fatalf("two tunes of one channel: %d %d, %d encoders", a.status, b.status, source.opened.Load())
	}
	_, err := ingest.NewTuner().Open(context.Background(), ref, tunerConfig(srv), livetv.NewSecret(srv.URL+"/auto/v2.1"))
	var limit *livetv.LimitError
	if !errors.As(err, &limit) || limit.Scope != livetv.LimitSource {
		t.Fatalf("a third tune: %v, want the source's limit", err)
	}
	if res := tune(t, srv, "3.1"); res.status != http.StatusServiceUnavailable || fx.State().Refused != 2 {
		t.Errorf("a third tune: %d, state %+v", res.status, fx.State())
	}
	_ = a.body.Close()
	_ = b.body.Close()
	waitFor(t, fx, "the last reader left", func(s tunerfixture.State) bool { return s.TunersInUse == 0 && len(s.Encoders) == 0 })
	// The feed leaves the state before its encoder is closed and reaped.
	waitUntil(t, "the encoder closed", func() bool { return source.closed.Load() == 1 })
}

// waitUntil polls ok for a few seconds.
func waitUntil(t *testing.T, what string, ok func() bool) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for !ok() {
		if time.Now().After(deadline) {
			t.Fatal(what)
		}
		time.Sleep(10 * time.Millisecond) //nolint:forbidigo // the poll interval of a wait on observable state.
	}
}

// readFor reads body until it ends or for d, and reports the bytes read and
// how it ended.
func readFor(body io.Reader, d time.Duration) (int, error) {
	type result struct {
		n   int
		err error
	}
	done := make(chan result, 1)
	go func() {
		n, err := io.Copy(io.Discard, body)
		done <- result{int(n), err}
	}()
	select {
	case r := <-done:
		if r.err == nil {
			r.err = io.EOF
		}
		return r.n, r.err
	case <-time.After(d):
		return -1, nil
	}
}

// TestFaults pins each misbehavior: an error status, a slow start, a
// stream cut after a while, a stream that stalls with its connection open,
// and a drop asked for while the fixture runs.
func TestFaults(t *testing.T) {
	fx, srv := start(t, tunerfixture.Config{Channels: 6, Tuners: 8, Faults: map[int]tunerfixture.Fault{
		1: {Status: http.StatusNotFound},
		2: {StartDelay: 300 * time.Millisecond},
		3: {DropAfter: 200 * time.Millisecond},
		4: {StallAfter: 200 * time.Millisecond},
		6: {StallAfter: 200 * time.Millisecond, DropAfter: 600 * time.Millisecond},
	}})
	if res := tune(t, srv, "1.1"); res.status != http.StatusNotFound {
		t.Errorf("status fault: %d", res.status)
	}
	began := time.Now()
	if res := tune(t, srv, "2.1"); res.status != http.StatusOK || time.Since(began) < 300*time.Millisecond {
		t.Errorf("slow start: %d after %s", res.status, time.Since(began))
	}
	if _, err := readFor(tune(t, srv, "3.1").body, 5*time.Second); !errors.Is(err, io.ErrUnexpectedEOF) {
		t.Errorf("drop: the stream ended with %v, want a cut connection", err)
	}

	stalled := tune(t, srv, "4.1")
	waitFor(t, fx, "the stalled stream's encoder stopped", func(s tunerfixture.State) bool { return !contains(s.Encoders, 4) })
	if _, err := readFor(stalled.body, 200*time.Millisecond); err != nil {
		// What was sent before the stall drains; then nothing comes
		// and the connection stays open.
		t.Errorf("stall: the stream ended with %v", err)
	}
	// A stream that stalls and then drops is cut at its drop time.
	began = time.Now()
	if _, err := readFor(tune(t, srv, "6.1").body, 5*time.Second); !errors.Is(err, io.ErrUnexpectedEOF) || time.Since(began) < 600*time.Millisecond {
		t.Errorf("stall then drop: the stream ended with %v after %s, want a cut connection at the drop", err, time.Since(began))
	}

	open := tune(t, srv, "5.1")
	waitFor(t, fx, "channel 5 tuned", func(s tunerfixture.State) bool { return contains(s.Encoders, 5) })
	res, err := http.Post(srv.URL+"/fixture/drop?channel=5", "", nil)
	if err != nil {
		t.Fatal(err)
	}
	_ = res.Body.Close()
	if res.StatusCode != http.StatusOK {
		t.Fatalf("drop: %d", res.StatusCode)
	}
	if _, err := readFor(open.body, 5*time.Second); !errors.Is(err, io.ErrUnexpectedEOF) {
		t.Errorf("a drop asked for: the stream ended with %v", err)
	}
	// A fault set while running applies to the next tune, and clears.
	if err := fx.SetFault(5, tunerfixture.Fault{Status: http.StatusForbidden}); err != nil {
		t.Fatal(err)
	}
	if res := tune(t, srv, "5.1"); res.status != http.StatusForbidden {
		t.Errorf("a fault set while running: %d", res.status)
	}
}

func contains(s []int, v int) bool {
	for _, x := range s {
		if x == v {
			return true
		}
	}
	return false
}

func TestParseFault(t *testing.T) {
	for spec, want := range map[string]string{
		"":                       "",
		"drop:20s":               "drop:20s",
		"slow:2s, status:503":    "slow:2s,status:503",
		"stall:1m,drop:5s":       "drop:5s,stall:1m0s",
		"status:503,slow:1500ms": "slow:1.5s,status:503",
	} {
		f, err := tunerfixture.ParseFault(spec)
		if err != nil || f.String() != want {
			t.Errorf("ParseFault(%q) = %q, %v; want %q", spec, f.String(), err, want)
		}
	}
	for _, bad := range []string{"drop", "drop:-1s", "status:200", "status:abc", "burn:1s"} {
		if _, err := tunerfixture.ParseFault(bad); err == nil {
			t.Errorf("ParseFault(%q) passed", bad)
		}
	}
	if n, f, err := tunerfixture.ParseChannelFault("12=drop:3s"); err != nil || n != 12 || f.DropAfter != 3*time.Second {
		t.Errorf("ParseChannelFault: %d %+v %v", n, f, err)
	}
}

// playlistAddresses are the playlist's stream addresses, channel 1 first.
func playlistAddresses(t *testing.T, srv *httptest.Server) []string {
	t.Helper()
	lineup, err := ingest.NewPlaylist("").Lineup(context.Background(), ref, playlistConfig(srv))
	if err != nil {
		t.Fatal(err)
	}
	out := make([]string, len(lineup.Channels))
	for i, ch := range lineup.Channels {
		out[i] = ch.Locator.Reveal()
	}
	return out
}

// open sends a GET or HEAD and keeps the body open until the test ends.
func open(t *testing.T, method, address string) tuned {
	t.Helper()
	req, err := http.NewRequestWithContext(context.Background(), method, address, nil)
	if err != nil {
		t.Fatal(err)
	}
	res, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = res.Body.Close() })
	return tuned{status: res.StatusCode, body: res.Body}
}

// TestHeadStartsNothing pins that a HEAD of a stream answers its headers
// without taking a tuner or starting an encoder.
func TestHeadStartsNothing(t *testing.T) {
	source := &fakeSource{}
	fx, srv := start(t, tunerfixture.Config{Channels: 2, Source: source.source})
	for _, address := range []string{srv.URL + "/auto/v1.1", playlistAddresses(t, srv)[1]} {
		if res := open(t, http.MethodHead, address); res.status != http.StatusOK {
			t.Errorf("HEAD %s: %d", address, res.status)
		}
	}
	if st := fx.State(); st.Tunes != 0 || st.EncoderStart != 0 || source.opened.Load() != 0 {
		t.Errorf("after two HEADs: %+v, %d encoders opened", st, source.opened.Load())
	}
}

// TestPlaylistEncoderCap pins the cap on channels playlist readers keep
// running: another reader of a running channel shares it, a new channel past
// the cap is answered 503, and one is admitted again once a channel stops.
func TestPlaylistEncoderCap(t *testing.T) {
	fx, srv := start(t, tunerfixture.Config{Channels: 3, MaxPlaylistEncoders: 1})
	addresses := playlistAddresses(t, srv)
	first := open(t, http.MethodGet, addresses[0])
	if again := open(t, http.MethodGet, addresses[0]); first.status != http.StatusOK || again.status != http.StatusOK {
		t.Fatalf("two readers of one channel: %d %d", first.status, again.status)
	}
	if res := open(t, http.MethodGet, addresses[1]); res.status != http.StatusServiceUnavailable {
		t.Errorf("a second channel past the cap: %d", res.status)
	}
	// A tuner stream is held to the tuner count, not to this cap.
	if res := tune(t, srv, "3.1"); res.status != http.StatusOK {
		t.Errorf("a tuner stream with the playlist cap reached: %d", res.status)
	}
	fx.Drop(1)
	waitFor(t, fx, "channel 1 stopped", func(s tunerfixture.State) bool { return !contains(s.Encoders, 1) })
	if res := open(t, http.MethodGet, addresses[1]); res.status != http.StatusOK {
		t.Errorf("a second channel once the first stopped: %d", res.status)
	}
}

// TestCloseWaitsForEncoders pins shutdown: Close returns once every encoder
// has been closed, and a tune after it starts none.
func TestCloseWaitsForEncoders(t *testing.T) {
	source := &fakeSource{}
	fx, srv := start(t, tunerfixture.Config{Channels: 2, Source: source.source})
	tune(t, srv, "1.1")
	tune(t, srv, "2.1")
	waitFor(t, fx, "both channels running", func(s tunerfixture.State) bool { return len(s.Encoders) == 2 })
	fx.Close()
	if opened, closed := source.opened.Load(), source.closed.Load(); opened != 2 || closed != 2 {
		t.Fatalf("after Close: %d encoders opened, %d closed", opened, closed)
	}
	if res := tune(t, srv, "1.1"); res.status == http.StatusOK || source.opened.Load() != 2 {
		t.Errorf("a tune after Close: %d, %d encoders opened", res.status, source.opened.Load())
	}
}

// TestTunerCount pins the tuner count the device reports: never 0, which
// would leave the server at its own default without saying so.
func TestTunerCount(t *testing.T) {
	_, srv := start(t, tunerfixture.Config{Channels: 1})
	lineup, err := ingest.NewTuner().Lineup(context.Background(), ref, tunerConfig(srv))
	if err != nil || lineup.Capacity != tunerfixture.DefaultTuners {
		t.Errorf("default tuner count: %d, %v", lineup.Capacity, err)
	}
	for _, bad := range []int{-1, 256} {
		if _, err := tunerfixture.New(tunerfixture.Config{Channels: 1, Tuners: bad, Source: (&fakeSource{}).source}); err == nil {
			t.Errorf("%d tuners accepted", bad)
		}
	}
}
