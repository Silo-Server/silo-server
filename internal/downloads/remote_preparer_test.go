package downloads

import (
	"context"
	"encoding/json"
	"errors"
	"io"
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
	"github.com/Silo-Server/silo-server/internal/models"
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

type remoteOnlySettings struct{ err error }

func (s remoteOnlySettings) GetAll(context.Context) (map[string]string, error) {
	return map[string]string{config.DownloadLocalTranscodeFallbackSettingKey: "false"}, s.err
}

// A job held back only for storage space keeps waiting for it, uncounted,
// while the fallback setting cannot be read.
func TestPreparationWaitsForStorageWhenFallbackSettingUnreadable(t *testing.T) {
	local := &recordingEncodePreparer{}
	preparer := newPoolPreparer(local, &nodepool.Node{ID: 1, URL: "http://transcode", Enabled: true, Healthy: true})
	preparer.remote = &recordingRemotePreparer{}
	preparer.SetStorageGate(func(int) bool { return true })
	preparer.SetSettingsReader(remoteOnlySettings{err: errors.New("settings unavailable")})
	_, err := preparer.PrepareFile(t.Context(), "artifact-1", playback.TranscodeOpts{}, "/tmp/out.mp4")
	if !errors.Is(err, ErrStorageFull) || local.calls != 0 {
		t.Fatalf("err = %v, local calls = %d; want a wait for storage", err, local.calls)
	}
}

// leavingNodePlanner empties the pool once a placement has failed.
type leavingNodePlanner struct {
	*nodepool.Planner
	leave func()
}

func (p leavingNodePlanner) ReserveTranscodeWorkWith(workID string, kind nodepool.JobKind, eligible func(*nodepool.Node) bool) (*nodepool.Node, func()) {
	defer p.leave()
	return p.Planner.ReserveTranscodeWorkWith(workID, kind, eligible)
}

// A job waits while a node might still take it, and stops waiting once every
// connected node has reported that it can't run the recipe.
func TestRemoteOnlyPreparationWaitsOnlyForNodesThatMightSupportIt(t *testing.T) {
	opts := playback.TranscodeOpts{
		ToneMapPolicy: tonemap.PolicyHardwareOnly, ToneMapMode: tonemap.ModeHardware, ToneMapSourceKind: tonemap.SourcePQ,
	}
	capable, err := json.Marshal(playback.HWAccelInfo{ToneMapCapabilities: tonemap.Capabilities{{
		Mode: tonemap.ModeHardware, SourceKinds: []tonemap.SourceKind{tonemap.SourcePQ},
	}}})
	if err != nil {
		t.Fatal(err)
	}
	node := func(id int, host string, change func(*nodepool.Node)) *nodepool.Node {
		n := &nodepool.Node{ID: id, URL: "http://" + host, Enabled: true, Healthy: true}
		if change != nil {
			change(n)
		}
		return n
	}
	full := func(n *nodepool.Node) { n.MaxJobs, n.ActiveJobs = new(1), 1 }
	draining := func(n *nodepool.Node) { n.DrainRequested = true }
	offline := func(n *nodepool.Node) { n.Healthy = false }
	for name, tc := range map[string]struct {
		nodes  []*nodepool.Node
		want   error
		leaves bool
	}{
		"every node lacks it":          {nodes: []*nodepool.Node{node(1, "lacks", nil), node(2, "lacks-too", nil)}, want: errNodesLackSupport},
		"busy node lacks it":           {nodes: []*nodepool.Node{node(1, "lacks", full)}, want: errNodesLackSupport},
		"capable node is offline":      {nodes: []*nodepool.Node{node(1, "lacks", nil), node(2, "capable", offline)}, want: errNodesLackSupport},
		"draining node lacks it":       {nodes: []*nodepool.Node{node(1, "lacks", draining)}, want: errNodesLackSupport},
		"node leaves after placement":  {nodes: []*nodepool.Node{node(1, "lacks", nil)}, want: errNoTranscodeNode, leaves: true},
		"no node connected":            {nodes: []*nodepool.Node{node(1, "lacks", offline)}, want: errNoTranscodeNode},
		"capable node is busy":         {nodes: []*nodepool.Node{node(1, "lacks", nil), node(2, "capable", full)}, want: errNoTranscodeNode},
		"capable node is draining":     {nodes: []*nodepool.Node{node(1, "lacks", nil), node(2, "capable", draining)}, want: errNoTranscodeNode},
		"node is still starting":       {nodes: []*nodepool.Node{node(1, "lacks", nil), node(2, "starting", nil)}, want: errNoTranscodeNode},
		"node must retry its GPU test": {nodes: []*nodepool.Node{node(1, "lacks", nil), node(2, "pending", nil)}, want: errNoTranscodeNode},
	} {
		t.Run(name, func(t *testing.T) {
			local := &recordingEncodePreparer{}
			preparer := newPoolPreparer(local, tc.nodes...)
			if tc.leaves {
				pool := nodepooltest.NewTranscodePool()
				pool.SetNodes(tc.nodes)
				preparer.planner = leavingNodePlanner{
					Planner: nodepool.NewPlanner(nodepool.NewProxyPool(), pool),
					leave:   func() { pool.SetNodes(nil) },
				}
			}
			preparer.remote = &recordingRemotePreparer{}
			preparer.SetSettingsReader(remoteOnlySettings{})
			preparer.probeClient = &http.Client{Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
				status, header, body := http.StatusOK, http.Header{}, "{}"
				switch r.URL.Host {
				case "capable":
					body = string(capable)
				case "starting":
					status = http.StatusServiceUnavailable
				case "pending":
					header.Set("X-Silo-Tone-Map-Probe-Timeout", string(tonemap.SourcePQ))
				}
				return &http.Response{StatusCode: status, Header: header, Body: io.NopCloser(strings.NewReader(body)), Request: r}, nil
			})}
			_, err := preparer.PrepareFile(t.Context(), "artifact-1", opts, "/tmp/out.mp4")
			if !errors.Is(err, tc.want) || local.calls != 0 {
				t.Fatalf("err = %v, local calls = %d; want %v", err, local.calls, tc.want)
			}
		})
	}
}

