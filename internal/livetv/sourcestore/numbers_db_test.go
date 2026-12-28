package sourcestore

import (
	"context"
	"errors"
	"maps"
	"testing"

	"github.com/Silo-Server/silo-server/internal/livetv"
	"github.com/Silo-Server/silo-server/internal/tv"
)

// unnumbered is a lineup of keys, in that order, whose entries carry no
// number, as a large list with no numbers does.
func unnumbered(keys ...string) livetv.Lineup {
	l := lineupOf(keys...)
	for i := range l.Channels {
		l.Channels[i].Number = ""
	}
	return l
}

// numbers reads the number of each channel of a source, by its key.
func numbers(t *testing.T, f *storeFixture, sourceID string) map[string]string {
	t.Helper()
	got := map[string]string{}
	for _, c := range readAll(t, f, sourceID, livetv.SourceChannelQuery{}) {
		got[c.SourceChannelID[len("id:"):]] = c.Number
	}
	return got
}

func (f *storeFixture) apply(src livetv.Source, lineup livetv.Lineup) {
	f.t.Helper()
	if _, err := f.store.ApplyLineup(context.Background(), src.ID, src.ConfigGeneration, lineup); err != nil {
		f.t.Fatal(err)
	}
}

func (f *storeFixture) edit(src livetv.Source, edit livetv.SourceEdit) livetv.Source {
	f.t.Helper()
	current, err := f.store.GetSource(context.Background(), src.ID)
	if err != nil {
		f.t.Fatal(err)
	}
	updated, err := f.store.UpdateSource(context.Background(), src.ID, current.Revision, edit)
	if err != nil {
		f.t.Fatal(err)
	}
	return updated
}

func expectNumbers(t *testing.T, step string, got, want map[string]string) {
	t.Helper()
	if !maps.Equal(got, want) {
		t.Errorf("%s: numbers %v, want %v", step, got, want)
	}
}

