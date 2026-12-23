package streamtelemetry

import (
	"net/http"
	"sync"
	"testing"
	"time"
)

func testConfig() Config {
	cfg := DefaultConfig("test-node")
	cfg.Enabled = true
	cfg.PublisherID = "test-publisher"
	cfg.PublisherEpoch = 1
	cfg.Retention = time.Millisecond
	return cfg
}

func testRoute(class Class) MediaRoute {
	return MediaRoute{Family: FamilyNative, Method: http.MethodGet, Pattern: "/media/{id}",
		Class: class, Role: RoleViewerEgress, CapRelevant: class != ClassTransfer, Enrolled: true}
}

func testAttachment(id string) Attachment {
	return Attachment{Subject: UserSubject(7), ProfileID: "profile", SessionID: id, MediaFileID: 42,
		PlayMethod: "direct", StartedAt: time.Unix(100, 0), StartedAtSource: StartedAtSourceSession,
		TokenIssuedAtSource: TokenIssuedAtSourceNone}
}

func TestReleaseConcurrentWithSweepDoesNotLoseOrDoubleCount(t *testing.T) {
	registry := NewRegistry(testConfig(), NewLocalStore(), nil)
	obs := registry.begin(testRoute(ClassPlayback), CaptureSet{Method: http.MethodGet, Pattern: "/media/{id}", ReceivedAt: time.Now()})
	registry.attach(obs, testAttachment("session-race"))
	obs.AddBytes(4096)
	var wg sync.WaitGroup
	wg.Add(2)
	go func() { defer wg.Done(); registry.release(obs, httpstreamOutcomeCompleted) }()
	go func() { defer wg.Done(); _ = registry.Sweep() }()
	wg.Wait()
	snapshot := registry.Sweep()
	if got := snapshot.Sessions[0].BytesAccepted; got != 4096 {
		t.Fatalf("bytes after concurrent release/sweep = %d", got)
	}
}

const httpstreamOutcomeCompleted = "completed"
