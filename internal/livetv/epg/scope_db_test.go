package epg

import (
	"context"
	"errors"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/Silo-Server/silo-server/internal/livetv"
)

// scopeFixture is two live sources that share guide ids, and guides that all
// list them.
type scopeFixture struct {
	*guideFixture
	hour   time.Time
	first  string
	second string
}

func newScopeFixture(t *testing.T) *scopeFixture {
	t.Helper()
	f := &scopeFixture{guideFixture: newGuideFixture(t)}
	f.hour, f.first, f.second = f.now.Truncate(time.Hour), f.sourceID, f.liveSource("second")
	f.writeDoc("guide.xml", guideDoc(f.hour, "+0000", map[string][]string{"one.example": {"One"}, "two.example": {"Two"}}))
	return f
}

func (f *scopeFixture) liveSource(name string) string {
	f.t.Helper()
	id := f.prefix + name
	f.exec(`INSERT INTO tv_sources (id, kind, name) VALUES ($1, 'playlist', $1)`, id)
	f.t.Cleanup(func() { _, _ = f.pool.Exec(context.Background(), `DELETE FROM tv_sources WHERE id = $1`, id) })
	return id
}

// in adds a channel to a live source, on and listed.
func (f *scopeFixture) in(source, name, guideID string) string {
	f.t.Helper()
	id := source + "-" + strings.ToLower(name)
	f.exec(`INSERT INTO tv_channels (id, source_id, source_channel_id, name, guide_id, source_name, enabled) VALUES ($1, $2, $1, $3, $4, $3, true)`,
		id, source, name, guideID)
	return id
}

// guide adds a guide source that is on, limited to live sources if any is given.
func (f *scopeFixture) guide(name string, limitedTo ...string) livetv.GuideSource {
	f.t.Helper()
	full, on := f.prefix+name, true
	source, err := f.store.CreateGuideSource(context.Background(), livetv.GuideSourceEdit{Name: &full, Enabled: &on,
		Config: &livetv.GuideSourceConfig{Location: livetv.Location{File: "guide.xml"}},
		Scope:  &livetv.GuideScope{Limited: len(limitedTo) > 0, SourceIDs: limitedTo}})
	if err != nil {
		f.t.Fatalf("create guide source: %v", err)
	}
	return source
}

func (f *scopeFixture) refresh(guide livetv.GuideSource) {
	f.t.Helper()
	if _, err := f.refresher().Refresh(context.Background(), guide.ID, false); err != nil {
		f.t.Fatalf("refresh %s: %v", guide.Name, err)
	}
}

func (f *scopeFixture) rescope(guide livetv.GuideSource, limitedTo ...string) ScopeChange {
	f.t.Helper()
	ctx := context.Background()
	current, err := f.store.GetGuideSource(ctx, guide.ID)
	if err != nil {
		f.t.Fatal(err)
	}
	_, change, err := f.store.UpdateGuideSourceScope(ctx, guide.ID, current.Revision,
		livetv.GuideSourceEdit{Scope: &livetv.GuideScope{Limited: len(limitedTo) > 0, SourceIDs: limitedTo}})
	if err != nil {
		f.t.Fatalf("change the scope of %s: %v", guide.Name, err)
	}
	return change
}

// requireGuide checks which guide has a channel, and that what the channel
// shows from now on is that guide's alone.
func (f *scopeFixture) requireGuide(channel string, want livetv.GuideSource) {
	f.t.Helper()
	if got := mapped(f.guideFixture, channel); got.GuideSourceID != want.ID {
		f.t.Errorf("%s is mapped to %q (%s), want %q", channel, got.GuideSourceID, got.Match, want.Name)
	}
	ahead := `SELECT count(*) FROM tv_epg_programs WHERE channel_id = $1 AND start_at > $2 AND epg_source_id `
	if want.ID != "" && f.count(ahead+`= $3`, channel, f.now, want.ID) == 0 {
		f.t.Errorf("%s has no programs of %s", channel, want.Name)
	}
	if n := f.count(ahead+`IS DISTINCT FROM $3`, channel, f.now, want.ID); n != 0 {
		f.t.Errorf("%s has %d programs of another guide than %q", channel, n, want.Name)
	}
}

// Two playlists that use the same guide ids each get their own guide,
// whichever guide is read first, one for every live source included.
func TestEachLiveSourceGetsItsOwnGuideDB(t *testing.T) {
	for _, order := range [][3]int{{0, 1, 2}, {2, 1, 0}, {1, 2, 0}} {
		f := newScopeFixture(t)
		a, b := f.in(f.first, "One", "one.example"), f.in(f.second, "One", "one.example")
		guides := []livetv.GuideSource{f.guide("wide"), f.guide("a", f.first), f.guide("b", f.second)}
		for _, i := range order {
			f.refresh(guides[i])
		}
		f.requireGuide(a, guides[1])
		f.requireGuide(b, guides[2])
	}
}

