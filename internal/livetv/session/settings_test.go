package session

import (
	"context"
	"errors"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/Silo-Server/silo-server/internal/tv"
)

// storedSettings is the settings table a test changes.
type storedSettings struct {
	mu    sync.Mutex
	value tv.Settings
	err   error
	reads atomic.Int32
	// gate, when set, holds every read until it is closed; reading, when
	// set, is closed by the first read that reaches it.
	gate    chan struct{}
	reading chan struct{}
	once    sync.Once
}

func (s *storedSettings) set(live bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.value = tv.Settings{Enabled: true, LiveEnabled: live}
}

func (s *storedSettings) fail(err error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.err = err
}

func (s *storedSettings) read(ctx context.Context) (tv.Settings, error) {
	s.reads.Add(1)
	s.mu.Lock()
	value, err, gate, reading := s.value, s.err, s.gate, s.reading
	s.mu.Unlock()
	if reading != nil {
		s.once.Do(func() { close(reading) })
	}
	if gate != nil {
		select {
		case <-gate:
		case <-ctx.Done():
			return tv.Settings{}, ctx.Err()
		}
	}
	return value, err
}

// Current answers from memory and never waits on a read: with reads that
// hang, a thousand calls take no time and start no read.
func TestCurrentNeverWaitsOnARead(t *testing.T) {
	stored := &storedSettings{gate: make(chan struct{})}
	defer close(stored.gate)
	settings := NewSettings(stored.read, time.Millisecond)
	done := make(chan time.Duration, 1)
	go func() {
		start := time.Now()
		for range 1000 {
			settings.LiveEnabled(t.Context())
			_, _ = settings.Current(t.Context())
		}
		done <- time.Since(start)
	}()
	select {
	case took := <-done:
		if took > 200*time.Millisecond {
			t.Errorf("1,000 calls took %v", took)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("Current waited on a read that hangs")
	}
	if n := stored.reads.Load(); n != 0 {
		t.Errorf("%d reads started by Current, want none", n)
	}
	if settings.LiveEnabled(t.Context()) {
		t.Error("live channels are on before any read")
	}
}

// Reads run one at a time: a read that begins while another runs waits
// for it, so its statement starts after the other's finished and sees no
// older snapshot. Two settings writes, each reading the table back after
// its commit, end on the last committed, and the refresher never puts back
// a value older than one kept.
func TestReadsRunOneAtATime(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		older := &storedSettings{gate: make(chan struct{}), reading: make(chan struct{})}
		older.set(true) // what the table held when the first read began
		newer := &storedSettings{}
		newer.set(false) // what it held after a later commit
		var which atomic.Pointer[storedSettings]
		which.Store(older)
		settings := NewSettings(func(ctx context.Context) (tv.Settings, error) { return which.Load().read(ctx) }, time.Hour)
		first := make(chan struct{})
		go func() {
			_, _ = settings.Refresh(context.Background())
			close(first)
		}()
		<-older.reading
		which.Store(newer)
		second := make(chan struct{})
		go func() {
			_, _ = settings.Refresh(context.Background())
			close(second)
		}()
		synctest.Wait()
		if n := older.reads.Load() + newer.reads.Load(); n != 1 {
			t.Errorf("%d reads running at once, want 1", n)
		}
		close(older.gate)
		<-first
		<-second
		if settings.LiveEnabled(t.Context()) {
			t.Error("the value kept is not the last read's")
		}
	})
}

// A read that fails keeps the last value.
func TestAFailedReadKeepsTheLastValue(t *testing.T) {
	stored := &storedSettings{}
	stored.set(true)
	settings := NewSettings(stored.read, time.Hour)
	if _, err := settings.Refresh(t.Context()); err != nil {
		t.Fatal(err)
	}
	stored.fail(errors.New("database down"))
	if _, err := settings.Refresh(t.Context()); err == nil {
		t.Fatal("a failed read answered no error")
	}
	if !settings.LiveEnabled(t.Context()) {
		t.Error("a failed read dropped the last value")
	}
}

// Boot reads the real value before requests, trying again a few times;
// until a read succeeds live channels are off.
func TestBootReadsTheValueTryingAgain(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		stored := &storedSettings{}
		stored.set(true)
		stored.fail(errors.New("database starting"))
		settings := NewSettings(stored.read, time.Second)
		go func() {
			time.Sleep(300 * time.Millisecond) //nolint:forbidigo // the bubble's clock: the database comes up
			stored.fail(nil)
		}()
		if err := settings.Load(t.Context()); err != nil {
			t.Fatalf("boot: %v", err)
		}
		if !settings.LiveEnabled(t.Context()) || stored.reads.Load() < 2 {
			t.Errorf("after boot: live %v, %d reads", settings.LiveEnabled(t.Context()), stored.reads.Load())
		}
		down := &storedSettings{}
		down.fail(errors.New("database down"))
		cold := NewSettings(down.read, time.Second)
		if err := cold.Load(t.Context()); err == nil || cold.LiveEnabled(t.Context()) {
			t.Errorf("a boot whose reads all failed: %v, live %v; want an error and live off", err, cold.LiveEnabled(t.Context()))
		}
	})
}

