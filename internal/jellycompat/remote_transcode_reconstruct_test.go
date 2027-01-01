package jellycompat

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Silo-Server/silo-server/internal/nodeauth"
	"github.com/Silo-Server/silo-server/internal/nodeauth/nodeauthtest"
	"github.com/Silo-Server/silo-server/internal/nodepool/nodepooltest"

	"github.com/Silo-Server/silo-server/internal/config"
	"github.com/Silo-Server/silo-server/internal/models"
	"github.com/Silo-Server/silo-server/internal/nodepool"
	"github.com/Silo-Server/silo-server/internal/playback"
	"github.com/Silo-Server/silo-server/internal/tonemap"
	"github.com/Silo-Server/silo-server/internal/transcodenode"
)

// stubRecipeNodeStore is an in-memory stand-in for the control-plane recipe
// store (*noderecipe.Store) so the round-trip tests can assert what central
// wrote and let the "node" read it back without Redis.
type stubRecipeNodeStore struct {
	mu         sync.Mutex
	cards      map[string]playback.RecipeCard
	putErr     error
	operations []string
}

func (s *stubRecipeNodeStore) Put(_ context.Context, sessionID string, card playback.RecipeCard) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.operations = append(s.operations, "put:"+sessionID)
	if s.putErr != nil {
		return s.putErr
	}
	if s.cards == nil {
		s.cards = make(map[string]playback.RecipeCard)
	}
	s.cards[sessionID] = card
	return nil
}

func TestStartRemoteTranscodeRequiresDurableNodeRecipe(t *testing.T) {
	recipeStore := &stubRecipeNodeStore{putErr: context.DeadlineExceeded}
	node := fakeTranscodeNode(t, nil)
	handler, _, playbackStore := newRemoteTranscodeHandler(t, node.URL, recipeStore)
	playbackStore.Put(PlaybackSession{ID: "play-1", UpstreamSessionID: "upstream-1"})

	err := handler.startRemoteTranscode(context.Background(), "play-1", "upstream-1", testRemoteTranscodeSource(), &models.MediaFile{ID: 42, FilePath: "/media/movie.mkv"}, 0, node.URL)
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("startRemoteTranscode() error = %v, want recipe-store deadline", err)
	}
	stored, ok := playbackStore.Get("play-1")
	if !ok {
		t.Fatal("playback session missing")
	}
	if stored.TranscodeStarted || stored.Recipe != nil {
		t.Fatalf("failed durable commit published transcode state: %+v", stored)
	}
}

func TestStartRemoteTranscodeRedactsInvalidNodeURL(t *testing.T) {
	handler, _, _ := newRemoteTranscodeHandler(t, "http://node.invalid", &stubRecipeNodeStore{})
	err := handler.startRemoteTranscode(
		context.Background(), "play-1", "upstream-1", testRemoteTranscodeSource(),
		&models.MediaFile{ID: 42, FilePath: "/media/movie.mkv"}, 0,
		"http://user:super-secret@%zz",
	)
	if err == nil {
		t.Fatal("startRemoteTranscode() error = nil")
	}
	if strings.Contains(err.Error(), "user") || strings.Contains(err.Error(), "super-secret") {
		t.Fatalf("startRemoteTranscode() leaked credentials: %v", err)
	}
}

func (s *stubRecipeNodeStore) Get(sessionID string) (playback.RecipeCard, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	card, ok := s.cards[sessionID]
	return card, ok
}

func (s *stubRecipeNodeStore) Delete(_ context.Context, sessionID string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	delete(s.cards, sessionID)
	s.operations = append(s.operations, "delete:"+sessionID)
	return nil
}

func (s *stubRecipeNodeStore) Operations() []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]string(nil), s.operations...)
}

