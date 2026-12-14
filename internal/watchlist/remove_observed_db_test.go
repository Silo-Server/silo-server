package watchlist

import (
	"context"
	"os"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"
)

// A delete reads the original title. Another request removes the last
// entry and adds the same TMDB ID again before the first delete resumes.
func TestRemoveObservedTitleKeepsReplacementDB(t *testing.T) {
	dsn := os.Getenv("SILO_TEST_DATABASE_URL")
	if dsn == "" {
		t.Skip("SILO_TEST_DATABASE_URL is not set")
	}
	ctx := t.Context()
	config, err := pgxpool.ParseConfig(dsn)
	if err != nil {
		t.Fatal(err)
	}
	config.MaxConns = 1
	pool, err := pgxpool.NewWithConfig(ctx, config)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(pool.Close)
	v := Viewer{ProfileID: uuid.NewString()}
	if err := pool.QueryRow(ctx, `INSERT INTO users (username,email,password_hash,role) VALUES ($1,$2,'x','user') RETURNING id`, v.ProfileID, v.ProfileID+"@example.test").Scan(&v.UserID); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _, _ = pool.Exec(context.Background(), `DELETE FROM users WHERE id=$1`, v.UserID) })
	if _, err := pool.Exec(ctx, `INSERT INTO user_profiles (id,user_id,name,is_primary) VALUES ($1,$2,'Parent',true)`, v.ProfileID, v.UserID); err != nil {
		t.Fatal(err)
	}
	titles := NewTitles(pool, nil, nil, nil, nil)
	snap := Snapshot{MediaType: "movie", TMDBID: 720000000 + v.UserID, Title: "Movie"}
	t.Cleanup(func() { _, _, _ = titles.Remove(context.Background(), v, snap.MediaType, snap.TMDBID) })
	add := func(viewer Viewer, at time.Time) {
		t.Helper()
		if _, added, err := titles.AddSnapshot(ctx, viewer, snap, at); err != nil || !added {
			t.Fatalf("add = %v, %v", added, err)
		}
	}
	observe := func() *Observation {
		t.Helper()
		entry, err := titles.Observe(ctx, v, snap.MediaType, snap.TMDBID)
		if err != nil {
			t.Fatal(err)
		}
		return entry
	}
	now := time.Now().UTC().Truncate(time.Microsecond)
	absent := observe()
	add(v, now)
	if removed, err := titles.RemoveObserved(ctx, v, absent); err != nil || removed {
		t.Fatalf("absent remove = %v, %v", removed, err)
	}
	for _, shared := range []bool{false, true} {
		if shared {
			other := Viewer{UserID: v.UserID, ProfileID: uuid.NewString()}
			add(other, now)
			t.Cleanup(func() { _, _, _ = titles.Remove(context.Background(), other, snap.MediaType, snap.TMDBID) })
		}
		original := observe()
		if removed, err := titles.RemoveObserved(ctx, v, original); err != nil || !removed {
			t.Fatalf("remove = %v, %v", removed, err)
		}
		// An import can preserve the original added_at on a replacement.
		add(v, now)
		if removed, err := titles.RemoveObserved(ctx, v, original); err != nil || removed {
			t.Fatalf("shared %v, stale remove = %v, %v", shared, removed, err)
		}
		if got := observe(); got == nil || got.EntryVersion == "" || got.EntryVersion == original.EntryVersion {
			t.Fatalf("shared %v, replacement = %+v", shared, got)
		}
	}

	// The other profile keeps the title alive. Replace our entry between the
	// out-of-transaction library insert and acquisition of the title lock.
	original := observe()
	library := &interruptedPromotion{memoryWatchlist: memoryWatchlist{}, replace: func() {
		if removed, err := titles.RemoveObserved(ctx, v, original); err != nil || !removed {
			t.Fatalf("remove during promotion = %v, %v", removed, err)
		}
		add(v, now)
	}}
	moved, _, err := titles.promoteOne(ctx, library, v, original.Title.ID, "synthetic", now)
	if err != nil || moved {
		t.Fatalf("promotion of stale version = %v, %v", moved, err)
	}
	if current := observe(); current == nil || current.EntryVersion == "" || current.EntryVersion == original.EntryVersion {
		t.Fatalf("lost replacement: %+v", current)
	}
	if len(library.memoryWatchlist) != 0 {
		t.Fatal("retained a stale library addition")
	}
}

type interruptedPromotion struct {
	memoryWatchlist
	replace func()
	source  string
}

func (s *interruptedPromotion) AddPromotedWatchlistEntry(ctx context.Context, profileID, id string, at time.Time, source string) (bool, error) {
	added, err := s.memoryWatchlist.AddPromotedWatchlistEntry(ctx, profileID, id, at, source)
	s.source = source
	s.replace()
	return added, err
}

func (s *interruptedPromotion) RemoveObservedWatchlistEntry(_ context.Context, _, id, version string) (bool, error) {
	if s.source != version {
		return false, nil
	}
	delete(s.memoryWatchlist, id)
	return true, nil
}
