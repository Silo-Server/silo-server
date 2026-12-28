package hub

import (
	"context"
	"testing"
	"time"

	"github.com/Silo-Server/silo-server/internal/livetv"
)

// What a channel is known for after its viewings. A bad evening is forgotten in
// two days, a channel that is uneven time after time is known for a month, and
// one that plays evenly is not held to an old accident.
func TestWhatIsRememberedOfAChannel(t *testing.T) {
	const day = 24 * time.Hour
	type viewing struct {
		after time.Duration // since the one before
		gap   time.Duration
		sure  bool // measured for minutes
		falls int
	}
	uneven := func(after time.Duration) viewing { return viewing{after, 10 * time.Second, false, 3} }
	once := func(after time.Duration) viewing { return viewing{after, 10 * time.Second, false, 1} }
	for _, c := range []struct {
		name     string
		viewings []viewing
		gap      time.Duration
		kept     time.Duration // from the last viewing
	}{
		{"one long gap", []viewing{once(0)}, 10 * time.Second, time.Hour},
		{"one long gap in minutes of watching", []viewing{{0, 10 * time.Second, true, 1}}, 10 * time.Second, time.Hour},
		{"one long gap, and another soon after", []viewing{once(0), once(30 * time.Minute)}, 10 * time.Second, 2 * day},
		{"one long gap, and another the next day", []viewing{once(0), once(day)}, 10 * time.Second, time.Hour},
		{"uneven once", []viewing{uneven(0)}, 10 * time.Second, 2 * day},
		{"uneven twice", []viewing{uneven(0), uneven(day)}, 10 * time.Second, 4 * day},
		{"back on the channel within the hour", []viewing{uneven(0), uneven(10 * time.Minute), uneven(10 * time.Minute)}, 10 * time.Second, 2 * day},
		{"uneven every day", []viewing{uneven(0), uneven(day), uneven(day), uneven(day), uneven(day), uneven(day)}, 10 * time.Second, 30 * day},
		{"uneven again after it was forgotten", []viewing{uneven(0), uneven(3 * day)}, 10 * time.Second, 2 * day},
		{"a short look finds less", []viewing{{0, 20 * time.Second, false, 3}, uneven(2 * time.Hour)}, 15 * time.Second, 4 * day},
		{"minutes find less", []viewing{{0, 20 * time.Second, false, 3}, {2 * time.Hour, 10 * time.Second, true, 3}}, 10 * time.Second, 4 * day},
		{"an even short look", []viewing{{0, 14 * time.Second, false, 3}, {time.Hour, 2 * time.Second, false, 3}}, 7 * time.Second, 2*day - time.Hour},
		{"two even short looks", []viewing{{0, 14 * time.Second, false, 3}, {time.Hour, 2 * time.Second, false, 3}, {time.Hour, 2 * time.Second, false, 3}}, 0, 0},
		{"even for minutes", []viewing{{0, 20 * time.Second, false, 3}, {time.Hour, 2 * time.Second, true, 3}}, 0, 0},
	} {
		t.Run(c.name, func(t *testing.T) {
			now := time.Date(2026, 12, 23, 20, 0, 0, 0, time.UTC)
			h := &Hub{gaps: map[restKey]livetv.ChannelGap{}, cfg: Config{Now: func() time.Time { return now }}}
			key := restKey{"c1", livetv.OutputCommon}
			for _, v := range c.viewings {
				now = now.Add(v.after)
				h.gaps[key] = learned(h.freshGapLocked(key), livetv.RenditionStats{Gap: v.gap, GapSure: v.sure, GapFalls: v.falls}, now)
			}
			if got := h.freshGapLocked(key).Gap; got != c.gap {
				t.Errorf("known for a gap of %v, want %v", got, c.gap)
			}
			if c.kept == 0 {
				return
			}
			last := now
			now = last.Add(c.kept - time.Second)
			if h.freshGapLocked(key).Gap == 0 {
				t.Errorf("forgotten before %v", c.kept)
			}
			now = last.Add(c.kept + time.Second)
			if h.freshGapLocked(key).Gap != 0 {
				t.Errorf("still known after %v", c.kept)
			}
		})
	}
}

// sharedGaps is the store of two servers that take turns.
type sharedGaps struct{ gap livetv.ChannelGap }

func (s *sharedGaps) ChannelGaps(context.Context, string) ([]livetv.ChannelGap, error) {
	if s.gap.Gap == 0 {
		return nil, nil
	}
	return []livetv.ChannelGap{s.gap}, nil
}
func (*sharedGaps) KeepChannelGap(context.Context, string, livetv.ChannelGap) error { return nil }
func (*sharedGaps) FixedDelay(context.Context, string) (time.Duration, error)       { return 0, nil }

// A server that gets the channels back asks again how they arrive: another had
// them meanwhile.
func TestAServerThatComesBackReadsTheGapsAgain(t *testing.T) {
	store := &sharedGaps{}
	h := New(Config{Parts: &livetv.Parts{}, Owners: NewOwners(), Gaps: store})
	h.recallGaps(t.Context(), "c1")
	if err := h.Suspend(t.Context()); err != nil {
		t.Fatal(err)
	}
	now := time.Now()
	store.gap = livetv.ChannelGap{Output: livetv.OutputCommon, Gap: 10 * time.Second, At: now, Until: now.Add(time.Hour)}
	h.Resume()
	h.recallGaps(t.Context(), "c1")
	h.mu.Lock()
	defer h.mu.Unlock()
	if got := h.freshGapLocked(restKey{"c1", livetv.OutputCommon}).Gap; got != 10*time.Second {
		t.Errorf("knows a gap of %v", got)
	}
}

// unevenRendition is one whose segments came with such a gap, again and again.
type unevenRendition struct {
	measuredRendition
	gap time.Duration
}

func (r unevenRendition) Stats() livetv.RenditionStats {
	return livetv.RenditionStats{Gap: r.gap, GapFalls: 3}
}

// A conversion that is too slow for its channel writes its segments late. That
// is no gap of the source, and the channel's next start need not wait for it.
func TestTheGapOfATooSlowConversionIsNotTheChannels(t *testing.T) {
	for _, c := range []struct {
		ended error
		known time.Duration
	}{
		{nil, 9 * time.Second},
		{livetv.ErrPackagerFailed, 9 * time.Second},
		{livetv.ErrConversionTooSlow, 0},
	} {
		h := New(Config{Parts: &livetv.Parts{}, Owners: NewOwners()})
		h.rememberGap(&ingest{channelID: "c1"}, livetv.OutputCommon, unevenRendition{measuredRendition{&rendition{err: c.ended}}, 9 * time.Second})
		h.mu.Lock()
		got := h.freshGapLocked(restKey{"c1", livetv.OutputCommon}).Gap
		h.mu.Unlock()
		if got != c.known {
			t.Errorf("after %v a gap of %v is known, want %v", c.ended, got, c.known)
		}
	}
}

// How far the audio was read says nothing of the video's rate or size.
func TestAudioLeftUnreadIsTheSameVideo(t *testing.T) {
	read, other := hevcStream, hevcStream
	read.AudioChannels, read.AudioSampleRate, read.AudioProfile = 2, 48000, livetv.AudioProfileLC
	other.Height++
	if !sameVideo(read, hevcStream) || sameVideo(other, hevcStream) {
		t.Error("told apart by the audio, or not by the picture")
	}
}