func TestConcurrentRemoteStartsPublishOneTrackedRoute(t *testing.T) {
	firstArrived := make(chan struct{})
	releaseFirst := make(chan struct{})
	var releaseOnce sync.Once
	t.Cleanup(func() { releaseOnce.Do(func() { close(releaseFirst) }) })
	var starts atomic.Int32
	node := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/transcode/start" {
			w.WriteHeader(http.StatusNotFound)
			return
		}
		if starts.Add(1) == 1 {
			close(firstArrived)
			<-releaseFirst
		}
		writeJSON(w, http.StatusAccepted, transcodenode.TranscodeStartResponse{HWAccel: tonemap.BackendQSV, RequireAudioTrack: true})
	}))
	t.Cleanup(node.Close)

	handler, _, store := newRemoteTranscodeHandler(t, node.URL, &stubRecipeNodeStore{})
	store.Put(PlaybackSession{ID: "play-1", UpstreamSessionID: "upstream-1"})
	start := func() error {
		return handler.startRemoteTranscode(context.Background(), "play-1", "upstream-1", testRemoteTranscodeSource(), &models.MediaFile{ID: 42, FilePath: "/media/movie.mkv"}, 0, node.URL)
	}
	firstResult := make(chan error, 1)
	secondResult := make(chan error, 1)
	go func() { firstResult <- start() }()
	select {
	case <-firstArrived:
	case <-time.After(2 * time.Second):
		t.Fatal("first remote start did not reach node")
	}
	go func() { secondResult <- start() }()
	time.Sleep(50 * time.Millisecond)
	startsBeforePublication := starts.Load()
	releaseOnce.Do(func() { close(releaseFirst) })
	if err := <-firstResult; err != nil {
		t.Fatalf("publishing remote start: %v", err)
	}
	if err := <-secondResult; !errors.Is(err, errRemoteStartAdoptedRemote) {
		t.Fatalf("waiting remote start error = %v, want adopted remote", err)
	}
	if startsBeforePublication != 1 {
		t.Fatalf("concurrent remote starts reached node %d times before publication, want 1", startsBeforePublication)
	}
	if got := starts.Load(); got != 1 {
		t.Fatalf("node starts = %d, want one tracked remote runtime", got)
	}
}

// TestMasterManifestGatesUnhealthyRemoteAdoption verifies the adoption redirect
// only fires while the winner's node is still healthy: a recipe another API
// server published is re-checked against the local pool before the client is
// sent to it.
func TestMasterManifestGatesUnhealthyRemoteAdoption(t *testing.T) {
	adoptedNode := httptest.NewServer(http.NotFoundHandler())
	defer adoptedNode.Close()
	adoptedURL := adoptedNode.URL
	const healthyURL = "http://healthy.invalid"
	newPool := func(adoptedHealthy bool) *nodepool.Planner {
		transcodes := nodepooltest.NewTranscodePool()
		transcodes.SetNodes([]*nodepool.Node{
			{URL: adoptedURL, Enabled: true, Healthy: adoptedHealthy},
			{URL: healthyURL, Enabled: true, Healthy: true},
		})
		proxies := nodepool.NewProxyPool()
		proxies.SetNodes([]*nodepool.Node{{URL: "https://proxy.example", Enabled: true, Healthy: true}})
		return nodepool.NewPlanner(proxies, transcodes)
	}

	tests := []struct {
		name            string
		adoptedHealthy  bool
		wantStatus      int
		wantRedirectURL string
	}{
		{name: "healthy winner adopts", adoptedHealthy: true, wantStatus: http.StatusTemporaryRedirect, wantRedirectURL: "https://proxy.example/stream/transcode/"},
		{name: "unhealthy winner is rejected", adoptedHealthy: false, wantStatus: http.StatusBadGateway},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			handler, _, playbackStore := newRemoteTranscodeHandler(t, adoptedURL, &stubRecipeNodeStore{})
			handler.NodePlanner = newPool(tt.adoptedHealthy)
			requireCompatWorkerRouting(handler)
			source := testRemoteTranscodeSource()
			playbackStore.Put(PlaybackSession{
				ID: "play-1", CompatToken: "compat-token", RouteItemID: "item",
				MediaSources:      []PlaybackMediaSource{source},
				UpstreamSessionID: "upstream-1", UpstreamPlayMethod: "transcode",
				TranscodeStarted: true,
				Recipe: &playback.RecipeCard{
					TranscodeNodeURL:    adoptedURL,
					MediaFileID:         source.FileID,
					AudioTrackIndex:     compatAudioTrackIndexOrDefault(source),
					RequireAudioTrack:   true,
					SourceAudioChannels: compatSourceAudioChannels(source),
				},
			})
			request := httptest.NewRequest(http.MethodGet, "/Videos/item/master.m3u8?PlaySessionId=play-1&MediaSourceId="+source.ID, nil)
			request = request.WithContext(context.WithValue(request.Context(), compatSessionKey, &Session{Token: "compat-token", StreamAppUserID: 7, ProfileID: "profile-1"}))
			recorder := httptest.NewRecorder()
			handler.HandleMasterManifest(recorder, request)
			if recorder.Code != tt.wantStatus {
				t.Fatalf("status = %d, want %d; body = %s", recorder.Code, tt.wantStatus, recorder.Body.String())
			}
			if tt.wantRedirectURL != "" {
				location := recorder.Header().Get("Location")
				if !strings.HasPrefix(location, tt.wantRedirectURL) {
					t.Fatalf("redirect = %q, want prefix %q", location, tt.wantRedirectURL)
				}
			} else if _, ok := playbackStore.Get("play-1"); ok {
				t.Fatal("rejected adoption left the published session in place")
			}
		})
	}
}