func TestNarrowingAScopeReleasesItsChannelsDB(t *testing.T) {
	f := newScopeFixture(t)
	ctx := context.Background()
	kept, released, picked := f.in(f.first, "One", "one.example"), f.in(f.second, "One", "one.example"), f.in(f.second, "Two", "")
	guide := f.guide("guide")
	if _, err := f.store.SetChannelMapping(ctx, picked, 1, livetv.GuideMapping{GuideSourceID: guide.ID, ChannelKey: "two.example",
		Match: livetv.GuideMatchOverride, Placeholder: -1}, nil); err != nil {
		t.Fatal(err)
	}
	f.refresh(guide)
	for _, id := range []string{kept, released, picked} {
		f.requireGuide(id, guide)
		f.exec(`INSERT INTO tv_channel_guide_misses (channel_id, epg_source_id, misses, since) VALUES ($1, $2, 1, now())`, id, guide.ID)
	}
	revision := func() int { return f.count(`SELECT revision FROM tv_channels WHERE id = $1`, released) }
	before := revision()

	change := f.rescope(guide, f.first)
	if !change.Changed || !slices.Equal(change.Released, []string{released}) || !slices.Equal(change.Freed, []string{f.second}) {
		t.Errorf("the edit answered %+v", change)
	}
	f.requireGuide(kept, guide)
	f.requireGuide(released, livetv.GuideSource{})
	f.requireGuide(picked, guide)
	if got := revision(); got != before+1 {
		t.Errorf("the released channel's revision went from %d to %d", before, got)
	}
	if n := f.count(`SELECT count(*) FROM tv_epg_programs WHERE channel_id = $1 AND end_at > $2`, released, f.now); n != 0 {
		t.Errorf("the released channel still shows %d programs", n)
	}
	if n := f.count(`SELECT count(*) FROM tv_epg_programs WHERE channel_id = $1 AND end_at = $2`, released, f.now); n != 1 {
		t.Error("the program that was on air did not end with the edit")
	}
	if n := f.count(`SELECT count(*) FROM tv_channel_guide_misses WHERE channel_id = $1`, released); n != 0 {
		t.Error("the released channel's misses stayed")
	}
	if n := f.count(`SELECT count(*) FROM tv_channel_guide_misses WHERE epg_source_id = $1`, guide.ID); n != 2 {
		t.Errorf("%d channels the guide still has kept their misses, want 2", n)
	}
	// Read again, it does not take the channel back.
	f.refresh(guide)
	f.requireGuide(released, livetv.GuideSource{})
	f.requireGuide(picked, guide)

	// Back to every live source, nothing is let go, and it goes first for
	// none: those of its former scope may ask others.
	if change := f.rescope(guide); len(change.Released) != 0 || !slices.Equal(change.Freed, []string{f.first}) {
		t.Errorf("the edit back answered %+v", change)
	}
	f.refresh(guide)
	f.requireGuide(released, guide)
}

// An edit of the scope that lands between a refresh's match and its write
// is seen: nothing is mapped by the scope the match had read.
func TestAScopeEditedDuringARefreshCountsDB(t *testing.T) {
	f := newScopeFixture(t)
	ctx := context.Background()
	first, second := f.in(f.first, "One", "one.example"), f.in(f.second, "One", "one.example")
	guide := f.guide("guide", f.first)
	lineup, err := f.store.mappable(ctx, guide.ID)
	if err != nil {
		t.Fatal(err)
	}
	refresher := f.refresher()
	matches := 0
	refresher.matched = func() {
		if matches++; matches == 1 {
			f.rescope(guide, f.second)
		}
	}
	if _, err := refresher.Refresh(ctx, guide.ID, false); err != nil {
		t.Fatal(err)
	}
	f.requireGuide(first, livetv.GuideSource{})
	f.requireGuide(second, guide)
	if _, err := f.store.SetMatched(ctx, lineup, map[string]livetv.GuideMapping{
		first: {GuideSourceID: guide.ID, ChannelKey: "one.example", Match: livetv.GuideMatchID}}); !errors.Is(err, livetv.ErrStale) {
		t.Errorf("mappings of the old scope were answered %v, want stale", err)
	}
}

// A guide for every live source that maps the channels first, on another
// server and while the limited one is about to, does not keep them.
func TestALimitedGuideWinsARacedFirstMatchDB(t *testing.T) {
	f := newScopeFixture(t)
	channel := f.in(f.first, "One", "one.example")
	wide, own := f.guide("wide"), f.guide("own", f.first)
	refresher := f.refresher()
	raced := false
	refresher.matched = func() {
		if !raced {
			raced = true
			f.refresh(wide)
		}
	}
	if _, err := refresher.Refresh(context.Background(), own.ID, false); err != nil {
		t.Fatal(err)
	}
	f.requireGuide(channel, own)
}

