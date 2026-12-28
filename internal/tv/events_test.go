package tv

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"reflect"
	"slices"
	"testing"
	"time"

	evt "github.com/Silo-Server/silo-server/internal/events"
)

func markOf(revision string, channelIDs ...string) LineupMark {
	return LineupMark{Revision: revision, Allowed: len(channelIDs) > 0, HasChannel: func(id string) bool { return slices.Contains(channelIDs, id) },
		Collections: map[string]struct{}{}}
}

func (m LineupMark) offered(collectionIDs ...string) LineupMark {
	m.Collections = idSet(collectionIDs)
	return m
}

// TestFoldedCuesTellAProfileOnlyOfWhatItSees pins the decision a connection
// makes on the cues it folded, which is the whole of what keeps one
// profile's events from telling of another's lineup.
//
// A profile is told of a rescheduled channel it sees, of the one change every
// profile may know, and, when its lineup revision moved, of a channel or
// collection that was in its lineup before or is in it now, and of a cue
// addressed to it. It is told nothing for a cue about anything else, even
// when its revision has moved meanwhile: a revision that moved for a reason
// no folded cue names is reported as unexplained and is not announced on
// that cue.
func TestFoldedCuesTellAProfileOnlyOfWhatItSees(t *testing.T) {
	sees := markOf("r1", "seen", "also-seen").offered("shown")
	moved := markOf("r2", "seen", "also-seen").offered("shown")
	type cue struct {
		event     string
		cue       Cue
		addressed bool
	}
	guide := func(c Cue) cue { return cue{EventGuideChanged, c, false} }
	lists := func(c Cue) cue { return cue{EventCollectionsChanged, c, false} }
	for name, c := range map[string]struct {
		cues        []cue
		before, now LineupMark
		event       string
		unexplained bool
		// read is whether the lineup must be read again to decide.
		read bool
	}{
		"a schedule change on a channel the profile sees":   {[]cue{guide(Cue{ChannelIDs: []string{"unseen", "seen"}})}, sees, sees, EventGuideChanged, false, true},
		"a schedule change on a channel it does not see":    {[]cue{guide(Cue{ChannelIDs: []string{"unseen"}})}, sees, sees, "", false, false},
		"a schedule change on a channel it no longer sees":  {[]cue{guide(Cue{ChannelIDs: []string{"seen"}})}, sees, markOf("r1", "also-seen").offered("shown"), "", false, true},
		"an edit to a channel it sees":                      {[]cue{guide(Cue{Channels: []string{"seen"}})}, sees, moved, EventGuideChanged, false, true},
		"an edit to a channel it sees that changed nothing": {[]cue{guide(Cue{Channels: []string{"seen"}})}, sees, sees, "", false, true},
		"an edit that shows it a channel":                   {[]cue{guide(Cue{Channels: []string{"new"}})}, sees, markOf("r2", "seen", "also-seen", "new").offered("shown"), EventGuideChanged, false, true},
		"an edit that takes a channel from it":              {[]cue{guide(Cue{Channels: []string{"seen"}})}, sees, markOf("r2", "also-seen").offered("shown"), EventGuideChanged, false, true},
		"an edit to a channel it does not see":              {[]cue{guide(Cue{Channels: []string{"unseen"}})}, sees, sees, "", false, true},
		"an edit to an unseen channel, its revision moved":  {[]cue{guide(Cue{Channels: []string{"unseen"}})}, sees, moved, "", true, true},
		"an edit to a collection it is offered":             {[]cue{lists(Cue{Collections: []string{"shown"}})}, sees, moved, EventCollectionsChanged, false, true},
		"a collection it is offered from now on":            {[]cue{lists(Cue{Collections: []string{"granted"}})}, sees, moved.offered("shown", "granted"), EventCollectionsChanged, false, true},
		"a collection it is no longer offered":              {[]cue{lists(Cue{Collections: []string{"shown"}})}, sees, moved.offered(), EventCollectionsChanged, false, true},
		"a collection edit that takes its last channel":     {[]cue{lists(Cue{Collections: []string{"shown"}})}, sees, markOf("r2"), EventGuideChanged, false, true},
		"an unoffered collection, its last channel gone":    {[]cue{lists(Cue{Collections: []string{"other"}})}, sees, markOf("r2"), "", true, true},
		"an edit to a collection it is not offered":         {[]cue{lists(Cue{Collections: []string{"other"}})}, sees, sees, "", false, true},
		"an unoffered collection, its revision moved":       {[]cue{lists(Cue{Collections: []string{"other"}})}, sees, moved, "", true, true},
		"its own favorite":                                  {[]cue{{EventCollectionsChanged, Cue{}, true}}, sees, moved, EventCollectionsChanged, false, true},
		"its own write that changed nothing":                {[]cue{{EventCollectionsChanged, Cue{}, true}}, sees, sees, "", false, true},
		"its child flag":                                    {[]cue{{EventGuideChanged, Cue{}, true}}, sees, markOf("r2"), EventGuideChanged, false, true},
		"TV channels turned on or off":                      {[]cue{guide(Cue{Everyone: true})}, sees, sees, EventGuideChanged, false, true},
		"TV channels turned on, for a profile with nothing": {[]cue{guide(Cue{Everyone: true})}, markOf("r0"), markOf("r0"), EventGuideChanged, false, true},
		"an unseen edit folded with its own favorite":       {[]cue{guide(Cue{Channels: []string{"unseen"}}), {EventCollectionsChanged, Cue{}, true}}, sees, moved, EventCollectionsChanged, false, true},
		"a collection edit folded with a seen channel's":    {[]cue{lists(Cue{Collections: []string{"shown"}}), guide(Cue{Channels: []string{"seen"}})}, sees, moved, EventGuideChanged, false, true},
		"an unseen edit folded with a seen reschedule":      {[]cue{guide(Cue{Channels: []string{"unseen"}}), guide(Cue{ChannelIDs: []string{"seen"}})}, sees, sees, EventGuideChanged, false, true},
	} {
		var fold CueFold
		if !fold.Empty() {
			t.Fatalf("%s: a new fold is not empty", name)
		}
		for _, cue := range c.cues {
			fold.Add(cue.event, cue.cue, cue.addressed)
		}
		if fold.Empty() {
			t.Errorf("%s: the fold is empty after its cues", name)
		}
		if got := fold.NeedsRead(c.before); got != c.read {
			t.Errorf("%s: needs a read = %v, want %v", name, got, c.read)
		}
		event, send, unexplained := fold.Decide(c.before, c.now)
		if event != c.event || send != (c.event != "") || unexplained != c.unexplained {
			t.Errorf("%s: decided %q (send %v, unexplained %v); want %q, unexplained %v", name, event, send, unexplained, c.event, c.unexplained)
		}
	}
}

