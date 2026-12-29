package ingest

import (
	"fmt"
	"io"
	"net/http"
	"strings"
	"testing"

	"github.com/Silo-Server/silo-server/internal/buildinfo"
	"github.com/Silo-Server/silo-server/internal/livetv"
)

// Every request to a source names the server, as its other outbound
// requests do, unless the source's own headers name a client. A provider
// that answers an unnamed client with a page instead of its playlist is
// read. Another host the channel leads to is asked by the same name.
func TestSourceRequestsNameTheServer(t *testing.T) {
	for _, configured := range []string{"", "Custom-Player/2.1"} {
		clock := newFakeClock()
		l, other := newLiveHLS(t, clock), newLiveHLS(t, clock)
		l.set(func(l *liveHLS) { l.segmentBase = other.url("/") })
		l.mux.HandleFunc("/list", func(w http.ResponseWriter, r *http.Request) {
			if strings.HasPrefix(r.Header.Get("User-Agent"), "Go-http-client") {
				_, _ = io.WriteString(w, "<html>please use a supported player</html>")
				return
			}
			_, _ = fmt.Fprintf(w, "#EXTM3U\n#EXTINF:-1,One\n%s\n", l.url("/live/media.m3u8"))
		})
		l.mux.HandleFunc("/discover.json", func(w http.ResponseWriter, r *http.Request) {})
		headers := map[string]livetv.Secret{}
		want := buildinfo.UserAgent()
		if configured != "" {
			headers["User-Agent"], want = livetv.NewSecret(configured), configured
		}
		a := hlsAdapter(clock)
		config := livetv.SourceConfig{Playlist: &livetv.PlaylistConfig{Location: livetv.Location{URL: livetv.NewSecret(l.url("/list"))}, Headers: headers}}
		lineup, err := a.Lineup(t.Context(), testRef, config)
		if err != nil {
			t.Fatalf("a provider that answers only a named client: %v", err)
		}
		s, err := a.Open(t.Context(), testRef, config, lineup.Channels[0].Locator)
		if err != nil {
			t.Fatalf("open: %v", err)
		}
		if _, err := readMarkers(t, s, 2); err != nil {
			t.Fatal(err)
		}
		_ = s.Close()
		if configured == "" {
			_, _ = NewTuner().Lineup(t.Context(), testRef, livetv.SourceConfig{Tuner: &livetv.TunerConfig{BaseURL: livetv.NewSecret(l.url("/"))}})
		}
		l.mu.Lock()
		for path, agent := range l.agents {
			if agent != want {
				t.Errorf("%s was asked by %q, want %q", path, agent, want)
			}
		}
		if _, ok := l.agents["/live/media.m3u8"]; !ok || len(l.agents) < 2 {
			t.Errorf("requests seen: %v", l.agents)
		}
		l.mu.Unlock()
		other.mu.Lock()
		for path, agent := range other.agents {
			if agent != want {
				t.Errorf("%s on another host was asked by %q, want %q", path, agent, want)
			}
		}
		if len(other.agents) == 0 {
			t.Error("no segment came from the other host")
		}
		other.mu.Unlock()
	}
}
