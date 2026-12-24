package bookworks

import (
	"context"
	"fmt"
	"slices"
	"sync"
	"testing"
	"time"

	"github.com/Silo-Server/silo-server/internal/userstore"
	"github.com/Silo-Server/silo-server/internal/userstore/pgstore"
)

// person is someone with a profile, a collection of their own, a server
// collection and an Audiobookshelf collection.
type person struct {
	*shelf
	user                            int
	profile, own, server, bookshelf string
	store                           userstore.UserStore
}

func (s *shelf) person() *person {
	s.t.Helper()
	r := &person{shelf: s, profile: s.tag, own: s.tag + "-own", server: s.tag + "-server", bookshelf: s.tag + "-abs"}
	s.scan(&r.user, `INSERT INTO users (username, email, password_hash, role) VALUES ($1, $1, '', 'user') RETURNING id`, s.tag)
	s.exec(`INSERT INTO user_profiles (user_id, id, name) VALUES ($1, $2, 'Reader')`, r.user, r.profile)
	for id, native := range map[string]bool{r.own: true, r.bookshelf: false} {
		s.exec(`INSERT INTO user_personal_collections (id, user_id, profile_id, creator_profile_id, name, collection_type, native)
			VALUES ($1, $2, $3, $3, 'Shelf', 'manual', $4)`, id, r.user, r.profile, native)
	}
	s.exec(`INSERT INTO library_collections (id, slug, library_id, title, collection_type) VALUES ($1, $1, $2, 'Shelf', 'manual')`, r.server, s.library)
	var err error
	if r.store, err = pgstore.NewPostgresProvider(s.pool).ForUser(context.Background(), r.user); err != nil {
		s.t.Fatal(err)
	}
	return r
}

// says gives the person every kind of state about an item. day is when they
// said it, and place where the item stands in their collections.
func (r *person) says(id string, day, place int) {
	r.t.Helper()
	at := time.Date(2026, 1, day, 12, 0, 0, 0, time.UTC)
	for _, table := range []string{"user_favorites", "user_watchlist", "user_not_interested"} {
		r.exec(`INSERT INTO `+table+` (user_id, profile_id, media_item_id, added_at) VALUES ($1, $2, $3, $4)`, r.user, r.profile, id, at)
	}
	r.exec(`INSERT INTO user_ratings (user_id, profile_id, media_item_id, rating, rated_at) VALUES ($1, $2, $3, $4, $5)`, r.user, r.profile, id, 1+day%10, at)
	r.exec(`INSERT INTO user_personal_collection_items (user_id, collection_id, media_item_id, position, added_at) VALUES ($1, $2, $3, $4, $5)`, r.user, r.own, id, place, at)
	if r.count(`SELECT count(*) FROM media_items WHERE content_id = $1`, id) > 0 {
		r.exec(`INSERT INTO library_collection_items (collection_id, media_item_id, position) VALUES ($1, $2, $3)`, r.server, id, place)
	}
}

func (s *shelf) count(sql string, args ...any) int {
	s.t.Helper()
	var n int
	s.scan(&n, sql, args...)
	return n
}

// kept lists all of the person's state as "kind item detail".
func (r *person) kept() []string {
	r.t.Helper()
	var out []string
	for kind, sql := range map[string]string{
		"favorite":       `SELECT media_item_id || ' day ' || extract(day FROM added_at AT TIME ZONE 'UTC') FROM user_favorites WHERE user_id = $1`,
		"watchlist":      `SELECT media_item_id || ' day ' || extract(day FROM added_at AT TIME ZONE 'UTC') FROM user_watchlist WHERE user_id = $1`,
		"not interested": `SELECT media_item_id || ' day ' || extract(day FROM added_at AT TIME ZONE 'UTC') FROM user_not_interested WHERE user_id = $1`,
		"rating":         `SELECT media_item_id || ' is ' || rating || ' day ' || extract(day FROM rated_at AT TIME ZONE 'UTC') FROM user_ratings WHERE user_id = $1`,
	} {
		for _, row := range r.strings(sql, r.user) {
			out = append(out, kind+" "+row)
		}
	}
	for kind, id := range map[string]string{"own": r.own, "audiobookshelf": r.bookshelf} {
		for _, row := range r.strings(`SELECT media_item_id || ' place ' || position || ' day ' || extract(day FROM added_at AT TIME ZONE 'UTC')
			FROM user_personal_collection_items WHERE user_id = $1 AND collection_id = $2`, r.user, id) {
			out = append(out, kind+" "+row)
		}
	}
	for _, row := range r.strings(`SELECT media_item_id || ' place ' || position FROM library_collection_items WHERE collection_id = $1`, r.server) {
		out = append(out, "server "+row)
	}
	slices.Sort(out)
	return out
}

