package livetvfake

import (
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/Silo-Server/silo-server/internal/access"
	"github.com/Silo-Server/silo-server/internal/livetv"
	"github.com/Silo-Server/silo-server/internal/tv"
)

func viewer(user int, player string) livetv.Viewer {
	return livetv.Viewer{Scope: access.Scope{UserID: user, ProfileID: "p"}, PlayerInstanceID: player}
}

func allChannels(users ...int) Access {
	out := Access{}
	for _, user := range users {
		out[Profile{user, "p"}] = map[string]livetv.LiveAccess{}
		for _, channel := range []string{"a", "b", "c"} {
			out[Profile{user, "p"}][channel] = livetv.LiveAccess{SourceID: "s1", Timeshift: 10 * time.Minute, AccessRevision: "r1"}
		}
	}
	return out
}

// TestSessionsShareAndSwitch walks the contract's admission rules on the
// fakes: a repeat of one attempt is one session, a second viewer shares the
// ingest and takes no slot, a full source refuses a third channel, a switch
// with a slot free opens first, and a switch at the limit releases first.
func TestSessionsShareAndSwitch(t *testing.T) {
	ctx := context.Background()
	hub := NewHub(2, 0)
	sessions := NewSessions(hub, allChannels(1, 2))
	start := func(v livetv.Viewer, channel, attempt, replace string) (livetv.Session, error) {
		return sessions.Start(ctx, livetv.StartRequest{Viewer: v, ChannelID: channel, AttemptID: attempt, ReplaceSessionID: replace})
	}
	first, err := start(viewer(1, "tv"), "a", "t1", "")
	if err != nil || first.State != livetv.SessionReady || first.IngestID == "" || first.Timeshift != 10*time.Minute {
		t.Fatalf("first session = %+v, %v", first, err)
	}
	if again, err := start(viewer(1, "tv"), "a", "t1", ""); err != nil || again.ID != first.ID || len(hub.Ingests()) != 1 {
		t.Fatalf("a repeat of the attempt = %+v, %v; want the first session and one ingest", again, err)
	}
	if _, err := start(viewer(1, "tv"), "b", "t1", ""); !errors.Is(err, livetv.ErrAttemptReused) {
		t.Errorf("an attempt reused for another channel: %v, want refused", err)
	}
	shared, err := start(viewer(2, "phone"), "a", "t2", "")
	if err != nil || shared.IngestID != first.IngestID || hub.Ingests()[0].Viewers != 2 {
		t.Fatalf("a second viewer = %+v, %v; want the same ingest", shared, err)
	}
	if _, err := start(viewer(2, "phone"), "b", "t3", shared.ID); err != nil || len(hub.Ingests()) != 2 {
		t.Fatalf("a switch with a slot free: %v, %d ingests", err, len(hub.Ingests()))
	}
	limit, full := errors.AsType[*livetv.LimitError](func() error { _, err := start(viewer(2, "tablet"), "c", "t4", ""); return err }())
	if !full || limit.Scope != livetv.LimitSource {
		t.Fatalf("a third channel on a source limited to two: %v, want the source limit", limit)
	}
	// Viewer 1 is the only viewer of "a" and the source is full: the switch
	// to "c" ends "a" first.
	switched, err := start(viewer(1, "tv"), "c", "t5", first.ID)
	if err != nil || !switched.ReleasedFirst || len(hub.Ingests()) != 2 {
		t.Fatalf("a switch at the limit = %+v, %v; want it released first", switched, err)
	}
	if _, err := sessions.Heartbeat(ctx, viewer(1, "tv"), first.ID, livetv.Beat{}); !errors.Is(err, livetv.ErrSessionEnded) {
		t.Errorf("a heartbeat of the replaced session: %v, want ended", err)
	}
	if replaced, _ := sessions.Get(ctx, viewer(1, "tv"), first.ID); replaced.EndReason != livetv.EndReplaced {
		t.Errorf("the replaced session ended with %q", replaced.EndReason)
	}
	if _, err := sessions.Get(ctx, viewer(2, "phone"), switched.ID); !errors.Is(err, livetv.ErrNotFound) {
		t.Errorf("another profile reads the session: %v, want not found", err)
	}
	if n, _ := sessions.EndFor(ctx, livetv.SessionFilter{UserID: 2}, livetv.EndSignedOut); n != 1 || len(hub.Ingests()) != 1 {
		t.Errorf("ending an account's sessions ended %d and left %d ingests", n, len(hub.Ingests()))
	}
}

// TestDeliveryChecksEveryFetch walks the delivery statuses on the fakes: a
// playlist cut to the session's window, a segment, a retired epoch, an
// unknown grant, and a session whose access changed.
func TestDeliveryChecksEveryFetch(t *testing.T) {
	ctx := context.Background()
	hub := NewHub(0, 0)
	allowed := allChannels(1)
	sessions := NewSessions(hub, allowed)
	session, err := sessions.Start(ctx, livetv.StartRequest{Viewer: viewer(1, "tv"), ChannelID: "a", AttemptID: "t1", MaxTimeshift: 16 * time.Second})
	if err != nil {
		t.Fatal(err)
	}
	delivery := &Delivery{Grants: Grants{}, Guard: sessions, Hub: hub}
	get := func(path string) (int, string) {
		rec := httptest.NewRecorder()
		delivery.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, path, nil))
		body, _ := io.ReadAll(rec.Body)
		if rec.Header().Get("Cache-Control") != livetv.DeliveryCache {
			t.Errorf("%s answered Cache-Control %q", livetv.ScrubDeliveryPath(path), rec.Header().Get("Cache-Control"))
		}
		return rec.Code, string(body)
	}
	base := strings.TrimSuffix(session.MasterPath.Reveal(), livetv.MasterName)
	if code, body := get(base + livetv.MasterName); code != 200 || !strings.Contains(body, livetv.MediaPath(1)) {
		t.Fatalf("master = %d %q", code, body)
	}
	if code, body := get(base + livetv.MediaPath(1)); code != 200 || strings.Count(body, "#EXTINF") != 4 {
		t.Fatalf("a 16 second window's playlist = %d with %d segments, want 4", code, strings.Count(body, "#EXTINF"))
	}
	if code, body := get(base + "e/1/seg_000008.ts"); code != 200 || body != "data" {
		t.Errorf("segment = %d %q", code, body)
	}
	if code, _ := get(base + "e/1/..%2Fsecret"); code != 404 {
		t.Errorf("a name the packager did not write = %d, want 404", code)
	}
	rendition, _ := hub.Rendition(session.IngestID)
	rendition.(*Rendition).Restart()
	if code, _ := get(base + livetv.MediaPath(1)); code != http.StatusGone {
		t.Errorf("a retired epoch = %d, want 410", code)
	}
	if code, _ := get(livetv.DeliveryPrefix + "nonsense/" + livetv.MasterName); code != 404 {
		t.Errorf("an unknown grant = %d, want 404", code)
	}
	// Admitted again under another revision: the session takes it and goes
	// on.
	allowed[Profile{1, "p"}]["a"] = livetv.LiveAccess{SourceID: "s1", AccessRevision: "r2"}
	if code, _ := get(base + livetv.MasterName); code != 200 {
		t.Errorf("a fetch the profile is admitted to again under another revision = %d, want 200", code)
	}
	if held, _ := sessions.Store.Get(ctx, session.ID); held.AccessRevision != "r2" || held.State == livetv.SessionEnded {
		t.Errorf("the session after it: revision %q, state %s", held.AccessRevision, held.State)
	}
	// A check that could not be read is no verdict: 503 to ask again, the
	// session neither ended nor its ingest released.
	sessions.Access = failingAccess{errors.New("the database is away")}
	rec := httptest.NewRecorder()
	delivery.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, base+livetv.MasterName, nil))
	if rec.Code != http.StatusServiceUnavailable || rec.Header().Get("Retry-After") == "" || len(hub.Ingests()) != 1 {
		t.Errorf("a fetch whose check failed = %d, Retry-After %q, %d ingests; want 503, a retry and the ingest kept", rec.Code, rec.Header().Get("Retry-After"), len(hub.Ingests()))
	}
	if held, _ := sessions.Store.Get(ctx, session.ID); held.State == livetv.SessionEnded {
		t.Error("a check that could not be read ended the session")
	}
	// A request the player canceled fails nothing: the check runs apart
	// from it.
	sessions.Access = allowed
	canceled, cancel := context.WithCancel(ctx)
	cancel()
	if _, err := sessions.Authorize(canceled, session.ID); err != nil {
		t.Errorf("a canceled fetch: %v, want the check to pass", err)
	}
	// A stream that goes on is checked and keeps its expiry.
	before, _ := sessions.Store.Get(ctx, session.ID)
	sessions.Store.Now = func() time.Time { return time.Now().Add(time.Second) }
	if checked, err := sessions.Recheck(ctx, session.ID); err != nil || !checked.ExpiresAt.Equal(before.ExpiresAt) {
		t.Errorf("a recheck: expires %v, was %v; %v", checked.ExpiresAt, before.ExpiresAt, err)
	}
	// A refusal is what ends it.
	delete(allowed[Profile{1, "p"}], "a")
	if code, _ := get(base + livetv.MasterName); code != http.StatusGone || len(hub.Ingests()) != 0 {
		t.Errorf("a fetch after the profile lost the channel = %d with %d ingests, want 410 and the ingest released", code, len(hub.Ingests()))
	}
	if held, _ := sessions.Store.Get(ctx, session.ID); held.EndReason != livetv.EndAccessChanged {
		t.Errorf("the refused session ended with %q", held.EndReason)
	}
}

