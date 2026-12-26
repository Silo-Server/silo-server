package api

import (
	"bytes"
	"io"
	"net/http"
	"os"
	"strings"
	"sync"
	"testing"

	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/Silo-Server/silo-server/internal/activitylog"
	"github.com/Silo-Server/silo-server/internal/clientip"
	"github.com/Silo-Server/silo-server/internal/config"
	"github.com/Silo-Server/silo-server/internal/livetv"
	"github.com/Silo-Server/silo-server/internal/playback"
	"github.com/Silo-Server/silo-server/internal/secret"
	"github.com/Silo-Server/silo-server/internal/userstore/pgstore"
)

// recordedRows is an activity log that keeps what it is given.
type recordedRows struct {
	mu   sync.Mutex
	rows []activitylog.LogEntry
}

func (r *recordedRows) Write(entry activitylog.LogEntry) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.rows = append(r.rows, entry)
}

func (r *recordedRows) Close() error { return nil }

func (r *recordedRows) paths() []string {
	r.mu.Lock()
	defer r.mu.Unlock()
	out := make([]string, len(r.rows))
	for i, row := range r.rows {
		out[i] = row.Path
	}
	return out
}

// exclusionAnswer is what a test request was answered.
type exclusionAnswer struct {
	status int
	header http.Header
}

// liveDeliveryServer serves the whole router over pool, with activity as its
// activity log.
func liveDeliveryServer(t *testing.T, pool *pgxpool.Pool, activity activitylog.Writer) string {
	t.Helper()
	cfg, err := config.LoadFromDB(map[string]string{})
	if err != nil {
		t.Fatal(err)
	}
	cfg.Auth.JWTSecret = "live-delivery-exclusions-secret-0123456789"
	cipher, err := secret.New(bytes.Repeat([]byte{7}, secret.MinMasterKeyLen))
	if err != nil {
		t.Fatal(err)
	}
	server := serveLiveTestAPI(t, Dependencies{Config: cfg, DB: pool, SecretCipher: cipher,
		ClientIPResolver: clientip.NewResolver(nil), NodeID: "live-delivery-exclusions", PublicURL: "https://silo.example.test",
		UserStoreProvider: pgstore.NewPostgresProvider(pool), SessionMgr: playback.NewSessionManager(0, 0), ActivityLogWriter: activity}, false)
	return server.URL
}

// TestLiveDeliveryIsNeitherCompressedNorLoggedAsActivityDB sends live
// delivery fetches through the whole router, with every middleware a real
// request passes, and pins the two things the router does for these paths
// that no part can: a segment and a playlist go out as the delivery handler
// wrote them, uncompressed and with the writer's fast path for a file
// intact, though the client accepts gzip and the same server compresses
// another answer; and no fetch writes an activity row, whether it is served
// or refused, while an ordinary request still does.
func TestLiveDeliveryIsNeitherCompressedNorLoggedAsActivityDB(t *testing.T) {
	dsn := os.Getenv("SILO_TEST_DATABASE_URL")
	if dsn == "" {
		t.Skip("SILO_TEST_DATABASE_URL is not set")
	}
	pool, err := pgxpool.New(t.Context(), dsn)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(pool.Close)

	// A delivery part that serves text a compressor would gladly take, and
	// notes whether the writer it was handed can still send a file.
	playlist := []byte("#EXTM3U\n" + strings.Repeat("#EXTINF:4.0,\nseg_000001.ts\n", 2000))
	segment := bytes.Repeat([]byte("transport stream packet "), 8000)
	var mu sync.Mutex
	fastPath := map[string]bool{}
	setLiveParts(t, liveTVPart{Name: "delivery", Build: func(_ Dependencies, core *liveTV) error {
		core.Delivery = http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			_, fast := w.(io.ReaderFrom)
			mu.Lock()
			fastPath[r.URL.Path] = fast
			mu.Unlock()
			w.Header().Set("Cache-Control", livetv.DeliveryCache)
			switch {
			case strings.Contains(r.URL.Path, "/unknown-grant/"):
				w.Header().Set(livetv.DeliveryRefusalHeader, livetv.RefusalNotFound)
				w.WriteHeader(http.StatusNotFound)
			case strings.HasSuffix(r.URL.Path, ".ts"):
				w.Header().Set("Content-Type", livetv.ContentTypeTS)
				_, _ = io.Copy(w, bytes.NewReader(segment))
			default:
				w.Header().Set("Content-Type", livetv.ContentTypeHLS)
				_, _ = w.Write(playlist)
			}
		})
		return nil
	}})

	activity := &recordedRows{}
	serverURL := liveDeliveryServer(t, pool, activity)

	// A transport that does not undo compression behind the test's back.
	client := &http.Client{Transport: &http.Transport{DisableCompression: true}}
	get := func(path string) (exclusionAnswer, []byte) {
		t.Helper()
		request, err := http.NewRequestWithContext(t.Context(), http.MethodGet, serverURL+path, nil)
		if err != nil {
			t.Fatal(err)
		}
		request.Header.Set("Accept-Encoding", "gzip, br, zstd")
		response, err := client.Do(request)
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = response.Body.Close() }()
		body, err := io.ReadAll(response.Body)
		if err != nil {
			t.Fatal(err)
		}
		return exclusionAnswer{response.StatusCode, response.Header}, body
	}

	// The control: this server does compress, and does log activity.
	control, _ := get("/api/v2/openapi.json")
	if control.status != http.StatusOK || control.header.Get("Content-Encoding") == "" {
		t.Fatalf("the control answer is %d with Content-Encoding %q; the server under test does not compress, so the test proves nothing",
			control.status, control.header.Get("Content-Encoding"))
	}

	base := livetv.DeliveryPrefix + "a-grant-of-some-length/"
	for path, want := range map[string][]byte{base + "e/1/seg_000001.ts": segment, base + "e/1/" + livetv.MediaName: playlist, base + livetv.MasterName: playlist} {
		response, body := get(path)
		if response.status != http.StatusOK || response.header.Get("Content-Encoding") != "" || !bytes.Equal(body, want) {
			t.Errorf("%s: %d, Content-Encoding %q, %d bytes of %d; want it as the handler wrote it", livetv.ScrubDeliveryPath(path),
				response.status, response.header.Get("Content-Encoding"), len(body), len(want))
		}
		if response.header.Get("Cache-Control") != livetv.DeliveryCache {
			t.Errorf("%s: Cache-Control %q", livetv.ScrubDeliveryPath(path), response.header.Get("Cache-Control"))
		}
		mu.Lock()
		fast := fastPath[path]
		mu.Unlock()
		if !fast {
			t.Errorf("%s: the writer the delivery handler was given cannot send a file directly", livetv.ScrubDeliveryPath(path))
		}
	}
	// A refused fetch of a made-up grant, as a flood would send.
	if refused, _ := get(livetv.DeliveryPrefix + "unknown-grant/" + livetv.MasterName); refused.status != http.StatusNotFound || refused.header.Get("Content-Encoding") != "" {
		t.Errorf("a refused fetch: %d, Content-Encoding %q", refused.status, refused.header.Get("Content-Encoding"))
	}

	logged := activity.paths()
	sawControl := false
	for _, path := range logged {
		if strings.HasPrefix(path, livetv.DeliveryPrefix) {
			t.Errorf("a delivery fetch wrote an activity row: %s", livetv.ScrubDeliveryPath(path))
		}
		sawControl = sawControl || path == "/api/v2/openapi.json"
	}
	if !sawControl {
		t.Fatalf("the control request wrote no activity row (rows: %d); the activity log is not wired, so the test proves nothing", len(logged))
	}
}