// TestListOrderNumbersStayWithTheirChannelsDB pins the list order mode
// through refreshes: channels are numbered in list order from the start;
// a refresh that reorders the list renumbers nothing; new channels get the
// next numbers after the highest given, in list order, passing over whole
// numbers set by hand, which stay; and a channel that goes absent keeps
// its number for when it returns.
func TestListOrderNumbersStayWithTheirChannelsDB(t *testing.T) {
	f := newStoreFixture(t)
	src := f.playlist("list-order")
	mode := livetv.NumberModeListOrder
	src = f.edit(src, livetv.SourceEdit{NumberMode: &mode})
	if src.NumberMode != livetv.NumberModeListOrder || src.NumberStart != 1 {
		t.Fatalf("source %s from %d, want list order from 1", src.NumberMode, src.NumberStart)
	}

	f.apply(src, unnumbered("a", "b", "c"))
	expectNumbers(t, "first refresh", numbers(t, f, src.ID), map[string]string{"a": "1", "b": "2", "c": "3"})

	f.apply(src, unnumbered("c", "a", "b"))
	expectNumbers(t, "a reordered list", numbers(t, f, src.ID), map[string]string{"a": "1", "b": "2", "c": "3"})

	f.apply(src, unnumbered("c", "e", "a", "d", "b"))
	expectNumbers(t, "two new channels", numbers(t, f, src.ID), map[string]string{"a": "1", "b": "2", "c": "3", "e": "4", "d": "5"})

	// Set by hand: one number in the way of the next, and one not a
	// whole number.
	if _, err := f.pool.Exec(context.Background(), `UPDATE tv_channels SET number = '6', number_overridden = true
		WHERE source_id = $1 AND source_channel_id = 'id:a'`, src.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := f.pool.Exec(context.Background(), `UPDATE tv_channels SET number = '7.1', number_overridden = true
		WHERE source_id = $1 AND source_channel_id = 'id:b'`, src.ID); err != nil {
		t.Fatal(err)
	}
	f.apply(src, unnumbered("c", "e", "a", "d", "f", "g"))
	expectNumbers(t, "past a number set by hand, b absent", numbers(t, f, src.ID),
		map[string]string{"a": "6", "b": "7.1", "c": "3", "e": "4", "d": "5", "f": "7", "g": "8"})

	f.apply(src, unnumbered("b", "c", "e", "a", "d", "f", "g"))
	expectNumbers(t, "b back", numbers(t, f, src.ID),
		map[string]string{"a": "6", "b": "7.1", "c": "3", "e": "4", "d": "5", "f": "7", "g": "8"})

	// A channel the source numbered, gone and back, and the whole list gone
	// and back: no number moves, and the next new channel follows them.
	f.apply(src, unnumbered("b", "e", "a", "d", "f", "g"))
	f.apply(src, livetv.Lineup{})
	f.apply(src, unnumbered("h", "b", "c", "e", "a", "d", "f", "g"))
	expectNumbers(t, "c gone, every channel gone, all back", numbers(t, f, src.ID),
		map[string]string{"a": "6", "b": "7.1", "c": "3", "e": "4", "d": "5", "f": "7", "g": "8", "h": "9"})
}

// TestListOrderNumbersFollowTheSourceSettingsDB pins the setting changes:
// turning the mode on numbers the channels in the order they were added;
// changing the start numbers them again from it; numbers set by hand stay
// and are passed over; turning the mode off hands the numbers back to the
// source at its next refresh; and turning it on again numbers afresh.
// Viewers are told of the channels that are on, once a change.
func TestListOrderNumbersFollowTheSourceSettingsDB(t *testing.T) {
	f := newStoreFixture(t)
	ctx := context.Background()
	src := f.playlist("list-order-settings")
	on := true
	src = f.edit(src, livetv.SourceEdit{Enabled: &on})
	f.apply(src, lineupOf("30", "10", "20"))
	expectNumbers(t, "source numbers", numbers(t, f, src.ID), map[string]string{"30": "30", "10": "10", "20": "20"})
	if _, err := f.pool.Exec(ctx, `UPDATE tv_channels SET number = '2', number_overridden = true
		WHERE source_id = $1 AND source_channel_id = 'id:10'`, src.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := f.pool.Exec(ctx, `UPDATE tv_channels SET enabled = true WHERE source_id = $1`, src.ID); err != nil {
		t.Fatal(err)
	}
	var told [][]string
	f.store.ChannelsChanged = func(_ context.Context, ids []string) { told = append(told, ids) }

	mode, start := livetv.NumberModeListOrder, 1
	src = f.edit(src, livetv.SourceEdit{NumberMode: &mode, NumberStart: &start})
	// Added 30, 10, 20: 30 gets 1, 10 keeps its 2, 20 passes over it.
	expectNumbers(t, "mode on", numbers(t, f, src.ID), map[string]string{"30": "1", "10": "2", "20": "3"})
	if len(told) != 1 || len(told[0]) != 2 {
		t.Errorf("told %v; want the two channels numbered again, in one cue", told)
	}

	told = nil
	start = 100
	src = f.edit(src, livetv.SourceEdit{NumberStart: &start})
	expectNumbers(t, "start 100", numbers(t, f, src.ID), map[string]string{"30": "100", "10": "2", "20": "101"})
	if len(told) != 1 || len(told[0]) != 2 {
		t.Errorf("told %v; want one cue", told)
	}

	told = nil
	name := f.prefix + "renamed" // the fixture's prefix, so that its cleanup deletes it
	f.edit(src, livetv.SourceEdit{Name: &name})
	if len(told) != 0 {
		t.Errorf("an edit that changes no number told %v", told)
	}

	source := livetv.NumberModeSource
	src = f.edit(src, livetv.SourceEdit{NumberMode: &source})
	expectNumbers(t, "mode off, before a refresh", numbers(t, f, src.ID), map[string]string{"30": "100", "10": "2", "20": "101"})
	f.apply(src, lineupOf("30", "10", "20"))
	expectNumbers(t, "mode off, refreshed", numbers(t, f, src.ID), map[string]string{"30": "30", "10": "2", "20": "20"})

	src = f.edit(src, livetv.SourceEdit{NumberMode: &mode})
	expectNumbers(t, "mode on again", numbers(t, f, src.ID), map[string]string{"30": "100", "10": "2", "20": "101"})
}

// TestListOrderSettingsAreBoundedDB pins the refusals of the start.
func TestListOrderSettingsAreBoundedDB(t *testing.T) {
	f := newStoreFixture(t)
	src := f.playlist("list-order-bounds")
	for _, start := range []int{livetv.MinNumberStart - 1, livetv.MaxNumberStart + 1} {
		current, err := f.store.GetSource(context.Background(), src.ID)
		if err != nil {
			t.Fatal(err)
		}
		var field *livetv.FieldError
		if _, err := f.store.UpdateSource(context.Background(), src.ID, current.Revision, livetv.SourceEdit{NumberStart: &start}); !errors.As(err, &field) {
			t.Errorf("start %d: %v, want a field error", start, err)
		}
	}
	mode := livetv.NumberMode("by_name")
	current, _ := f.store.GetSource(context.Background(), src.ID)
	var field *livetv.FieldError
	if _, err := f.store.UpdateSource(context.Background(), src.ID, current.Revision, livetv.SourceEdit{NumberMode: &mode}); !errors.As(err, &field) {
		t.Errorf("an unknown mode: %v, want a field error", err)
	}
}

// setByHand writes a channel's number as an administrator's edit does.
func setByHand(t *testing.T, f *storeFixture, sourceID, key, number string) {
	t.Helper()
	repo := tv.NewRepository(f.pool)
	var id string
	if err := f.pool.QueryRow(context.Background(), `SELECT id FROM tv_channels WHERE source_id = $1 AND source_channel_id = $2`,
		sourceID, "id:"+key).Scan(&id); err != nil {
		t.Fatal(err)
	}
	c, err := repo.GetChannel(context.Background(), id)
	if err != nil {
		t.Fatal(err)
	}
	c.Number = number
	if _, err := repo.UpdateChannel(context.Background(), c); err != nil {
		t.Fatal(err)
	}
}

// TestListOrderKeepsNumbersSetByHandOnANumberedSourceDB pins what a number
// set by hand is in list order on a source that carries its own numbers:
// any number an administrator writes, its source's number included, is set
// by hand and stays through a refresh and a new first number; the source's
// numbers never move where the next channel's number starts; and clearing
// a number set by hand gives the channel back to list order, numbered at
// the next refresh.
func TestListOrderKeepsNumbersSetByHandOnANumberedSourceDB(t *testing.T) {
	f := newStoreFixture(t)
	src := f.playlist("list-order-numbered")
	f.apply(src, lineupOf("500", "501", "502"))
	mode := livetv.NumberModeListOrder
	src = f.edit(src, livetv.SourceEdit{NumberMode: &mode})
	expectNumbers(t, "mode on", numbers(t, f, src.ID), map[string]string{"500": "1", "501": "2", "502": "3"})

	setByHand(t, f, src.ID, "500", "500") // the source's own number
	setByHand(t, f, src.ID, "501", "77")
	f.apply(src, lineupOf("500", "501", "502", "503"))
	expectNumbers(t, "a refresh with a new channel", numbers(t, f, src.ID), map[string]string{"500": "500", "501": "77", "502": "3", "503": "4"})

	start := 10
	src = f.edit(src, livetv.SourceEdit{NumberStart: &start})
	expectNumbers(t, "a new first number", numbers(t, f, src.ID), map[string]string{"500": "500", "501": "77", "502": "10", "503": "11"})

	setByHand(t, f, src.ID, "501", "")
	f.apply(src, lineupOf("500", "501", "502", "503"))
	expectNumbers(t, "cleared, then refreshed", numbers(t, f, src.ID), map[string]string{"500": "500", "501": "12", "502": "10", "503": "11"})
}

// TestARenumberOfASourceThatIsOffTellsNoViewerDB pins that numbering a
// source's channels again while the source is off tells no viewer: no
// lineup shows them.
func TestARenumberOfASourceThatIsOffTellsNoViewerDB(t *testing.T) {
	f := newStoreFixture(t)
	src := f.playlist("list-order-off")
	f.apply(src, lineupOf("20", "10"))
	if _, err := f.pool.Exec(context.Background(), `UPDATE tv_channels SET enabled = true WHERE source_id = $1`, src.ID); err != nil {
		t.Fatal(err)
	}
	var told int
	f.store.ChannelsChanged = func(context.Context, []string) { told++ }
	f.store.SourceChanged = func(context.Context, string) { told++ }
	mode := livetv.NumberModeListOrder
	f.edit(src, livetv.SourceEdit{NumberMode: &mode})
	if told != 0 {
		t.Errorf("told %d times of a renumber of a source that is off", told)
	}
}
