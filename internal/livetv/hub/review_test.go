package hub

import (
	"context"
	"errors"
	"io"
	"slices"
	"testing"
	"time"

	"github.com/Silo-Server/silo-server/internal/livetv"
)

func transcoding(f *fixture, limit int) *fullNode {
	f.feeder.info = livetv.StreamInfo{VideoCodec: "mpeg2video", AudioCodec: "ac3"}
	return f.places(limit)
}

// TestAFullNodeMakesRoomForAConversion: with a transcode node that takes one
// job, a channel in its grace period gives its place to a transcoding channel of
// another source, and the only viewer of a transcoding channel can switch to
// such a one, releasing first; a viewer that is not the only one keeps its
// channel.
func TestAFullNodeMakesRoomForAConversion(t *testing.T) {
	setup := func(t *testing.T) (f *fixture, source, other string) {
		f = newFixture(t, Config{})
		transcoding(f, 1)
		source, other = f.source(t, 1), f.source(t, 1)
		return f, source, other
	}
	t.Run("grace", func(t *testing.T) {
		f, source, other := setup(t)
		first := f.mustJoin(t, "s1", "t1", source, "")
		_ = f.hub.Leave(t.Context(), "s1")
		next := f.mustJoin(t, "s2", "t2", other, "")
		if _, err := f.hub.Rendition(first.IngestID); !errors.Is(err, livetv.ErrIngestEnded) || !next.StartedTranscode {
			t.Fatalf("the channel in grace kept its place: %v, %+v", err, next)
		}
	})
	t.Run("release first", func(t *testing.T) {
		f, source, other := setup(t)
		old := f.mustJoin(t, "a", "t1", source, "")
		next := f.mustJoin(t, "b", "t2", other, "a")
		if !next.ReleasedFirst || slices.Contains(f.hub.Attached(), "a") {
			t.Fatalf("switch: %+v, attached %v; want released first", next, f.hub.Attached())
		}
		if _, err := f.hub.Rendition(old.IngestID); !errors.Is(err, livetv.ErrIngestEnded) {
			t.Fatalf("the old channel: %v", err)
		}
		if n := f.hub.conversions(); n != 1 {
			t.Fatalf("%d conversions", n)
		}
	})
	t.Run("not the only viewer", func(t *testing.T) {
		f, source, other := setup(t)
		f.mustJoin(t, "a", "t1", source, "")
		f.mustJoin(t, "other", "t1", source, "")
		_, err := f.join(t, "b", "t2", other, "a")
		if limitScope(err) != livetv.LimitConversions || !slices.Contains(f.hub.Attached(), "a") {
			t.Fatalf("err %v, attached %v: want the conversion limit and the old channel kept", err, f.hub.Attached())
		}
	})
}

// TestNothingEndsForAPlaceThatIsNoUse: when the end of a conversion would leave
// no place for another, as on a node that drains, a viewer who switches keeps the
// channel they have, and one nobody watches keeps its grace period.
func TestNothingEndsForAPlaceThatIsNoUse(t *testing.T) {
	f := newFixture(t, Config{})
	node := transcoding(f, 2)
	source := f.source(t, 3)
	watched := f.mustJoin(t, "a", "t1", source, "")
	unwatched := f.mustJoin(t, "s", "t2", source, "")
	_ = f.hub.Leave(t.Context(), "s")
	node.drain()
	if _, err := f.join(t, "b", "t3", f.source(t, 1), "a"); limitScope(err) != livetv.LimitConversions {
		t.Fatalf("the switch: %v, want the conversion limit", err)
	}
	if !slices.Contains(f.hub.Attached(), "a") {
		t.Error("the viewer lost the channel they switched from")
	}
	for name, id := range map[string]string{"the watched channel": watched.IngestID, "the one in its grace period": unwatched.IngestID} {
		if _, err := f.hub.Rendition(id); err != nil {
			t.Errorf("%s: %v", name, err)
		}
	}
}

