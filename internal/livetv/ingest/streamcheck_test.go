package ingest

import (
	"context"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/Silo-Server/silo-server/internal/livetv"
)

// The source test holds a playlist's stream addresses to the rule a tune
// holds them to: an address the policy refuses fails the test as
// blocked_address, which the admin page words as a network the server may
// not reach and the private network switch, while the channels are still
// counted. It opens no connection to a stream address, and a name that
// does not resolve hides no refused host after it.
func TestTheSourceTestAppliesTheRuleToStreamAddresses(t *testing.T) {
	var connections atomic.Int32
	counted := func() *httptest.Server {
		server := httptest.NewUnstartedServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {}))
		server.Config.ConnState = func(_ net.Conn, state http.ConnState) {
			if state == http.StateNew {
				connections.Add(1)
			}
		}
		server.Start()
		t.Cleanup(server.Close)
		allow(t, server)
		return server
	}
	streams := counted()
	dir := t.TempDir()
	a := NewPlaylist(dir)
	test := func(name, document string, allowPrivate bool) livetv.TestResult {
		t.Helper()
		writeFile(t, dir, name, "#EXTM3U\n"+document)
		result, err := a.Test(t.Context(), livetv.SourceRef{}, livetv.SourceConfig{Playlist: &livetv.PlaylistConfig{
			Location: livetv.Location{File: name}, AllowPrivate: allowPrivate}})
		if err != nil {
			t.Fatal(err)
		}
		return result
	}
	local := "#EXTINF:-1,Local\n" + streams.URL + "/1.ts\n"
	private := "#EXTINF:-1,Private\nhttp://10.255.0.7/acct/2.ts\n"
	unknown := "#EXTINF:-1,Unknown\nhttp://nowhere.invalid/3.ts\n"

	if r := test("allowed.txt", local+unknown, false); !r.OK || r.Failure != "" || r.Channels != 2 {
		t.Errorf("streams the rule allows, or whose name does not resolve: %+v", r)
	}
	if r := test("private.txt", local+private, false); r.OK || r.Failure != livetv.FailureBlockedAddress || r.Channels != 2 {
		t.Errorf("a private stream address without the switch: %+v, want blocked_address with both channels counted", r)
	}
	if r := test("unknown-first.txt", unknown+private, false); r.Failure != livetv.FailureBlockedAddress {
		t.Errorf("a refused host after a name that does not resolve: %+v", r)
	}
	if r := test("metadata.txt", "#EXTINF:-1,Metadata\nhttp://169.254.169.254/latest/1.ts\n", true); r.Failure != livetv.FailureBlockedAddress {
		t.Errorf("an address refused whatever the switch: %+v", r)
	}
	// Ports of one host are one host of the sample: streams on four ports
	// of one host do not keep a refused host after them from the check.
	var ports strings.Builder
	for i := range streamCheckHosts {
		port := counted()
		fmt.Fprintf(&ports, "#EXTINF:-1,Port %d\n%s/port%d.ts\n", i, port.URL, i)
	}
	if r := test("ports.txt", ports.String()+private, false); r.Failure != livetv.FailureBlockedAddress {
		t.Errorf("a refused host after streams on four ports of another: %+v", r)
	}
	if n := connections.Load(); n != 0 {
		t.Errorf("the test opened %d connections to stream addresses", n)
	}
	// A test that ends before a name could resolve fails; it is never
	// taken for one that passed.
	ended, cancel := context.WithCancel(t.Context())
	cancel()
	writeFile(t, dir, "ended.txt", "#EXTM3U\n"+unknown+private)
	if r, err := a.Test(ended, livetv.SourceRef{}, livetv.SourceConfig{Playlist: &livetv.PlaylistConfig{
		Location: livetv.Location{File: "ended.txt"}}}); !errors.Is(err, context.Canceled) {
		t.Errorf("a test whose context ended: %+v, %v; want the context's error", r, err)
	}
}

