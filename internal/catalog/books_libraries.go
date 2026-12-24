package catalog

import (
	"context"
	"fmt"
	"log/slog"
	"slices"
	"sync/atomic"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/Silo-Server/silo-server/internal/librarykind"
)

const (
	// booksLibrariesRefreshAfter is the age at which the known library types are
	// read again, by the next access rule that uses them.
	booksLibrariesRefreshAfter = 15 * time.Second
	// booksLibrariesMaxAge is the age past which they say nothing. Another node
	// may have changed a library since.
	booksLibrariesMaxAge = time.Minute
	// booksLibrariesLoadTimeout bounds one read of them.
	booksLibrariesLoadTimeout = 5 * time.Second
)

// booksLibraries knows the libraries that TrackBooksLibraries reads.
var booksLibraries booksLibraryTracker

// booksLibraryTracker remembers which libraries are books libraries, the only
// ones that hold books. Judging a book by its editions takes joins that double
// the time to count a large movies library, so ApplyItemAccess leaves them out
// where no library of a read is one.
//
// What it says decides only the cost and never shows a hidden book. Where it
// says there are none, a read excludes books altogether. A library that turned
// into a books library on another node a moment ago shows its books late, and a
// library it does not know may hold books.
type booksLibraryTracker struct {
	pool    atomic.Pointer[pgxpool.Pool]
	known   atomic.Pointer[booksLibrarySnapshot]
	loading atomic.Bool
}

type booksLibrarySnapshot struct {
	// holdsBooks has an entry for each library.
	holdsBooks map[int]bool
	// revision is the folderReadRevision before the read, which every change of
	// a library on this node raises.
	revision uint64
	loadedAt time.Time
}

// TrackBooksLibraries lets the access rules know which libraries of pool's
// database hold books. A process that does not call it assumes that any may.
func TrackBooksLibraries(ctx context.Context, pool *pgxpool.Pool) {
	booksLibraries.pool.Store(pool)
	booksLibraries.load(ctx, pool)
}

func (t *booksLibraryTracker) load(ctx context.Context, pool *pgxpool.Pool) {
	ctx, cancel := context.WithTimeout(ctx, booksLibrariesLoadTimeout)
	defer cancel()
	snapshot := &booksLibrarySnapshot{holdsBooks: map[int]bool{}, revision: folderReadRevision.Load(), loadedAt: time.Now()}
	err := func() error {
		rows, err := pool.Query(ctx, `SELECT id, type FROM media_folders`)
		if err != nil {
			return err
		}
		defer rows.Close()
		for rows.Next() {
			var id int
			var kind string
			if err := rows.Scan(&id, &kind); err != nil {
				return err
			}
			snapshot.holdsBooks[id] = librarykind.IsBooks(kind)
		}
		return rows.Err()
	}()
	if err != nil {
		slog.WarnContext(ctx, "reading which libraries hold books", "component", "catalog", "error", fmt.Errorf("listing library types: %w", err))
		return
	}
	t.known.Store(snapshot)
}

// none reports whether it is known that no library of libraryIDs, nil for all
// of the server's, holds books.
func (t *booksLibraryTracker) none(libraryIDs []int) bool {
	pool := t.pool.Load()
	if pool == nil {
		return false
	}
	known := t.known.Load()
	current := known != nil && known.revision == folderReadRevision.Load()
	if (!current || time.Since(known.loadedAt) > booksLibrariesRefreshAfter) && t.loading.CompareAndSwap(false, true) {
		go func() {
			defer t.loading.Store(false)
			t.load(context.Background(), pool)
		}()
	}
	if !current || time.Since(known.loadedAt) > booksLibrariesMaxAge {
		return false
	}
	if libraryIDs == nil {
		for _, books := range known.holdsBooks {
			if books {
				return false
			}
		}
		return true
	}
	return !slices.ContainsFunc(libraryIDs, func(id int) bool {
		books, listed := known.holdsBooks[id]
		return books || !listed
	})
}

// withoutAbsentBooks is the filter for a read of items of types, empty for any,
// with books excluded when none of the libraries it allows holds any.
func (f AccessFilter) withoutAbsentBooks(types []string) AccessFilter {
	if rowsJudgedAmong(types, f) != everyRow && booksLibraries.none(f.AllowedLibraryIDs) {
		f.ExcludedMediaTypes = append(slices.Clone(f.ExcludedMediaTypes), bookItemType)
	}
	return f
}
