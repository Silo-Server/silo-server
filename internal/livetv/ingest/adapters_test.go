package ingest

import (
	"bytes"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Silo-Server/silo-server/internal/livetv"
	"github.com/Silo-Server/silo-server/internal/livetv/livetvtest"
)

// allow lets the guarded clients this package makes reach servers, and
// only them, for the rest of the test: the guard itself is what the tests go
// through.
func allow(t *testing.T, servers ...*httptest.Server) {
	t.Helper()
	livetvtest.AllowServers(t, servers...)
}

// readAll reads a stream to its end or n bytes.
func readSome(t *testing.T, s livetv.Stream, n int) []byte {
	t.Helper()
	var got []byte
	buf := make([]byte, 64*tsBytes)
	for len(got) < n {
		k, err := s.Read(buf)
		got = append(got, buf[:k]...)
		if err != nil {
			break
		}
	}
	return got
}

func TestPlaylistAdapter(t *testing.T) {
	stream := h264Stream(200)
	var sawHeader atomic.Bool
	mux := http.NewServeMux()
	srv := httptest.NewServer(mux)
	defer srv.Close()
	mux.HandleFunc("/list", func(w http.ResponseWriter, r *http.Request) {
		sawHeader.Store(r.Header.Get("X-Account") == "acct")
		_, _ = fmt.Fprintf(w, "#EXTM3U\n#EXTINF:-1 tvg-id=\"one\" tvg-chno=\"1\",One\n%s/u/p/1.ts\n#EXTINF:-1,Two\n%s/u/p/2.ts\n", srv.URL, srv.URL)
	})
	mux.HandleFunc("/empty", func(w http.ResponseWriter, r *http.Request) { _, _ = fmt.Fprint(w, "#EXTM3U\n") })
	mux.HandleFunc("/denied", func(w http.ResponseWriter, r *http.Request) { w.WriteHeader(http.StatusForbidden) })
	mux.HandleFunc("/broken", func(w http.ResponseWriter, r *http.Request) { w.WriteHeader(http.StatusBadGateway) })
	mux.HandleFunc("/slow", func(w http.ResponseWriter, r *http.Request) {
		_, _ = fmt.Fprint(w, "#EXTM3U\n")
		w.(http.Flusher).Flush()
		<-r.Context().Done()
	})
	mux.HandleFunc("/silent", func(_ http.ResponseWriter, r *http.Request) { <-r.Context().Done() })
	mux.HandleFunc("/u/p/1.ts", func(w http.ResponseWriter, r *http.Request) { _, _ = w.Write(stream) })
	mux.HandleFunc("/u/p/html.ts", func(w http.ResponseWriter, r *http.Request) { _, _ = fmt.Fprint(w, "<html>max connections</html>") })
	mux.HandleFunc("/u/p/silent.ts", func(w http.ResponseWriter, r *http.Request) {
		w.(http.Flusher).Flush()
		<-r.Context().Done()
	})

	allow(t, srv)
	a := NewPlaylist("")
	a.openTimeout = 300 * time.Millisecond
	a.clients.documentTimeout = 300 * time.Millisecond
	ref := livetv.SourceRef{ID: "src", ConfigGeneration: 1}
	config := func(path string) livetv.SourceConfig {
		return livetv.SourceConfig{Playlist: &livetv.PlaylistConfig{Location: livetv.Location{URL: livetv.NewSecret(srv.URL + path)},
			Headers: map[string]livetv.Secret{"X-Account": livetv.NewSecret("acct")}}}
	}

	lineup, err := a.Lineup(t.Context(), ref, config("/list"))
	if err != nil || len(lineup.Channels) != 2 || !sawHeader.Load() {
		t.Fatalf("lineup %+v, %v, header sent %v", lineup, err, sawHeader.Load())
	}
	if c := lineup.Channels[0]; c.Name != "One" || c.Number != "1" || c.GuideID != "one" || c.KeyMethod != livetv.KeyLocator {
		t.Errorf("first channel %+v", c)
	}

	for path, want := range map[string]string{
		"/empty": livetv.FailureNoChannels, "/denied": livetv.FailureDenied, "/broken": livetv.FailureUnreachable,
		"/slow": livetv.FailureDownloadTimedOut, "/silent": livetv.FailureTimedOut,
	} {
		result, err := a.Test(t.Context(), livetv.SourceRef{}, config(path))
		if err != nil || result.OK || result.Failure != want {
			t.Errorf("test of %s: %+v, %v; want failure %s", path, result, err, want)
		}
	}
	if result, err := a.Test(t.Context(), livetv.SourceRef{}, config("/list")); err != nil || !result.OK || result.Channels != 2 {
		t.Errorf("test of a good playlist: %+v, %v", result, err)
	}
	if _, err := a.Test(t.Context(), livetv.SourceRef{}, livetv.SourceConfig{}); !errors.Is(err, livetv.ErrInvalid) {
		t.Errorf("a config of another kind is the server's own error: %v", err)
	}

	s, err := a.Open(t.Context(), ref, config("/list"), lineup.Channels[0].Locator)
	if err != nil {
		t.Fatalf("open: %v", err)
	}
	if info := s.Info(); info.VideoCodec != "h264" || info.Height != 1080 {
		t.Errorf("info %+v", info)
	}
	if got := readSome(t, s, len(stream)); len(got) != len(stream) {
		t.Errorf("read %d of %d bytes", len(got), len(stream))
	}
	_ = s.Close()

	for path, want := range map[string]error{
		"/u/p/html.ts": livetv.ErrUpstreamUnavailable, "/denied": livetv.ErrUpstreamDenied, "/broken": livetv.ErrUpstreamUnavailable,
		"/u/p/silent.ts": errOpenBudget,
	} {
		if _, err := a.Open(t.Context(), ref, config("/list"), livetv.NewSecret(srv.URL+path)); !errors.Is(err, want) {
			t.Errorf("open %s: %v, want %v", path, err, want)
		}
	}
	a.Forget(ref)
}