type unsupportedPreparer struct{}

func (unsupportedPreparer) PrepareFile(context.Context, string, playback.TranscodeOpts, string) (PreparedArtifact, error) {
	return PreparedArtifact{}, errNodesLackSupport
}

func TestUnsupportedPreparationFailsWithReasonDB(t *testing.T) {
	repo, pool, fileID := newArtifactTestRepo(t)
	ctx := t.Context()
	row, _, err := repo.EnsureQueued(ctx, newArtifact(t, fileID, "unsupported"))
	if err != nil {
		t.Fatal(err)
	}
	linkRecoveryDownload(t, pool, fileID, row.ID, StatusPreparing)
	files := fakeFileResolver{file: &models.MediaFile{ID: fileID}}
	manager := NewArtifactManager(repo, NewRepository(pool), files, unsupportedPreparer{}, "worker", nil, nil)
	for attempt := 1; attempt <= row.MaxAttempts; attempt++ {
		if _, err := pool.Exec(ctx, "UPDATE download_artifacts SET next_retry_at = now() WHERE id = $1", row.ID); err != nil {
			t.Fatal(err)
		}
		job, err := repo.ClaimNext(ctx, manager.owner, time.Minute, nil)
		if err != nil || job.ID != row.ID || job.Attempts != attempt {
			t.Fatalf("claim %d = %+v, %v", attempt, job, err)
		}
		manager.encodeOne(ctx, job)
	}
	const reason = "No connected transcode node supports this file"
	got, err := repo.GetByID(ctx, row.ID)
	if err != nil || got.Status != ArtifactFailed || got.ErrorMessage != reason {
		t.Fatalf("job = %+v, %v; want failed with a reason", got, err)
	}
	var status, message string
	if err := pool.QueryRow(ctx, "SELECT status, error_message FROM downloads WHERE artifact_id = $1", row.ID).Scan(&status, &message); err != nil {
		t.Fatal(err)
	}
	if status != StatusFailed || message != reason {
		t.Fatalf("download = %s, %q", status, message)
	}
}

func TestRemoteOnlyPreparationWaitsForPlacementDB(t *testing.T) {
	repo, pool, fileID := newArtifactTestRepo(t)
	ctx := t.Context()
	row, _, err := repo.EnsureQueued(ctx, newArtifact(t, fileID, "remote-only"))
	if err != nil {
		t.Fatal(err)
	}
	linkRecoveryDownload(t, pool, fileID, row.ID, StatusPreparing)
	run := func(preparer *NodeAwarePreparer) *Artifact {
		t.Helper()
		files := fakeFileResolver{file: &models.MediaFile{ID: fileID}}
		manager := NewArtifactManager(repo, NewRepository(pool), files, preparer, "worker", nil, nil)
		manager.SetSettingsReader(remoteOnlySettings{})
		job, err := repo.ClaimNext(ctx, manager.owner, time.Minute, nil)
		if err != nil || job.ID != row.ID {
			t.Fatalf("claim = %v, %v", job, err)
		}
		manager.encodeOne(ctx, job)
		got, err := repo.GetByID(ctx, row.ID)
		if err != nil {
			t.Fatal(err)
		}
		return got
	}
	local := &recordingEncodePreparer{}
	waiting := run(newPoolPreparer(local))
	if waiting.Status != ArtifactQueued || waiting.Attempts != 0 || waiting.LeaseOwner != "" ||
		waiting.NextRetryAt == nil || waiting.ErrorMessage == "" || local.calls != 0 {
		t.Fatalf("expected an uncounted wait with a reason and no lease, got %+v", waiting)
	}
	if _, err := repo.ClaimNext(ctx, "other", time.Minute, nil); !errors.Is(err, ErrNoArtifactJob) {
		t.Fatalf("job immediately claimable: %v", err)
	}

	// A fresh worker sees a node after the delay. A refusal costs an attempt.
	node := &nodepool.Node{ID: 1, URL: "http://transcode", Enabled: true, Healthy: true}
	retry := func(remote downloadprepare.RemotePreparer) *Artifact {
		t.Helper()
		if _, err := pool.Exec(ctx, "UPDATE download_artifacts SET next_retry_at = now() WHERE id = $1", row.ID); err != nil {
			t.Fatal(err)
		}
		p := newPoolPreparer(local, node)
		p.remote = remote
		return run(p)
	}
	refused := retry(&attestationRemotePreparer{prepareErr: downloadprepare.ErrNodeAtCapacity, statErr: downloadprepare.ErrArtifactNotFound})
	if refused.Attempts != 1 || local.calls != 0 {
		t.Fatalf("node refusal should consume an attempt, got %+v", refused)
	}
	if ready := retry(&recordingRemotePreparer{}); ready.Status != ArtifactReady || ready.OriginNodeID != node.ID {
		t.Fatalf("expected remote preparation to finish, got %+v", ready)
	}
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
