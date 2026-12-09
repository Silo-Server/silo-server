package transcodenode

import (
	"bytes"
	"compress/gzip"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"

	"github.com/Silo-Server/silo-server/internal/nodeauth/nodeauthtest"
)

func TestSkipTranscodeNodeMediaCompression(t *testing.T) {
	tests := []struct {
		method, path string
		want         bool
	}{
		{http.MethodGet, "/api/v1/health", false},
		{http.MethodHead, "/api/v1/health", true},
		{http.MethodGet, "/hw-capabilities", false},
		{http.MethodGet, "/status", false},
		{http.MethodGet, "/downloads/artifacts", false},
		{http.MethodGet, "/downloads/artifacts/art-123", true},
		{http.MethodHead, "/downloads/artifacts/art-123", true},
		{http.MethodDelete, "/downloads/artifacts/art-123", false},
		{http.MethodGet, "/remux/sess-1", true},
		{http.MethodHead, "/remux/sess-1", true},
		{http.MethodGet, "/transcode/sess-1/master.m3u8", false},
		{http.MethodGet, "/transcode/sess-1/segment/sub_00001.vtt", false},
		{http.MethodGet, "/transcode/sess-1/segment/sub_3_00001.vtt", false},
		{http.MethodGet, "/transcode/sess-1/segment/00001.m4s", true},
		{http.MethodGet, "/transcode/sess-1/segment/00001.ts", true},
		{http.MethodPost, "/transcode/sess-1/segment/00001.ts/downloaded", false},
	}
	for _, tt := range tests {
		t.Run(tt.method+" "+tt.path, func(t *testing.T) {
			if got := skipTranscodeNodeMediaCompression(httptest.NewRequest(tt.method, tt.path, nil)); got != tt.want {
				t.Fatalf("skipTranscodeNodeMediaCompression = %v, want %v", got, tt.want)
			}
		})
	}
}

func TestTranscodeNodeCompressesHealthStatusAndArtifactsListing(t *testing.T) {
	const nodeKey = "node-compress-key"
	srv := newTestServer(t)
	srv.SetNodeKey(nodeKey)
	srv.metrics = newFakeSampler()
	// Populate several artifact files so /downloads/artifacts exceeds minEncodedLength.
	if err := os.MkdirAll(srv.artifactRoot, 0o755); err != nil {
		t.Fatal(err)
	}
	for i := range 10 {
		name := filepath.Join(srv.artifactRoot, "0123456789abcdef0123456789abcde"+string(rune('0'+i))+".mp4")
		if err := os.WriteFile(name, []byte("mp4-artifact-bytes"), 0o600); err != nil {
			t.Fatal(err)
		}
	}

	server := httptest.NewServer(srv.Handler())
	t.Cleanup(server.Close)
	client := &http.Client{Transport: &http.Transport{DisableCompression: true}}
	t.Cleanup(client.CloseIdleConnections)

	getGzip := func(path string, signed bool) ([]byte, []byte) {
		t.Helper()
		req, err := http.NewRequest(http.MethodGet, server.URL+path, nil)
		if err != nil {
			t.Fatal(err)
		}
		req.Header.Set("Accept-Encoding", "gzip")
		if signed {
			nodeauthtest.Sign(t, req, nodeKey)
		}
		resp, err := client.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		wire, err := io.ReadAll(resp.Body)
		_ = resp.Body.Close()
		if err != nil {
			t.Fatal(err)
		}
		if resp.StatusCode != http.StatusOK || resp.Header.Get("Content-Encoding") != "gzip" {
			t.Fatalf("%s: status=%d enc=%q", path, resp.StatusCode, resp.Header.Get("Content-Encoding"))
		}
		zr, err := gzip.NewReader(bytes.NewReader(wire))
		if err != nil {
			t.Fatalf("%s gzip.NewReader: %v", path, err)
		}
		decoded, err := io.ReadAll(zr)
		_ = zr.Close()
		if err != nil {
			t.Fatalf("%s gunzip: %v", path, err)
		}
		if len(wire) >= len(decoded) {
			t.Fatalf("%s did not shrink: wire=%d raw=%d", path, len(wire), len(decoded))
		}
		return wire, decoded
	}

	_, healthRaw := getGzip("/api/v1/health", false)
	var health HealthResponse
	if err := json.Unmarshal(healthRaw, &health); err != nil || health.Status != "ok" {
		t.Fatalf("health decode: %q err=%v", healthRaw, err)
	}

	_, statusRaw := getGzip("/status", true)
	if !bytes.Contains(statusRaw, []byte(`"status":"ok"`)) {
		t.Fatalf("status decode: %q", statusRaw)
	}

	_, listRaw := getGzip("/downloads/artifacts", true)
	if !bytes.Contains(listRaw, []byte("0123456789abcdef")) {
		t.Fatalf("artifacts listing decode: %q", listRaw)
	}

	// Binary artifact download stays identity-encoded even when gzip is accepted.
	req, err := http.NewRequest(http.MethodGet, server.URL+"/downloads/artifacts/0123456789abcdef0123456789abcde0", nil)
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Accept-Encoding", "gzip")
	nodeauthtest.Sign(t, req, nodeKey)
	resp, err := client.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	artBody, _ := io.ReadAll(resp.Body)
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusOK || resp.Header.Get("Content-Encoding") != "" || string(artBody) != "mp4-artifact-bytes" {
		t.Fatalf("binary artifact = %d enc=%q body=%q", resp.StatusCode, resp.Header.Get("Content-Encoding"), artBody)
	}
}