// want is what kept lists for one item: the first day anything was said about
// it, the day of the last rating, and its first place.
func want(id string, firstDay, ratedDay, place int) []string {
	return []string{
		fmt.Sprintf("favorite %s day %d", id, firstDay),
		fmt.Sprintf("not interested %s day %d", id, firstDay),
		fmt.Sprintf("own %s place %d day %d", id, place, firstDay),
		fmt.Sprintf("rating %s is %d day %d", id, 1+ratedDay%10, ratedDay),
		fmt.Sprintf("server %s place %d", id, place),
		fmt.Sprintf("watchlist %s day %d", id, firstDay),
	}
}

func (r *person) wantKept(when string, groups ...[]string) {
	r.t.Helper()
	all := slices.Concat(groups...)
	slices.Sort(all)
	if got := r.kept(); !slices.Equal(got, all) {
		r.t.Fatalf("%s, state is\n%q\nwant\n%q", when, got, all)
	}
}

// What a person said about any edition is found on the book, once, through
// everything that happens to the book.
func TestStateFollowsTheBookDB(t *testing.T) {
	s := newShelf(t)
	r := s.person()
	audio := s.add(book{title: "The Long Road", author: "Ada Marsh"})
	member := []string{fmt.Sprintf("audiobookshelf %s place 0 day 3", audio)}
	s.exec(`INSERT INTO user_personal_collection_items (user_id, collection_id, media_item_id, position, added_at) VALUES ($1, $2, $3, 0, '2026-01-03 12:00Z')`, r.user, r.bookshelf, audio)

	// Linked: one edition alone, then two more at once.
	r.says(audio, 7, 7)
	first := s.ensure(audio)
	r.wantKept("with one edition linked", member, want(first, 7, 7, 7))
	second := s.add(book{title: "The Long Road", author: "Ada Marsh"})
	ebook := s.add(book{kind: kindEbook, title: "The Long Road", author: "Ada Marsh"})
	r.says(second, 9, 2)
	r.says(ebook, 5, 4)
	if joined := s.ensure(ebook); joined != first || s.workOf(second) != first {
		t.Fatalf("the ebook joined %s and the second recording %s, want %s", joined, s.workOf(second), first)
	}
	r.wantKept("with three editions linked", member, want(first, 5, 9, 2))

	// Renamed, to an ID that still has the state of a book that was deleted.
	named := s.openLibraryID(1)
	r.says(named, 2, 9)
	s.exec(`UPDATE user_ratings SET rated_at = '2026-01-20 12:00Z', rating = 1 WHERE user_id = $1 AND media_item_id = $2`, r.user, named)
	s.claim(audio, 1, claimSourceFile)
	if got := s.ensure(audio); got != named {
		t.Fatalf("the book is %s, want its catalog ID %s", got, named)
	}
	renamed := want(named, 2, 20, 2)
	r.wantKept("after a rename", member, renamed)

	// Merged with another book that has state too.
	other := s.add(book{title: "Another Road", author: "Ada Marsh"})
	alone := s.ensure(other)
	r.says(alone, 1, 1)
	s.exec(`UPDATE user_ratings SET rated_at = '2026-01-28 12:00Z', rating = 9 WHERE user_id = $1 AND media_item_id = $2`, r.user, alone)
	s.claim(other, 1, claimSourceFile)
	if got := s.ensure(other); got != named {
		t.Fatalf("the other book joined %s, want %s", got, named)
	}
	merged := want(named, 1, 28, 1)
	r.wantKept("after a merge", member, merged)

	// Split: the book keeps everything, and the edition that leaves takes nothing.
	s.claim(other, 2, claimSourceFile)
	if got := s.ensure(other); got == named {
		t.Fatal("the other edition did not leave the book")
	}
	r.wantKept("after a split", member, merged)
}

// Merging two items as Match does carries what a person said about either,
// also about one that had no book yet.
func TestItemMergeKeepsStateOfUnlinkedEditionsDB(t *testing.T) {
	for name, linked := range map[string]struct{ from, to bool }{
		"the source has a book":      {from: true},
		"the destination has a book": {to: true},
		"both have books":            {from: true, to: true},
	} {
		t.Run(name, func(t *testing.T) {
			s := newShelf(t)
			r := s.person()
			// A pass links every edition it finds near the one it is for, so the
			// one that stays without a book comes last.
			add := func(title string, link bool) string {
				id := s.add(book{kind: kindEbook, title: title, author: "Ada Marsh"})
				if link {
					s.ensure(id)
				}
				return id
			}
			var from, to string
			if linked.from {
				from = add("Copper", true)
				to = add("Harbor", linked.to)
			} else {
				to = add("Harbor", true)
				from = add("Copper", false)
			}
			if (s.workOf(from) != "") != linked.from || (s.workOf(to) != "") != linked.to {
				t.Fatalf("books are %q and %q, want %+v", s.workOf(from), s.workOf(to), linked)
			}
			r.says(from, 4, 6)
			r.says(to, 8, 3)
			merge := s.begin()
			if err := merge.merge(from, to); err != nil {
				t.Fatal(err)
			}
			merge.commit()
			r.wantKept("after the merge", want(s.workOf(to), 4, 8, 3))
		})
	}
}