// masterWorker is a transcode node that runs jobs and answers playlists.
type masterWorker struct {
	*httptest.Server
	starts, stops atomic.Int32
	onRead        func(w http.ResponseWriter) // runs before each playlist
}

func newMasterWorker(t *testing.T) *masterWorker {
	t.Helper()
	worker := &masterWorker{}
	worker.Server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.URL.Path == "/transcode/start":
			worker.starts.Add(1)
			writeJSON(w, http.StatusAccepted, transcodenode.TranscodeStartResponse{RequireAudioTrack: true})
		case strings.HasSuffix(r.URL.Path, "/master.m3u8"):
			if worker.onRead != nil {
				worker.onRead(w)
			}
			_, _ = w.Write([]byte("#EXTM3U\n#EXT-X-TARGETDURATION:2\n#EXTINF:2,\nseg_00000.ts\n"))
		case r.Method == http.MethodDelete:
			worker.stops.Add(1)
			w.WriteHeader(http.StatusNoContent)
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(worker.Close)
	return worker
}

// newMasterPlays builds an API server over the shared store and the given
// nodes, and a request for the master playlist of one of its plays.
func newMasterPlays(t *testing.T, store *PlaybackSessionStore, workers *nodepool.TranscodePool, proxies *nodepool.ProxyPool) (*PlaybackHandler, func(play string) *httptest.ResponseRecorder) {
	t.Helper()
	handler, _, _ := newRemoteTranscodeHandler(t, "", &stubRecipeNodeStore{})
	sessions := playback.NewSessionManager(0, 0)
	handler.sessionMgr, handler.tm.Sessions, handler.playbackStore = sessions, sessions, store
	handler.NodePlanner = nodepool.NewPlanner(proxies, workers)
	return handler, func(play string) *httptest.ResponseRecorder {
		viewer := &Session{Token: "compat-token", StreamAppUserID: 7, ProfileID: "profile-1"}
		request := httptest.NewRequest(http.MethodGet, "/Videos/item/master.m3u8?PlaySessionId="+play+"&MediaSourceId="+testRemoteTranscodeSource().ID, nil)
		recorder := httptest.NewRecorder()
		handler.HandleMasterManifest(recorder, request.WithContext(context.WithValue(request.Context(), compatSessionKey, viewer)))
		return recorder
	}
}

