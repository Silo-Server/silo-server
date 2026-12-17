package nodeconfig

import (
	"bytes"
	"context"
	"errors"
	"net/http"
	"strconv"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/Silo-Server/silo-server/internal/config"
	"github.com/Silo-Server/silo-server/internal/nodecontrol"
	"github.com/Silo-Server/silo-server/internal/streamtoken"
)

// fakeCore answers FetchConfig like the core: the current document, 304 when
// the caller names its revision, or the error set on it.
type fakeCore struct {
	mu       sync.Mutex
	revision int
	doc      nodecontrol.NodeConfig
	err      error
	reads    []time.Time
}

func newFakeCore(body nodecontrol.NodeConfigBody) *fakeCore {
	core := &fakeCore{}
	core.set(body)
	return core
}

func (c *fakeCore) set(body nodecontrol.NodeConfigBody) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.revision++
	c.doc = nodecontrol.NodeConfig{Revision: "rev-" + strconv.Itoa(c.revision), NodeConfigBody: body}
}

func (c *fakeCore) fail(err error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.err = err
}

func (c *fakeCore) readTimes() []time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return append([]time.Time(nil), c.reads...)
}

func (c *fakeCore) FetchConfig(_ context.Context, etag string) (*nodecontrol.NodeConfig, bool, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.reads = append(c.reads, time.Now())
	if c.err != nil {
		return nil, false, c.err
	}
	if etag == `"`+c.doc.Revision+`"` {
		return nil, true, nil
	}
	doc := c.doc
	return &doc, false, nil
}

func remoteBody() nodecontrol.NodeConfigBody {
	return nodecontrol.NodeConfigBody{
		Node:     nodecontrol.NodeIdentity{ID: 7, Name: "gpu-1", URL: "http://gpu-1:8080"},
		Playback: nodecontrol.PlaybackConfig{FFmpegPath: "ffmpeg", HWAccel: "vaapi", TranscodeDir: "/tmp/node-transcode"},
		Logging:  nodecontrol.LoggingConfig{Level: "info", CaptureLevel: "warn"},
	}
}

var errCoreDown = errors.New("connection refused")

// A drain request changes no setting the node runs with: the config pointer
// stays, so no handler refuses work over it, and the drain callbacks run.
// A failed poll keeps everything.
func TestRemoteDrainChangeKeepsTheConfigAndRunsCallbacks(t *testing.T) {
	core := newFakeCore(remoteBody())
	remote := NewRemote(core, "")
	remote.OnLoad(func(cfg *config.Config) { cfg.Playback.FFmpegPath = "/resolved/" + cfg.Playback.FFmpegPath })
	if err := remote.Load(t.Context()); err != nil {
		t.Fatal(err)
	}
	before := remote.Config()
	var drains []bool
	remote.OnNodeDrainChange(func(requested bool) { drains = append(drains, requested) })

	body := remoteBody()
	body.DrainRequested = true
	core.set(body)
	if err := remote.ForceReload(t.Context()); err != nil {
		t.Fatal(err)
	}
	if remote.Config() != before || !remote.NodeDrainRequested() || len(drains) != 1 || !drains[0] {
		t.Fatalf("after a drain request: same config %v, drain %v, callbacks %v", remote.Config() == before, remote.NodeDrainRequested(), drains)
	}
	if before.Playback.FFmpegPath != "/resolved/ffmpeg" {
		t.Fatalf("normalizer not applied: %q", before.Playback.FFmpegPath)
	}

	core.fail(errCoreDown)
	if err := remote.ForceReload(t.Context()); err == nil {
		t.Fatal("a failed read reported success")
	}
	if remote.Config() != before || !remote.NodeDrainRequested() {
		t.Fatal("a failed read changed the configuration")
	}
}

// While the core refuses the key, every call the node makes gets 401; they
// ask for a configuration read at most once a poll interval.
func TestRemotePacesRereadsWhileTheKeyIsRejected(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		core := newFakeCore(remoteBody())
		remote := NewRemote(core, "")
		if err := remote.Load(t.Context()); err != nil {
			t.Fatal(err)
		}
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		go remote.Run(ctx)

		core.fail(&nodecontrol.StatusError{Path: nodecontrol.PathConfig, Status: http.StatusUnauthorized})
		remote.ReportUnauthorized()
		synctest.Wait()
		if !remote.KeyRejected() {
			t.Fatal("a 401 on another call did not lead to a read that found the key rejected")
		}
		readsAfterRejection := len(core.readTimes())
		for range 20 {
			remote.ReportUnauthorized()
			time.Sleep(time.Second) //nolint:forbidigo // advances the synctest bubble's fake clock
			synctest.Wait()
		}
		// Run's own poll at 30 s falls outside the 20 s above.
		if got := len(core.readTimes()); got != readsAfterRejection {
			t.Fatalf("20 refused calls in 20 s caused %d reads, want none", got-readsAfterRejection)
		}

		core.fail(nil)
		time.Sleep(RemotePollInterval) //nolint:forbidigo // advances the synctest bubble's fake clock
		synctest.Wait()
		if remote.KeyRejected() {
			t.Fatal("a read the core answered did not clear the rejection")
		}
	})
}

