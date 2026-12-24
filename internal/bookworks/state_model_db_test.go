package bookworks

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"math/rand/v2"
	"slices"
	"testing"
	"time"

	"github.com/Silo-Server/silo-server/internal/userstore"
)

// stateWorld is a library whose books keep changing IDs, with people who name
// books and editions by any ID they ever had. Each user store in it has a model:
// which books each profile listed. A book is told apart by a tag on its row,
// which stays with it through every rename.
type stateWorld struct {
	*shelf
	rng      *rand.Rand
	editions []string
	stores   map[string]userstore.UserStore
	profiles []string

	bookOf map[string]string // edition -> tag of its book
	owner  map[string]string // every ID a book or edition ever had -> tag
	joined map[string]string // tag of a book that merged -> tag it merged into
	listed map[string]map[string]bool
	books  int

	number map[string]int // edition -> the catalog number its file names
	unused int            // a catalog number no file ever named
}

func newStateWorld(t *testing.T, seed uint64) *stateWorld {
	s := newShelf(t)
	r := s.person()
	w := &stateWorld{
		shelf: s, rng: rand.New(rand.NewPCG(seed, 2026)),
		stores:   map[string]userstore.UserStore{"database": r.store, "file": s.server(t.TempDir()).UserStore, "file seldom used": s.server(t.TempDir()).UserStore},
		profiles: []string{r.profile, "other"},
		bookOf:   map[string]string{}, owner: map[string]string{}, joined: map[string]string{}, listed: map[string]map[string]bool{},
		number: map[string]int{}, unused: 100,
	}
	for range 5 {
		w.newEdition()
	}
	return w
}

func (w *stateWorld) pick(ids []string) string { return ids[w.rng.IntN(len(ids))] }

func (w *stateWorld) key(store, profile, tag string) string {
	return store + "/" + profile + "/" + tag
}

func (w *stateWorld) set(store, profile, tag string, on bool) {
	if w.listed[store] == nil {
		w.listed[store] = map[string]bool{}
	}
	w.listed[store][w.key(store, profile, tag)] = on
}

func (w *stateWorld) isSet(store, profile, tag string) bool {
	return w.listed[store][w.key(store, profile, tag)]
}

// last returns the book that tag is, or joined.
func (w *stateWorld) last(tag string) string {
	for w.joined[tag] != "" {
		tag = w.joined[tag]
	}
	return tag
}

// book returns the tag of the book that an ID leads to now.
func (w *stateWorld) book(id string) string { return w.last(w.owner[id]) }

// ensure links an edition. Where EnsureWork gives way to other writers for good,
// LinkMissing tries again later; here that is at once.
func (w *stateWorld) ensure(edition string) {
	w.t.Helper()
	var err error
	for range 10 {
		if _, err = w.service.EnsureWork(context.Background(), edition); err == nil || !retryable(err) {
			break
		}
	}
	if err != nil {
		w.t.Fatal(err)
	}
}

// observe reads what the last step did to the books and moves the model along:
// a book that is gone joined the one its editions are in now. merged says which
// edition went into which.
func (w *stateWorld) observe(merged map[string]string) {
	w.t.Helper()
	before := maps.Clone(w.bookOf)
	now := map[string]string{} // tag -> ID
	for _, edition := range w.editions {
		work := w.workOf(edition)
		tags := w.strings(`SELECT unnest(custom_tags) FROM media_items WHERE content_id = $1`, work)
		if len(tags) == 0 {
			w.books++
			tags = []string{fmt.Sprintf("book %d", w.books)}
			w.exec(`UPDATE media_items SET custom_tags = $2 WHERE content_id = $1`, work, tags)
		}
		w.bookOf[edition], w.owner[edition], now[tags[0]] = tags[0], tags[0], work
	}
	for from, to := range merged {
		w.bookOf[from], w.owner[from] = w.bookOf[to], w.bookOf[to]
	}
	for edition, tag := range before {
		if now[tag] != "" || w.joined[tag] != "" {
			continue
		}
		into := w.bookOf[edition]
		w.joined[tag] = into
		for store := range w.stores {
			for _, profile := range w.profiles {
				if w.isSet(store, profile, tag) {
					w.set(store, profile, into, true)
				}
			}
		}
	}
	for tag, id := range now {
		w.owner[id] = tag
	}
}

func (w *stateWorld) newEdition() {
	n := w.added + 1
	id := w.add(book{title: fmt.Sprintf("Title %d", n), author: fmt.Sprintf("Author %d", n), path: fmt.Sprintf("%d/a/b/x.m4b", n)})
	w.ensure(id)
	w.editions = append(w.editions, id)
	w.observe(nil)
}

// claimAnother gives an edition one of a few catalog IDs, so books take, give
// up and share them all the time.
func (w *stateWorld) claimAnother() {
	w.name(w.pick(w.editions), w.rng.IntN(6))
}

func (w *stateWorld) name(edition string, number int) {
	w.number[edition] = number
	w.claim(edition, number, claimSourceFile)
	w.ensure(edition)
	w.observe(nil)
}