// TestAbandonEndsAnIngestNobodyElseWatches: a starter whose session is
// refused after the join leaves no ingest behind for a later viewer to
// share uncharged; an ingest someone else watches goes on.
func TestAbandonEndsAnIngestNobodyElseWatches(t *testing.T) {
	f := newFixture(t, Config{})
	transcoding(f, 2)
	source := f.source(t, 4)
	alone := f.mustJoin(t, "s1", "t1", source, "")
	if err := f.hub.Abandon(t.Context(), "s1"); err != nil {
		t.Fatal(err)
	}
	if _, err := f.hub.Rendition(alone.IngestID); !errors.Is(err, livetv.ErrIngestEnded) {
		t.Fatalf("an abandoned ingest nobody watches: %v", err)
	}
	shared := f.mustJoin(t, "s2", "t2", source, "")
	f.mustJoin(t, "s3", "t2", source, "")
	_ = f.hub.Abandon(t.Context(), "s2")
	if _, err := f.hub.Rendition(shared.IngestID); err != nil {
		t.Fatalf("an abandoned ingest another viewer watches: %v", err)
	}
}

// TestAStartNobodyWaitsForGivesUpItsSlot: when every viewer waiting on a
// start gave up, another channel of the same source can take the slot
// without waiting for that start to finish.
func TestAStartNobodyWaitsForGivesUpItsSlot(t *testing.T) {
	f := newFixture(t, Config{StartTimeout: 10 * time.Second})
	f.feeder.ready = make(chan struct{})
	source := f.source(t, 1)
	waiting, giveUp := context.WithCancel(t.Context())
	gaveUp := make(chan error, 1)
	go func() {
		_, err := f.hub.Join(waiting, livetv.JoinRequest{SessionID: "s1", ChannelID: "c1", SourceID: source, UserID: 1})
		gaveUp <- err
	}()
	waitFor(t, func() bool { return f.hub.IsAttached("s1") })
	giveUp()
	<-gaveUp
	joined := make(chan error, 1)
	go func() {
		_, err := f.hub.Join(t.Context(), livetv.JoinRequest{SessionID: "s2", ChannelID: "c2", SourceID: source, UserID: 1})
		joined <- err
	}()
	time.Sleep(50 * time.Millisecond) //nolint:forbidigo // lets the second join meet the full source before the first start could finish.
	close(f.feeder.ready)
	if err := <-joined; err != nil {
		t.Fatalf("a channel of the same source: %v", err)
	}
}

// TestEndChannelWaitsForAnIngestAlreadyEnding: a source change that finds
// its channel's ingest already ending returns only once that ingest has
// given its slot back.
func TestEndChannelWaitsForAnIngestAlreadyEnding(t *testing.T) {
	f := newFixture(t, Config{Grace: time.Millisecond})
	f.feeder.hold = make(chan struct{})
	defer close(f.feeder.hold)
	source := f.source(t, 1)
	f.mustJoin(t, "s1", "c1", source, "")
	_ = f.hub.Leave(t.Context(), "s1")
	waitFor(t, func() bool {
		f.hub.mu.Lock()
		defer f.hub.mu.Unlock()
		return len(f.hub.ending) == 1
	})
	ctx, cancel := context.WithTimeout(t.Context(), 50*time.Millisecond)
	defer cancel()
	if err := f.hub.EndChannel(ctx, "c1"); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("EndChannel on an ending ingest: %v, want it to wait", err)
	}
}

// TestClosingAReaderWakesItsNext: a reader closed while it waits for a
// block returns at once.
func TestClosingAReaderWakesItsNext(t *testing.T) {
	reader := NewRingOf(livetv.RingBytes).Reader()
	done := make(chan error, 1)
	go func() {
		_, err := reader.Next(context.Background())
		done <- err
	}()
	time.Sleep(10 * time.Millisecond) //nolint:forbidigo // lets Next start waiting before the reader is closed.
	reader.Close()
	select {
	case err := <-done:
		if !errors.Is(err, io.EOF) {
			t.Fatalf("next: %v", err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("a closed reader's Next did not return")
	}
}
