package epg

import (
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Silo-Server/silo-server/internal/buildinfo"
	"github.com/Silo-Server/silo-server/internal/livetv"
	"github.com/Silo-Server/silo-server/internal/livetv/livetvtest"
)

// TestOpenerReadsTheImportDirectoryOnly pins the file location: a file in
// the import directory is read, and a path that leaves it, a missing file
// and a server with no directory all fail alike.
func TestOpenerReadsTheImportDirectoryOnly(t *testing.T) {
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "guide.xml"), []byte("<tv/>"), 0o600); err != nil {
		t.Fatal(err)
	}
	outside := filepath.Join(t.TempDir(), "secret.xml")
	if err := os.WriteFile(outside, []byte("<tv/>"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(outside, filepath.Join(dir, "link.xml")); err != nil {
		t.Fatal(err)
	}
	opener := &Opener{ImportDir: dir}
	body, err := opener.Open(t.Context(), livetv.GuideSourceConfig{Location: livetv.Location{File: "guide.xml"}})
	if err != nil {
		t.Fatalf("open: %v", err)
	}
	_ = body.Close()
	for name, open := range map[string]func() error{
		"a parent path":       func() error { _, err := opener.Open(t.Context(), fileConfig("../guide.xml")); return err },
		"a link out":          func() error { _, err := opener.Open(t.Context(), fileConfig("link.xml")); return err },
		"a missing file":      func() error { _, err := opener.Open(t.Context(), fileConfig("none.xml")); return err },
		"no import directory": func() error { _, err := (&Opener{}).Open(t.Context(), fileConfig("guide.xml")); return err },
	} {
		if err := open(); !errors.Is(err, livetv.ErrImportFile) || FailureCode(err) != livetv.FailureFileNotFound {
			t.Errorf("%s: %v", name, err)
		}
	}
}

func fileConfig(path string) livetv.GuideSourceConfig {
	return livetv.GuideSourceConfig{Location: livetv.Location{File: path}}
}

// A server can gzip the HTTP response even when the file is already gzip.
func TestFetchGzippedXMLTVWithHTTPGzip(t *testing.T) {
	doc := guideDoc(utc("2026-12-08T00:00:00Z"), "+0000", map[string][]string{"a": {"News"}})
	body := gzipped(t, gzipped(t, doc))
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Encoding", "gzip")
		_, _ = io.WriteString(w, body)
	}))
	t.Cleanup(server.Close)
	livetvtest.AllowServers(t, server)
	cfg := livetv.GuideSourceConfig{Location: livetv.Location{URL: livetv.NewSecret(server.URL + "/guide.xml.gz")}}
	r, err := (&Opener{}).Open(t.Context(), cfg)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = r.Close() }()
	out := &sink{}
	if _, _, err := (&Parser{}).ParseCounted(t.Context(), r, out); err != nil {
		t.Fatal(err)
	}
	if got := out.program(t, "a now").ChannelKey; got != "a" {
		t.Errorf("program channel = %q, want a", got)
	}
}