// A source's headers go to its own host and not to a host it redirects to.
func TestPlaylistHeadersStayOnTheirHost(t *testing.T) {
	var seen atomic.Value
	other := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		seen.Store(r.Header.Get("X-Account"))
		_, _ = fmt.Fprint(w, "#EXTM3U\n#EXTINF:-1,One\nhttp://h.example/1.ts\n")
	}))
	defer other.Close()
	var first atomic.Value
	origin := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		first.Store(r.Header.Get("X-Account"))
		http.Redirect(w, r, other.URL+"/list", http.StatusFound)
	}))
	defer origin.Close()
	config := livetv.SourceConfig{Playlist: &livetv.PlaylistConfig{Location: livetv.Location{URL: livetv.NewSecret(origin.URL + "/list")},
		Headers: map[string]livetv.Secret{"X-Account": livetv.NewSecret("acct")}}}
	allow(t, origin, other)
	if _, err := NewPlaylist("").Lineup(t.Context(), livetv.SourceRef{}, config); err != nil {
		t.Fatal(err)
	}
	if first.Load() != "acct" || seen.Load() != "" {
		t.Errorf("headers: %v at the source, %v at the host it redirected to; want them at the source only", first.Load(), seen.Load())
	}
}

// Only a playlist's channels are followed from https to http: its document
// and everything of a tuner are not.
func TestOnlyPlaylistChannelsFollowARedirectToHTTP(t *testing.T) {
	from := httptest.NewRequest(http.MethodGet, "https://provider.test/live.ts", nil)
	to := httptest.NewRequest(http.MethodGet, "http://edge.test/live.ts", nil)
	playlist := makeClients(playlistPolicy(&livetv.PlaylistConfig{}), time.Second)
	tuner := makeClients(livetv.AddressPolicy{AllowPrivate: true, DeviceHost: "provider.test"}, time.Second)
	if err := playlist.stream.CheckRedirect(to, []*http.Request{from}); err != nil {
		t.Errorf("a playlist's channel: %v, want it followed", err)
	}
	for name, client := range map[string]*http.Client{"a playlist's document": playlist.document, "a tuner's document": tuner.document, "a tuner's channel": tuner.stream} {
		if err := client.CheckRedirect(to, []*http.Request{from}); !errors.Is(err, livetv.ErrBlockedAddress) {
			t.Errorf("%s: %v, want it refused", name, err)
		}
	}
}

