package ingest

import (
	"bytes"
	"fmt"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/Silo-Server/silo-server/internal/livetv"
)

// redactionParts are pieces of the addresses below; none may reach an
// error, a result or a log line.
var redactionParts = []string{"acctuser", "acctpass", "tokenvalue", "headervalue"}

func assertNoAddress(t *testing.T, where, text string) {
	t.Helper()
	for _, part := range redactionParts {
		if strings.Contains(text, part) {
			t.Errorf("%s holds %q: %s", where, part, text)
		}
	}
}

// A failed fetch and a failed open reveal no part of the address, through
// the guard and through a client whose own errors carry it: a plain stream
// address, and each request a segmented channel makes (its master, variant
// segments and keys, and where they redirect).
func TestFailuresRevealNoAddress(t *testing.T) {
	var logs bytes.Buffer
	saved := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(&logs, &slog.HandlerOptions{Level: slog.LevelDebug})))
	t.Cleanup(func() { slog.SetDefault(saved) })

	mux := http.NewServeMux()
	srv := httptest.NewServer(mux)
	defer srv.Close()
	mux.HandleFunc("/acctuser/acctpass/denied", func(w http.ResponseWriter, r *http.Request) {
		http.Error(w, "denied for acctuser", http.StatusForbidden)
	})
	mux.HandleFunc("/acctuser/acctpass/cut", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Length", "100000")
		// Cut before the program map: the stream never became valid.
		_, _ = w.Write(makeTS(tsStreamSpec{videoType: streamH264})[:200])
	})
	mux.HandleFunc("/acctuser/acctpass/html", func(w http.ResponseWriter, r *http.Request) {
		_, _ = fmt.Fprint(w, "<html>acctuser has too many connections</html>")
	})
	// Segmented channels: each request of theirs fails in its own way, and
	// every address in them carries the account and a token.
	hls := func(path, body string) {
		mux.HandleFunc(path, func(w http.ResponseWriter, r *http.Request) { _, _ = fmt.Fprint(w, body) })
	}
	const media = "#EXTM3U\n#EXT-X-TARGETDURATION:2\n"
	hls("/acctuser/acctpass/hls-denied.m3u8", media+"#EXTINF:2,\nseg-denied.ts?token=tokenvalue\n#EXTINF:2,\nseg-denied.ts?token=tokenvalue&n=2\n")
	mux.HandleFunc("/acctuser/acctpass/seg-denied.ts", func(w http.ResponseWriter, r *http.Request) {
		http.Error(w, "denied for acctuser", http.StatusForbidden)
	})
	hls("/acctuser/acctpass/hls-cut.m3u8", media+"#EXTINF:2,\ncut?token=tokenvalue\n")
	hls("/acctuser/acctpass/hls-map.m3u8", media+"#EXT-X-MAP:URI=\"init.mp4?token=tokenvalue\"\n#EXTINF:2,\nseg.m4s?token=tokenvalue\n")
	hls("/acctuser/acctpass/hls-blocked.m3u8", media+"#EXTINF:2,\nhttp://192.0.2.7/acctuser/acctpass/s.ts?token=tokenvalue\n")
	hls("/acctuser/acctpass/hls-master.m3u8", "#EXTM3U\n#EXT-X-STREAM-INF:BANDWIDTH=1\nmissing.m3u8?token=tokenvalue\n")
	hls("/acctuser/acctpass/hls-html.m3u8", media+"#EXTINF:2,\nhtml?token=tokenvalue\n")
	hls("/acctuser/acctpass/hls-key.m3u8", media+"#EXT-X-KEY:METHOD=AES-128,URI=\"nokey?token=tokenvalue\"\n#EXTINF:2,\nhtml?token=tokenvalue\n")
	hls("/acctuser/acctpass/hls-key-blocked.m3u8",
		media+"#EXT-X-KEY:METHOD=AES-128,URI=\"http://192.0.2.7/acctuser/acctpass/k?token=tokenvalue\"\n#EXTINF:2,\nhtml?token=tokenvalue\n")
	closed := httptest.NewServer(http.NotFoundHandler())
	closedURL := closed.URL
	closed.Close()

	addresses := []string{
		srv.URL + "/acctuser/acctpass/denied?token=tokenvalue",
		srv.URL + "/acctuser/acctpass/cut?token=tokenvalue",
		srv.URL + "/acctuser/acctpass/html?token=tokenvalue",
		closedURL + "/acctuser/acctpass/1.ts?token=tokenvalue",
		"http://acctuser-host.invalid/acctuser/acctpass/1.ts?token=tokenvalue",
		"http://192.0.2.7/acctuser/acctpass/1.ts?token=tokenvalue",
		"http://acctuser:acctpass@h.example/1.ts",
		"not a url %zz acctuser",
		srv.URL + "/acctuser/acctpass/hls-denied.m3u8?token=tokenvalue",
		srv.URL + "/acctuser/acctpass/hls-cut.m3u8?token=tokenvalue",
		srv.URL + "/acctuser/acctpass/hls-map.m3u8?token=tokenvalue",
		srv.URL + "/acctuser/acctpass/hls-blocked.m3u8?token=tokenvalue",
		srv.URL + "/acctuser/acctpass/hls-master.m3u8?token=tokenvalue",
		srv.URL + "/acctuser/acctpass/hls-html.m3u8?token=tokenvalue",
		srv.URL + "/acctuser/acctpass/hls-key.m3u8?token=tokenvalue",
		srv.URL + "/acctuser/acctpass/hls-key-blocked.m3u8?token=tokenvalue",
	}
	headers := map[string]livetv.Secret{"X-Key": livetv.NewSecret("headervalue")}
	run := func(name string, addresses []string) {
		a := NewPlaylist("")
		a.openTimeout = time.Second
		ref := livetv.SourceRef{ID: "s", ConfigGeneration: 1}
		for _, address := range addresses {
			config := livetv.SourceConfig{Playlist: &livetv.PlaylistConfig{Location: livetv.Location{URL: livetv.NewSecret(address)}, Headers: headers}}
			_, err := a.Lineup(t.Context(), ref, config)
			assertNoAddress(t, name+" lineup error", fmt.Sprintf("%v %+v %#v", err, err, err))
			result, err := a.Test(t.Context(), livetv.SourceRef{}, config)
			assertNoAddress(t, name+" test", fmt.Sprintf("%+v %v", result, err))
			_, err = a.Open(t.Context(), ref, config, livetv.NewSecret(address))
			if err == nil {
				t.Errorf("%s: an open of a failing address succeeded", name)
			}
			assertNoAddress(t, name+" open error", fmt.Sprintf("%v %+v %#v", err, err, err))
			tuner := livetv.SourceConfig{Tuner: &livetv.TunerConfig{BaseURL: livetv.NewSecret(address)}}
			_, err = NewTuner().Lineup(t.Context(), ref, tuner)
			assertNoAddress(t, name+" tuner error", fmt.Sprintf("%v %+v %#v", err, err, err))
		}
	}
	// Through the guard as it stands: loopback, documentation and private
	// addresses are refused, a name that does not resolve is unreachable.
	run("refused", addresses)
	// Through the guard with the test's servers allowed: refusals, a cut
	// body, an HTML answer and a refused connection come from the servers.
	allow(t, srv, closed)
	run("reached", addresses)
	assertNoAddress(t, "the log", logs.String())
}
