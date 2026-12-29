package handlers

import (
	"context"
	"fmt"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/Silo-Server/silo-server/internal/access"
	"github.com/Silo-Server/silo-server/internal/cache"
	"github.com/Silo-Server/silo-server/internal/database/dbtest"
	evt "github.com/Silo-Server/silo-server/internal/events"
	"github.com/Silo-Server/silo-server/internal/models"
	"github.com/Silo-Server/silo-server/internal/tv"
)

// relayBus is an event bus between the hubs of two API servers in one
// process: what one publishes, every subscriber is handed, in order.
type relayBus struct{ handlers []cache.EventHandler }

func (b *relayBus) Publish(_ context.Context, _ string, event cache.Event) error {
	for _, handler := range b.handlers {
		handler(event)
	}
	return nil
}

func (b *relayBus) Subscribe(_ context.Context, _ string, handler cache.EventHandler) error {
	b.handlers = append(b.handlers, handler)
	return nil
}

func (*relayBus) Close() error { return nil }

// tvEventSockets is two API servers sharing an event bus and a database.
// The admin, viewer and profile services publish on one server's hub; the
// real events socket endpoint, over the real projection, is on the other's,
// so every event a connection gets crossed the bus and was decided on the
// server that holds the connection.
type tvEventSockets struct {
	*tvSocketServer
	f         *tvAdminFixture
	publisher *evt.Hub
	events    *tv.Events
	lineups   *swappedTVLineups
	projector *tv.Projector
	viewer    *TVViewerHandler
	settings  *TVSettingsHandler
}

// swappedTVLineups reads through the source it holds, which a test may
// replace.
type swappedTVLineups struct {
	mu     sync.Mutex
	source TVLineupSource
}

func (s *swappedTVLineups) LineupMark(ctx context.Context, scope access.Scope) (tv.LineupMark, error) {
	s.mu.Lock()
	source := s.source
	s.mu.Unlock()
	return source.LineupMark(ctx, scope)
}

// tvTestTiming keeps a test's waits short: cues fold for a few milliseconds
// and a dropped cue is recovered from soon after. The periodic check is off
// the table, so nothing a test does not publish produces a frame.
var tvTestTiming = tvSocketTiming{
	coalesce: [2]time.Duration{5 * time.Millisecond, 15 * time.Millisecond},
	lagged:   [2]time.Duration{20 * time.Millisecond, 40 * time.Millisecond},
	periodic: [2]time.Duration{time.Hour, 2 * time.Hour},
	retry:    [2]time.Duration{10 * time.Millisecond, 20 * time.Millisecond},
	retryMax: time.Second,
}

func newTVEventSockets(t *testing.T) *tvEventSockets {
	t.Helper()
	// Its frames carry lineup revisions, of every channel of the database:
	// in a database of its own, no other test's channel moves them between
	// the change and the frame.
	f := newTVAdminFixtureAt(t, dbtest.Own(t))
	bus := &relayBus{}
	s := &tvEventSockets{f: f, publisher: evt.NewHub("publishing-server", bus), projector: tv.NewProjector(f.repo)}
	socketHub := evt.NewHub("socket-server", bus)
	for _, hub := range []*evt.Hub{s.publisher, socketHub} {
		if err := hub.Start(t.Context()); err != nil {
			t.Fatalf("start hub: %v", err)
		}
	}
	store := &fakeServerSettingsStore{values: map[string]string{tv.SettingEnabled: "true"}}
	s.events = tv.NewEvents(s.publisher, tv.NewSettingsReader(store))
	f.h.SetEvents(s.events)
	s.viewer = NewTVViewerHandler(s.projector, nil)
	s.viewer.SetEvents(s.events)
	s.settings = NewTVSettingsHandler(store)
	s.settings.SetEvents(s.events)
	s.lineups = &swappedTVLineups{source: s.projector}
	s.tvSocketServer = newTVSocketServer(t, socketHub, s.lineups, tvTestTiming)
	return s
}

// open connects a device of scope's profile and returns it once it holds
// its tv snapshot, the profile's lineup revision.
func (s *tvEventSockets) open(name, role string, scope access.Scope) *tvEventSocket {
	s.t.Helper()
	c := s.dial(name, role, scope)
	if want := fmt.Sprintf(`{"lineup_revision":%q}`, s.revision(scope)); c.snapshot != want {
		s.t.Fatalf("%s: tv snapshot %s; want the profile's lineup revision %s", name, c.snapshot, want)
	}
	return c
}

func (s *tvEventSockets) revision(scope access.Scope) string {
	s.t.Helper()
	_, revision, err := s.projector.VisibleChannels(s.t.Context(), scope, tv.ChannelQuery{})
	if err != nil {
		s.t.Fatalf("lineup revision: %v", err)
	}
	return revision
}

// after runs change and returns, for each connection, the tv events it was
// sent because of it, by name (see tvSocketServer.settled). Every tv frame
// must carry the receiving profile's current lineup revision and nothing
// that names a channel or collection.
func (s *tvEventSockets) after(change func(), secrets []string, conns ...*tvEventSocket) map[string][]string {
	s.t.Helper()
	change()
	got := map[string][]string{}
	s.settled(s.publisher, func(c *tvEventSocket, frame evt.EventsEventMessage, raw string) {
		if want := fmt.Sprintf(`{"lineup_revision":%q}`, s.revision(c.scope)); string(frame.Data) != want {
			s.t.Errorf("%s: %s carries %s; want exactly %s", c.name, frame.Event, frame.Data, want)
		}
		for _, secret := range secrets {
			if strings.Contains(raw, secret) {
				s.t.Errorf("%s: frame %s names %s", c.name, raw, secret)
			}
		}
		got[c.name] = append(got[c.name], frame.Event)
	}, conns...)
	return got
}

