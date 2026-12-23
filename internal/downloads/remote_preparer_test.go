package downloads

import (
	"context"
	"errors"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/Silo-Server/silo-server/internal/nodeauth"
	"github.com/Silo-Server/silo-server/internal/nodepool/nodepooltest"
	"github.com/Silo-Server/silo-server/internal/nodesource"
	"github.com/Silo-Server/silo-server/internal/nodesource/nodesourcetest"

	"github.com/Silo-Server/silo-server/internal/config"
	"github.com/Silo-Server/silo-server/internal/downloadprepare"
	"github.com/Silo-Server/silo-server/internal/nodeauth/nodeauthtest"
	"github.com/Silo-Server/silo-server/internal/nodepool"
	"github.com/Silo-Server/silo-server/internal/playback"
	"github.com/Silo-Server/silo-server/internal/tonemap"
)

type recordingEncodePreparer struct{ calls int }

type roundTripFunc func(*http.Request) (*http.Response, error)

func (f roundTripFunc) RoundTrip(request *http.Request) (*http.Response, error) {
	return f(request)
}

func (p *recordingEncodePreparer) PrepareFile(_ context.Context, _ string, _ playback.TranscodeOpts, outputPath string) (PreparedArtifact, error) {
	p.calls++
	return PreparedArtifact{OutputPath: outputPath, FileSize: 8}, nil
}

type recordingRemotePreparer struct {
	nodeURL   string
	secret    string
	request   downloadprepare.Request
	deleted   string
	deleteURL string
}

type nonReservingCapacityPlanner struct {
	node            *nodepool.Node
	reservationUsed bool
}

func (p *nonReservingCapacityPlanner) ReserveTranscodeWork(string, nodepool.JobKind) (*nodepool.Node, func()) {
	return nil, nil
}

func (p *nonReservingCapacityPlanner) ReserveTranscodeWorkWith(string, nodepool.JobKind, func(*nodepool.Node) bool) (*nodepool.Node, func()) {
	p.reservationUsed = true
	return nil, nil
}

func (p *nonReservingCapacityPlanner) TranscodeWorkAvailableWith(eligible func(*nodepool.Node) bool) bool {
	return eligible(p.node)
}

func (p *nonReservingCapacityPlanner) TranscodeNode(int) (*nodepool.Node, bool) {
	return nil, false
}

func (p *nonReservingCapacityPlanner) TranscodeNodeURLs() []string {
	return []string{p.node.URL}
}

func (p *recordingRemotePreparer) Prepare(_ context.Context, nodeURL string, keys nodeauth.Keyring, req downloadprepare.Request) (downloadprepare.Result, error) {
	p.nodeURL, p.request = nodeURL, req
	p.secret, _ = keys.KeyFor(nodeauth.TargetTranscode, nodeURL)
	return downloadprepare.Result{ArtifactID: req.ArtifactID, FileSize: 1234, ExecutionFingerprint: req.ExecutionFingerprint()}, nil
}

func (p *recordingRemotePreparer) Stat(_ context.Context, _ string, _ nodeauth.Keyring, artifactID string) (downloadprepare.Result, error) {
	return downloadprepare.Result{ArtifactID: artifactID, FileSize: 1234}, nil
}

func (p *recordingRemotePreparer) Delete(_ context.Context, nodeURL string, _ nodeauth.Keyring, artifactID string) error {
	p.deleted = artifactID
	p.deleteURL = nodeURL
	return nil
}

type attestationRemotePreparer struct {
	prepareResult downloadprepare.Result
	prepareErr    error
	statResult    downloadprepare.Result
	statErr       error
	deleteErr     error
	deletes       int
}

func (p *attestationRemotePreparer) Prepare(context.Context, string, nodeauth.Keyring, downloadprepare.Request) (downloadprepare.Result, error) {
	return p.prepareResult, p.prepareErr
}

func (p *attestationRemotePreparer) Stat(context.Context, string, nodeauth.Keyring, string) (downloadprepare.Result, error) {
	return p.statResult, p.statErr
}

func (p *attestationRemotePreparer) Delete(context.Context, string, nodeauth.Keyring, string) error {
	p.deletes++
	return p.deleteErr
}

