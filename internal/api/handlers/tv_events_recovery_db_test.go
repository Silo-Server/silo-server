package handlers

import (
	"context"
	"fmt"
	"sync"
	"testing"
	"time"

	"github.com/Silo-Server/silo-server/internal/access"
	evt "github.com/Silo-Server/silo-server/internal/events"
	"github.com/Silo-Server/silo-server/internal/models"
	"github.com/Silo-Server/silo-server/internal/tv"
	"github.com/Silo-Server/silo-server/internal/userstore"
	"github.com/Silo-Server/silo-server/internal/userstore/pgstore"
)

// heldTVLineups holds a connection's loop after one lineup read, as a slow
// socket write or a loaded database would. The first read closes entered
// and waits for release; later reads pass.
type heldTVLineups struct {
	inner            TVLineupSource
	once             sync.Once
	entered, release chan struct{}
}

func (h *heldTVLineups) LineupMark(ctx context.Context, scope access.Scope) (tv.LineupMark, error) {
	mark, err := h.inner.LineupMark(ctx, scope)
	h.once.Do(func() {
		close(h.entered)
		<-h.release
	})
	return mark, err
}

// renameTVChannel is an administrator's edit of a channel's name.
func (f *tvAdminFixture) renameTVChannel(id, name string) {
	f.t.Helper()
	current, err := f.h.GetAdminTVChannel(f.t.Context(), id)
	if err != nil {
		f.t.Fatal(err)
	}
	edit := current.Channel
	edit.Name = f.prefix + name
	if _, err := f.h.UpdateAdminTVChannels(f.t.Context(), []tv.Channel{edit}); err != nil {
		f.t.Fatalf("rename: %v", err)
	}
}

// TestADroppedCueIsToldOnTheConnectionsOwnTimerDB pins, end to end, one way
// an edit a profile cannot see could turn into a frame for it.
//
// A child's connection is held in a lineup read while a sibling profile's
// favorite writes fill its buffer in the hub, which then drops the cue for
// the child's own next write. The connection now holds a revision that is
// not the profile's. It must be told the current one with no further cue,
// because the hub reported the drop; and an administrator's rename of a
// channel the child cannot see must send it nothing, not the overdue event.
func TestADroppedCueIsToldOnTheConnectionsOwnTimerDB(t *testing.T) {
	s := newTVEventSockets(t)
	f, ctx := s.f, t.Context()
	seen, unseen := f.channel("seen"), f.channel("unseen")
	kids := f.collection("kids", seen.ID)
	rest := f.collection("rest", unseen.ID)
	household := f.account()
	parent, kid := f.profile(household, "parent", false), f.profile(household, "kid", true)
	f.grant(kid, household, kids.ID)
	tablet := s.open("kid-tablet", models.RoleUser, kid)
	current := tablet.snapshot

	held := &heldTVLineups{inner: s.projector, entered: make(chan struct{}), release: make(chan struct{})}
	s.lineups.mu.Lock()
	s.lineups.source = held
	s.lineups.mu.Unlock()
	favorite := func(scope access.Scope, on bool) {
		if err := s.viewer.TVSetFavorite(ctx, scope, seen.ID, on); err != nil {
			t.Fatal(err)
		}
	}
	favorite(kid, true) // read, and then the loop is held
	select {
	case <-held.entered:
	case <-time.After(10 * time.Second):
		t.Fatal("the connection never read its lineup")
	}
	for i := range 70 { // none of these is the child's to hear; they fill its buffer
		favorite(parent, i%2 == 0)
	}
	if s.hub.Dropped(evt.ChannelTV) == 0 {
		t.Fatal("the hub dropped nothing; the buffer did not fill")
	}
	favorite(kid, false) // its cue is dropped
	close(held.release)

	// The favorite is gone again, so the profile's revision is the one the
	// snapshot carried; the frame for the first write carried another.
	if now := fmt.Sprintf(`{"lineup_revision":%q}`, s.revision(kid)); now != current {
		t.Fatalf("the profile's revision is %s; want it back at the snapshot's %s", now, current)
	}
	if events := tablet.until(t, current); events[len(events)-1] != tv.EventGuideChanged {
		t.Errorf("the dropped change was told as %v; want it told last, as tv.guide_changed", events)
	}
	got := s.after(func() { f.renameTVChannel(unseen.ID, "unseen-renamed") }, []string{seen.ID, unseen.ID, kids.ID, rest.ID, f.prefix}, tablet)
	if len(got) != 0 {
		t.Errorf("an edit of a channel the child cannot see sent its connection %v", got)
	}
}