// A source that redirects without end is a source that cannot be reached,
// not an address the guard refuses.
func TestRedirectLoopIsUnreachable(t *testing.T) {
	loop := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { http.Redirect(w, r, "/again", http.StatusFound) }))
	defer loop.Close()
	allow(t, loop)
	config := livetv.SourceConfig{Playlist: &livetv.PlaylistConfig{Location: livetv.Location{URL: livetv.NewSecret(loop.URL + "/list")}}}
	if result, _ := NewPlaylist("").Test(t.Context(), livetv.SourceRef{}, config); result.Failure != livetv.FailureUnreachable {
		t.Errorf("a redirect loop: %+v, want unreachable", result)
	}
}

func TestPlaylistReadsTheImportDirectory(t *testing.T) {
	dir := t.TempDir()
	writeFile(t, dir, "list.txt", "#EXTM3U\n#EXTINF:-1,One\nhttp://h.example/1.ts\n")
	a := NewPlaylist(dir)
	file := func(name string) livetv.SourceConfig {
		return livetv.SourceConfig{Playlist: &livetv.PlaylistConfig{Location: livetv.Location{File: name}}}
	}
	if result, _ := a.Test(t.Context(), livetv.SourceRef{}, file("list.txt")); !result.OK || result.Channels != 1 {
		t.Errorf("a file of the import directory: %+v", result)
	}
	for _, name := range []string{"missing.txt", "../list.txt", "/etc/passwd"} {
		if result, _ := a.Test(t.Context(), livetv.SourceRef{}, file(name)); result.Failure != livetv.FailureFileNotFound {
			t.Errorf("%s: %+v, want file_not_found", name, result)
		}
	}
	if result, _ := NewPlaylist("").Test(t.Context(), livetv.SourceRef{}, file("list.txt")); result.Failure != livetv.FailureFileNotFound {
		t.Errorf("no import directory: %+v", result)
	}
}

// tunerEmulator serves a device's discovery documents and streams.
// tunerEmulator serves a device's discovery documents (srv) and its
// streams (streams: srv itself, or a second server on another port, which is
// the shape real devices have: documents on port 80, streams on 5004).
type tunerEmulator struct {
	srv     *httptest.Server
	streams *httptest.Server
	busy    atomic.Bool
	// deviceError is what a busy device says beside its 503.
	deviceError atomic.Value
	redirect    atomic.Value
	lineup      func(base string) []tunerChannel
	lineupU     string
}

func newTunerEmulator(t *testing.T, stream []byte) *tunerEmulator {
	return newTunerEmulatorOn(t, stream, false)
}