// The refresher follows the table, which is how a write another server
// took arrives; it backs off while reads fail; Close stops it, and no
// goroutine of it outlives Close (synctest.Test fails on one).
func TestTheRefresherFollowsTheTableAndStops(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		stored := &storedSettings{}
		settings := NewSettings(stored.read, time.Second)
		settings.Start(t.Context())
		stored.set(true)
		time.Sleep(1500 * time.Millisecond) //nolint:forbidigo // the bubble's clock: one refresh interval
		synctest.Wait()
		if !settings.LiveEnabled(t.Context()) {
			t.Error("a write another server took was not seen within the refresh interval")
		}
		stored.fail(errors.New("database down"))
		before := stored.reads.Load()
		time.Sleep(time.Minute) //nolint:forbidigo // the bubble's clock: a minute of failing reads
		synctest.Wait()
		if n := stored.reads.Load() - before; n > 15 {
			t.Errorf("%d reads in a minute of failures, want it to back off", n)
		}
		if !settings.LiveEnabled(t.Context()) {
			t.Error("failing reads dropped the last value")
		}
		settings.Close()
		after := stored.reads.Load()
		time.Sleep(time.Minute) //nolint:forbidigo // the bubble's clock: a minute after Close
		synctest.Wait()
		if n := stored.reads.Load(); n != after {
			t.Errorf("%d reads after Close", n-after)
		}
	})
}

// A settings write's read-back wakes the refresher: one that failed is read
// again at once, not at the next tick; one that succeeded ends the
// refresher's backoff, so a write another server takes next is seen within
// the refresh interval.
func TestAWriteReadBackWakesTheRefresher(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		stored := &storedSettings{}
		settings := NewSettings(stored.read, 10*time.Second)
		settings.Start(t.Context())
		defer settings.Close()
		stored.set(true)
		stored.fail(errors.New("a blip"))
		if _, err := settings.Refresh(t.Context()); err == nil {
			t.Fatal("the read-back answered no error")
		}
		stored.fail(nil)
		synctest.Wait()
		if !settings.LiveEnabled(t.Context()) {
			t.Error("a failed read-back was not read again until the next tick")
		}

		backedOff := NewSettings(stored.read, time.Second)
		stored.fail(errors.New("database down"))
		backedOff.Start(t.Context())
		defer backedOff.Close()
		time.Sleep(time.Minute) //nolint:forbidigo // the bubble's clock: the refresher backs off
		stored.fail(nil)
		if _, err := backedOff.Refresh(t.Context()); err != nil {
			t.Fatal(err)
		}
		stored.set(false)                   // a write another server takes
		time.Sleep(1500 * time.Millisecond) //nolint:forbidigo // the bubble's clock: one refresh interval
		synctest.Wait()
		if backedOff.LiveEnabled(t.Context()) {
			t.Error("after a read-back succeeded, the refresher slept out its backoff")
		}
	})
}

// After the database recovers with no write on this server, the refresher's
// backoff is what bounds how soon it sees the table again: 5 s at most.
func TestARecoveredDatabaseIsSeenWithinTheBackoffCap(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		stored := &storedSettings{}
		stored.fail(errors.New("database down"))
		settings := NewSettings(stored.read, time.Second)
		settings.Start(t.Context())
		defer settings.Close()
		// The bubble's clock: the refresher backs off; the database comes
		// back just after one of its failed reads.
		time.Sleep(62 * time.Second) //nolint:forbidigo // see above
		stored.fail(nil)
		stored.set(true)
		recovered := time.Now()
		for !settings.LiveEnabled(t.Context()) && time.Since(recovered) < time.Minute {
			time.Sleep(100 * time.Millisecond) //nolint:forbidigo // the bubble's clock
		}
		if took := time.Since(recovered); took > 5*time.Second+settingsReadTimeout {
			t.Errorf("a recovered database was seen after %v", took)
		}
	})
}

// Close returns at once, even while the refresher's read hangs; a second
// Start does not start a second refresher.
func TestCloseIsPromptAndStartIsOnce(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		stored := &storedSettings{gate: make(chan struct{}), reading: make(chan struct{})}
		defer close(stored.gate)
		settings := NewSettings(stored.read, time.Second)
		settings.Start(context.Background())
		settings.Start(context.Background())
		<-stored.reading // the refresher's read hangs
		synctest.Wait()
		if n := stored.reads.Load(); n != 1 {
			t.Errorf("%d refreshers reading, want 1", n)
		}
		start := time.Now()
		settings.Close()
		if took := time.Since(start); took > 100*time.Millisecond {
			t.Errorf("Close took %v while a read hung", took)
		}
	})
}

// A read's bound covers its wait for the read before it: read-backs of
// several writes, queued behind a read that hangs, each give up within the
// one bound of their own start, not one bound after the other.
func TestQueuedReadsKeepTheirOwnBound(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		stored := &storedSettings{gate: make(chan struct{})}
		defer close(stored.gate)
		settings := NewSettings(stored.read, time.Hour)
		var wg sync.WaitGroup
		took := make(chan time.Duration, 3)
		for range 3 {
			wg.Go(func() {
				start := time.Now()
				_, _ = settings.Refresh(context.Background())
				took <- time.Since(start)
			})
		}
		wg.Wait()
		close(took)
		for d := range took {
			if d > settingsReadTimeout {
				t.Errorf("a read-back took %v, past its bound of %v", d, settingsReadTimeout)
			}
		}
	})
}