// TestAFoldIsTheUnionOfItsCuesAndFillsUp pins the two things folding must
// keep: every id any cue named is still decided on after two hundred cues
// folded into one, and a fold that names more than a connection holds says
// so, so the connection acts before folding further. The cue every profile
// may know can be taken out and answered on its own.
func TestAFoldIsTheUnionOfItsCuesAndFillsUp(t *testing.T) {
	var fold CueFold
	for i := range 200 {
		fold.Add(EventGuideChanged, Cue{Channels: []string{fmt.Sprintf("channel-%d", i)}}, false)
	}
	if fold.Full() {
		t.Fatal("200 single edits fill a fold")
	}
	before, now := markOf("r1", "channel-199"), markOf("r2", "channel-199")
	if event, send, _ := fold.Decide(before, now); !send || event != EventGuideChanged {
		t.Errorf("the last of 200 folded edits was decided as %q, send %v; want the profile told of the guide", event, send)
	}
	if _, send, unexplained := fold.Decide(markOf("r1", "other"), markOf("r2", "other")); send || !unexplained {
		t.Errorf("200 folded edits of channels the profile does not see: send %v, unexplained %v; want nothing sent", send, unexplained)
	}
	for i := 200; !fold.Full(); i++ {
		if i > 100000 {
			t.Fatal("a fold never fills")
		}
		fold.Add(EventGuideChanged, Cue{ChannelIDs: []string{fmt.Sprintf("channel-%d", i)}}, false)
	}
	fold.Add(EventGuideChanged, Cue{Everyone: true}, false)
	if !fold.TakeEveryone() || fold.TakeEveryone() {
		t.Error("the cue for everyone is not taken out exactly once")
	}
}