// failingAccess is an Access whose read fails.
type failingAccess struct{ err error }

func (f failingAccess) LiveAccess(context.Context, access.Scope, string, time.Time) (livetv.LiveAccess, error) {
	return livetv.LiveAccess{}, f.err
}

// TestStoresKeepIdentity walks a refresh on the fake store: a key keeps its
// channel across refreshes, an entry that left is marked absent, and an
// administrator's name survives; then a guide refresh's matching.
func TestStoresKeepIdentity(t *testing.T) {
	ctx := context.Background()
	store := NewSourceStore()
	name := "Antenna"
	source, err := store.CreateSource(ctx, tv.SourceKindPlaylist, livetv.SourceEdit{Name: &name,
		Config: &livetv.SourceConfig{Playlist: &livetv.PlaylistConfig{Location: livetv.Location{File: "channels.txt"}}}})
	if err != nil || !source.ConfigPresent || source.ConfigGeneration != 1 || source.Enabled {
		t.Fatalf("created %+v, %v", source, err)
	}
	lineup := func(names ...string) livetv.Lineup {
		var out livetv.Lineup
		for _, n := range names {
			out.Channels = append(out.Channels, livetv.LineupChannel{Key: "num:" + n, KeyMethod: livetv.KeyNumber, Name: "Channel " + n, Number: n,
				Locator: livetv.NewSecret("http://stream.example.test/" + n + ".ts")})
		}
		return out
	}
	if result, err := store.ApplyLineup(ctx, source.ID, 1, lineup("1", "2")); err != nil || result.Added != 2 {
		t.Fatalf("first refresh = %+v, %v", result, err)
	}
	before, _ := store.ListSourceChannels(ctx, source.ID)
	result, err := store.ApplyLineup(ctx, source.ID, 1, lineup("2", "3"))
	after, _ := store.ListSourceChannels(ctx, source.ID)
	if err != nil || result.Added != 1 || result.Absent != 1 || result.Unchanged != 1 || len(after) != 3 ||
		after[1].ID != before[1].ID || after[0].Present || !after[1].Present {
		t.Fatalf("second refresh = %+v, %v; channels %+v", result, err, after)
	}
	if _, err := store.ApplyLineup(ctx, source.ID, 7, lineup("1")); !errors.Is(err, livetv.ErrStale) {
		t.Errorf("a refresh of another generation: %v, want stale", err)
	}
	if locator, generation, err := store.Locator(ctx, after[1].ID); err != nil || generation != 1 || !strings.HasSuffix(locator.Reveal(), "/2.ts") {
		t.Errorf("locator = %v at generation %d, %v", locator, generation, err)
	}
	restoredStoreRecovers(t, store, source.ID, after[1].ID, lineup("2", "3"))

	guide := NewGuideStore()
	guide.Channels = []livetv.MappableChannel{{ID: "c1", GuideID: "one"}, {ID: "c2", Name: "Two"}, {ID: "c3", Name: "Three"}}
	gs, _ := guide.CreateGuideSource(ctx, livetv.GuideSourceEdit{Config: &livetv.GuideSourceConfig{Location: livetv.Location{File: "guide.xml"}}})
	listed := []livetv.GuideChannel{{Key: "one"}, {Key: "2", DisplayNames: []string{"two"}}}
	mappable, _ := guide.Mappable(ctx)
	_ = guide.SetMappings(ctx, livetv.MatchGuide(gs.ID, mappable, listed))
	mapped, _ := guide.Mappable(ctx)
	if mapped[0].Current.Match != livetv.GuideMatchID || mapped[1].Current.ChannelKey != "2" || mapped[2].Current.Match != livetv.GuideMatchNone {
		t.Errorf("mappings = %+v", mapped)
	}
}

// restoredStoreRecovers pins the state after a restore: the lineup is there
// and no address is, so a channel is unavailable, not unknown, and its
// source is listed for a refresh once it is turned on.
func restoredStoreRecovers(t *testing.T, store *SourceStore, sourceID, channelID string, again livetv.Lineup) {
	t.Helper()
	ctx := context.Background()
	// After a restore the lineup is there and no address is: the channel is
	// unavailable, not unknown, and its source is listed for a refresh once
	// it is turned on.
	store.DropLocators()
	if _, _, err := store.Locator(ctx, channelID); !errors.Is(err, livetv.ErrUpstreamUnavailable) || errors.Is(err, livetv.ErrNotFound) {
		t.Errorf("a channel without its address: %v, want unavailable", err)
	}
	if missing, _ := store.MissingLocators(ctx); len(missing) != 0 {
		t.Errorf("a source that is off is listed for a refresh: %v", missing)
	}
	on := true
	enabled, _ := store.UpdateSource(ctx, sourceID, mustSource(t, store, sourceID).Revision, livetv.SourceEdit{Enabled: &on})
	if missing, _ := store.MissingLocators(ctx); !slices.Equal(missing, []string{enabled.ID}) {
		t.Errorf("sources missing addresses = %v, want the one", missing)
	}
	if _, err := store.ApplyLineup(ctx, sourceID, 1, again); err != nil {
		t.Fatal(err)
	}
	if missing, _ := store.MissingLocators(ctx); len(missing) != 0 {
		t.Errorf("after a refresh sources still miss addresses: %v", missing)
	}
}

func mustSource(t *testing.T, store *SourceStore, id string) livetv.Source {
	t.Helper()
	source, err := store.GetSource(context.Background(), id)
	if err != nil {
		t.Fatal(err)
	}
	return source
}

