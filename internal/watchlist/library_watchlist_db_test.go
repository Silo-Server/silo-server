package watchlist

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"os"
	"strconv"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/Silo-Server/silo-server/internal/catalog"
	"github.com/Silo-Server/silo-server/internal/userstore"
	"github.com/Silo-Server/silo-server/internal/userstore/pgstore"
)

// TestOnLibraryWatchlistFindsTheTitlesLibraryItemDB pins how a request card
// learns that its title is on the library watchlist when the card carries no
// library item, as for a title held only above the viewer's playback quality
// limit: the title's TMDB ID leads to the library item, and that item's
// library watchlist entry counts.
func TestOnLibraryWatchlistFindsTheTitlesLibraryItemDB(t *testing.T) {
	dsn := os.Getenv("SILO_TEST_DATABASE_URL")
	if dsn == "" {
		t.Skip("SILO_TEST_DATABASE_URL is not set")
	}
	ctx, cancel := context.WithTimeout(t.Context(), time.Minute)
	defer cancel()
	pool, err := pgxpool.New(ctx, dsn)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(pool.Close)
	b := make([]byte, 4)
	_, _ = rand.Read(b)
	sfx := hex.EncodeToString(b)
	base := 730000000 + int(time.Now().UnixNano()%1000000)
	inLibrary, notInLibrary := base, base+1

	var user int
	if err := pool.QueryRow(ctx, `INSERT INTO users (username, email, password_hash, role, permissions) VALUES ($1::text, $1::text || '@example.test', 'h', 'user', '{}') RETURNING id`, "wlol-"+sfx).Scan(&user); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _, _ = pool.Exec(context.Background(), `DELETE FROM users WHERE id = $1`, user) })
	stores := pgstore.NewPostgresProvider(pool)
	store, err := stores.ForUser(ctx, user)
	if err != nil {
		t.Fatal(err)
	}
	profile := "p-" + sfx
	if err := store.CreateProfile(ctx, userstore.Profile{ID: profile, Name: "Viewer"}); err != nil {
		t.Fatal(err)
	}
	folder, movie := seedLibraryMovie(ctx, t, pool, sfx, inLibrary, "tt"+strconv.Itoa(base))

	titles := NewTitles(pool, catalog.NewItemRepository(pool), stores, nil, nil)
	viewer := Viewer{UserID: user, ProfileID: profile}
	onKey := TitleKey{MediaType: mediaTypeMovie, TMDBID: inLibrary}
	offKey := TitleKey{MediaType: mediaTypeMovie, TMDBID: notInLibrary}
	keys := []TitleIDs{{TitleKey: onKey}, {TitleKey: offKey}}

	on, err := titles.OnLibraryWatchlist(ctx, viewer, keys)
	if err != nil {
		t.Fatal(err)
	}
	if on[onKey] || on[offKey] {
		t.Fatalf("before the add: on = %v, want none", on)
	}
	if _, err := store.AddToWatchlistAt(ctx, profile, movie, time.Now().UTC()); err != nil {
		t.Fatal(err)
	}
	if on, err = titles.OnLibraryWatchlist(ctx, viewer, keys); err != nil {
		t.Fatal(err)
	}
	if !on[onKey] || on[offKey] {
		t.Fatalf("after the add: on = %v, want only %v", on, onKey)
	}

	// A title delete cannot choose between two visible matches. A duplicate
	// outside the viewer's libraries does not make the choice ambiguous.
	seedLibraryMovie(ctx, t, pool, sfx+"dup", inLibrary, "")
	if on, err = titles.OnLibraryWatchlist(ctx, viewer, keys); err != nil || on[onKey] {
		t.Fatalf("two visible matches: on = %v, err = %v", on, err)
	}
	viewer.Access = catalog.AccessFilter{UserID: user, ProfileID: profile, AllowedLibraryIDs: []int{folder}}
	if on, err = titles.OnLibraryWatchlist(ctx, viewer, keys); err != nil || !on[onKey] {
		t.Fatalf("one visible match: on = %v, err = %v", on, err)
	}

	// An item in a library the viewer can no longer open does not count.
	viewer.Access = catalog.AccessFilter{UserID: user, ProfileID: profile, AllowedLibraryIDs: []int{}}
	if on, err = titles.OnLibraryWatchlist(ctx, viewer, keys); err != nil {
		t.Fatal(err)
	}
	if on[onKey] {
		t.Fatalf("without library access: on = %v, want none", on)
	}
}