func putMasterPlay(store *PlaybackSessionStore, id string) {
	store.Put(PlaybackSession{ID: id, CompatToken: "compat-token", RouteItemID: "item", MediaSources: []PlaybackMediaSource{testRemoteTranscodeSource()}})
}

// A player may ask for its master playlist again at any time. The worker and
// the proxy count its own stream by then, so a full one must not cost the
// player that stream, while another play still finds no room.
func TestRepeatedMasterManifestKeepsItsStream(t *testing.T) {
	const proxyA, proxyB = "https://proxy-a.example", "https://proxy-b.example"
	tests := []struct {
		name                    string
		execution               config.PlaybackExecutionPreference
		egress                  config.PlaybackEgressPreference
		workerCap               *int
		workerGroup             *string
		workerDown, proxyADown  bool
		wantStatus, otherStatus int
		noSecondProxy           bool
		wantProxy               string
	}{
		{name: "full worker, only workers transcode", workerCap: new(1), execution: config.PlaybackExecutionWorkerOnly, wantStatus: http.StatusOK, otherStatus: http.StatusServiceUnavailable},
		{name: "full worker, default settings", workerCap: new(1), wantStatus: http.StatusOK},
		{name: "full proxy, only proxies deliver", egress: config.PlaybackEgressProxyOnly, wantStatus: http.StatusTemporaryRedirect, wantProxy: proxyA, otherStatus: http.StatusServiceUnavailable},
		{name: "proxy down, full worker, only proxies deliver", workerCap: new(1), workerGroup: new("no proxies here"), egress: config.PlaybackEgressProxyOnly, proxyADown: true, wantStatus: http.StatusTemporaryRedirect, wantProxy: proxyB, otherStatus: http.StatusServiceUnavailable},
		{name: "proxy down, full worker, no other proxy", workerCap: new(1), egress: config.PlaybackEgressProxyOnly, proxyADown: true, noSecondProxy: true, wantStatus: http.StatusServiceUnavailable, otherStatus: http.StatusServiceUnavailable},
		{name: "worker down", workerCap: new(1), execution: config.PlaybackExecutionWorkerOnly, workerDown: true, wantStatus: http.StatusOK},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			worker, spare := newMasterWorker(t), newMasterWorker(t)
			workers, proxies := nodepooltest.NewTranscodePool(), nodepool.NewProxyPool()
			nodes := []*nodepool.Node{{ID: 1, URL: worker.URL, Enabled: true, Healthy: true, MaxJobs: tt.workerCap, Group: tt.workerGroup}}
			workers.SetNodes(nodes)
			if tt.egress != "" {
				proxies.SetNodes([]*nodepool.Node{{ID: 3, URL: proxyA, Enabled: true, Healthy: true, MaxJobs: new(1)}})
			}
			store := NewPlaybackSessionStore(time.Hour, nil)
			putMasterPlay(store, "play-1")
			putMasterPlay(store, "play-2")
			handler, get := newMasterPlays(t, store, workers, proxies)
			handler.FFmpegPath, _ = writeCompatFFmpegFailingOn(t, "never")
			handler.TranscodeDir = t.TempDir()
			handler.PlaybackConfig = func() config.PlaybackConfig {
				policy := config.DefaultPlaybackRoutingPolicy()
				policy.VideoTranscodeExecution = cmp.Or(tt.execution, policy.VideoTranscodeExecution)
				policy.VideoTranscodeEgress = cmp.Or(tt.egress, policy.VideoTranscodeEgress)
				return config.PlaybackConfig{Routing: policy}
			}
			if first := get("play-1"); first.Code >= http.StatusBadRequest {
				t.Fatalf("first playlist = %d %s", first.Code, first.Body)
			}
			play, _ := store.Get("play-1")
			upstream := play.UpstreamSessionID
			defer handler.tm.CloseTranscodeSession(upstream, "")

			if !tt.noSecondProxy {
				workers.ApplyHealthReport(1, worker.URL, nodepool.HealthReport{Healthy: !tt.workerDown, ActiveJobs: 1}, time.Now())
			}
			if tt.workerDown {
				workers.SetNodes(append(nodes, &nodepool.Node{ID: 2, URL: spare.URL, Enabled: true, Healthy: true}))
			}
			if tt.egress != "" {
				proxies.ApplyHealthReport(3, proxyA, nodepool.HealthReport{Healthy: !tt.proxyADown, ActiveJobs: 1}, time.Now())
			}
			if tt.proxyADown && !tt.noSecondProxy {
				proxies.SetNodes(append(proxies.Nodes(), &nodepool.Node{ID: 4, URL: proxyB, Enabled: true, Healthy: true}))
			}

			repeat := get("play-1")
			if repeat.Code != tt.wantStatus || !strings.HasPrefix(repeat.Header().Get("Location"), tt.wantProxy) {
				t.Fatalf("repeated playlist = %d to %q %s", repeat.Code, repeat.Header().Get("Location"), repeat.Body)
			}
			if repeat.Code == http.StatusServiceUnavailable && repeat.Header().Get("Retry-After") == "" {
				t.Error("the refusal does not ask the player to retry")
			}
			if tt.noSecondProxy {
				// The proxy is back before the worker has reported the stream.
				// Only the stream's reservation still shows the worker is full.
				proxies.ApplyHealthReport(3, proxyA, nodepool.HealthReport{Healthy: true}, time.Now())
			}
			if tt.otherStatus != 0 {
				if other := get("play-2"); other.Code != tt.otherStatus {
					t.Errorf("another play = %d, want %d", other.Code, tt.otherStatus)
				}
			}
			play, ok := store.Get("play-1")
			if !ok || play.UpstreamSessionID != upstream || handler.tm.GetTranscodeSession(upstream) != nil {
				t.Fatalf("the repeat replaced the stream (play kept = %t)", ok)
			}
			// The worker builds the stream from the card in the node store.
			card, _ := handler.RecipeNodeStore.(*stubRecipeNodeStore).Get(upstream)
			if want := map[bool]string{false: worker.URL, true: spare.URL}[tt.workerDown]; play.Recipe.TranscodeNodeURL != want || card.TranscodeNodeURL != want {
				t.Fatalf("stream runs on %s with a card for %s, want %s", play.Recipe.TranscodeNodeURL, card.TranscodeNodeURL, want)
			}
			if starts := worker.starts.Load() + spare.starts.Load(); starts != 1 || !tt.workerDown && worker.stops.Load() != 0 {
				t.Fatalf("worker starts = %d, stops = %d", starts, worker.stops.Load())
			}
		})
	}
}