// TestExpiredSessionsLeaveTheHub pins the reaper: a player that dies sends
// no stop, its record expires by itself, and a reap then frees its channel's
// stream, so another channel of a one-stream source can be watched.
func TestExpiredSessionsLeaveTheHub(t *testing.T) {
	ctx := context.Background()
	hub := NewHub(1, 0)
	sessions := NewSessions(hub, allChannels(1, 2))
	now := time.Date(2026, 1, 2, 18, 0, 0, 0, time.UTC)
	sessions.Store.Now = func() time.Time { return now }
	if _, err := sessions.Start(ctx, livetv.StartRequest{Viewer: viewer(1, "tv"), ChannelID: "a", AttemptID: "t1"}); err != nil {
		t.Fatal(err)
	}
	start := func() error {
		_, err := sessions.Start(ctx, livetv.StartRequest{Viewer: viewer(2, "phone"), ChannelID: "b", AttemptID: "t2"})
		return err
	}
	if _, full := errors.AsType[*livetv.LimitError](start()); !full {
		t.Fatal("a second channel on a one-stream source was opened")
	}
	if n, _ := sessions.Reap(ctx); n != 0 {
		t.Fatalf("a reap with every session live detached %d", n)
	}
	now = now.Add(livetv.SessionExpiry + time.Second)
	if n, err := sessions.Reap(ctx); err != nil || n != 1 || len(hub.Ingests()) != 0 {
		t.Fatalf("a reap after the expiry detached %d, %v, and left %d ingests", n, err, len(hub.Ingests()))
	}
	if err := start(); err != nil {
		t.Fatalf("the freed stream could not be used: %v", err)
	}
}

// TestRetriedStartTakesOneAttachment pins the order of a start: the attempt
// is reserved before anything is taken, so two requests of one attempt that
// arrive together leave one session and one attachment.
func TestRetriedStartTakesOneAttachment(t *testing.T) {
	ctx := context.Background()
	hub := NewHub(0, 0)
	sessions := NewSessions(hub, allChannels(1))
	req := livetv.StartRequest{Viewer: viewer(1, "tv"), ChannelID: "a", AttemptID: "t1"}
	ids := make(chan string, 8)
	var wg sync.WaitGroup
	for range 8 {
		wg.Go(func() {
			session, err := sessions.Start(ctx, req)
			if err != nil {
				t.Errorf("start: %v", err)
			}
			ids <- session.ID
		})
	}
	wg.Wait()
	close(ids)
	first := <-ids
	for id := range ids {
		if id != first {
			t.Errorf("one attempt made sessions %s and %s", first, id)
		}
	}
	if attached := hub.Attached(); !slices.Equal(attached, []string{first}) {
		t.Fatalf("the hub holds %v, want the one session", attached)
	}
}

// TestTranscodeSlots pins how a transcode is counted: the slot is taken
// after the claim, once per channel whatever its viewers, a full server
// refuses the channel and releases its claim, and the account whose join
// started the transcode is the one charged.
func TestTranscodeSlots(t *testing.T) {
	ctx := context.Background()
	hub := NewHub(0, 0)
	hub.Transcodes, hub.TranscodeLimit = map[string]bool{"a": true, "b": true}, 1
	sessions := NewSessions(hub, allChannels(1, 2))
	sessions.Limits = AccountLimits{MaxTranscodes: 1}
	start := func(user int, channel, attempt string) (livetv.Session, error) {
		return sessions.Start(ctx, livetv.StartRequest{Viewer: viewer(user, "tv"), ChannelID: channel, AttemptID: attempt})
	}
	first, err := start(1, "a", "t1")
	if err != nil || !first.ChargedTranscode {
		t.Fatalf("the first viewer of a transcoded channel = %+v, %v; want it charged", first, err)
	}
	second, err := start(2, "a", "t2")
	if err != nil || second.ChargedTranscode || second.IngestID != first.IngestID {
		t.Fatalf("a second viewer = %+v, %v; want the same rendition and no second charge", second, err)
	}
	limit, full := errors.AsType[*livetv.LimitError](func() error { _, err := start(2, "b", "t3"); return err }())
	if !full || limit.Scope != livetv.LimitConversions || len(hub.Ingests()) != 1 {
		t.Fatalf("a second transcode on a server that allows one: %v with %d ingests; want the conversion limit and no ingest left behind", limit, len(hub.Ingests()))
	}
	if _, transcodes, _ := sessions.Store.CountAccount(ctx, 1); transcodes != 1 {
		t.Errorf("account 1 is charged %d transcodes, want 1", transcodes)
	}
	if _, transcodes, _ := sessions.Store.CountAccount(ctx, 2); transcodes != 0 {
		t.Errorf("account 2 is charged %d transcodes, want none", transcodes)
	}
}

// TestFeedAndRing walks the data path's fakes: a feed's blocks reach a reader
// whole, and an adapter counts its tuners.
func TestFeedAndRing(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	ring := NewRing()
	feeder := &Feeder{Blocks: Packets(3, 1), Info: livetv.StreamInfo{VideoCodec: "mpeg2video", Interlaced: true}}
	states := make(chan livetv.FeedState, 4)
	done := make(chan error, 1)
	go func() {
		done <- feeder.Feed(ctx, livetv.FeedTarget{ChannelID: "a"}, ring, func(s livetv.FeedState, _ livetv.StreamInfo) { states <- s })
	}()
	block, err := ring.Reader().Next(ctx)
	if err != nil || len(block) != 3*livetv.TSPacketBytes || block[0] != 0x47 {
		t.Fatalf("read %d bytes, %v", len(block), err)
	}
	if err := ring.WriteBlocks(make([]byte, 100)); !errors.Is(err, livetv.ErrInvalid) {
		t.Errorf("a block of part of a packet: %v, want refused", err)
	}
	cancel()
	if err := <-done; err != nil || <-states != livetv.FeedStarting || <-states != livetv.FeedReady {
		t.Errorf("the feed ended with %v", err)
	}
	plan, err := Planner{}.Plan(feeder.Info)
	if _, refused := (Planner{}).Plan(livetv.StreamInfo{VideoCodec: "vvc"}); err != nil || !plan.Transcodes() || !plan.Deinterlace || !errors.Is(refused, livetv.ErrUnsupportedSource) {
		t.Errorf("plan = %+v, %v; vvc: %v", plan, err, refused)
	}
	// The video every client plays is passed through; audio never is.
	plain := livetv.StreamInfo{VideoCodec: "h264", BitDepth: 8, Chroma: livetv.Chroma420, AudioCodec: "aac", AudioProfile: livetv.AudioProfileLC, AudioChannels: 2}
	if copied, _ := (Planner{}).Plan(plain); copied.Transcodes() || copied.AudioCopy || copied.AudioChannels != 2 {
		t.Errorf("progressive 8-bit 4:2:0 H.264 with stereo AAC-LC is planned as %+v", copied)
	}
	// What the stream does not say, or says that few players take, is
	// transcoded: High 10, 4:2:2, surround or HE AAC, and a stream whose
	// validation learned none of it.
	for name, change := range map[string]func(*livetv.StreamInfo){
		"10-bit video":       func(i *livetv.StreamInfo) { i.BitDepth = 10 },
		"4:2:2 video":        func(i *livetv.StreamInfo) { i.Chroma = livetv.Chroma422 },
		"video that is mute": func(i *livetv.StreamInfo) { i.BitDepth, i.Chroma = 0, "" },
	} {
		info := plain
		change(&info)
		if plan, err := (Planner{}).Plan(info); err != nil || !plan.Transcodes() {
			t.Errorf("%s is planned as %+v, %v; want a transcode", name, plan, err)
		}
	}
	for name, change := range map[string]func(*livetv.StreamInfo){
		"5.1 AAC":               func(i *livetv.StreamInfo) { i.AudioChannels = 6 },
		"HE AAC":                func(i *livetv.StreamInfo) { i.AudioProfile = livetv.AudioProfileHE },
		"AAC that says no more": func(i *livetv.StreamInfo) { i.AudioChannels, i.AudioProfile = 0, "" },
	} {
		info := plain
		change(&info)
		if plan, _ := (Planner{}).Plan(info); plan.AudioCopy || plan.AudioChannels != 2 {
			t.Errorf("%s is planned as %+v; want it made stereo AAC-LC", name, plan)
		}
	}
	if ac3, _ := (Planner{}).Plan(livetv.StreamInfo{VideoCodec: "h264", AudioCodec: "ac3"}); ac3.AudioCopy || ac3.AudioCodec != "aac" {
		t.Errorf("AC-3 audio is planned as %+v; want it made AAC for every viewer", ac3)
	}

	adapter := &Adapter{SourceKind: tv.SourceKindTuner, Capacity: 1, Streams: map[string][]byte{"5.1": Packets(1, 5)}}
	one, err := adapter.Open(context.Background(), livetv.SourceRef{}, livetv.SourceConfig{}, livetv.NewSecret("5.1"))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := adapter.Open(context.Background(), livetv.SourceRef{}, livetv.SourceConfig{}, livetv.NewSecret("5.1")); err == nil {
		t.Error("a second stream on a one-tuner device was opened")
	}
	_ = one.Close()
	if _, err := adapter.Open(context.Background(), livetv.SourceRef{}, livetv.SourceConfig{}, livetv.NewSecret("5.1")); err != nil {
		t.Errorf("a stream after the tuner was freed: %v", err)
	}
}