// TestAChildFlagChangeIsToldToItsProfileAndByNoUnseenEditDB reproduces the
// second way, end to end. Whether a profile is a child decides its whole
// lineup, and is read from the profile row on every projection.
//
// Set through the profile service, the flag is told to that profile's
// connections at once, as tv.guide_changed, and to no sibling's. And when
// the flag moves with no cue at all (a restore writes the row directly, or
// the cue is lost), an administrator's edit of a channel no profile sees
// must not be what announces it: that edit sends the profile nothing.
func TestAChildFlagChangeIsToldToItsProfileAndByNoUnseenEditDB(t *testing.T) {
	s := newTVEventSockets(t)
	f, ctx := s.f, t.Context()
	seen, off := f.channel("seen"), f.channel("off")
	all := f.collection("all", seen.ID)
	disabled, err := f.h.GetAdminTVChannel(ctx, off.ID)
	if err != nil {
		t.Fatal(err)
	}
	disabled.Enabled = false
	if _, err := f.h.UpdateAdminTVChannels(ctx, []tv.Channel{disabled.Channel}); err != nil {
		t.Fatal(err)
	}
	account := f.account()
	parent, teen := f.profile(account, "parent", false), f.profile(account, "teen", false)
	f.exec(`UPDATE user_profiles SET is_primary = true WHERE id = $1`, parent.ProfileID)
	profiles := NewProfileHandler(pgstore.NewPostgresProvider(f.pool))
	profiles.SetTVEvents(s.events)
	secrets := []string{seen.ID, off.ID, all.ID, f.prefix}
	parentTV, teenPhone := s.open("parent-tv", models.RoleUser, parent), s.open("teen-phone", models.RoleUser, teen)

	if got := s.after(func() { f.renameTVChannel(off.ID, "off-1") }, secrets, parentTV, teenPhone); len(got) != 0 {
		t.Fatalf("control: an edit of a channel that is off sent %v", got)
	}
	before := s.revision(teen)
	got := s.after(func() {
		if _, err := profiles.UpdateProfile(ctx, ProfileUpdateCommand{
			UserID: account, ProfileID: teen.ProfileID, ActiveProfileID: parent.ProfileID,
			VerifyProfile: func(*userstore.Profile) error { return nil },
			Request:       ProfileUpdateRequest{IsChild: new(true)},
		}); err != nil {
			t.Fatalf("make the profile a child: %v", err)
		}
	}, secrets, parentTV, teenPhone)
	if s.revision(teen) == before {
		t.Fatal("the child flag did not move the profile's lineup revision")
	}
	if want := map[string][]string{"teen-phone": {tv.EventGuideChanged}}; fmt.Sprint(got) != fmt.Sprint(want) {
		t.Errorf("making the profile a child sent %v; want %v", got, want)
	}

	// The flag moves back with no cue.
	f.exec(`UPDATE user_profiles SET is_child = false WHERE id = $1`, teen.ProfileID)
	if s.revision(teen) != before {
		t.Fatal("clearing the child flag did not restore the profile's lineup revision")
	}
	if got := s.after(func() { f.renameTVChannel(off.ID, "off-2") }, secrets, parentTV, teenPhone); len(got) != 0 {
		t.Errorf("an edit of a channel that is off sent %v; want nothing: it must not announce the profile's own change", got)
	}
}

// profileGuideHub checks the committed profile through a separate connection
// as soon as a guide subscriber could receive the change.
type profileGuideHub struct {
	t    *testing.T
	f    *profileSetDBFixture
	id   string
	sent int
}

func (h *profileGuideHub) PublishJSON(ctx context.Context, channel evt.EventChannel, event string, _ any, opts evt.PublishOptions) error {
	h.sent++
	if channel != evt.ChannelTV || event != tv.EventGuideChanged || opts.UserID != h.f.userID || opts.ProfileID != h.id {
		h.t.Errorf("unexpected guide notification %s %s for %d/%s", channel, event, opts.UserID, opts.ProfileID)
	}
	profile, err := h.f.store.GetProfile(ctx, h.id)
	if err != nil || profile == nil || !profile.IsChild {
		h.t.Errorf("child flag not committed when the guide was notified: %v", err)
	}
	return nil
}

func TestProfileSetChildChangeRefreshesTVGuideDB(t *testing.T) {
	f := newProfileSetDBFixture(t, 4)
	parent, teen := newSetItem("Parent"), newSetItem("Teen")
	f.mustApply(t, setDoc(t, 1, parent, teen))
	hub := &profileGuideHub{t: t, f: f, id: f.profileBySyncID(t, teen.syncID()).ID}
	store := &fakeServerSettingsStore{values: map[string]string{tv.SettingEnabled: "true"}}
	f.handler.SetTVEvents(tv.NewEvents(hub, tv.NewSettingsReader(store)))
	change := setDoc(t, 2, parent, teen.with("is_child", true))
	f.mustApply(t, change)
	f.mustApply(t, change)
	if hub.sent != 1 {
		t.Fatalf("child flag change and replay sent %d guide notifications, want one", hub.sent)
	}
}