// race runs acts, each of them a round's own, at the same time and a few of
// them at once. Its delay spreads the acts of a round over the time a link takes.
func (s *shelf) race(acts ...func() error) {
	s.t.Helper()
	var wg sync.WaitGroup
	slots := make(chan struct{}, 24)
	for i, act := range acts {
		wg.Go(func() {
			slots <- struct{}{}
			defer func() { <-slots }()
			time.Sleep(time.Duration(i*7%12) * 500 * time.Microsecond) //nolint:forbidigo // spreads racing writers, waits for nothing
			if err := act(); err != nil {
				s.t.Errorf("act %d: %v", i, err)
			}
		})
	}
	wg.Wait()
}

// A person touches an edition while two servers link its book. Whatever comes
// first, what they said last is what the book says.
//
// The rounds, and links that start over on a lock, take a few seconds.
func TestStateWritesRaceLinksDB(t *testing.T) {
	s := newShelf(t)
	r := s.person()
	const rounds = 40
	var acts []func() error
	pairs := make([][]string, rounds)
	for round := range rounds {
		title := fmt.Sprintf("Race %d", round)
		pair := []string{
			s.add(book{title: title, author: "Ada Marsh"}),
			s.add(book{kind: kindEbook, title: title, author: "Ada Marsh"}),
		}
		pairs[round] = pair
		added, removed := pair[round%2], pair[(round+1)%2]
		if _, err := r.store.AddToWatchlist(t.Context(), r.profile, removed); err != nil {
			t.Fatal(err)
		}
		acts = append(acts,
			func() error { _, err := s.service.EnsureWork(t.Context(), pair[0]); return err },
			func() error { _, err := r.store.AddFavorite(t.Context(), r.profile, added); return err },
			func() error { _, err := r.store.RemoveFromWatchlist(t.Context(), r.profile, removed); return err },
			func() error { return r.store.AddCollectionItem(t.Context(), r.own, added, round) },
			func() error { _, err := s.service.EnsureWork(t.Context(), pair[1]); return err },
		)
	}
	s.race(acts...)
	for round, pair := range pairs {
		s.wantTogether(pair[0], pair[1])
		work := s.workOf(pair[0])
		if n := s.count(`SELECT count(*) FROM user_favorites WHERE user_id = $1 AND media_item_id = $2`, r.user, work); n != 1 {
			t.Errorf("round %d: the favorite set during the link is not on the book", round)
		}
		if n := s.count(`SELECT count(*) FROM user_personal_collection_items WHERE user_id = $1 AND media_item_id = $2`, r.user, work); n != 1 {
			t.Errorf("round %d: the collection does not hold the book", round)
		}
	}
	if n := s.count(`SELECT count(*) FROM user_favorites WHERE user_id = $1`, r.user); n != rounds {
		t.Errorf("%d favorites, want %d", n, rounds)
	}
	if back := s.strings(`SELECT media_item_id FROM user_watchlist WHERE user_id = $1`, r.user); len(back) > 0 {
		t.Errorf("removed watchlist entries are back: %q", back)
	}
}

// The same with a book that takes its catalog ID, or merges into another,
// while a person names it by the ID they still see.
func TestStateWritesRaceRenamesDB(t *testing.T) {
	s := newShelf(t)
	r := s.person()
	const rounds = 24
	var acts []func() error
	seen := make([]string, rounds)
	for round := range rounds {
		author := fmt.Sprintf("Author %d", round)
		edition := s.add(book{title: fmt.Sprintf("Rename %d", round), author: author})
		seen[round] = s.ensure(edition)
		if round%2 == 1 {
			// The ID is taken, so this one merges instead.
			holder := s.add(book{title: fmt.Sprintf("Holder %d", round), author: author})
			s.claim(holder, 10+round, claimSourceFile)
			s.ensure(holder)
		}
		s.claim(edition, 10+round, claimSourceFile)
		acts = append(acts,
			func() error { _, err := s.service.EnsureWork(t.Context(), edition); return err },
			func() error { _, err := r.store.AddFavorite(t.Context(), r.profile, seen[round]); return err },
		)
	}
	s.race(acts...)
	for round, old := range seen {
		if n := s.count(`SELECT count(*) FROM user_favorites WHERE user_id = $1 AND media_item_id = $2`, r.user, s.openLibraryID(10+round)); n != 1 {
			t.Errorf("round %d: the favorite is not on the book", round)
		}
		if removed, err := r.store.RemoveFavorite(t.Context(), r.profile, old); err != nil || !removed {
			t.Errorf("round %d: removing by the old ID: %v, %v", round, removed, err)
		}
	}
}