// A stop can reach an API server that never served the play. The worker must
// still end the job, and a late request must not bring the stream back.
func TestStopOnAnotherServerEndsWorkerJob(t *testing.T) {
	worker, workers := newMasterWorker(t), nodepooltest.NewTranscodePool()
	workers.SetNodes([]*nodepool.Node{{ID: 1, URL: worker.URL, Enabled: true, Healthy: true}})
	store := NewPlaybackSessionStore(time.Hour, nil)
	putMasterPlay(store, "play-1")
	_, get := newMasterPlays(t, store, workers, nodepool.NewProxyPool())
	other, _ := newMasterPlays(t, store, workers, nodepool.NewProxyPool())
	if first := get("play-1"); first.Code != http.StatusOK {
		t.Fatalf("first playlist = %d %s", first.Code, first.Body)
	}
	stop := httptest.NewRequest(http.MethodDelete, "/Videos/ActiveEncodings?PlaySessionId=play-1", nil)
	other.HandleDeleteActiveEncodings(httptest.NewRecorder(), withCompatSession(stop, "compat-token"))
	if late := get("play-1"); late.Code != http.StatusNotFound || worker.stops.Load() != 1 || worker.starts.Load() != 1 {
		t.Fatalf("late playlist = %d, worker starts = %d, stops = %d", late.Code, worker.starts.Load(), worker.stops.Load())
	}
}

