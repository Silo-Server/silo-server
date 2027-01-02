package tv

import (
	"context"
	"errors"
	"slices"
	"strconv"
	"sync"
	"testing"
	"time"
)

// manyOnlyStore answers the rows it is asked for and fails a test that
// reads the whole table.
type manyOnlyStore struct {
	t     *testing.T
	asked []string
}

func (s *manyOnlyStore) GetAll(context.Context) (map[string]string, error) {
	s.t.Error("the TV settings read every settings row")
	return map[string]string{}, nil
}

func (s *manyOnlyStore) GetMany(_ context.Context, keys ...string) (map[string]string, error) {
	s.asked = append(s.asked, keys...)
	return map[string]string{SettingEnabled: "true", SettingLiveEnabled: "true"}, nil
}

// The TV settings read their own rows and no other: a store that reads
// rows by key is asked for the TV keys only.
func TestTheTVSettingsReadOnlyTheirRows(t *testing.T) {
	store := &manyOnlyStore{t: t}
	settings, err := NewSettingsReader(store).Settings(t.Context())
	if err != nil || !settings.Enabled || !settings.LiveEnabled {
		t.Fatalf("%+v %v", settings, err)
	}
	want := []string{SettingEnabled, SettingLiveEnabled, SettingTimeshiftWindowSeconds, SettingScratchMaxBytes,
		SettingLineupCacheMiB, SettingAccessMode, SettingShowSourceGroups, SettingLiveTieBreak,
		SettingProgramImageStorage, SettingProgramImageDir, SettingProgramImageSaving, SettingProgramImageMaxBytes, SettingProgramImagesClearedAt}
	slices.Sort(want)
	slices.Sort(store.asked)
	if !slices.Equal(store.asked, want) {
		t.Errorf("asked for %v, want the TV keys %v", store.asked, want)
	}
}

// budgetStore answers tv.lineup_cache_mib as it is set, or fails.
type budgetStore struct {
	mu    sync.Mutex
	mib   string
	fail  bool
	reads int
}

func (s *budgetStore) read() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.reads
}

func (s *budgetStore) set(mib string, fail bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.mib, s.fail = mib, fail
}

func (s *budgetStore) GetAll(context.Context) (map[string]string, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.reads++
	if s.fail {
		return nil, errors.New("unreachable")
	}
	return map[string]string{SettingLineupCacheMiB: s.mib}, nil
}

// TestTheCacheBudgetFollowsTheSetting pins WatchLineupCacheBudget: the
// budget is the setting from the start, follows a change within an
// interval, lets go at once a base the smaller budget no longer holds, and
// keeps what it had when the setting cannot be read.
func TestTheCacheBudgetFollowsTheSetting(t *testing.T) {
	store := &budgetStore{mib: "64"}
	p := &Projector{}
	p.EnableLineupCache()
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	WatchLineupCacheBudget(ctx, NewSettingsReader(store), p, 5*time.Millisecond)
	if got := p.lineupCacheBudget(); got != 64<<20 {
		t.Fatalf("budget %d at the start, want 64 MiB", got)
	}
	// A base of about 22 MiB: held under 64 MiB, not under 16.
	channels := make([]Channel, 60_000)
	for i := range channels {
		channels[i].ID = strconv.Itoa(i)
	}
	base := newLineupBase(channels, nil, nil, true)
	if base.coreCost() <= 16<<20 || base.coreCost() > 64<<20 {
		t.Fatalf("the base costs %d bytes", base.coreCost())
	}
	if got, _ := p.cache.base(t.Context(), true, func(*lineupBase) (*lineupBase, error) { return base, nil }); got != base {
		t.Fatal("the base was not answered")
	}
	held := func() bool {
		p.cache.mu.Lock()
		defer p.cache.mu.Unlock()
		return p.cache.shared != nil
	}
	if !held() {
		t.Fatal("a base under the budget was not kept")
	}
	store.set("16", false)
	waitFor(t, "the smaller budget", func() bool { return p.lineupCacheBudget() == 16<<20 && !held() })
	store.set("", true)
	failed := store.read()
	waitFor(t, "two failed reads", func() bool { return store.read() >= failed+2 })
	if got := p.lineupCacheBudget(); got != 16<<20 {
		t.Errorf("budget %d after failed reads, want the 16 MiB it had", got)
	}
}

func waitFor(t *testing.T, what string, done func() bool) {
	t.Helper()
	for deadline := time.Now().Add(5 * time.Second); !done(); time.Sleep(time.Millisecond) { //nolint:forbidigo // polls observable state, with a deadline
		if time.Now().After(deadline) {
			t.Fatalf("%s: not within 5 s", what)
		}
	}
}