// One host spelled four ways is one host of the sample: it does not keep a
// refused host after it from the check.
func TestTheSampleCountsAHostOnceHoweverItIsSpelled(t *testing.T) {
	streams := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {}))
	defer streams.Close()
	allow(t, streams)
	_, port, _ := strings.Cut(strings.TrimPrefix(streams.URL, "http://127.0.0.1"), ":")
	var document strings.Builder
	document.WriteString("#EXTM3U\n")
	for i, host := range []string{"127.0.0.1", "[::ffff:127.0.0.1]", "[::FFFF:127.0.0.1]", "[0:0:0:0:0:ffff:7f00:1]"} {
		fmt.Fprintf(&document, "#EXTINF:-1,Spelling %d\nhttp://%s:%s/s%d.ts\n", i, host, port, i)
	}
	document.WriteString("#EXTINF:-1,Private\nhttp://10.255.0.7/acct/p.ts\n")
	dir := t.TempDir()
	writeFile(t, dir, "list.txt", document.String())
	result, err := NewPlaylist(dir).Test(t.Context(), livetv.SourceRef{}, livetv.SourceConfig{Playlist: &livetv.PlaylistConfig{
		Location: livetv.Location{File: "list.txt"}}})
	if err != nil || result.Failure != livetv.FailureBlockedAddress {
		t.Errorf("a refused host after one host spelled four ways: %+v, %v", result, err)
	}
	for _, names := range [][]string{{"Example.COM", "example.com", "EXAMPLE.com.", "example.com."}, {"2001:db8::1", "2001:DB8::1", "2001:db8:0::1"}} {
		for _, name := range names[1:] {
			if hostKey(name) != hostKey(names[0]) {
				t.Errorf("%q and %q are keyed %q and %q", names[0], name, hostKey(names[0]), hostKey(name))
			}
		}
	}
}

func TestPlaylistLocalStreamsStayOnConfiguredEndpoint(t *testing.T) {
	for _, addr := range livetv.OwnAddresses() {
		if !addr.IsGlobalUnicast() || !(livetv.AddressPolicy{AllowPrivate: true}).Allows(addr, nil) {
			continue
		}
		local := func(port string) string { return "http://" + net.JoinHostPort(addr.String(), port) }
		source := livetv.Location{URL: livetv.NewSecret(local("9191") + "/output/m3u")}
		defaultSource := livetv.Location{URL: livetv.NewSecret(local("80") + "/output/m3u")}
		policy := playlistPolicy(&livetv.PlaylistConfig{Location: defaultSource, AllowPrivate: true})
		mixed := []livetv.LineupChannel{
			{Locator: livetv.NewSecret(strings.TrimSuffix(local("80"), ":80") + "/allowed")},
			{Locator: livetv.NewSecret(local("9192") + "/other")},
		}
		if blocked, err := refusedStreamAddress(t.Context(), policy, mixed); err != nil || !blocked {
			t.Errorf("mixed ports: blocked %t, %v", blocked, err)
		}
		for _, tc := range []struct {
			location livetv.Location
			port     string
			blocked  bool
		}{
			{source, "9191", false}, {source, "9192", true},
			{livetv.Location{File: "local.m3u"}, "9191", true},
			{livetv.Location{URL: livetv.NewSecret("https://tv.example:9191/list")}, "9191", true},
		} {
			policy := playlistPolicy(&livetv.PlaylistConfig{Location: tc.location, AllowPrivate: true})
			blocked, err := refusedStreamAddress(t.Context(), policy, []livetv.LineupChannel{{Locator: livetv.NewSecret(local(tc.port) + "/proxy/ts/stream/news")}})
			if err != nil || blocked != tc.blocked {
				t.Errorf("stream port %s: blocked %t, %v, want %t", tc.port, blocked, err, tc.blocked)
			}
		}
		return
	}
	t.Skip("requires a non-loopback network interface")
}