// newTunerEmulatorOn is the emulator with its streams on a port of their own
// when separate is set.
func newTunerEmulatorOn(t *testing.T, stream []byte, separate bool) *tunerEmulator {
	e := &tunerEmulator{}
	mux := http.NewServeMux()
	e.srv = httptest.NewServer(mux)
	t.Cleanup(e.srv.Close)
	e.streams = e.srv
	streamMux := mux
	if separate {
		streamMux = http.NewServeMux()
		e.streams = httptest.NewServer(streamMux)
		t.Cleanup(e.streams.Close)
	}
	mux.HandleFunc("/discover.json", func(w http.ResponseWriter, r *http.Request) {
		if to, _ := e.redirect.Load().(string); to != "" {
			http.Redirect(w, r, to+r.URL.Path, http.StatusFound)
			return
		}
		lineup := e.lineupU
		if lineup == "" {
			lineup = e.srv.URL + "/lineup.json"
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"DeviceID": "1050ABCD", "ModelNumber": "TUNER-2", "TunerCount": 3,
			"LineupURL": lineup, "BaseURL": "http://elsewhere.example"})
	})
	mux.HandleFunc("/lineup.json", func(w http.ResponseWriter, r *http.Request) { _ = json.NewEncoder(w).Encode(e.lineup(e.streams.URL)) })
	streamMux.HandleFunc("/auto/", func(w http.ResponseWriter, r *http.Request) {
		if to, _ := e.redirect.Load().(string); to != "" {
			http.Redirect(w, r, to+r.URL.Path, http.StatusFound)
			return
		}
		if e.busy.Load() {
			if says, _ := e.deviceError.Load().(string); says != "" {
				w.Header().Set("X-HDHomeRun-Error", says)
			}
			w.WriteHeader(http.StatusServiceUnavailable)
			return
		}
		_, _ = w.Write(stream)
	})
	e.lineup = func(base string) []tunerChannel {
		return []tunerChannel{
			{GuideNumber: "2.1\x00", GuideName: "K\x00TWO", URL: base + "/auto/v2.1", VideoCodec: "MPEG2", AudioCodec: "AC3"},
			{GuideNumber: "4.1", GuideName: "KFOR", URL: base + "/auto/v4.1", VideoCodec: "H264", AudioCodec: "AAC"},
			{GuideNumber: "5.1", GuideName: "Other host", URL: "http://192.0.2.10:5004/auto/v5.1"},
			{GuideNumber: "6.1", GuideName: "Locked", URL: base + "/auto/v6.1", DRM: 1},
			{GuideNumber: "7.1", GuideName: "Next gen", URL: base + "/auto/v7.1", VideoCodec: "HEVC", AudioCodec: "AC4"},
			{GuideNumber: "2.1", GuideName: "Twice", URL: base + "/auto/v2.1"},
			{GuideNumber: "8.1", GuideName: "No address"},
		}
	}
	return e
}

type tunerFixture struct {
	a      *Tuner
	e      *tunerEmulator
	config livetv.SourceConfig
	ref    livetv.SourceRef
	stream []byte
}

func newTunerFixture(t *testing.T) tunerFixture {
	stream := makeTS(tsStreamSpec{videoType: streamMPEG2Video, audioType: streamATSCAC3, mpeg2: true, padding: 50})
	e := newTunerEmulator(t, stream)
	allow(t, e.srv)
	a := NewTuner()
	a.openTimeout = time.Second
	a.clients.documentTimeout = 2 * time.Second
	return tunerFixture{a: a, e: e, stream: stream, ref: livetv.SourceRef{ID: "tuner", ConfigGeneration: 1},
		config: livetv.SourceConfig{Tuner: &livetv.TunerConfig{BaseURL: livetv.NewSecret(e.srv.URL)}}}
}

// A real device lists its streams on another port than its documents: the
// tuner is held to its device on any port (livetv.SameDevice and
// AddressPolicy.DeviceHost), and another host is still rejected.
func TestTunerStreamsOnAnotherPort(t *testing.T) {
	stream := makeTS(tsStreamSpec{videoType: streamMPEG2Video, audioType: streamATSCAC3, mpeg2: true, padding: 50})
	e := newTunerEmulatorOn(t, stream, true)
	allow(t, e.srv, e.streams)
	a := NewTuner()
	a.openTimeout, a.clients.documentTimeout = time.Second, 2*time.Second
	config := livetv.SourceConfig{Tuner: &livetv.TunerConfig{BaseURL: livetv.NewSecret(e.srv.URL)}}
	ref := livetv.SourceRef{ID: "tuner", ConfigGeneration: 1}
	lineup, err := a.Lineup(t.Context(), ref, config)
	if err != nil || len(lineup.Channels) != 4 || lineup.Rejected[livetv.RejectOtherHost] != 1 {
		t.Fatalf("lineup %d channels, rejected %v, %v; want the stream port admitted and the other host still rejected",
			len(lineup.Channels), lineup.Rejected, err)
	}
	s, err := a.Open(t.Context(), ref, config, lineup.Channels[0].Locator)
	if err != nil {
		t.Fatalf("open on the stream port: %v", err)
	}
	_ = s.Close()
}

