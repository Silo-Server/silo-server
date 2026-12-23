package nodeconfig

import (
	"bytes"
	"context"
	"errors"
	"net/http"
	"strconv"
	"sync"
	"testing"
	"time"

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

func (c *fakeCore) FetchConfig(_ context.Context, etag string) (*nodecontrol.NodeConfig, bool, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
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
	if remote.StreamTokenKeys() != nil {
		t.Fatal("a document without a proxy section gives keys")
	}
	before := remote.Config()

	body.Proxy = &nodecontrol.ProxyConfig{
		StreamTokenKeys: &nodecontrol.StreamTokenKeys{KeySet: streamtoken.KeySet{{ID: "st1-a", Key: keyBytes(1)}}},
	}
	core.set(body)
	if err := remote.ForceReload(t.Context()); err != nil {
		t.Fatal(err)
	}
	if got := remote.StreamTokenKeys(); len(got) != 1 || got[0].ID != "st1-a" {
		t.Fatalf("keys %+v after the first document with keys", got)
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

	// A failed poll keeps the keys the proxy holds. A throttled one does not
	// report the node's key rejected, which would take a healthy node out of
	// routing.
	for _, failure := range []error{errCoreDown, &nodecontrol.StatusError{Path: nodecontrol.PathConfig, Status: http.StatusTooManyRequests}} {
		core.fail(failure)
		if err := remote.ForceReload(t.Context()); err == nil || len(remote.StreamTokenKeys()) != 2 || remote.KeyRejected() {
			t.Fatalf("after %v: error %v, %d keys, key rejected %v; want an error and nothing changed", failure, err, len(remote.StreamTokenKeys()), remote.KeyRejected())
		}
	}
}