// Another request can change the play while this one waits for its worker.
// Whatever the worker then answers must not rebind, stop or end that stream.
func TestMasterManifestLeavesConcurrentChangeAlone(t *testing.T) {
	tests := []struct {
		name string
		// change runs as the worker answers the playlist request under test.
		change     func(t *testing.T, w http.ResponseWriter, handler *PlaybackHandler, store *PlaybackSessionStore, get func(string) *httptest.ResponseRecorder, workerURL string)
		wantStatus int
		wantOn     func(worker, spare string) string
	}{
		{
			name: "another version was picked",
			change: func(t *testing.T, _ http.ResponseWriter, _ *PlaybackHandler, store *PlaybackSessionStore, _ func(string) *httptest.ResponseRecorder, _ string) {
				if err := store.Update("play-1", func(play *PlaybackSession) error {
					play.UpstreamSessionID, play.TranscodeStarted = "replacement", false
					play.Recipe, play.RoutingAssignment = nil, nil
					return nil
				}); err != nil {
					t.Error(err)
				}
			},
			wantStatus: http.StatusConflict,
			wantOn:     func(_, _ string) string { return "" },
		},
		{
			name: "the stream moved and the old worker fails",
			change: func(t *testing.T, w http.ResponseWriter, handler *PlaybackHandler, store *PlaybackSessionStore, _ func(string) *httptest.ResponseRecorder, workerURL string) {
				if err := store.Update("play-1", func(play *PlaybackSession) error {
					play.RoutingAssignment = compatRemoteVideoAPIRoutingAssignment(workerURL)
					return nil
				}); err != nil {
					t.Error(err)
				}
				play, _ := store.Get("play-1")
				if _, err := handler.moveCompatTranscodeOffNode(t.Context(), play.UpstreamSessionID, workerURL); err != nil {
					t.Error(err)
				}
				w.WriteHeader(http.StatusServiceUnavailable)
			},
			wantStatus: http.StatusConflict,
			wantOn:     func(_, spare string) string { return spare },
		},
		{
			name: "the player asks again before its first playlist",
			change: func(t *testing.T, _ http.ResponseWriter, _ *PlaybackHandler, _ *PlaybackSessionStore, get func(string) *httptest.ResponseRecorder, _ string) {
				if second := get("play-1"); second.Code != http.StatusOK {
					t.Errorf("second request = %d %s", second.Code, second.Body)
				}
			},
			wantStatus: http.StatusOK,
			wantOn:     func(worker, _ string) string { return worker },
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			worker, spare, workers := newMasterWorker(t), newMasterWorker(t), nodepooltest.NewTranscodePool()
			nodes := []*nodepool.Node{{ID: 1, URL: worker.URL, Enabled: true, Healthy: true, MaxJobs: new(1)}}
			workers.SetNodes(nodes)
			store := NewPlaybackSessionStore(time.Hour, nil)
			putMasterPlay(store, "play-1")
			handler, get := newMasterPlays(t, store, workers, nodepool.NewProxyPool())
			requireCompatWorkerRouting(handler)
			worker.onRead = func(w http.ResponseWriter) {
				worker.onRead = nil
				workers.SetNodes(append(nodes, &nodepool.Node{ID: 2, URL: spare.URL, Enabled: true, Healthy: true, MaxJobs: new(1)}))
				workers.ApplyHealthReport(1, worker.URL, nodepool.HealthReport{Healthy: true, ActiveJobs: 1}, time.Now())
				tt.change(t, w, handler, store, get, worker.URL)
				workers.ApplyHealthReport(2, spare.URL, nodepool.HealthReport{Healthy: true, ActiveJobs: 1}, time.Now())
			}
			if answer := get("play-1"); answer.Code != tt.wantStatus {
				t.Errorf("playlist = %d %s, want %d", answer.Code, answer.Body, tt.wantStatus)
			}
			play, ok := store.Get("play-1")
			if !ok {
				t.Fatal("the play ended")
			}
			if on := compatRemoteWorkerURL(play); on != tt.wantOn(worker.URL, spare.URL) || on == "" && play.RoutingAssignment != nil {
				t.Fatalf("stream runs on %q with route %+v", on, play.RoutingAssignment)
			}
			if spare.stops.Load() != 0 || worker.starts.Load()+spare.starts.Load() != 1 {
				t.Fatalf("worker starts = %d, spare starts = %d, spare stops = %d", worker.starts.Load(), spare.starts.Load(), spare.stops.Load())
			}
		})
	}
}