// Virtual tuners can serve discovery and lineup below a profile-specific
// directory. A missing LineupURL must keep the same prefix as discovery.
func TestTunerBasePath(t *testing.T) {
	mux := http.NewServeMux()
	srv := httptest.NewServer(mux)
	defer srv.Close()
	allow(t, srv)
	mux.HandleFunc("/hdhr/Local%20TV/discover.json", func(w http.ResponseWriter, r *http.Request) {
		_, _ = fmt.Fprint(w, `{"DeviceID":"virtual","TunerCount":2}`)
	})
	mux.HandleFunc("/hdhr/Local%20TV/lineup.json", func(w http.ResponseWriter, r *http.Request) {
		_ = json.NewEncoder(w).Encode([]tunerChannel{{GuideNumber: "2", GuideName: "News", URL: srv.URL + "/proxy/ts/stream/news"}})
	})
	for _, suffix := range []string{"", "/"} {
		config := livetv.SourceConfig{Tuner: &livetv.TunerConfig{BaseURL: livetv.NewSecret(srv.URL + "/hdhr/Local%20TV" + suffix)}}
		result, err := NewTuner().Test(t.Context(), livetv.SourceRef{}, config)
		if err != nil || !result.OK || result.Channels != 1 || result.DeviceID != "virtual" {
			t.Errorf("profile prefix with suffix %q: %+v, %v", suffix, result, err)
		}
	}
}

func TestTunerLineup(t *testing.T) {
	f := newTunerFixture(t)
	a, e, config, ref := f.a, f.e, f.config, f.ref
	lineup, err := a.Lineup(t.Context(), ref, config)
	if err != nil {
		t.Fatal(err)
	}
	if lineup.DeviceID != "1050ABCD" || lineup.Capacity != 3 || len(lineup.Channels) != 4 {
		t.Fatalf("lineup %+v", lineup)
	}
	want := map[livetv.RejectReason]int{livetv.RejectOtherHost: 1, livetv.RejectDuplicate: 1, livetv.RejectNoAddress: 1}
	for reason, n := range want {
		if lineup.Rejected[reason] != n {
			t.Errorf("rejected %v, want %v", lineup.Rejected, want)
		}
	}
	byKey := map[string]livetv.LineupChannel{}
	for _, c := range lineup.Channels {
		byKey[c.Key] = c
	}
	if c := byKey["2.1"]; c.KeyMethod != livetv.KeyTuner || c.Name != "KTWO" || c.VideoCodec != "mpeg2video" || c.AudioCodec != "ac3" || c.Unsupported != "" {
		t.Errorf("2.1: %+v", c)
	}
	if byKey["6.1"].Unsupported != "unsupported_source" || byKey["7.1"].Unsupported != "unsupported_source" {
		t.Errorf("an encrypted or unplayable channel is marked: %+v %+v", byKey["6.1"], byKey["7.1"])
	}

	// A lineup address the device names on another host is not followed.
	e.lineupU = "http://192.0.2.10/lineup.json"
	if lineup, err := a.Lineup(t.Context(), ref, config); err != nil || len(lineup.Channels) != 4 {
		t.Errorf("an off-host lineup address: %d channels, %v; want the device's own lineup", len(lineup.Channels), err)
	}
	e.lineupU = ""

	result, err := a.Test(t.Context(), livetv.SourceRef{}, config)
	if err != nil || !result.OK || result.DeviceID != "1050ABCD" || result.Model != "TUNER-2" || result.Capacity != 3 || result.Channels != 4 {
		t.Errorf("test %+v, %v", result, err)
	}
}