// passOn has one book give up its catalog ID and another take it at once.
func (w *stateWorld) passOn() {
	from, to := w.pick(w.editions), w.pick(w.editions)
	if number := w.number[from]; number != 0 && from != to {
		w.unused++
		w.name(from, w.unused)
		w.name(to, number)
	}
}

// mergeItems merges two editions as Match does, while profiles list the one
// that goes away in every store.
func (w *stateWorld) mergeItems() {
	from, to := w.pick(w.editions), w.pick(w.editions)
	if from == to {
		return
	}
	fromBook, profile := w.bookOf[from], w.pick(w.profiles)
	merge := w.begin()
	acts := []func() error{func() error {
		return errors.Join(merge.merge(from, to), merge.Commit(context.Background()))
	}}
	for _, store := range w.stores {
		acts = append(acts, func() error {
			_, _, err := store.(userstore.FavoritesBatchUpdater).UpdateFavoritesBatch(context.Background(), profile, []string{to, from}, nil, time.Now())
			return err
		})
	}
	w.race(acts...)
	w.editions = slices.DeleteFunc(w.editions, func(id string) bool { return id == from })
	w.observe(map[string]string{from: to})
	delete(w.bookOf, from)
	for name, store := range w.stores {
		w.set(name, profile, w.bookOf[to], true)
		// The book that lost the edition may have other ones. It got the entry
		// when the write came first.
		if left := w.last(fromBook); left != w.bookOf[to] {
			on, err := store.IsFavorite(context.Background(), profile, w.idOf(left))
			if err != nil {
				w.t.Fatal(err)
			}
			w.set(name, profile, left, w.isSet(name, profile, left) || on)
		}
	}
}

// idOf returns the ID a book has now.
func (w *stateWorld) idOf(tag string) string {
	for edition, of := range w.bookOf {
		if of == tag {
			return w.workOf(edition)
		}
	}
	w.t.Fatalf("no edition of %s is left", tag)
	return ""
}

// change lists or unlists some books in some of the stores, naming each by any
// ID that ever led to it.
func (w *stateWorld) change() {
	profile := w.pick(w.profiles)
	var add, remove []string
	taken := map[string]bool{}
	for range 1 + w.rng.IntN(3) {
		id := w.pick(slices.Sorted(maps.Keys(w.owner)))
		if tag := w.book(id); !taken[tag] {
			taken[tag] = true
			if w.rng.IntN(5) < 3 {
				add = append(add, id)
			} else {
				remove = append(remove, id)
			}
		}
	}
	for _, name := range slices.Sorted(maps.Keys(w.stores)) {
		if w.rng.IntN(6) < map[string]int{"file": 2, "file seldom used": 5}[name] {
			continue // Moves pile up before this store looks again.
		}
		store := w.stores[name]
		var err error
		if len(add) == 1 && len(remove) == 0 {
			_, err = store.AddFavorite(context.Background(), profile, add[0])
		} else {
			_, _, err = store.(userstore.FavoritesBatchUpdater).UpdateFavoritesBatch(context.Background(), profile, add, remove, time.Now())
		}
		if err != nil {
			w.t.Fatal(err)
		}
		for _, id := range add {
			w.set(name, profile, w.book(id), true)
		}
		for _, id := range remove {
			w.set(name, profile, w.book(id), false)
		}
	}
}

// check compares a store's whole list with the model: every listed book once,
// by the ID it has now, and nothing else.
func (w *stateWorld) check(step int, name string) {
	w.t.Helper()
	for _, profile := range w.profiles {
		entries, err := w.stores[name].ListFavorites(context.Background(), profile, 100, 0)
		if err != nil {
			w.t.Fatal(err)
		}
		var got, want []string
		for _, entry := range entries {
			got = append(got, entry.MediaItemID)
		}
		for _, tag := range slices.Compact(slices.Sorted(maps.Values(w.bookOf))) {
			if w.isSet(name, profile, tag) {
				want = append(want, w.idOf(tag))
			}
		}
		slices.Sort(got)
		slices.Sort(want)
		if !slices.Equal(got, want) {
			w.t.Fatalf("step %d, %s of %s lists\n%q\nwant\n%q", step, name, profile, got, want)
		}
	}
}

// Whatever happens to books and their IDs, both user stores list what each
// person last said about the book they meant.
//
// Each step is a few transactions, and an EnsureWork that meets another one
// starts over, so a run takes seconds.
func TestStateOfRandomBooksDB(t *testing.T) {
	for seed := range uint64(4) {
		t.Run(fmt.Sprintf("seed %d", seed), func(t *testing.T) {
			w := newStateWorld(t, seed)
			for step := range 45 {
				switch n := w.rng.IntN(20); {
				case n < 6:
					w.claimAnother()
				case n < 9:
					w.passOn()
				case n < 10:
					w.newEdition()
				case n < 12 && len(w.editions) > 3:
					w.mergeItems()
				default:
					w.change()
				}
				if w.rng.IntN(4) == 0 {
					w.check(step, "database")
				}
				if w.rng.IntN(8) == 0 {
					w.check(step, "file")
				}
			}
			for name := range w.stores {
				w.check(45, name)
			}
		})
	}
}