// newRemoteTranscodeHandler builds a handler wired for the remote (offloaded)
// transcode path: a fake node that accepts /transcode/start, an upstream
// session carrying the native identity used to build the recipe, and a stub
// recipe store standing in for the control-plane Redis store.
func newRemoteTranscodeHandler(t *testing.T, nodeURL string, recipeStore *stubRecipeNodeStore) (*PlaybackHandler, *testCompatSessionManager, *PlaybackSessionStore) {
	t.Helper()

	playbackStore := NewPlaybackSessionStore(time.Hour, nil)
	sessionMgr := &testCompatSessionManager{
		sessions: map[string]*playback.Session{
			"upstream-1": {
				ID:               "upstream-1",
				UserID:           7,
				ProfileID:        "profile-1",
				MediaFileID:      42,
				PlayMethod:       playback.PlayTranscode,
				BasePlayMethod:   playback.PlayTranscode,
				TranscodeNodeURL: nodeURL,
			},
		},
	}
	handler := &PlaybackHandler{
		playbackStore:   playbackStore,
		sessionMgr:      sessionMgr,
		fileResolver:    testCompatFileResolver{file: &models.MediaFile{ID: 42, FilePath: "/media/movie.mkv"}},
		tm:              keyedTranscodeManager(),
		JWTSecret:       "test-secret",
		NodeKeys:        nodeauthtest.SameKey("test-secret"),
		RecipeNodeStore: recipeStore,
	}
	return handler, sessionMgr, playbackStore
}

// fakeTranscodeNode returns an httptest server that accepts /transcode/start
// with 202 Accepted (the only response the start path inspects) and records
// the request body it received.
func fakeTranscodeNode(t *testing.T, received *transcodenode.TranscodeStartRequest) *httptest.Server {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/transcode/start" {
			w.WriteHeader(http.StatusNotFound)
			return
		}
		var request transcodenode.TranscodeStartRequest
		body, _ := io.ReadAll(r.Body)
		_ = json.Unmarshal(body, &request)
		if received != nil {
			*received = request
		}
		writeJSON(w, http.StatusAccepted, transcodenode.TranscodeStartResponse{
			SessionID: request.SessionID, Status: "started",
			AudioRecipeVersion:    request.AudioRecipeVersion,
			RequireAudioTrack:     request.RequireAudioTrack,
			CopyFMP4RecipeVersion: request.CopyFMP4RecipeVersion,
			ThrottleSeconds:       request.ThrottleSeconds,
			CopyAudioCodec:        request.CopyAudioCodec,
		})
	}))
	t.Cleanup(srv.Close)
	return srv
}

func testRemoteTranscodeSource() PlaybackMediaSource {
	codec := NewResourceIDCodec()
	version := testCompatVersion()
	source := testCompatSource(codec, version)
	return source
}