// TestTVEventsReachOnlyTheProfilesThatSeeTheChangeDB pins the tv channel end
// to end: real sockets, the real hub, the real projection and database, and
// the admin and viewer services as publishers on another server than the one
// that holds the sockets.
//
// A child profile is granted one collection and so sees one channel. Every
// administrator change to the other channel, and to a collection the child
// is not granted, sends the child's connection nothing at all, while the
// adult profiles, which see everything, are told. A change to the channel
// the child sees reaches it too. A profile's own favorite reaches that
// profile's devices and no other profile, sibling or stranger, and a write
// that changes nothing sends nothing. A grant reaches the profile it is for.
// Turning TV channels off reaches everyone. No frame names a channel or a
// collection: each carries the receiving profile's own lineup revision.
func TestTVEventsReachOnlyTheProfilesThatSeeTheChangeDB(t *testing.T) {
	s := newTVEventSockets(t)
	f, ctx := s.f, t.Context()
	folder, _ := f.library("main", "Drama", 60, 45)
	seen, unseen := f.channel("seen"), f.channel("unseen")
	kids := f.collection("kids", seen.ID)
	rest := f.collection("rest", unseen.ID)
	household, elsewhere := f.account(), f.account()
	parent, kid, stranger := f.profile(household, "parent", false), f.profile(household, "kid", true), f.profile(elsewhere, "stranger", false)
	f.grant(kid, household, kids.ID)
	secrets := []string{seen.ID, unseen.ID, kids.ID, rest.ID, f.prefix}

	phone, tvSet := s.open("parent-phone", models.RoleUser, parent), s.open("parent-tv", models.RoleAdmin, parent)
	tablet, other := s.open("kid-tablet", models.RoleUser, kid), s.open("stranger", models.RoleUser, stranger)
	all := []*tvEventSocket{phone, tvSet, tablet, other}
	adults := map[string][]string{"parent-phone": {tv.EventGuideChanged}, "parent-tv": {tv.EventGuideChanged}, "stranger": {tv.EventGuideChanged}}
	everyone := map[string][]string{"parent-phone": {tv.EventGuideChanged}, "parent-tv": {tv.EventGuideChanged}, "stranger": {tv.EventGuideChanged}, "kid-tablet": {tv.EventGuideChanged}}

	rename := func(channel tv.AdminChannel, name string) func() {
		return func() {
			current, err := f.h.GetAdminTVChannel(ctx, channel.ID)
			if err != nil {
				t.Fatal(err)
			}
			edit := current.Channel
			edit.Name = f.prefix + name
			if _, err := f.h.UpdateAdminTVChannels(ctx, []tv.Channel{edit}); err != nil {
				t.Fatalf("rename: %v", err)
			}
		}
	}
	rule := func(channel tv.AdminChannel) func() {
		return func() { f.rule(channel.ID, tv.Selector{LibraryIDs: []int{folder}}) }
	}
	favorite := func(scope access.Scope, on bool) func() {
		return func() {
			if err := s.viewer.TVSetFavorite(ctx, scope, seen.ID, on); err != nil {
				t.Fatalf("favorite: %v", err)
			}
		}
	}
	collections := func(names ...string) map[string][]string {
		want := map[string][]string{}
		for _, name := range names {
			want[name] = []string{tv.EventCollectionsChanged}
		}
		return want
	}
	for _, step := range []struct {
		name   string
		change func()
		want   map[string][]string
	}{
		{"an edit to the channel the child does not see", rename(unseen, "unseen-renamed"), adults},
		{"a schedule for the channel the child does not see", rule(unseen), adults},
		{"an edit to the channel the child sees", rename(seen, "seen-renamed"), everyone},
		{"a schedule for the channel the child sees", rule(seen), everyone},
		{"an edit to a collection the child is not granted", func() {
			current, err := f.h.GetAdminTVCollection(ctx, rest.ID)
			if err != nil {
				t.Fatal(err)
			}
			edit := current.Collection
			edit.Name = f.prefix + "rest-renamed"
			if _, err := f.h.UpdateAdminTVCollection(ctx, edit); err != nil {
				t.Fatalf("rename collection: %v", err)
			}
		}, collections("parent-phone", "parent-tv", "stranger")},
		{"the parent's favorite", favorite(parent, true), collections("parent-phone", "parent-tv")},
		{"the same favorite again", favorite(parent, true), collections()},
		{"the child's favorite", favorite(kid, true), collections("kid-tablet")},
		{"the stranger's favorite", favorite(stranger, true), collections("stranger")},
		{"a grant of the other collection to the child", func() {
			if _, err := f.h.ReplaceAdminTVCollectionProfiles(ctx, rest.ID, []tv.ProfileRef{{UserID: kid.UserID, ProfileID: kid.ProfileID}}, household); err != nil {
				t.Fatalf("grant: %v", err)
			}
		}, collections("kid-tablet")},
		{"TV channels turned off", func() {
			if _, err := s.settings.UpdateAdminTVSettings(ctx, tv.SettingsPatch{Enabled: new(false)}, nil); err != nil {
				t.Fatalf("turn off: %v", err)
			}
		}, everyone},
		{"an edit while TV channels are off", rename(seen, "seen-while-off"), map[string][]string{}},
	} {
		got := s.after(step.change, secrets, all...)
		if fmt.Sprint(got) != fmt.Sprint(step.want) {
			t.Errorf("%s: sent %v; want %v", step.name, got, step.want)
		}
	}
}
