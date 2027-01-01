package ingest

import (
	"bytes"
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Silo-Server/silo-server/internal/access"
	"github.com/Silo-Server/silo-server/internal/livetv"
	"github.com/Silo-Server/silo-server/internal/livetv/delivery"
	"github.com/Silo-Server/silo-server/internal/livetv/session"
)

type everyone struct{ source string }

func (e everyone) LiveAccess(context.Context, access.Scope, string, time.Time) (livetv.LiveAccess, error) {
	return livetv.LiveAccess{SourceID: e.source, AccessRevision: "1", Timeshift: time.Minute}, nil
}

// A player that takes the channel as it came gets the source's own packets, from
// a picture on, over one answer that lasts until the session ends.
func TestAChannelIsPassedOnAsItCame(t *testing.T) {
	p := newAccountProvider(t, true)
	p.chunk = makeTS(tsStreamSpec{videoType: streamMPEG2Video, mpeg2: true, audioType: streamATSCAC3, audioES: ac3Frame(2, false), padding: 20})
	rig := newZapRig(t, p, 1, 1, time.Second)
	parts := &livetv.Parts{Hub: rig.hub, Access: everyone{rig.sourceID}, SessionStore: session.NewStore(time.Now)}
	parts.Grants = delivery.NewGrants(func() string { return "test-signing-secret" })
	var broken atomic.Bool
	parts.FetchGuard = &delivery.Guard{Parts: parts, LoginSessions: func(context.Context, string, int) (bool, error) {
		if broken.Load() {
			return false, errors.New("the database is away")
		}
		return true, nil
	}}
	sessions := session.New(session.Config{Parts: parts, Store: parts.SessionStore, Now: time.Now, Installation: func() string { return "here" }})
	parts.Sessions = sessions
	served := httptest.NewServer(&delivery.Handler{Grants: parts.Grants, Guard: parts.FetchGuard, Parts: parts})
	t.Cleanup(served.Close) // behind the answers still open

	started, err := sessions.Start(t.Context(), livetv.StartRequest{ChannelID: rig.channels[0], InstallationID: "here", AttemptID: "1",
		Viewer: livetv.Viewer{Scope: access.Scope{UserID: 1, ProfileID: "p"}, LoginSessionID: "login", PlayerInstanceID: "tv"},
		Capabilities: livetv.ClientCapabilities{Direct: &livetv.DirectCapabilities{
			VideoCodecs: []string{codecMPEG2}, AudioCodecs: []string{codecAC3}, Interlaced: true}}})
	if err != nil || started.State != livetv.SessionReady || !started.Direct {
		t.Fatalf("started %+v, %v", started, err)
	}
	ask := func(method string, path livetv.Secret) *http.Response {
		t.Helper()
		req, _ := http.NewRequestWithContext(t.Context(), method, served.URL+path.Reveal(), nil)
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = resp.Body.Close() })
		return resp
	}
	get := func(path livetv.Secret) *http.Response { return ask(http.MethodGet, path) }
	stream := livetv.StreamPath(started.MasterPath)
	first := get(stream) //nolint:bodyclose // closed in ask
	got := make([]byte, 64*tsBytes)
	if _, err := io.ReadFull(first.Body, got); err != nil || first.StatusCode != http.StatusOK || first.ContentLength >= 0 {
		t.Fatalf("%d, %v", first.StatusCode, err)
	}
	if got[0] != tsSync || got[1]&0x1f != 0 || got[2] != 0 {
		t.Error("it does not begin with the program's tables")
	}
	if !bytes.Contains(p.chunk, got[4*tsBytes:5*tsBytes]) {
		t.Error("the packets are not the source's")
	}
	if resp := get(started.MasterPath); resp.StatusCode != http.StatusNotFound { //nolint:bodyclose // closed in ask
		t.Errorf("a playlist of a direct session: %d", resp.StatusCode)
	}

	// Asking for the headers takes the stream from nobody.
	if resp := ask(http.MethodHead, stream); resp.StatusCode != http.StatusOK { //nolint:bodyclose // closed in ask
		t.Errorf("HEAD: %d", resp.StatusCode)
	}
	if _, err := io.ReadFull(first.Body, got); err != nil {
		t.Errorf("after a HEAD: %v", err)
	}

	// The player opens it again: the first answer ends, and the source sees nothing.
	second := get(stream) //nolint:bodyclose // closed in ask
	if _, err := io.Copy(io.Discard, first.Body); err != nil {
		t.Errorf("the first answer did not end well: %v", err)
	}
	// A check that cannot be made lets nothing more through.
	broken.Store(true)
	began := time.Now()
	if _, err := io.Copy(io.Discard, second.Body); err != nil || time.Since(began) > 10*time.Second {
		t.Errorf("without a check it went on for %v, %v", time.Since(began), err)
	}
	broken.Store(false)
	time.Sleep(delivery.LoginFresh) //nolint:forbidigo // how long the last answer about the login is kept
	third := get(stream)            //nolint:bodyclose // closed in ask
	if third.StatusCode != http.StatusOK {
		t.Fatalf("once it can be checked again: %d", third.StatusCode)
	}
	if err := sessions.Stop(t.Context(), started.Viewer, started.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := io.Copy(io.Discard, third.Body); err != nil {
		t.Errorf("the end of the session: %v", err)
	}
	if resp := get(stream); resp.StatusCode != http.StatusGone { //nolint:bodyclose // closed in ask
		t.Errorf("after the session: %d", resp.StatusCode)
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.dials != 1 || p.overlaps != 0 {
		t.Errorf("%d dials, %d at once", p.dials, p.overlaps)
	}
}
