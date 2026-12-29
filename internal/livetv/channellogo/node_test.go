//go:build silo_node

package channellogo

import (
	"bytes"
	"context"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/Silo-Server/silo-server/internal/livetv"
)

// A build without the image library cannot make a logo: the service says so
// once when it starts, signs no URL and answers every request not found, so
// clients draw monograms.
func TestLogosAreOffInABuildWithoutImages(t *testing.T) {
	var logs bytes.Buffer
	candidates := &fakeNodeCandidates{}
	svc := New(Config{Dir: t.TempDir() + "/logos", Secret: "s", Candidates: candidates,
		Log: slog.New(slog.NewTextHandler(&logs, nil))})
	if err := svc.Start(context.Background()); err != nil {
		t.Fatal(err)
	}
	defer func() { _ = svc.Close() }()
	if n := strings.Count(logs.String(), "TV channel logos are off"); n != 1 {
		t.Errorf("said %d times that logos are off: %s", n, logs.String())
	}
	if urls := svc.URLs(context.Background(), []string{"ch"}); len(urls) != 0 || candidates.calls != 0 {
		t.Errorf("signed %v, read %d times", urls, candidates.calls)
	}
	r := httptest.NewRequest(http.MethodGet, Route+"ch/0123456789abcdef0123456789abcdef?exp=1&sig=s", nil)
	if err := svc.ServeLogo(httptest.NewRecorder(), r); err != ErrNotFound {
		t.Errorf("the route: %v, want not found", err)
	}
}

type fakeNodeCandidates struct{ calls int }

func (f *fakeNodeCandidates) Candidates(context.Context, []string) (map[string][]Candidate, error) {
	f.calls++
	return map[string][]Candidate{"ch": {{Address: livetv.NewSecret("http://192.0.2.1/a.png"), Origin: OriginPlaylist, SourceID: "s"}}}, nil
}