// recordedCue is one publish a fakeEventHub saw.
type recordedCue struct {
	Channel evt.EventChannel
	Event   string
	Cue     Cue
	Opts    evt.PublishOptions
}

type fakeEventHub struct {
	published []recordedCue
	err       error
}

func (h *fakeEventHub) PublishJSON(_ context.Context, channel evt.EventChannel, event string, data any, opts evt.PublishOptions) error {
	var cue Cue
	raw, _ := json.Marshal(data)
	_ = json.Unmarshal(raw, &cue)
	h.published = append(h.published, recordedCue{channel, event, cue, opts})
	return h.err
}

// TestEventsPublishOneCuePerChange pins what each change publishes: one cue
// on the tv channel, kept from plugins, named for the event a profile it
// reaches is sent, and naming what changed: the rescheduled channels, the
// channels or the collections an administrator wrote. A profile's own change
// is addressed to that profile and no other cue is addressed to anyone;
// nothing is published for no ids or for a profile that cannot be named. A
// failing hub and a nil publisher are no error to the caller.
func TestEventsPublishOneCuePerChange(t *testing.T) {
	hub := &fakeEventHub{}
	events := NewEvents(hub, NewSettingsReader(storedSettings{SettingEnabled: "true"}))
	ctx := context.Background()
	events.ScheduleChanged(ctx, []string{"a", "b"})
	events.ScheduleChanged(ctx, nil)
	events.ChannelsChanged(ctx, "c", "d")
	events.ChannelsChanged(ctx)
	events.CollectionsChanged(ctx, "k")
	events.CollectionsChanged(ctx)
	events.ProfileChanged(ctx, 7, "p")
	events.ProfileChanged(ctx, 0, "p")
	events.ProfileChanged(ctx, 7, "")
	events.ProfileAccessChanged(ctx, 7, "p")
	events.ProfileAccessChanged(ctx, 0, "p")
	events.ProfileAccessChanged(ctx, 7, "")
	events.AvailabilityChanged(ctx)

	shared, own := evt.PublishOptions{V2Only: true}, evt.PublishOptions{V2Only: true, UserID: 7, ProfileID: "p"}
	want := []recordedCue{
		{evt.ChannelTV, EventGuideChanged, Cue{ChannelIDs: []string{"a", "b"}}, shared},
		{evt.ChannelTV, EventGuideChanged, Cue{Channels: []string{"c", "d"}}, shared},
		{evt.ChannelTV, EventCollectionsChanged, Cue{Collections: []string{"k"}}, shared},
		{evt.ChannelTV, EventCollectionsChanged, Cue{}, own},
		{evt.ChannelTV, EventGuideChanged, Cue{}, own},
		{evt.ChannelTV, EventGuideChanged, Cue{Everyone: true}, shared},
	}
	if !reflect.DeepEqual(hub.published, want) {
		t.Errorf("published\n%+v\nwant\n%+v", hub.published, want)
	}

	hub.err = errors.New("bus down")
	events.ChannelsChanged(ctx, "c")
	var none *Events
	none.ScheduleChanged(ctx, []string{"a"})
	none.ProfileChanged(ctx, 7, "p")
	none.ProfileAccessChanged(ctx, 7, "p")
	none.AvailabilityChanged(ctx)
	if NewEvents(nil, NewSettingsReader(storedSettings{})) != nil || NewEvents(hub, nil) != nil {
		t.Error("a publisher without a hub or settings is not nil")
	}
}