// The guide limited to a channel's live source has it until three of its own
// refreshes over a day have missed it, however soon another guide that lists
// the channel is read; then the other gets it, also where the first still
// lists the channel, with programs that are over.
func TestALimitedGuideGivesAChannelUpAfterItsThirdMissDB(t *testing.T) {
	other := map[string]string{"two.example": "Two"}
	for name, missing := range map[string]func(now time.Time) string{
		"not listed": func(now time.Time) string { return hourlyDoc(now, 48, other) },
		"over": func(now time.Time) string {
			_, rest, _ := strings.Cut(hourlyDoc(now, 48, other), "<tv>\n")
			return strings.TrimSuffix(hourlyDoc(now.Add(-12*time.Hour), 2, map[string]string{"one.example": "One"}), "</tv>\n") + rest
		},
	} {
		t.Run(name, func(t *testing.T) {
			f := newScopeFixture(t)
			channel := f.in(f.first, "One", "one.example")
			wide, own := f.guide("wide"), f.guide("own", f.first)
			full := func(now time.Time) string {
				return hourlyDoc(now, 72, map[string]string{"one.example": "One", "two.example": "Two"})
			}
			read := func(guide livetv.GuideSource, doc func(time.Time) string) {
				t.Helper()
				f.writeDoc("guide.xml", doc(f.now.Truncate(time.Hour)))
				f.refresh(guide)
			}
			read(own, full)
			for _, hours := range []time.Duration{1, 12} {
				f.now = f.now.Add(hours * time.Hour)
				read(own, missing)
			}
			f.now = f.now.Add(13 * time.Hour)
			read(wide, full)
			f.requireGuide(channel, own)
			read(own, missing)
			read(wide, full)
			f.requireGuide(channel, wide)
			// Listed again, it goes back.
			read(own, full)
			f.requireGuide(channel, own)
		})
	}
}

func TestAHandMappingOutsideTheScopeIsRefusedDB(t *testing.T) {
	f := newScopeFixture(t)
	ctx := context.Background()
	channel := f.in(f.second, "One", "")
	guide := f.guide("guide", f.first)
	pick := func(key string) error {
		current, err := f.store.SourceChannel(ctx, channel)
		if err != nil {
			t.Fatal(err)
		}
		_, err = f.store.SetChannelMapping(ctx, channel, current.Revision,
			livetv.GuideMapping{GuideSourceID: guide.ID, ChannelKey: key, Match: livetv.GuideMatchOverride, Placeholder: -1}, nil)
		return err
	}
	if field, ok := errors.AsType[*livetv.FieldError](pick("one.example")); !ok || field.Field != "guide_source_id" {
		t.Errorf("a pick outside the scope was answered %v", field)
	}
	f.rescope(guide, f.second)
	if err := pick("one.example"); err != nil {
		t.Errorf("a pick inside the scope: %v", err)
	}
	f.rescope(guide, f.first)
	if err := pick("two.example"); err != nil {
		t.Errorf("a pick made before the scope left the channel out could not be corrected: %v", err)
	}
}

// A new live source asks the guides that serve it and no other, whether they
// were never read or listed one of its guide ids.
func TestOnlyTheGuidesOfALiveSourceAreAskedDB(t *testing.T) {
	f := newScopeFixture(t)
	ctx := context.Background()
	wide, own, other := f.guide("wide"), f.guide("own", f.second), f.guide("other", f.first)
	channels := []string{f.in(f.second, "One", "ONE.example")}
	requireAsked := func(when string) {
		t.Helper()
		for _, wholeSource := range []bool{true, false} {
			got, err := f.store.GuideSourcesFor(ctx, channels, wholeSource)
			if err != nil {
				t.Fatal(err)
			}
			if !slices.Contains(got, wide.ID) || !slices.Contains(got, own.ID) || slices.Contains(got, other.ID) {
				t.Errorf("%s (whole source %t) asked %v, want %s and %s and not %s", when, wholeSource, got, wide.ID, own.ID, other.ID)
			}
		}
	}
	requireAsked("guides never read")
	for _, guide := range []livetv.GuideSource{other, own, wide} {
		f.refresh(guide)
	}
	f.exec(`UPDATE tv_channels SET guide_source_id = NULL, guide_channel_key = '', guide_match = 'none' WHERE id = $1`, channels[0])
	requireAsked("guides that list its id")
}

func TestAScopeNamesLiveSourcesOnlyDB(t *testing.T) {
	f := newScopeFixture(t)
	guide := f.guide("guide")
	for _, id := range []string{"no-such-source", "scheduled"} {
		_, err := f.store.UpdateGuideSource(context.Background(), guide.ID, guide.Revision,
			livetv.GuideSourceEdit{Scope: &livetv.GuideScope{Limited: true, SourceIDs: []string{f.first, id}}})
		if field, ok := errors.AsType[*livetv.FieldError](err); !ok || field.Field != "source_ids" {
			t.Errorf("a scope that names %s was answered %v", id, err)
		}
	}
}