// TestOpenerFetchesWithoutTellingTheAddress pins the address location,
// through the guarded client: a fetch sends the source's headers to its
// host and to no other, each refusal maps to its code, a body that stops
// sending is given up, a loopback server the test did not allow is refused,
// and no error carries any part of the address.
func TestOpenerFetchesWithoutTellingTheAddress(t *testing.T) {
	const credential = "account-7-secret"
	elsewhere := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("X-Token") != "" {
			w.WriteHeader(http.StatusTeapot)
			return
		}
		_, _ = io.WriteString(w, "<tv/>")
	}))
	t.Cleanup(elsewhere.Close)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/" + credential + "/moved":
			http.Redirect(w, r, elsewhere.URL+"/guide.xml", http.StatusFound)
		case "/" + credential + "/guide.xml":
			if r.Header.Get("X-Token") != "t-9" {
				w.WriteHeader(http.StatusBadRequest)
				return
			}
			_, _ = io.WriteString(w, "<tv/>")
		case "/" + credential + "/denied":
			w.WriteHeader(http.StatusForbidden)
		case "/" + credential + "/stall":
			_, _ = io.WriteString(w, "<tv>")
			w.(http.Flusher).Flush()
			<-r.Context().Done()
		default:
			w.WriteHeader(http.StatusServiceUnavailable)
		}
	}))
	t.Cleanup(server.Close)
	address := func(path string) livetv.GuideSourceConfig {
		return livetv.GuideSourceConfig{Location: livetv.Location{URL: livetv.NewSecret(server.URL + "/" + credential + path)},
			Headers: map[string]livetv.Secret{"X-Token": livetv.NewSecret("t-9")}}
	}
	livetvtest.AllowServers(t, server, elsewhere)
	plain := &Opener{StallTimeout: 50 * time.Millisecond}
	body, err := plain.Open(t.Context(), address("/guide.xml"))
	if err != nil {
		t.Fatalf("open: %v", err)
	}
	if text, _ := io.ReadAll(body); string(text) != "<tv/>" {
		t.Errorf("body = %q", text)
	}
	_ = body.Close()

	check := func(name string, err error, code string) {
		t.Helper()
		if FailureCode(err) != code {
			t.Errorf("%s: %v gives %s, want %s", name, err, FailureCode(err), code)
		}
		if err != nil && (strings.Contains(err.Error(), credential) || strings.Contains(err.Error(), "127.0.0.1")) {
			t.Errorf("%s: the error tells the address: %v", name, err)
		}
	}
	// A redirect to another host gets none of the source's headers.
	body, err = plain.Open(t.Context(), address("/moved"))
	if err != nil {
		t.Fatalf("a redirect elsewhere: %v; want it followed without the header", err)
	}
	_ = body.Close()
	_, err = plain.Open(t.Context(), address("/denied"))
	check("a refusal", err, livetv.FailureDenied)
	_, err = plain.Open(t.Context(), address("/gone"))
	check("a server error", err, livetv.FailureUnreachable)
	body, err = plain.Open(t.Context(), address("/stall"))
	if err != nil {
		t.Fatalf("open the stalling body: %v", err)
	}
	_, _, err = (&Parser{}).ParseCounted(context.Background(), body, &sink{})
	_ = body.Close()
	check("a body that stops sending", err, livetv.FailureUnreachable)
	unallowed := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { _, _ = io.WriteString(w, "<tv/>") }))
	t.Cleanup(unallowed.Close)
	_, err = plain.Open(t.Context(), livetv.GuideSourceConfig{Location: livetv.Location{URL: livetv.NewSecret(unallowed.URL + "/" + credential)}})
	check("a loopback server the test did not allow", err, livetv.FailureBlockedAddress)
	_, err = (&Opener{}).Open(t.Context(), livetv.GuideSourceConfig{Location: livetv.Location{URL: livetv.NewSecret("ftp://guide.example.test/" + credential)}})
	check("another scheme", err, livetv.FailureBlockedAddress)
}

// A guide fetch names the server unless the source's headers name a client.
func TestOpenerNamesTheServer(t *testing.T) {
	var agent atomic.Value
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		agent.Store(r.Header.Get("User-Agent"))
		_, _ = io.WriteString(w, "<tv/>")
	}))
	t.Cleanup(server.Close)
	livetvtest.AllowServers(t, server)
	for _, named := range []string{"", "Guide-Reader/1"} {
		config := livetv.GuideSourceConfig{Location: livetv.Location{URL: livetv.NewSecret(server.URL + "/guide.xml")}, Headers: map[string]livetv.Secret{}}
		want := buildinfo.UserAgent()
		if named != "" {
			config.Headers["User-Agent"], want = livetv.NewSecret(named), named
		}
		body, err := (&Opener{}).Open(t.Context(), config)
		if err != nil {
			t.Fatal(err)
		}
		_ = body.Close()
		if got, _ := agent.Load().(string); got != want {
			t.Errorf("asked by %q, want %q", got, want)
		}
	}
}