// TestALargeChangeIsSeveralCuesThatEachNameTheirShare pins the bound on a
// cue. A change to more channels or collections than one cue names is
// published as several cues, every id in exactly one of them. It is never
// published as a cue that names nothing: a connection cannot tell from such
// a cue whether its profile may hear of the change.
func TestALargeChangeIsSeveralCuesThatEachNameTheirShare(t *testing.T) {
	ids := make([]string, 2*MaxCueIDs+44)
	for i := range ids {
		ids[i] = fmt.Sprintf("id-%d", i)
	}
	for name, c := range map[string]struct {
		publish func(*Events)
		ids     func(Cue) []string
	}{
		"rescheduled channels": {func(e *Events) { e.ScheduleChanged(context.Background(), ids) }, func(c Cue) []string { return c.ChannelIDs }},
		"edited channels":      {func(e *Events) { e.ChannelsChanged(context.Background(), ids...) }, func(c Cue) []string { return c.Channels }},
		"edited collections":   {func(e *Events) { e.CollectionsChanged(context.Background(), ids...) }, func(c Cue) []string { return c.Collections }},
	} {
		hub := &fakeEventHub{}
		c.publish(NewEvents(hub, NewSettingsReader(storedSettings{SettingEnabled: "true"})))
		var got []string
		for _, published := range hub.published {
			share := c.ids(published.Cue)
			if len(share) == 0 || len(share) > MaxCueIDs || len(published.Cue.ChannelIDs)+len(published.Cue.Channels)+len(published.Cue.Collections) != len(share) {
				t.Errorf("%s: a cue names %d ids of its kind (%+v); want 1 to %d and no other kind", name, len(share), published.Cue, MaxCueIDs)
			}
			got = append(got, share...)
		}
		if len(hub.published) != 3 || !reflect.DeepEqual(got, ids) {
			t.Errorf("%s: %d cues naming %d ids; want 3 cues naming each of %d once, in order", name, len(hub.published), len(got), len(ids))
		}
		// The 200 channels of the largest bulk edit fit one cue.
		hub.published = nil
		NewEvents(hub, NewSettingsReader(storedSettings{SettingEnabled: "true"})).ChannelsChanged(context.Background(), ids[:MaxBulkChannelEdits]...)
		if len(hub.published) != 1 {
			t.Errorf("%s: a bulk edit of %d channels is %d cues, want 1", name, MaxBulkChannelEdits, len(hub.published))
		}
	}
}

type failingSettings struct{}

func (failingSettings) GetAll(context.Context) (map[string]string, error) {
	return nil, errors.New("settings unreadable")
}

// TestEventsStaySilentWhileTVIsOff pins that nothing an administrator does
// to the lineup while TV channels are off, or while the switch cannot be
// read, is published to viewers: none can read the lineup then. What is
// published is to administrators only and names nothing: that the lineup
// changed, for a change of a channel or a collection, so the other servers'
// admin channel lists follow. The one cue viewers get either way is that
// the switch itself turned.
func TestEventsStaySilentWhileTVIsOff(t *testing.T) {
	for name, settings := range map[string]SettingsStore{
		"off":        storedSettings{},
		"unreadable": failingSettings{},
	} {
		hub := &fakeEventHub{}
		events := NewEvents(hub, NewSettingsReader(settings))
		ctx := context.Background()
		events.ScheduleChanged(ctx, []string{"a"})
		events.ChannelsChanged(ctx, "a")
		events.CollectionsChanged(ctx, "k")
		events.ProfileChanged(ctx, 7, "p")
		events.ProfileAccessChanged(ctx, 7, "p")
		// The channel's change and the collection's, and nothing of the
		// schedule or of one profile's own state.
		if len(hub.published) != 2 {
			t.Errorf("%s: published %+v; want the two changes of the lineup told to administrators", name, hub.published)
		}
		for _, sent := range hub.published {
			if sent.Channel != evt.ChannelTVAdmin || sent.Event != EventAdminLineupChanged || !sent.Opts.AdminOnly || !sent.Opts.V2Only ||
				len(sent.Cue.Channels)+len(sent.Cue.ChannelIDs)+len(sent.Cue.Collections) != 0 {
				t.Errorf("%s: published %+v; want only that the lineup changed, to administrators, naming nothing", name, sent)
			}
		}
		hub.published = nil
		events.AvailabilityChanged(ctx)
		if len(hub.published) != 1 || !hub.published[0].Cue.Everyone {
			t.Errorf("%s: turning the switch published %+v; want the one cue for everyone", name, hub.published)
		}
	}
}