func TestTunerOpen(t *testing.T) {
	f := newTunerFixture(t)
	a, e, config, ref, stream := f.a, f.e, f.config, f.ref, f.stream
	locator := livetv.NewSecret(e.srv.URL + "/auto/v2.1")
	s, err := a.Open(t.Context(), ref, config, locator)
	if err != nil {
		t.Fatalf("open: %v", err)
	}
	if info := s.Info(); info.VideoCodec != "mpeg2video" || info.AudioCodec != "ac3" || info.Width != 720 {
		t.Errorf("info %+v", info)
	}
	_ = s.Close()
	e.busy.Store(true)
	if _, err := a.Open(t.Context(), ref, config, locator); !isLimit(err, livetv.LimitSource) {
		t.Errorf("every tuner in use: %v, want a source limit", err)
	}
	// The device says what else its 503 is: a channel with no signal leaves
	// the source and its other channels alone.
	for says, limit := range map[string]bool{"805 All Tuners In Use": true, "806 Tune Failed": false, "807 No Video Data": false,
		"811 Content Protection Required": false} {
		e.deviceError.Store(says)
		_, err := a.Open(t.Context(), ref, config, locator)
		if pause, _, _ := slowDownOf(err); isLimit(err, livetv.LimitSource) != limit || (pause > 0) != limit || isDefinite(err) == limit {
			t.Errorf("a device that says %q: %v, the source paused %v", says, err, pause)
		}
	}
	if _, err := a.Open(t.Context(), ref, config, livetv.NewSecret("http://192.0.2.10:5004/auto/v5.1")); !errors.Is(err, livetv.ErrBlockedAddress) {
		t.Errorf("an address off the device's host: %v, want blocked", err)
	}
	// A redirect to another port of the device is followed, as a real
	// device's tune is; one to another host is not.
	other := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { _, _ = w.Write(stream) }))
	defer other.Close()
	allow(t, other)
	e.redirect.Store(other.URL)
	e.busy.Store(false)
	s, err = a.Open(t.Context(), ref, config, locator)
	if err != nil {
		t.Errorf("a tune redirected to another port of the device: %v", err)
	} else {
		_ = s.Close()
	}
	e.redirect.Store("http://192.0.2.10:5004")
	if _, err := a.Open(t.Context(), ref, config, locator); !errors.Is(err, livetv.ErrBlockedAddress) {
		t.Errorf("a tune redirected to another host: %v, want blocked", err)
	}
	if _, err := a.Lineup(t.Context(), livetv.SourceRef{}, config); !errors.Is(err, livetv.ErrBlockedAddress) {
		t.Errorf("a discovery document redirected to another host: %v, want blocked", err)
	}
}

func isLimit(err error, scope livetv.LimitScope) bool {
	limit, ok := errors.AsType[*livetv.LimitError](err)
	return ok && limit.Scope == scope
}

// discoveryResponder answers discovery requests as a device does; extra
// tags (another address) are added to show they are not followed.
func discoveryResponder(t *testing.T, deviceID uint32) *net.UDPConn {
	t.Helper()
	conn, err := net.ListenUDP("udp4", &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1)})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = conn.Close() })
	go func() {
		buf := make([]byte, 1500)
		for {
			n, from, err := conn.ReadFromUDP(buf)
			if err != nil {
				return
			}
			if n < 4 || binary.BigEndian.Uint16(buf[0:2]) != packetDiscoverRequest {
				continue
			}
			payload := []byte{tagDeviceType, 4, 0, 0, 0, 1, tagDeviceID, 4}
			payload = binary.BigEndian.AppendUint32(payload, deviceID)
			payload = append(payload, tagTunerCount, 1, 2)
			other := "http://198.51.100.7:80"
			payload = append(payload, 0x2A, byte(len(other)))
			payload = append(payload, other...)
			_, _ = conn.WriteToUDP(framePacket(packetDiscoverReply, payload), from)
			_, _ = conn.WriteToUDP([]byte("not a reply"), from)
		}
	}()
	return conn
}

