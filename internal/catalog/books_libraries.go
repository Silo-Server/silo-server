package catalog

import (
	"context"
	"log/slog"
	"slices"
	"sync/atomic"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/Silo-Server/silo-server/internal/librarykind"
)

// catalogFact is something about the whole catalog that queries are built by,
// and that would cost too much to ask before each of them. A node reads it again
// from time to time, in the background, when a query wants it.
//
// A fact decides what a query costs. It may leave out rows for as long as it is
// out of date, but must never show one that should be hidden.
type catalogFact[T any] struct {
	name string // for the log, as in "the libraries that hold books"
	read func(context.Context, *pgxpool.Pool) (T, error)
	// refreshAfter is the age at which it is read again, and maxAge the age past
	// which it is not known: another node may have changed the catalog since.
	refreshAfter, maxAge time.Duration

	known   atomic.Pointer[catalogFactValue[T]]
	loading atomic.Bool
}

type catalogFactValue[T any] struct {
	value T
	// revision is the folderReadRevision before the read, which every change of
	// a library on this node raises.
	revision uint64
	readAt   time.Time
}

// catalogFactTimeout bounds one read of a fact.
const catalogFactTimeout = 10 * time.Second

// catalogFactsPool is the database the facts are about, nil in a process that
// does not call TrackBooksLibraries. No fact is known there.
var catalogFactsPool atomic.Pointer[pgxpool.Pool]

// booksLibraries has an entry for each library: whether it is a books library,
// the only kind that holds books. Judging a book by its editions takes joins that
// double the time to count a large movies library, so ApplyItemAccess leaves them
// out, and books altogether, where no library of a read is one. A library that
// turned into a books library on another node a moment ago shows its books late.
var booksLibraries = catalogFact[map[int]bool]{
	name: "the libraries that hold books", refreshAfter: 15 * time.Second, maxAge: time.Minute,
	read: func(ctx context.Context, pool *pgxpool.Pool) (map[int]bool, error) {
		rows, err := pool.Query(ctx, `SELECT id, type FROM media_folders`)
		if err != nil {
			return nil, err
		}
		libraries := map[int]bool{}
		var id int
		var kind string
		_, err = pgx.ForEachRow(rows, []any{&id, &kind}, func() error {
			libraries[id] = librarykind.IsBooks(kind)
			return nil
		})
		return libraries, err
	},
}

// looseEditions is whether an audiobook or ebook has no book: while the upgrade
// runs, or when one could not be linked. Otherwise a list of books need not look
// for them, which takes a pass over all editions. One that a scan added and has
// yet to link is missing from such a list until the next read.
var looseEditions = catalogFact[bool]{
	name: "the editions without a book", refreshAfter: time.Minute, maxAge: 2 * time.Minute,
	read: func(ctx context.Context, pool *pgxpool.Pool) (loose bool, err error) {
		err = pool.QueryRow(ctx, `SELECT EXISTS (
			SELECT 1 FROM media_items mi
			WHERE mi.type = ANY($1) AND `+LinkedEditionExclusionWhere("mi")+` AND `+MangaChapterExclusionWhere("mi")+`
		)`, editionItemTypes).Scan(&loose)
		return loose, err
	},
}

// TrackBooksLibraries lets the queries of this process know which libraries of
// pool's database hold books. One that does not call it assumes that any may.
func TrackBooksLibraries(ctx context.Context, pool *pgxpool.Pool) {
	catalogFactsPool.Store(pool)
	booksLibraries.load(ctx, pool)
}

func (f *catalogFact[T]) load(ctx context.Context, pool *pgxpool.Pool) {
	ctx, cancel := context.WithTimeout(ctx, catalogFactTimeout)
	defer cancel()
	next := &catalogFactValue[T]{revision: folderReadRevision.Load(), readAt: time.Now()}
	var err error
	if next.value, err = f.read(ctx, pool); err != nil {
		slog.WarnContext(ctx, "reading a fact about the catalog", "component", "catalog", "fact", f.name, "error", err)
		return
	}
	f.known.Store(next)
}

// get returns the value, and whether it is known. It starts a read when the
// value is due for one.
func (f *catalogFact[T]) get() (value T, ok bool) {
	pool := catalogFactsPool.Load()
	if pool == nil {
		return value, false
	}
	known := f.known.Load()
	current := known != nil && known.revision == folderReadRevision.Load()
	if (!current || time.Since(known.readAt) > f.refreshAfter) && f.loading.CompareAndSwap(false, true) {
		go func() {
			defer f.loading.Store(false)
			f.load(context.Background(), pool)
		}()
	}
	if !current || time.Since(known.readAt) > f.maxAge {
		return value, false
	}
	return known.value, true
}

// withoutAbsentBooks is the filter for a read of items of types, empty for any,
// with books excluded when none of the libraries it allows holds any.
func (f AccessFilter) withoutAbsentBooks(types []string) AccessFilter {
	if rowsJudgedAmong(types, f) != everyRow && noneHoldsBooks(f.AllowedLibraryIDs) {
		f.ExcludedMediaTypes = append(slices.Clone(f.ExcludedMediaTypes), bookItemType)
	}
	return f
}

// OnlyBooks reports whether a list of items of types, empty for any, in libraryIDs,
// nil for all, can hold nothing but books and editions: by its types, or because
// every library of it is known to be a books library.
func OnlyBooks(types []string, libraryIDs []int) bool {
	if len(types) > 0 {
		return !slices.ContainsFunc(types, func(kind string) bool { return kind != bookItemType && !slices.Contains(editionItemTypes, kind) })
	}
	libraries, known := booksLibraries.get()
	return known && len(libraryIDs) > 0 && !slices.ContainsFunc(libraryIDs, func(id int) bool { return !libraries[id] })
}

// noneHoldsBooks reports whether it is known that no library of libraryIDs, nil
// for all of the server's, holds books.
func noneHoldsBooks(libraryIDs []int) bool {
	libraries, known := booksLibraries.get()
	if !known {
		return false
	}
	if libraryIDs == nil {
		for _, books := range libraries {
			if books {
				return false
			}
		}
		return true
	}
	return !slices.ContainsFunc(libraryIDs, func(id int) bool {
		books, listed := libraries[id]
		return books || !listed
	})
}