// TestScheduleRefresherFoldsABurstIntoOnePass pins how a burst of scans is
// handled: however many scans finish while the refresher waits, it makes one
// pass, for each of their libraries once. A scan that finishes after that
// gets a pass of its own, and a library that cannot be one is ignored.
func TestScheduleRefresherFoldsABurstIntoOnePass(t *testing.T) {
	passes := make(chan []int, 8)
	refresher := newScheduleRefresher(func(_ context.Context, libraryIDs []int) { passes <- libraryIDs }, 50*time.Millisecond)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go refresher.Run(ctx)

	next := func() []int {
		t.Helper()
		select {
		case ids := <-passes:
			return ids
		case <-time.After(5 * time.Second):
			t.Fatal("no pass was made")
			return nil
		}
	}
	for i := range 500 {
		refresher.LibraryChanged(3 - i%3)
	}
	refresher.LibraryChanged(0)
	refresher.LibraryChanged(-4)
	if got := next(); !reflect.DeepEqual(got, []int{1, 2, 3}) {
		t.Fatalf("the burst's pass covered %v; want each library once", got)
	}
	// Had the burst been split, what was left of it would come before this.
	refresher.LibraryChanged(9)
	if got := next(); !reflect.DeepEqual(got, []int{9}) {
		t.Fatalf("the pass after the burst covered %v; want only the library changed since", got)
	}
	var none *ScheduleRefresher
	none.LibraryChanged(1)
}

// TestScanRefreshDoesNothingWhileTVIsOff pins the refresher's guard: while
// TV channels are off, or their switch cannot be read, a pass after a scan
// neither rebuilds a schedule nor publishes, and while they are on it
// rebuilds the scanned libraries' channels and publishes the ones a rebuild
// changed, a failed rebuild's included.
func TestScanRefreshDoesNothingWhileTVIsOff(t *testing.T) {
	for name, c := range map[string]struct {
		on       bool
		err      error
		rebuilds int
	}{
		"on":         {true, nil, 1},
		"off":        {false, nil, 0},
		"unreadable": {true, errors.New("settings unreadable"), 0},
	} {
		var rebuilt [][]int
		var published [][]string
		refreshWhileEnabled(
			func(context.Context) (bool, error) { return c.on, c.err },
			func(_ context.Context, libraryIDs []int) ([]string, error) {
				rebuilt = append(rebuilt, libraryIDs)
				return []string{"changed"}, errors.New("another channel failed")
			},
			func(_ context.Context, channelIDs []string) { published = append(published, channelIDs) },
		)(context.Background(), []int{4, 9})
		if len(rebuilt) != c.rebuilds || len(published) != c.rebuilds {
			t.Errorf("%s: %d rebuilds and %d publishes, want %d of each", name, len(rebuilt), len(published), c.rebuilds)
		}
		if c.rebuilds == 1 && (!reflect.DeepEqual(rebuilt[0], []int{4, 9}) || !reflect.DeepEqual(published[0], []string{"changed"})) {
			t.Errorf("%s: rebuilt %v and published %v; want the scanned libraries and the changed channel", name, rebuilt, published)
		}
	}
}

