package downloadprepare

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/Silo-Server/silo-server/internal/nodeauth/nodeauthtest"
	"github.com/Silo-Server/silo-server/internal/playback"
	"github.com/Silo-Server/silo-server/internal/tonemap"
)

// testNodeKeys signs every request in these tests as a transcode node whose
// key is "secret".
var testNodeKeys = nodeauthtest.NodeKey("secret")

func TestRequestExecutionFingerprintBindsRecipeButNotArtifactHandle(t *testing.T) {
	base := Request{
		ArtifactID: "attempt-a", InputPath: "/media/hdr.mkv", SourceVideoCodec: "h264",
		SourceVideoProfile: "High 10", SourceVideoBitDepth: 10, SoftwareVideoDecode: true,
		ToneMapPolicy: tonemap.PolicySoftwareOnly, ToneMapMode: tonemap.ModeSoftware,
		ToneMapSourceKind: tonemap.SourcePQ, ToneMapRecipeVersion: playback.TransformationHDRToSDRToneMapRecipeVersionV3,
		ToneMapPreflightRequired: true, ToneMapSourceRevision: tonemap.SourceRevision{MediaFileID: 42, FileSize: 100},
		ToneMapDVConfigPresent: true, ToneMapDVBLCompatIDPresent: true, ToneMapDVBLPresent: true, ToneMapDVRPUPresent: true,
		TargetCodecVideo: "h264", TargetCodecAudio: "aac", TargetResolution: "1080p",
		TargetBitrateKbps: 8000, AudioTrackIndex: 1,
		AudioRecipeVersion:  playback.TransformationAudioToAACRecipeVersionV3,
		SourceAudioChannels: 6, TargetAudioChannels: 2, TargetAudioBitrateKbps: 256, TotalDuration: 7200,
	}
	want := base.ExecutionFingerprint()
	if want == "" {
		t.Fatal("ExecutionFingerprint() is empty")
	}
	handleOnly := base
	handleOnly.ArtifactID = "attempt-b"
	if got := handleOnly.ExecutionFingerprint(); got != want {
		t.Fatalf("artifact handle changed execution fingerprint: %q != %q", got, want)
	}
	// Artifacts prepared before the progressive flag existed keep their keys.
	progressive := base
	progressive.SourceVideoProgressive = true
	if got := progressive.ExecutionFingerprint(); got != want {
		t.Fatalf("progressive source flag changed execution fingerprint: %q != %q", got, want)
	}
	changed := base
	changed.SoftwareVideoDecode = false
	if got := changed.ExecutionFingerprint(); got == want {
		t.Fatal("byte-affecting software decode did not change execution fingerprint")
	}
	changed = base
	changed.AudioRecipeVersion = base.AudioRecipeVersion + "-changed"
	if got := changed.ExecutionFingerprint(); got == want {
		t.Fatal("byte-affecting audio recipe version did not change execution fingerprint")
	}
	changed = base
	changed.SourceAudioChannels = 8
	if got := changed.ExecutionFingerprint(); got == want {
		t.Fatal("byte-affecting source channel count did not change execution fingerprint")
	}
	changed = base
	changed.TargetAudioChannels = 6
	if got := changed.ExecutionFingerprint(); got == want {
		t.Fatal("byte-affecting target channel count did not change execution fingerprint")
	}
	changed = base
	changed.TargetAudioBitrateKbps = 320
	if got := changed.ExecutionFingerprint(); got == want {
		t.Fatal("byte-affecting target audio bitrate did not change execution fingerprint")
	}
	changed = base
	changed.TotalDuration++
	if got := changed.ExecutionFingerprint(); got == want {
		t.Fatal("byte-affecting duration did not change execution fingerprint")
	}
	// A node must leave an audiobook's cover art out, so the flag travels and
	// an older node that drops it cannot return the matching fingerprint.
	changed = NewRequest("attempt-a", playback.TranscodeOpts{InputPath: "/media/book.flac", TargetCodecVideo: "copy", TargetCodecAudio: "aac", AudioOnly: true})
	wire, err := json.Marshal(changed)
	if err != nil {
		t.Fatal(err)
	}
	var decoded Request
	if err := json.Unmarshal(wire, &decoded); err != nil || !decoded.TranscodeOpts("ffmpeg", "none", "", nil).AudioOnly {
		t.Fatalf("audio-only flag lost on the wire: %s %v", wire, err)
	}
	dropped := decoded
	dropped.AudioOnly = false
	if dropped.ExecutionFingerprint() == decoded.ExecutionFingerprint() {
		t.Fatal("audio-only flag did not change execution fingerprint")
	}
}

func TestHTTPPreparerOpenStopsStalledBodyRead(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "video/mp4")
		w.WriteHeader(http.StatusOK)
		if flusher, ok := w.(http.Flusher); ok {
			flusher.Flush()
		}
		<-r.Context().Done()
	}))
	defer server.Close()

	resp, err := (HTTPPreparer{ReadIdleTimeout: 50 * time.Millisecond}).Open(
		context.Background(), server.URL, testNodeKeys, "artifact-stalled", http.MethodGet, nil,
	)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = resp.Body.Close() }()
	started := time.Now()
	_, err = io.ReadAll(resp.Body)
	if !errors.Is(err, ErrRelayReadIdle) {
		t.Fatalf("ReadAll error = %v, want ErrRelayReadIdle", err)
	}
	if elapsed := time.Since(started); elapsed > time.Second {
		t.Fatalf("stalled read took %s, want a bounded failure", elapsed)
	}
}