func TestDiscoveryUsesTheAnswersAddress(t *testing.T) {
	e := newTunerEmulator(t, nil)
	allow(t, e.srv)
	responder := discoveryResponder(t, 0x1050ABCD)
	d := NewDiscovery(NewTuner())
	d.Wait = 300 * time.Millisecond
	d.targets = func() []*net.UDPAddr { return []*net.UDPAddr{responder.LocalAddr().(*net.UDPAddr)} }
	u, _ := url.Parse(e.srv.URL)
	d.httpPort, _ = strconv.Atoi(u.Port())
	found, err := d.Discover(t.Context())
	if err != nil || len(found) != 1 {
		t.Fatalf("found %+v, %v", found, err)
	}
	got := found[0]
	if got.DeviceID != "1050ABCD" || got.Model != "TUNER-2" || got.TunerCount != 3 {
		t.Errorf("found %+v", got)
	}
	if base := got.BaseURL.Reveal(); base != "http://127.0.0.1:"+u.Port() {
		t.Errorf("base %q: the address the answer came from, not one it names", base)
	}
	if _, ok := parseDiscoveryReply(append(framePacket(packetDiscoverReply, []byte{tagDeviceType, 4, 0, 0, 0, 1}), 0)); ok {
		t.Errorf("a frame of the wrong length is refused")
	}
	bad := framePacket(packetDiscoverReply, []byte{tagDeviceType, 4, 0, 0, 0, 1, tagDeviceID, 4, 1, 2, 3, 4})
	bad[len(bad)-1] ^= 0xFF
	if _, ok := parseDiscoveryReply(bad); ok {
		t.Errorf("a wrong checksum is refused")
	}
	if !strings.HasPrefix(string(discoverRequest()[:2]), "\x00\x02") {
		t.Errorf("the request's type")
	}
}

// A device that answers discovery and then never serves its document costs
// discovery a few seconds, not a document request's whole timeout.
func TestDiscoveryBoundsEachDevice(t *testing.T) {
	reached := make(chan struct{}, 1)
	stuck := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		select {
		case reached <- struct{}{}:
		default:
		}
		<-r.Context().Done()
	}))
	defer stuck.Close()
	allow(t, stuck)
	responder := discoveryResponder(t, 0x1050ABCD)
	d := NewDiscovery(NewTuner())
	d.Wait, d.deviceTimeout = 200*time.Millisecond, 300*time.Millisecond
	d.targets = func() []*net.UDPAddr { return []*net.UDPAddr{responder.LocalAddr().(*net.UDPAddr)} }
	u, _ := url.Parse(stuck.URL)
	d.httpPort, _ = strconv.Atoi(u.Port())
	start := time.Now()
	found, err := d.Discover(t.Context())
	if elapsed := time.Since(start); elapsed > 3*time.Second || err != nil || len(found) != 0 {
		t.Errorf("after %v: %+v %v; want no tuner, quickly", elapsed, found, err)
	}
	select {
	case <-reached:
	default:
		t.Errorf("the device's document was never asked for, so its bound was not tested")
	}
}