// newPoolPreparer builds a preparer that plans over a transcode pool of nodes
// and signs node requests with the JWT secret "secret".
func newPoolPreparer(local EncodePreparer, nodes ...*nodepool.Node) *NodeAwarePreparer {
	pool := nodepooltest.NewTranscodePool()
	pool.SetNodes(nodes)
	cfg := &config.Config{}
	cfg.Auth.JWTSecret = "secret"
	preparer := NewNodeAwarePreparer(local, nodepool.NewPlanner(nodepool.NewProxyPool(), pool), func() *config.Config { return cfg })
	preparer.SetNodeKeys(nodeauthtest.NodeKey(cfg.Auth.JWTSecret))
	return preparer
}

// softwarePQToneMap is a software BT.2390 tone map for PQ sources.
func softwarePQToneMap() tonemap.Capabilities {
	return tonemap.Capabilities{{
		Mode: tonemap.ModeSoftware, Backend: tonemap.BackendSoftware, Filter: tonemap.SoftwareFilterBT2390,
		SourceKinds: []tonemap.SourceKind{tonemap.SourcePQ},
	}}
}

// cachedToneMap is a node capability entry that stays fresh for a minute.
func cachedToneMap(capabilities tonemap.Capabilities) remoteToneMapCapabilities {
	return remoteToneMapCapabilities{probe: tonemap.ProbeResult{Capabilities: capabilities}, expiresAt: time.Now().Add(time.Minute)}
}

func newToneMapPreparerTest(t *testing.T, remote downloadprepare.RemotePreparer) (*NodeAwarePreparer, *recordingEncodePreparer, playback.TranscodeOpts) {
	t.Helper()
	const nodeURL = "http://tone-map-node"
	local := &recordingEncodePreparer{}
	preparer := newPoolPreparer(local, &nodepool.Node{ID: 22, URL: nodeURL, Enabled: true, Healthy: true})
	preparer.remote = remote
	preparer.capabilities[nodeURL] = cachedToneMap(softwarePQToneMap())
	opts := playback.TranscodeOpts{
		ToneMapPolicy: tonemap.PolicySoftwareOnly, ToneMapMode: tonemap.ModeSoftware,
		ToneMapSourceKind: tonemap.SourcePQ, ToneMapRecipeVersion: playback.TransformationHDRToSDRToneMapRecipeVersionV3,
		ToneMapSourceRevision: tonemap.SourceRevision{MediaFileID: 42, FileSize: 100, StreamSignature: "stream"},
	}
	return preparer, local, opts
}

func TestNodeAwarePreparerRejectsUnattestedOrMismatchedToneMapPrepareResult(t *testing.T) {
	revision := tonemap.SourceRevision{MediaFileID: 42, FileSize: 100, StreamSignature: "stream"}
	valid := downloadprepare.Result{
		ArtifactID:                       "artifact-tone-map",
		FileSize:                         55,
		ToneMapRecipeVersion:             playback.TransformationHDRToSDRToneMapRecipeVersionV3,
		ToneMapMode:                      tonemap.ModeSoftware,
		ToneMapSourceRevisionFingerprint: revision.Fingerprint(),
	}
	tests := []struct {
		name   string
		result downloadprepare.Result
	}{
		{name: "empty artifact id", result: downloadprepare.Result{FileSize: 55}},
		{name: "old node omits receipt", result: downloadprepare.Result{ArtifactID: "artifact-tone-map", FileSize: 55}},
		{name: "recipe version", result: func() downloadprepare.Result { result := valid; result.ToneMapRecipeVersion = "stale"; return result }()},
		{name: "mode", result: func() downloadprepare.Result {
			result := valid
			result.ToneMapMode = tonemap.ModeHardware
			return result
		}()},
		{name: "source revision", result: func() downloadprepare.Result {
			result := valid
			result.ToneMapSourceRevisionFingerprint = "wrong"
			return result
		}()},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			remote := &attestationRemotePreparer{prepareResult: test.result, statErr: downloadprepare.ErrArtifactNotFound}
			preparer, local, opts := newToneMapPreparerTest(t, remote)
			if test.name != "old node omits receipt" {
				remote.prepareResult.ExecutionFingerprint = downloadprepare.NewRequest("artifact-tone-map", opts).ExecutionFingerprint()
			}
			prepared, err := preparer.PrepareFile(context.Background(), "artifact-tone-map", opts, "/local/artifact.mp4")
			if err != nil || prepared.OutputPath == "" || local.calls != 1 {
				t.Fatalf("prepared=%+v err=%v local calls=%d, want local fallback", prepared, err, local.calls)
			}
			if remote.deletes != 1 {
				t.Fatalf("remote deletes = %d, want rejected artifact cleanup", remote.deletes)
			}
		})
	}
}