// TestRepeatOfARefusedAttempt pins what a retry gets after a refusal whose
// response was lost: the same refusal, with nothing taken, even once a
// stream is free again; a new attempt is what starts a session. A repeat of
// an attempt whose session has since ended answers that ended session.
func TestRepeatOfARefusedAttempt(t *testing.T) {
	ctx := context.Background()
	hub := NewHub(1, 0)
	sessions := NewSessions(hub, allChannels(1, 2))
	start := func(user int, channel, attempt string) (livetv.Session, error) {
		return sessions.Start(ctx, livetv.StartRequest{Viewer: viewer(user, "tv"), ChannelID: channel, AttemptID: attempt})
	}
	first, err := start(1, "a", "t1")
	if err != nil {
		t.Fatal(err)
	}
	for range 2 {
		_, err := start(2, "b", "t2")
		if limit, ok := errors.AsType[*livetv.LimitError](err); !ok || limit.Scope != livetv.LimitSource {
			t.Fatalf("a second channel on a source of one stream: %v, want the source's limit", err)
		}
	}
	if attached := hub.Attached(); !slices.Equal(attached, []string{first.ID}) {
		t.Fatalf("the refused attempts left %v attached", attached)
	}
	if err := sessions.Stop(ctx, viewer(1, "tv"), first.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := start(2, "b", "t2"); err == nil {
		t.Fatal("a repeat of a refused attempt started a session once a stream was free")
	}
	if _, err := start(2, "b", "t3"); err != nil {
		t.Fatalf("a new attempt: %v", err)
	}
	again, err := start(1, "a", "t1")
	if err != nil || again.ID != first.ID || again.State != livetv.SessionEnded || again.EndReason != livetv.EndStopped {
		t.Fatalf("a repeat of an attempt whose session was stopped: %+v, %v; want that ended session", again, err)
	}
	for _, refused := range []error{&livetv.LimitError{Scope: livetv.LimitAccount}, &livetv.LimitError{Scope: livetv.LimitServer},
		livetv.ErrUnsupportedSource, livetv.ErrUpstreamDenied, livetv.ErrUpstreamUnavailable, livetv.ErrCoordination, livetv.ErrOwnerUnreachable} {
		back := livetv.RefusalOf(refused).Err()
		wantLimit, isLimit := errors.AsType[*livetv.LimitError](refused)
		gotLimit, gotIsLimit := errors.AsType[*livetv.LimitError](back)
		if isLimit != gotIsLimit || (isLimit && wantLimit.Scope != gotLimit.Scope) || (!isLimit && !errors.Is(back, refused)) {
			t.Errorf("%v was recorded and came back as %v", refused, back)
		}
	}
}

// TestAChannelFoundUnplayableIsNotDialedAgain pins the record of a channel
// the server cannot play: once marked at open, a start answers the
// unsupported-source error without the hub being asked, the channel stays
// listed with its reason, the mark lapses after a day, a refresh that finds
// the entry unchanged keeps it and one that finds it changed clears it, and
// a mark the source's own lineup makes has no age.
func TestAChannelFoundUnplayableIsNotDialedAgain(t *testing.T) {
	ctx := context.Background()
	store := NewSourceStore()
	now := time.Date(2026, 12, 7, 12, 0, 0, 0, time.UTC)
	store.Now = func() time.Time { return now }
	name := "Antenna"
	source, err := store.CreateSource(ctx, tv.SourceKindPlaylist, livetv.SourceEdit{Name: &name,
		Config: &livetv.SourceConfig{Playlist: &livetv.PlaylistConfig{Location: livetv.Location{File: "channels.txt"}}}})
	if err != nil {
		t.Fatal(err)
	}
	lineup := func(address string, tunerMarked bool) livetv.Lineup {
		entry := livetv.LineupChannel{Key: "num:1", KeyMethod: livetv.KeyNumber, Name: "One", Number: "1", Locator: livetv.NewSecret(address)}
		if tunerMarked {
			entry.Unsupported, entry.VideoCodec = livetv.UnsupportedSource, "hevc"
		}
		return livetv.Lineup{Channels: []livetv.LineupChannel{entry}}
	}
	apply := func(l livetv.Lineup) livetv.SourceChannel {
		t.Helper()
		if _, err := store.ApplyLineup(ctx, source.ID, 1, l); err != nil {
			t.Fatal(err)
		}
		channels, _ := store.ListSourceChannels(ctx, source.ID)
		return channels[0]
	}
	channel := apply(lineup("http://stream.example.test/1.ts", false))

	hub := NewHub(0, 0)
	sessions := NewSessions(hub, Access{Profile{1, "p"}: {channel.ID: {SourceID: source.ID, AccessRevision: "r1"}}})
	sessions.Store.Now, sessions.Playability = store.Now, store
	start := func(attempt string) error {
		_, err := sessions.Start(ctx, livetv.StartRequest{Viewer: viewer(1, "tv"), ChannelID: channel.ID, AttemptID: attempt})
		return err
	}
	if err := start("t1"); err != nil {
		t.Fatalf("a channel with no mark: %v", err)
	}
	_, _ = sessions.EndFor(ctx, livetv.SessionFilter{UserID: 1}, livetv.EndStopped)
	joins := func() int { return hub.next }
	before := joins()

	// The feeder opened the stream and found a codec the server refuses.
	if err := store.MarkUnplayable(ctx, channel.ID, livetv.Unplayable{Reason: livetv.UnsupportedSource, VideoCodec: "hevc", AudioCodec: "ac4", Since: now}); err != nil {
		t.Fatal(err)
	}
	if err := start("t2"); !errors.Is(err, livetv.ErrUnsupportedSource) || joins() != before {
		t.Fatalf("a marked channel: %v, %d ingests started; want unsupported and none", err, joins()-before)
	}
	listed := apply(lineup("http://stream.example.test/1.ts", false))
	if listed.Unsupported != livetv.UnsupportedSource || listed.VideoCodec != "hevc" || listed.UnsupportedAt == nil || !listed.Present {
		t.Fatalf("after a refresh that found the entry unchanged: %+v; want the mark kept and the channel listed", listed)
	}
	now = now.Add(livetv.UnplayableFor + time.Minute)
	if err := start("t3"); err != nil {
		t.Fatalf("a day later the stream is tried again: %v", err)
	}
	_, _ = sessions.EndFor(ctx, livetv.SessionFilter{UserID: 1}, livetv.EndStopped)

	_ = store.MarkUnplayable(ctx, channel.ID, livetv.Unplayable{Reason: livetv.UnsupportedSource, Since: now})
	if cleared := apply(lineup("http://stream.example.test/moved/1.ts", false)); cleared.Unsupported != "" || cleared.UnsupportedAt != nil {
		t.Fatalf("after a refresh that found another address: %+v; want the mark cleared", cleared)
	}
	if err := start("t4"); err != nil {
		t.Fatalf("after the entry changed: %v", err)
	}
	_, _ = sessions.EndFor(ctx, livetv.SessionFilter{UserID: 1}, livetv.EndStopped)

	// A tuner's lineup marks the channel itself: no age, no lapse, also over
	// a mark made at open on an entry that did not otherwise change.
	_ = store.MarkUnplayable(ctx, channel.ID, livetv.Unplayable{Reason: livetv.UnsupportedSource, VideoCodec: "hevc", Since: now})
	if marked := apply(lineup("http://stream.example.test/moved/1.ts", true)); marked.Unsupported != livetv.UnsupportedSource || marked.UnsupportedAt != nil {
		t.Fatalf("a channel its source marks: %+v", marked)
	}
	now = now.Add(30 * livetv.UnplayableFor)
	if err := start("t5"); !errors.Is(err, livetv.ErrUnsupportedSource) {
		t.Fatalf("a channel its source marks, a month later: %v, want unsupported", err)
	}
	if err := store.MarkUnplayable(ctx, "no-such-channel", livetv.Unplayable{Reason: livetv.UnsupportedSource}); !errors.Is(err, livetv.ErrNotFound) {
		t.Errorf("marking a channel that does not exist: %v", err)
	}
}

// TestARefreshNeverTurnsAChannelOn pins whose a channel's switch is: a
// channel a refresh adds starts turned off, one an administrator turned on
// stays on through refreshes, and one that left the lineup and came back
// has the state it left with, on or off.
func TestARefreshNeverTurnsAChannelOn(t *testing.T) {
	ctx := context.Background()
	store := NewSourceStore()
	name := "Antenna"
	source, err := store.CreateSource(ctx, tv.SourceKindPlaylist, livetv.SourceEdit{Name: &name,
		Config: &livetv.SourceConfig{Playlist: &livetv.PlaylistConfig{Location: livetv.Location{File: "channels.txt"}}}})
	if err != nil {
		t.Fatal(err)
	}
	lineup := func(numbers ...string) livetv.Lineup {
		var out livetv.Lineup
		for _, n := range numbers {
			out.Channels = append(out.Channels, livetv.LineupChannel{Key: "num:" + n, KeyMethod: livetv.KeyNumber, Name: "Channel " + n, Number: n,
				Locator: livetv.NewSecret("http://stream.example.test/" + n + ".ts")})
		}
		return out
	}
	state := func(l livetv.Lineup) map[string][2]bool { // number -> {enabled, present}
		t.Helper()
		if _, err := store.ApplyLineup(ctx, source.ID, 1, l); err != nil {
			t.Fatal(err)
		}
		channels, _ := store.ListSourceChannels(ctx, source.ID)
		out := map[string][2]bool{}
		for _, c := range channels {
			out[c.SourceNumber] = [2]bool{c.Enabled, c.Present}
		}
		return out
	}
	if got := state(lineup("1", "2", "3")); got["1"][0] || got["2"][0] || got["3"][0] {
		t.Fatalf("a first refresh turned channels on: %v", got)
	}
	// An administrator turns 1 and 2 on.
	store.mu.Lock()
	for i := range store.channels[source.ID] {
		if n := store.channels[source.ID][i].SourceNumber; n == "1" || n == "2" {
			store.channels[source.ID][i].Enabled = true
		}
	}
	store.mu.Unlock()
	got := state(lineup("1", "4")) // 2 and 3 leave, 4 arrives
	if !got["1"][0] || got["4"][0] || !got["2"][0] || got["2"][1] || got["3"][0] {
		t.Fatalf("after channels left and one arrived: %v; want 1 on, 4 off, 2 absent and still on, 3 off", got)
	}
	got = state(lineup("1", "2", "3", "4")) // 2 and 3 return
	if !got["2"][0] || !got["2"][1] || got["3"][0] || !got["3"][1] || got["4"][0] {
		t.Fatalf("after channels returned: %v; want 2 back on, 3 back off, 4 still off", got)
	}
}

// TestGuideRefreshesAreRequestedWithAFloor pins the request for a guide
// refresh that a hand mapping or a lineup refresh makes: it queues one
// refresh, a second request inside five minutes queues none, a request
// after it queues another, a guide source that is off or unknown is left
// alone, and a build with no guide part does nothing.
func TestGuideRefreshesAreRequestedWithAFloor(t *testing.T) {
	ctx := context.Background()
	admin := NewAdmin(&Adapter{SourceKind: tv.SourceKindPlaylist})
	// The clock is read by the refresh jobs the requests start, on their
	// own goroutines, while the test moves it.
	var clockMu sync.Mutex
	now := time.Date(2026, 12, 7, 12, 0, 0, 0, time.UTC)
	clock := func() time.Time {
		clockMu.Lock()
		defer clockMu.Unlock()
		return now
	}
	advance := func(d time.Duration) {
		clockMu.Lock()
		defer clockMu.Unlock()
		now = now.Add(d)
	}
	admin.SetClock(clock)
	on, name := true, "Guide"
	create := func(enabled bool) livetv.GuideSource {
		t.Helper()
		source, err := admin.CreateGuideSource(ctx, livetv.GuideSourceEdit{Name: &name, Enabled: &enabled,
			Config: &livetv.GuideSourceConfig{Location: livetv.Location{File: "guide.xml"}}})
		if err != nil {
			t.Fatal(err)
		}
		return source
	}
	first, second, off := create(on), create(on), create(false)
	elsewhere, err := admin.Guide.CreateGuideSource(ctx, livetv.GuideSourceEdit{Name: &name, Enabled: &on,
		Scope: &livetv.GuideScope{Limited: true, SourceIDs: []string{"live-2"}}})
	if err != nil {
		t.Fatal(err)
	}
	refreshes := &countingGuideAdmin{GuideAdmin: admin, count: map[string]int{}}
	// kept are the refreshes waiting for their floor to end.
	var kept []func()
	var waits []time.Duration
	requests := &livetv.GuideRequests{Admin: func() livetv.GuideAdmin { return refreshes }, Now: clock,
		After: func(d time.Duration, f func()) { waits, kept = append(waits, d), append(kept, f) }}

	for i := range 100 { // a hundred channels mapped by hand in a minute
		queued, err := requests.Request(ctx, first.ID)
		if err != nil || queued != (i == 0) {
			t.Fatalf("request %d: queued %t, %v", i+1, queued, err)
		}
	}
	if n, err := requests.RequestServing(ctx, []string{"live-1"}); err != nil || n != 1 || refreshes.count[second.ID] != 1 || refreshes.count[off.ID] != 0 || refreshes.count[elsewhere.ID] != 0 {
		t.Fatalf("a request for the guide sources of live-1 queued %d, %v; counts %v; want the one not asked yet, and neither the one turned off nor the one limited to live-2", n, err, refreshes.count)
	}
	// The ninety-nine requests inside the floor are kept as one refresh that
	// runs when the floor ends: a mapping made after the first refresh read
	// the mappings still reaches the guide.
	if len(kept) != 1 || waits[0] != livetv.GuideRequestFloor || refreshes.count[first.ID] != 1 {
		t.Fatalf("%d refreshes kept for the end of the floor (waits %v), %d run so far; want one kept and one run", len(kept), waits, refreshes.count[first.ID])
	}
	// Five minutes on, the refreshes asked for so far are long over. Their
	// jobs run on the job runner's goroutines, so the test waits for them:
	// a kept request that met one still running would rightly be kept once
	// more instead (TestAGuideRequestDuringARefreshRunsOnceMore).
	advance(livetv.GuideRequestFloor)
	refreshes.waitFinished(t, admin.Jobs)
	kept[0]()
	refreshes.waitFinished(t, admin.Jobs)
	if refreshes.count[first.ID] != 2 {
		t.Fatalf("at the end of the floor: %d refreshes of the first, want the kept one to have run", refreshes.count[first.ID])
	}
	if queued, _ := requests.Request(ctx, first.ID); queued || len(kept) != 2 {
		t.Fatalf("a request just after the kept refresh: queued %t, %d kept; want it kept for the next floor", queued, len(kept))
	}
	advance(livetv.GuideRequestFloor + time.Second)
	refreshes.waitFinished(t, admin.Jobs)
	if queued, _ := requests.Request(ctx, first.ID); !queued || refreshes.count[first.ID] != 3 {
		t.Fatalf("after the floor: queued %t, %d refreshes of the first", queued, refreshes.count[first.ID])
	}
	if queued, err := requests.Request(ctx, "no-such-guide"); queued || err != nil {
		t.Errorf("an unknown guide source: queued %t, %v", queued, err)
	}
	none := &livetv.GuideRequests{Admin: func() livetv.GuideAdmin { return nil }}
	if n, err := none.RequestServing(ctx, []string{"live-1"}); n != 0 || err != nil {
		t.Errorf("without a guide part: %d, %v", n, err)
	}
	var unset *livetv.GuideRequests
	if queued, err := unset.Request(ctx, first.ID); queued || err != nil {
		t.Errorf("a nil requester: %t, %v", queued, err)
	}
}

type countingGuideAdmin struct {
	livetv.GuideAdmin
	count map[string]int
	// jobs are the refresh jobs it was answered.
	jobs []string
}

func (c *countingGuideAdmin) RefreshGuideSource(ctx context.Context, id string) (livetv.Job, error) {
	c.count[id]++
	job, err := c.GuideAdmin.RefreshGuideSource(ctx, id)
	if err == nil {
		c.jobs = append(c.jobs, job.ID)
	}
	return job, err
}

// waitFinished waits for every refresh job it was answered to finish.
func (c *countingGuideAdmin) waitFinished(t *testing.T, jobs livetv.Jobs) {
	t.Helper()
	deadline := time.After(10 * time.Second)
	for _, id := range c.jobs {
		for {
			job, err := jobs.Get(id)
			if err != nil {
				t.Fatalf("refresh job %s: %v", id, err)
			}
			if job.FinishedAt != nil {
				break
			}
			select {
			case <-deadline:
				t.Fatalf("refresh job %s is still %s", id, job.State)
			case <-time.After(time.Millisecond):
			}
		}
	}
}

// runningGuideAdmin answers a refresh with a job already running, as the
// job runner does for a refresh that started before the request, until
// running is false.
type runningGuideAdmin struct {
	livetv.GuideAdmin
	running bool
	count   int
}

func (r *runningGuideAdmin) RefreshGuideSource(context.Context, string) (livetv.Job, error) {
	r.count++
	if r.running {
		return livetv.Job{ID: "job-1", State: livetv.JobRunning}, nil
	}
	return livetv.Job{ID: "job-2", State: livetv.JobQueued}, nil
}

// TestAGuideRequestDuringARefreshRunsOnceMore pins that a request which
// finds its guide source's refresh already running, so possibly past the
// point where it read the lineup, is not folded into it: once that refresh
// is over, one more runs, whatever the floor says. Channels turned on while
// a refresh runs get their programs from the next one, not from the
// schedule hours later.
func TestAGuideRequestDuringARefreshRunsOnceMore(t *testing.T) {
	ctx := t.Context()
	admin := NewAdmin(&Adapter{SourceKind: tv.SourceKindPlaylist})
	on, name := true, "Guide"
	source, err := admin.CreateGuideSource(ctx, livetv.GuideSourceEdit{Name: &name, Enabled: &on,
		Config: &livetv.GuideSourceConfig{Location: livetv.Location{File: "guide.xml"}}})
	if err != nil {
		t.Fatal(err)
	}
	refreshes := &runningGuideAdmin{GuideAdmin: admin, running: true}
	var kept []func()
	requests := &livetv.GuideRequests{Admin: func() livetv.GuideAdmin { return refreshes },
		After: func(_ time.Duration, f func()) { kept = append(kept, f) }}
	if _, err := requests.Request(ctx, source.ID); err != nil {
		t.Fatal(err)
	}
	if len(kept) != 1 {
		t.Fatalf("a request that joined a running refresh kept %d to run after it; want one", len(kept))
	}
	// Still running when the wait ends: wait again, and ask nothing new.
	kept[0]()
	if len(kept) != 2 || refreshes.count != 2 {
		t.Fatalf("still running: %d kept, %d asked", len(kept), refreshes.count)
	}
	refreshes.running = false
	kept[1]()
	if refreshes.count != 3 || len(kept) != 2 {
		t.Fatalf("after the running refresh: %d asked, %d kept; want one more refresh queued and nothing kept", refreshes.count, len(kept))
	}
}

// TestSettledGuideRequestsWaitForTheBurstToEnd pins RequestSettled: requests
// that keep coming within GuideSettleWait of each other are held, then made
// once a source, GuideSettleMost after the first at the latest.
func TestSettledGuideRequestsWaitForTheBurstToEnd(t *testing.T) {
	ctx := t.Context()
	admin := NewAdmin(&Adapter{SourceKind: tv.SourceKindPlaylist})
	on, name := true, "Guide"
	source, err := admin.CreateGuideSource(ctx, livetv.GuideSourceEdit{Name: &name, Enabled: &on,
		Config: &livetv.GuideSourceConfig{Location: livetv.Location{File: "guide.xml"}}})
	if err != nil {
		t.Fatal(err)
	}
	refreshes := &runningGuideAdmin{GuideAdmin: admin}
	now := time.Date(2026, 12, 8, 12, 0, 0, 0, time.UTC)
	var kept []func()
	requests := &livetv.GuideRequests{Admin: func() livetv.GuideAdmin { return refreshes }, Now: func() time.Time { return now },
		After: func(_ time.Duration, f func()) { kept = append(kept, f) }}
	// fire runs what is due by now: each timer set so far.
	fire := func() {
		due := kept
		kept = nil
		for _, run := range due {
			run()
		}
	}
	start := now
	var askedAt time.Duration
	// A group turned on every four seconds for a minute.
	for range 15 {
		requests.RequestSettled([]string{source.ID, source.ID})
		now = now.Add(4 * time.Second)
		fire()
		if refreshes.count == 1 && askedAt == 0 {
			askedAt = now.Sub(start)
		}
	}
	if refreshes.count != 1 || askedAt < livetv.GuideSettleMost || askedAt > livetv.GuideSettleMost+livetv.GuideSettleWait {
		t.Fatalf("%d refreshes asked while the burst went on, the first after %v; want one, once it had lasted GuideSettleMost", refreshes.count, askedAt)
	}
	// The requests since are made once, after the floor of the first.
	now = now.Add(livetv.GuideRequestFloor)
	for range 3 {
		fire()
	}
	if refreshes.count != 2 || len(kept) != 0 {
		t.Errorf("%d refreshes after the burst, %d timers left; want one more for the requests since, and nothing held", refreshes.count, len(kept))
	}
}

// A switch within one source that releases first and then fails leaves the
// viewer with neither channel, as the real hub does: the feed's failure
// comes after the release.
func TestFakeHubReleasesFirstBeforeAFailure(t *testing.T) {
	ctx := context.Background()
	hub := NewHub(0, 0)
	if _, err := hub.Join(ctx, livetv.JoinRequest{SessionID: "a", ChannelID: "c1", SourceID: "s"}); err != nil {
		t.Fatal(err)
	}
	hub.JoinErr = livetv.ErrUpstreamDenied
	if _, err := hub.Join(ctx, livetv.JoinRequest{SessionID: "b", ChannelID: "c2", SourceID: "s", ReplaceSessionID: "a"}); !errors.Is(err, livetv.ErrUpstreamDenied) {
		t.Fatalf("%v", err)
	}
	if !slices.Contains(hub.Ended, "a") {
		t.Errorf("the replaced session was kept: ended %v", hub.Ended)
	}
}

// A switch within a tuner source with a tuner free opens the new channel
// first, as for any source with room: a tuner's limit is its device's.
func TestFakeHubOpensFirstOnATuner(t *testing.T) {
	ctx := context.Background()
	hub := NewHub(2, 0)
	hub.Tuners = map[string]bool{"s": true}
	if _, err := hub.Join(ctx, livetv.JoinRequest{SessionID: "a", ChannelID: "c1", SourceID: "s"}); err != nil {
		t.Fatal(err)
	}
	switched, err := hub.Join(ctx, livetv.JoinRequest{SessionID: "b", ChannelID: "c2", SourceID: "s", ReplaceSessionID: "a"})
	if err != nil || switched.ReleasedFirst {
		t.Fatalf("a switch on a tuner with one free = %+v, %v; want it opened first", switched, err)
	}
}

// TestTheFakeRefusesWhatTheStoreRefuses pins the fake source store to the
// database store's refusals for groups and switches: a page size out of
// range, and a switch that names no way or two.
func TestTheFakeRefusesWhatTheStoreRefuses(t *testing.T) {
	ctx := context.Background()
	store := NewSourceStore()
	name := "Antenna"
	source, err := store.CreateSource(ctx, tv.SourceKindPlaylist, livetv.SourceEdit{Name: &name,
		Config: &livetv.SourceConfig{Playlist: &livetv.PlaylistConfig{Location: livetv.Location{File: "channels.txt"}}}})
	if err != nil {
		t.Fatal(err)
	}
	var field *livetv.FieldError
	if _, err := store.ListSourceGroups(ctx, source.ID, livetv.SourceGroupQuery{Limit: -1}); !errors.As(err, &field) {
		t.Errorf("a group page of -1: %v, want a field error", err)
	}
	for name, change := range map[string]livetv.ChannelSwitch{
		"none":     {Enabled: true},
		"two ways": {Enabled: true, All: true, Groups: []string{"G1"}},
	} {
		if _, err := store.SwitchSourceChannels(ctx, source.ID, change); !errors.As(err, &field) {
			t.Errorf("%s: %v, want a field error", name, err)
		}
	}
	if _, err := store.SwitchSourceChannels(ctx, source.ID, livetv.ChannelSwitch{Enabled: true, All: true}); err != nil {
		t.Errorf("all: %v", err)
	}
}

// TestChannelsTheSourceTurnsOnAreCounted pins the fake's enabled count for
// channels a source turns on itself: a new channel of an `on` source, and the
// channels of a group an edit follows. Turning one off again counts down to
// what is on, never below.
func TestChannelsTheSourceTurnsOnAreCounted(t *testing.T) {
	t.Run("revisions and the edit's count", testFollowingAGroupBumpsRevisions)
	ctx := context.Background()
	store := NewSourceStore()
	name, on := "Antenna", livetv.NewChannelsOn
	source, err := store.CreateSource(ctx, tv.SourceKindPlaylist, livetv.SourceEdit{Name: &name, NewChannels: &on,
		Config: &livetv.SourceConfig{Playlist: &livetv.PlaylistConfig{Location: livetv.Location{File: "channels.txt"}}}})
	if err != nil {
		t.Fatal(err)
	}
	entry := func(n, group string) livetv.LineupChannel {
		return livetv.LineupChannel{Key: "num:" + n, KeyMethod: livetv.KeyNumber, Name: "Channel " + n, Number: n, Group: group,
			Locator: livetv.NewSecret("http://stream.example.test/" + n + ".ts")}
	}
	if _, err := store.ApplyLineup(ctx, source.ID, 1, livetv.Lineup{Channels: []livetv.LineupChannel{entry("1", "News")}}); err != nil {
		t.Fatal(err)
	}
	count := func() int {
		t.Helper()
		got, err := store.GetSource(ctx, source.ID)
		if err != nil {
			t.Fatal(err)
		}
		source = got
		return got.EnabledCount
	}
	if got := count(); got != 1 {
		t.Fatalf("after an on source added a channel: enabled_count %d, want 1", got)
	}
	if _, err := store.SwitchSourceChannels(ctx, source.ID, livetv.ChannelSwitch{All: true, Enabled: false}); err != nil {
		t.Fatal(err)
	}
	if got := count(); got != 0 {
		t.Fatalf("after turning it off: enabled_count %d, want 0", got)
	}
	off := livetv.NewChannelsOff
	if _, err := store.UpdateSource(ctx, source.ID, source.Revision, livetv.SourceEdit{NewChannels: &off}); err != nil {
		t.Fatal(err)
	}
	count()
	if _, err := store.ApplyLineup(ctx, source.ID, 1, livetv.Lineup{Channels: []livetv.LineupChannel{entry("1", "News"), entry("2", "News"), entry("3", "Sports")}}); err != nil {
		t.Fatal(err)
	}
	count()
	groups, news := livetv.NewChannelsGroups, []string{"News"}
	if _, err := store.UpdateSource(ctx, source.ID, source.Revision, livetv.SourceEdit{NewChannels: &groups, FollowedGroups: &news}); err != nil {
		t.Fatal(err)
	}
	if got := count(); got != 2 {
		t.Fatalf("after following News: enabled_count %d, want 2", got)
	}
}

// testFollowingAGroupBumpsRevisions pins that following a group changes
// each channel it turns on as the store does (its revision), and the edit
// answers how many it turned on.
func testFollowingAGroupBumpsRevisions(t *testing.T) {
	ctx := t.Context()
	store := NewSourceStore()
	src, err := store.CreateSource(ctx, tv.SourceKindPlaylist, livetv.SourceEdit{Name: new("Groups")})
	if err != nil {
		t.Fatal(err)
	}
	lineup := livetv.Lineup{Channels: []livetv.LineupChannel{
		{Key: "id:1", KeyMethod: livetv.KeyChannelID, Name: "One", Group: "Sports"},
		{Key: "id:2", KeyMethod: livetv.KeyChannelID, Name: "Two", Group: "Sports"},
		{Key: "id:3", KeyMethod: livetv.KeyChannelID, Name: "Three", Group: "News"},
	}}
	if _, err := store.ApplyLineup(ctx, src.ID, src.ConfigGeneration, lineup); err != nil {
		t.Fatal(err)
	}
	before, _ := store.ListSourceChannels(ctx, src.ID)
	mode, followed := livetv.NewChannelsGroups, []string{"Sports"}
	got, _ := store.GetSource(ctx, src.ID)
	updated, err := store.UpdateSource(ctx, src.ID, got.Revision, livetv.SourceEdit{NewChannels: &mode, FollowedGroups: &followed})
	if err != nil || updated.TurnedOn != 2 {
		t.Fatalf("follow: turned on %d, %v; want 2", updated.TurnedOn, err)
	}
	after, _ := store.ListSourceChannels(ctx, src.ID)
	for i := range after {
		bumped := after[i].Revision > before[i].Revision
		if bumped != (after[i].SourceGroup == "Sports") {
			t.Errorf("%s: revision %d, was %d", after[i].Name, after[i].Revision, before[i].Revision)
		}
	}
}

// TestTheFakeRemovesUnlistedChannelsAsTheStoreDoes pins the fake's removal
// window (livetv.Source.RemoveUnlistedAfterDays), as sourcestore keeps it:
// a channel the source stops listing counts down only while the source is
// on and refreshing successfully, and a refresh that follows a successful
// one while it is on deletes it once its days are up; the first refresh
// after turning the source on deletes nothing.
func TestTheFakeRemovesUnlistedChannelsAsTheStoreDoes(t *testing.T) {
	ctx := context.Background()
	store := NewSourceStore()
	clock := time.Date(2026, 3, 1, 0, 0, 0, 0, time.UTC)
	store.Now = func() time.Time { return clock }
	name, one, on, off, never := "Antenna", 1, true, false, time.Duration(0)
	source, err := store.CreateSource(ctx, tv.SourceKindPlaylist, livetv.SourceEdit{Name: &name, Enabled: &on, RemoveUnlistedAfterDays: &one,
		RefreshInterval: &never, Config: &livetv.SourceConfig{Playlist: &livetv.PlaylistConfig{Location: livetv.Location{File: "channels.txt"}}}})
	if err != nil {
		t.Fatal(err)
	}
	apply := func(numbers ...string) livetv.RefreshResult {
		t.Helper()
		var l livetv.Lineup
		for _, n := range numbers {
			l.Channels = append(l.Channels, livetv.LineupChannel{Key: "num:" + n, KeyMethod: livetv.KeyNumber, Name: "Channel " + n, Number: n,
				Locator: livetv.NewSecret("http://stream.example.test/" + n + ".ts")})
		}
		result, err := store.ApplyLineup(ctx, source.ID, source.ConfigGeneration, l)
		if err != nil {
			t.Fatal(err)
		}
		return result
	}
	channel := func(number string) *livetv.SourceChannel {
		channels, _ := store.ListSourceChannels(ctx, source.ID)
		for i := range channels {
			if channels[i].SourceNumber == number {
				return &channels[i]
			}
		}
		return nil
	}
	edit := func(e livetv.SourceEdit) {
		t.Helper()
		current, _ := store.GetSource(ctx, source.ID)
		if source, err = store.UpdateSource(ctx, source.ID, current.Revision, e); err != nil {
			t.Fatal(err)
		}
	}
	apply("1", "2")
	apply("1")
	if c := channel("2"); c == nil || c.RemovalIn == nil || *c.RemovalIn != 24*time.Hour {
		t.Fatalf("left: %+v; want a day left", c)
	}
	edit(livetv.SourceEdit{Enabled: &off})
	clock = clock.Add(30 * 24 * time.Hour)
	edit(livetv.SourceEdit{Enabled: &on})
	if got := apply("1"); got.Removed != 0 || channel("2") == nil {
		t.Fatalf("the first refresh after thirty days off: removed %d; want nothing", got.Removed)
	}
	clock = clock.Add(24 * time.Hour)
	if got := apply("1"); got.Removed != 1 || channel("2") != nil {
		t.Fatalf("a day counted: removed %d; want the channel removed", got.Removed)
	}
}

// TestTheFakeCountsRemovalAsTheStoreDoes pins the fake to the database
// store's count: a gap counts a day at most, an edit of the interval stops
// the clock, a channel goes only once two counting refreshes missed it,
// and RemovalDueAt counts what a lower window makes due.
func TestTheFakeCountsRemovalAsTheStoreDoes(t *testing.T) {
	ctx := context.Background()
	store := NewSourceStore()
	clock := time.Date(2026, 3, 1, 0, 0, 0, 0, time.UTC)
	store.Now = func() time.Time { return clock }
	name, two, on, week := "Antenna", 2, true, 7*24*time.Hour
	source, err := store.CreateSource(ctx, tv.SourceKindPlaylist, livetv.SourceEdit{Name: &name, Enabled: &on, RemoveUnlistedAfterDays: &two,
		RefreshInterval: &week, Config: &livetv.SourceConfig{Playlist: &livetv.PlaylistConfig{Location: livetv.Location{File: "channels.txt"}}}})
	if err != nil {
		t.Fatal(err)
	}
	apply := func(numbers ...string) livetv.RefreshResult {
		t.Helper()
		var l livetv.Lineup
		for _, n := range numbers {
			l.Channels = append(l.Channels, livetv.LineupChannel{Key: "num:" + n, KeyMethod: livetv.KeyNumber, Name: "Channel " + n, Number: n,
				Locator: livetv.NewSecret("http://stream.example.test/" + n + ".ts")})
		}
		result, err := store.ApplyLineup(ctx, source.ID, source.ConfigGeneration, l)
		if err != nil {
			t.Fatal(err)
		}
		return result
	}
	apply("1", "2", "3")
	apply("1", "3")
	clock = clock.Add(8 * 24 * time.Hour)
	if got := apply("1", "3"); got.Removed != 0 {
		t.Fatalf("eight days down on a weekly source: removed %d; want a day counted", got.Removed)
	}
	if due, err := store.RemovalDueAt(ctx, source.ID, 1); err != nil || due != 1 {
		t.Fatalf("a window of a day: %d due (%v), want 1", due, err)
	}
	if _, err := store.RemovalDueAt(ctx, source.ID, 366); err == nil {
		t.Fatal("a window of 366 days: no error")
	}
	daily := 24 * time.Hour
	current, _ := store.GetSource(ctx, source.ID)
	if source, err = store.UpdateSource(ctx, source.ID, current.Revision, livetv.SourceEdit{RefreshInterval: &daily}); err != nil {
		t.Fatal(err)
	}
	clock = clock.Add(24 * time.Hour)
	// Stopped by the edit: the day before the next refresh is not counted.
	apply("1")
	clock = clock.Add(24 * time.Hour)
	if got := apply("1"); got.Removed != 1 {
		t.Fatalf("two days counted, missed twice: removed %d, want 2 gone and 3 kept", got.Removed)
	}
	// Failing one refresh in two, it counts nothing, and says so.
	stalled := func() bool {
		current, err := store.GetSource(ctx, source.ID)
		if err != nil {
			t.Fatal(err)
		}
		return current.RemovalStalled
	}
	for i := range livetv.RemovalStalledAfter {
		if stalled() {
			t.Fatalf("stalled after %d failed refreshes", i)
		}
		if err := store.RecordFailure(ctx, source.ID, "unreachable"); err != nil {
			t.Fatal(err)
		}
		clock = clock.Add(time.Hour)
		apply("1")
	}
	if !stalled() {
		t.Fatalf("not stalled after %d failed refreshes", livetv.RemovalStalledAfter)
	}
	clock = clock.Add(time.Hour)
	if apply("1"); stalled() {
		t.Fatal("stalled after a refresh that moved the clock")
	}
}

// TestTheFakeRefusesAPickIntoAGuideSourceThatIsOff pins the fake guide store
// to the database store's refusal of a hand-picked guide channel on a guide
// source that is off, or that does not exist.
func TestTheFakeRefusesAPickIntoAGuideSourceThatIsOff(t *testing.T) {
	ctx := context.Background()
	store := NewGuideStore()
	store.Channels = []livetv.MappableChannel{{ID: "c1", Name: "Alpha"}}
	name, on, off := "Guide", true, false
	source, err := store.CreateGuideSource(ctx, livetv.GuideSourceEdit{Name: &name, Enabled: &off})
	if err != nil {
		t.Fatal(err)
	}
	pick := livetv.GuideMapping{GuideSourceID: source.ID, ChannelKey: "alpha.test", Match: livetv.GuideMatchOverride}
	var field *livetv.FieldError
	if _, err := store.SetOverride(ctx, "c1", 1, pick); !errors.As(err, &field) {
		t.Errorf("a pick on a guide source that is off: %v, want a field error", err)
	}
	if _, err := store.SetOverride(ctx, "c1", 1, livetv.GuideMapping{GuideSourceID: "gone", ChannelKey: "alpha.test",
		Match: livetv.GuideMatchOverride}); !errors.As(err, &field) {
		t.Errorf("a pick on no guide source: %v, want a field error", err)
	}
	if _, err := store.UpdateGuideSource(ctx, source.ID, source.Revision, livetv.GuideSourceEdit{Enabled: &on}); err != nil {
		t.Fatal(err)
	}
	if _, err := store.SetOverride(ctx, "c1", 1, pick); err != nil {
		t.Errorf("a pick on a guide source that is on: %v", err)
	}
}