// A proxy that works from its node key verifies stream tokens with the
// public keys of its document. They are not part of the Config, so the proxy
// reads them from the last document on every call and follows a rotation with
// its next poll, with no config change in between.
func TestRemoteServesTheDocumentsStreamTokenKeys(t *testing.T) {
	keyBytes := func(fill byte) []byte { return bytes.Repeat([]byte{fill}, 32) }
	body := remoteBody()
	core := newFakeCore(body)
	remote := NewRemote(core, "")
	if remote.StreamTokenKeys() != nil || remote.Proxy() != nil {
		t.Fatal("keys before the first read")
	}
	if err := remote.Load(t.Context()); err != nil {
		t.Fatal(err)
	}
	if remote.StreamTokenKeys() != nil || remote.Proxy().GrantCacheMS() != nodecontrol.DefaultGrantCacheMillis || remote.Proxy().SyncMS() != nodecontrol.DefaultSyncMillis {
		t.Fatal("a document without a proxy section gives keys, or not the default cache and sync times")
	}
	before := remote.Config()

	strict := 0
	body.Proxy = &nodecontrol.ProxyConfig{
		StreamTokenKeys:  &nodecontrol.StreamTokenKeys{KeySet: streamtoken.KeySet{{ID: "st1-a", Key: keyBytes(1)}}},
		GrantCacheMillis: &strict,
	}
	core.set(body)
	if err := remote.ForceReload(t.Context()); err != nil {
		t.Fatal(err)
	}
	if got := remote.StreamTokenKeys(); len(got) != 1 || got[0].ID != "st1-a" || remote.Proxy().GrantCacheMS() != 0 {
		t.Fatalf("keys %+v, cache %d ms after the first document with keys", got, remote.Proxy().GrantCacheMS())
	}

	rotated := body
	rotated.Proxy = &nodecontrol.ProxyConfig{StreamTokenKeys: &nodecontrol.StreamTokenKeys{KeySet: streamtoken.KeySet{
		{ID: "st1-a", Key: keyBytes(1), NotAfter: time.Unix(1_900_000_000, 0)}, {ID: "st1-b", Key: keyBytes(2)}}}}
	core.set(rotated)
	if err := remote.ForceReload(t.Context()); err != nil {
		t.Fatal(err)
	}
	if got := remote.StreamTokenKeys(); len(got) != 2 || got[1].ID != "st1-b" || got[0].NotAfter.IsZero() {
		t.Fatalf("keys after a rotation = %+v", got)
	}
	if remote.Config() != before {
		t.Fatal("a key rotation replaced the Config, which makes handlers refuse work in flight")
	}

	// A failed poll keeps the keys the proxy holds.
	core.fail(errCoreDown)
	if err := remote.ForceReload(t.Context()); err == nil || len(remote.StreamTokenKeys()) != 2 {
		t.Fatal("a failed read dropped the keys")
	}
}

// A proxy's Remote builds a proxy's config, names the URL of its row, and
// tells whoever follows the proxy section when only that changed: a key
// rotation or a new cache time moves no setting of the Config, so OnChange
// stays silent, and the proxy would otherwise go on advertising what it could
// do with the previous keys.
func TestProxyRemoteReportsProxySectionChanges(t *testing.T) {
	body := remoteBody()
	body.Node = nodecontrol.NodeIdentity{ID: 11, Name: "edge-11", URL: "http://edge-11:8090"}
	body.Proxy = &nodecontrol.ProxyConfig{}
	core := newFakeCore(body)
	remote := NewProxyRemote(core, ":8090")
	configChanges, proxyChanges := 0, 0
	remote.OnChange(func(_, _ *config.Config) { configChanges++ })
	remote.OnProxyChange(func() { proxyChanges++ })
	if remote.NodeURL() != "" {
		t.Fatal("a URL before the first read")
	}
	if err := remote.Load(t.Context()); err != nil {
		t.Fatal(err)
	}
	if got := remote.Config().Server; got.Mode != "proxy" || got.Listen != ":8090" {
		t.Fatalf("server config = %+v, want a proxy listening on :8090", got)
	}
	if remote.NodeURL() != "http://edge-11:8090" || remote.NodeName() != "edge-11" {
		t.Fatalf("identity = %q %q", remote.NodeURL(), remote.NodeName())
	}
	if proxyChanges != 0 {
		t.Fatal("the first read counted as a change")
	}

	withKeys := body
	withKeys.Proxy = &nodecontrol.ProxyConfig{StreamTokenKeys: &nodecontrol.StreamTokenKeys{
		KeySet: streamtoken.KeySet{{ID: "st1-a", Key: bytes.Repeat([]byte{1}, 32)}}}}
	core.set(withKeys)
	if err := remote.ForceReload(t.Context()); err != nil {
		t.Fatal(err)
	}
	if proxyChanges != 1 || configChanges != 0 {
		t.Fatalf("after the keys arrived: %d proxy changes, %d config changes; want 1 and 0", proxyChanges, configChanges)
	}

	// The same proxy section under a new revision is no change.
	drained := withKeys
	drained.DrainRequested = true
	core.set(drained)
	if err := remote.ForceReload(t.Context()); err != nil {
		t.Fatal(err)
	}
	if proxyChanges != 1 {
		t.Fatalf("%d proxy changes after a document that changed nothing of the section", proxyChanges)
	}
	if NewRemote(core, "").mode != transcodeMode {
		t.Fatal("a transcode node's Remote no longer builds a transcode config")
	}
}