func TestNodeAwarePreparerCapabilityErrorsRedactNodeURLSecrets(t *testing.T) {
	const (
		username       = "probe-operator"
		password       = "node-password"
		querySecret    = "query-secret"
		fragmentSecret = "fragment-secret"
	)
	nodeURL := "https://" + username + ":" + password + "@node.example:9443/transcode?access_token=" + querySecret + "#" + fragmentSecret
	planner := &nonReservingCapacityPlanner{node: &nodepool.Node{URL: nodeURL}}
	cfg := &config.Config{}
	cfg.Auth.JWTSecret = "jwt-secret"
	preparer := NewNodeAwarePreparer(nil, planner, func() *config.Config { return cfg })
	preparer.SetNodeKeys(nodeauthtest.NodeKey(cfg.Auth.JWTSecret))
	preparer.probeClient = &http.Client{Transport: roundTripFunc(func(*http.Request) (*http.Response, error) {
		return nil, errors.New("connection refused")
	})}

	_, err := preparer.toneMapCapabilitiesByNode(context.Background())
	if err == nil {
		t.Fatal("capability probe returned no error")
	}
	message := err.Error()
	for _, secret := range []string{username, password, querySecret, fragmentSecret} {
		if strings.Contains(message, secret) {
			t.Fatalf("capability error contains %q: %q", secret, message)
		}
	}
	if !strings.Contains(message, "https://node.example:9443/transcode") || !strings.Contains(message, "connection refused") {
		t.Fatalf("capability error lost useful diagnostics: %q", message)
	}
}

// A job dispatched to a node carries a source grant naming that node; a
// source that cannot be granted is prepared here instead.
func TestNodeAwarePreparerGrantsTheChosenNodeItsSource(t *testing.T) {
	opts := playback.TranscodeOpts{InputPath: "/media/movie.mkv", MediaFileID: 42, TargetCodecVideo: "h264", TargetCodecAudio: "aac"}

	local := &recordingEncodePreparer{}
	remote := &recordingRemotePreparer{}
	p := newPoolPreparer(local, &nodepool.Node{ID: 17, URL: "http://idle", Enabled: true, Healthy: true})
	p.remote = remote
	p.SetSourceGrants(nodesourcetest.Granter{})
	if _, err := p.PrepareFile(context.Background(), "artifact-1", opts, "/local/artifact-1.mp4"); err != nil {
		t.Fatal(err)
	}
	if want := nodesourcetest.Grant(17, 42, "/media/movie.mkv"); remote.request.SourceGrant != want || local.calls != 0 {
		t.Fatalf("remote grant = %q (local calls %d), want %q", remote.request.SourceGrant, local.calls, want)
	}

	local, remote = &recordingEncodePreparer{}, &recordingRemotePreparer{}
	p = newPoolPreparer(local, &nodepool.Node{ID: 17, URL: "http://idle", Enabled: true, Healthy: true})
	p.remote = remote
	p.SetSourceGrants(nodesourcetest.Granter{Err: nodesource.ErrSourceGone})
	if _, err := p.PrepareFile(context.Background(), "artifact-2", opts, "/local/artifact-2.mp4"); err != nil {
		t.Fatal(err)
	}
	if local.calls != 1 || remote.request.ArtifactID != "" {
		t.Fatalf("local calls = %d, remote request = %+v; want the job prepared here", local.calls, remote.request)
	}
}