// A tuner configured by a name that does not resolve right now is a tuner
// to try again, not an address refused for good; and one address spelled
// two ways is one device.
func TestTunerDeviceNameAndSpelling(t *testing.T) {
	a := NewTuner()
	config := livetv.SourceConfig{Tuner: &livetv.TunerConfig{BaseURL: livetv.NewSecret("http://tuner.invalid")}}
	_, err := a.Open(t.Context(), livetv.SourceRef{ID: "t", ConfigGeneration: 1}, config, livetv.NewSecret("http://192.168.1.50:5004/auto/v2.1"))
	if !errors.Is(err, livetv.ErrUpstreamUnavailable) || errors.Is(err, livetv.ErrUpstreamDenied) {
		t.Errorf("a name that does not resolve: %v, want unavailable", err)
	}
	base, _ := url.Parse("http://[fd00::1]")
	addrs, err := deviceAddrs(t.Context(), base)
	if err != nil {
		t.Fatal(err)
	}
	lineup := tunerLineup(base, []tunerChannel{{GuideNumber: "2.1", GuideName: "K", URL: "http://[fd00:0:0:0:0:0:0:1]:5004/auto/v2.1"}}, addrs)
	if len(lineup.Channels) != 1 {
		t.Errorf("the device's address spelled another way: %+v", lineup.Rejected)
	}
}

// An open whose source never answers with headers ran out of its time.
func TestOpenStalledBeforeHeadersIsOutOfTime(t *testing.T) {
	stall := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { <-r.Context().Done() }))
	defer stall.Close()
	allow(t, stall)
	a := NewPlaylist("")
	a.openTimeout = 300 * time.Millisecond
	config := livetv.SourceConfig{Playlist: &livetv.PlaylistConfig{Location: livetv.Location{File: "x"}}}
	if _, err := a.Open(t.Context(), livetv.SourceRef{ID: "s", ConfigGeneration: 1}, config, livetv.NewSecret(stall.URL+"/1.ts")); !errors.Is(err, errOpenBudget) {
		t.Errorf("a stall before headers: %v, want the open's budget", err)
	}
}

// A tuner document over its bound is too large even when it parses: a
// lineup followed by megabytes of padding is refused, not applied.
func TestTunerDocumentBoundHoldsOnSuccess(t *testing.T) {
	f := newTunerFixture(t)
	padded := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/discover.json" {
			_, _ = w.Write([]byte(`{"DeviceID":"1","TunerCount":1}`))
			return
		}
		_, _ = w.Write([]byte(`[{"GuideNumber":"2.1","GuideName":"K","URL":"` + "http://" + r.Host + `/auto/v2.1"}]`))
		_, _ = w.Write(bytes.Repeat([]byte(" "), maxTunerDocumentBytes+1))
	}))
	defer padded.Close()
	allow(t, padded)
	config := livetv.SourceConfig{Tuner: &livetv.TunerConfig{BaseURL: livetv.NewSecret(padded.URL)}}
	if _, err := f.a.Lineup(t.Context(), livetv.SourceRef{}, config); !errors.Is(err, ErrTooLarge) {
		t.Errorf("a padded lineup: %v, want too large", err)
	}
}

// A private address saved without the switch (a name resolving to one, or
// a source saved before save refused literals) is refused at test, at a
// refresh's read and at open, by the guard.
func TestAPrivateAddressWithoutTheSwitchIsRefused(t *testing.T) {
	a := NewPlaylist("")
	config := livetv.SourceConfig{Playlist: &livetv.PlaylistConfig{Location: livetv.Location{URL: livetv.NewSecret("http://10.20.30.40/acct/list")}}}
	if result, _ := a.Test(t.Context(), livetv.SourceRef{}, config); result.Failure != livetv.FailureBlockedAddress {
		t.Errorf("test: %+v", result)
	}
	if _, err := a.Lineup(t.Context(), livetv.SourceRef{ID: "s", ConfigGeneration: 1}, config); !errors.Is(err, livetv.ErrBlockedAddress) {
		t.Errorf("refresh: %v", err)
	}
	if _, err := a.Open(t.Context(), livetv.SourceRef{ID: "s", ConfigGeneration: 1}, config, livetv.NewSecret("http://10.20.30.41/acct/1.ts")); !errors.Is(err, livetv.ErrBlockedAddress) {
		t.Errorf("open: %v", err)
	}
}