// TestStartRemoteTranscode_UpdateFailureRollsBackNode asserts the local-path
// rollback is mirrored: a compat-store Update failure closes the already-started
// node ffmpeg (DELETE /transcode/{id}) so it isn't leaked.
func TestStartRemoteTranscode_UpdateFailureRollsBackNode(t *testing.T) {
	recipeStore := &stubRecipeNodeStore{}
	deleted := make(chan string, 1)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == http.MethodPost && r.URL.Path == "/transcode/start":
			w.WriteHeader(http.StatusAccepted)
		case r.Method == http.MethodDelete:
			deleted <- r.URL.Path
			w.WriteHeader(http.StatusOK)
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	t.Cleanup(srv.Close)

	handler, _, _ := newRemoteTranscodeHandler(t, srv.URL, recipeStore)
	// No play session put → Update("missing") fails, triggering rollback.
	source := testRemoteTranscodeSource()
	err := handler.startRemoteTranscode(context.Background(), "missing", "upstream-1", source, &models.MediaFile{ID: 42, FilePath: "/media/movie.mkv"}, 0, srv.URL)
	if err == nil {
		t.Fatal("expected error when compat Update fails")
	}

	select {
	case path := <-deleted:
		if path != "/transcode/upstream-1" {
			t.Fatalf("rollback DELETE path = %q, want /transcode/upstream-1", path)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("expected rollback DELETE to the node after Update failure")
	}
}

// keyedTranscodeManager is a transcode manager that signs its DELETEs to
// nodes, as the handler's constructor wires it.
func keyedTranscodeManager() *playback.TranscodeManager {
	tm := playback.NewTranscodeManager()
	tm.NodeKeysFn = func() nodeauth.Keyring { return nodeauthtest.SameKey("test-secret") }
	return tm
}

func TestStartRemoteTranscode_NodeRestartReconstruct(t *testing.T) {
	recipeStore := &stubRecipeNodeStore{}
	node := fakeTranscodeNode(t, nil)
	handler, _, playbackStore := newRemoteTranscodeHandler(t, node.URL, recipeStore)

	playbackStore.Put(PlaybackSession{
		ID:                 "play-1",
		CompatToken:        "token-1",
		UpstreamSessionID:  "upstream-1",
		UpstreamPlayMethod: "transcode",
		MediaSources:       []PlaybackMediaSource{testRemoteTranscodeSource()},
	})

	source := testRemoteTranscodeSource()
	err := handler.startRemoteTranscode(
		context.Background(),
		"play-1",
		"upstream-1",
		source,
		&models.MediaFile{ID: 42, FilePath: "/media/movie.mkv"},
		0,
		node.URL,
	)
	if err != nil {
		t.Fatalf("startRemoteTranscode: %v", err)
	}

	// Node side: it lost its session map; reconstruct reads the recipe central
	// wrote keyed by the upstream session id.
	card, ok := recipeStore.Get("upstream-1")
	if !ok {
		t.Fatal("expected recipe in control-plane store after remote start")
	}
	if card.SessionID != "upstream-1" {
		t.Fatalf("recipe SessionID = %q, want upstream-1", card.SessionID)
	}
	if card.TranscodeNodeURL != node.URL {
		t.Fatalf("recipe TranscodeNodeURL = %q, want %q", card.TranscodeNodeURL, node.URL)
	}
	// The recipe must be reconstruct-complete: the node refuses to rebuild from a
	// recipe lacking encode parameters (server.go reconstructFromToken).
	if card.SegmentDuration <= 0 || card.TargetCodecVideo == "" {
		t.Fatalf("recipe not reconstruct-complete: seg=%d video=%q", card.SegmentDuration, card.TargetCodecVideo)
	}
	if card.UserID != 7 || card.ProfileID != "profile-1" || card.MediaFileID != 42 {
		t.Fatalf("recipe identity wrong: user=%d profile=%q file=%d", card.UserID, card.ProfileID, card.MediaFileID)
	}
	if card.InputPath != "/media/movie.mkv" {
		t.Fatalf("recipe InputPath = %q, want /media/movie.mkv", card.InputPath)
	}
}