// TestLiveEventsAreAddressed pins the three live events: a session's end is
// published to its profile only, and never without one; a source's change
// and a capacity change are published for administrators on tv_admin. All
// three are kept from plugins and are published with TV channels turned
// off, since turning them off is one of their causes.
func TestLiveEventsAreAddressed(t *testing.T) {
	type sent struct {
		Channel evt.EventChannel
		Event   string
		Body    string
		Opts    evt.PublishOptions
	}
	var got []sent
	hub := publishFunc(func(channel evt.EventChannel, event string, data any, opts evt.PublishOptions) {
		raw, _ := json.Marshal(data)
		got = append(got, sent{channel, event, string(raw), opts})
	})
	events := NewEvents(hub, NewSettingsReader(storedSettings{SettingEnabled: "false"}))
	ctx := context.Background()
	events.SessionEnded(ctx, 7, "p", "s1", "signed_out")
	events.SessionEnded(ctx, 0, "p", "s2", "expired")
	events.SessionEnded(ctx, 7, "", "s3", "expired")
	events.SourceUpdated(ctx, UpdatedSource, "src", false)
	events.SourceUpdated(ctx, UpdatedGuideSource, "guide", true)
	events.SourceUpdated(ctx, UpdatedSource, "", false)
	events.CapacityChanged(ctx)
	var none *Events
	none.SessionEnded(ctx, 7, "p", "s1", "expired")
	none.SourceUpdated(ctx, UpdatedSource, "src", false)
	none.CapacityChanged(ctx)

	admins := evt.PublishOptions{V2Only: true, AdminOnly: true}
	want := []sent{
		{evt.ChannelTV, EventSessionEnded, `{"session_id":"s1","reason":"signed_out"}`, evt.PublishOptions{V2Only: true, UserID: 7, ProfileID: "p"}},
		{evt.ChannelTVAdmin, EventSourceUpdated, `{"kind":"source","id":"src"}`, admins},
		{evt.ChannelTVAdmin, EventSourceUpdated, `{"kind":"guide_source","id":"guide","deleted":true}`, admins},
		{evt.ChannelTVAdmin, EventCapacityChanged, `null`, admins},
	}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("published\n%+v\nwant\n%+v", got, want)
	}
}

type publishFunc func(evt.EventChannel, string, any, evt.PublishOptions)

func (f publishFunc) PublishJSON(_ context.Context, channel evt.EventChannel, event string, data any, opts evt.PublishOptions) error {
	f(channel, event, data, opts)
	return nil
}

func (m LineupMark) from(sourceIDs ...string) LineupMark {
	m.Sources = idSet(sourceIDs)
	return m
}

// TestSourceCuesTellAProfileOnlyOfSourcesItSees pins the one cue a change
// to hundreds of a source's channels is published as. A profile is told of
// it when its revision moved and it saw or sees a channel of the source; a
// profile that sees none of the source's channels, a child granted other
// collections, is told nothing, whatever moved. A cue of many schedules of
// a source is told to a profile that sees a channel of it.
func TestSourceCuesTellAProfileOnlyOfSourcesItSees(t *testing.T) {
	sees := markOf("r1", "seen").from("big")
	moved := markOf("r2", "seen").from("big")
	other := markOf("r1", "kids").from("scheduled")
	otherMoved := markOf("r2", "kids").from("scheduled")
	for name, c := range map[string]struct {
		cue         Cue
		before, now LineupMark
		event       string
		read        bool
	}{
		"channels of its source changed":            {Cue{Sources: []string{"big"}}, sees, moved, EventGuideChanged, true},
		"its source changed nothing it sees":        {Cue{Sources: []string{"big"}}, sees, sees, "", true},
		"a source turned on, now in its lineup":     {Cue{Sources: []string{"big"}}, markOf("r1").from(), moved, EventGuideChanged, true},
		"a source turned off, gone from its lineup": {Cue{Sources: []string{"big"}}, sees, markOf("r2").from(), EventGuideChanged, true},
		"a source it does not see":                  {Cue{Sources: []string{"big"}}, other, other, "", true},
		"a source it does not see, revision moved":  {Cue{Sources: []string{"big"}}, other, otherMoved, "", true},
		"schedules of its source":                   {Cue{ScheduleSources: []string{"big"}}, sees, sees, EventGuideChanged, true},
		"schedules of a source it does not see":     {Cue{ScheduleSources: []string{"big"}}, other, other, "", false},
	} {
		var fold CueFold
		fold.Add(EventGuideChanged, c.cue, false)
		if fold.Empty() {
			t.Errorf("%s: the fold is empty after its cue", name)
		}
		if got := fold.NeedsRead(c.before); got != c.read {
			t.Errorf("%s: needs a read = %v, want %v", name, got, c.read)
		}
		if event, send, _ := fold.Decide(c.before, c.now); event != c.event || send != (c.event != "") {
			t.Errorf("%s: decided %q (send %v); want %q", name, event, send, c.event)
		}
	}
}
