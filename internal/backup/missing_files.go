package backup

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"slices"
	"strings"
	"sync"
	"time"

	"golang.org/x/sync/errgroup"

	"github.com/Silo-Server/silo-server/internal/blobstore"
)

const (
	// missingHereConcurrency bounds the requests missingHere has in flight.
	missingHereConcurrency = 8
	// missingHereListFrom is how many files missingHere checks one by one
	// before it lists a remote store instead. A remote store answers a check
	// in tens of milliseconds, and a server with tens of thousands of
	// uploaded images has about four files for each.
	missingHereListFrom = 2000
	// missingHereConfirm is how many files a listing lacks, in each of its
	// ranges, missingHere confirms with Stat before it believes the rest.
	missingHereConfirm = 100
	// missingHerePage is the objects one listing request asks for, the most
	// S3 answers at once.
	missingHerePage = 1000
)

// missingHereListTimeout bounds the listing, so a store that answers it slowly
// or never leaves time to check several thousand files one by one before the
// web app stops waiting. A variable so tests can lower it.
var missingHereListTimeout = 30 * time.Second

// missingHere lists the keys missing from the named store, in key order. A
// server without that store has none of them. A few keys, and any on a local
// store, are checked with Stat; many on an S3 store are looked up in its
// listing, and what the listing cannot settle is checked with Stat.
func (s *Service) missingHere(ctx context.Context, storeName string, keys []string) ([]string, error) {
	keys = slices.Clone(keys)
	slices.Sort(keys)
	keys = slices.Compact(keys)
	store := s.stores[storeName]
	if store == nil {
		return keys, nil
	}
	if len(keys) < missingHereListFrom || !strings.HasPrefix(store.Identity(), blobstore.BackendS3+"|") {
		return statMissing(ctx, store, keys)
	}
	absent, unlisted := listMissing(ctx, store, keys)
	// A listing that left out objects the store has must not report them
	// missing: Stat confirms the first of each range, and all when one of
	// those is there.
	var confirm, rest []string
	for _, r := range absent {
		n := min(len(r), missingHereConfirm)
		confirm, rest = append(confirm, r[:n]...), append(rest, r[n:]...)
	}
	missing, err := statMissing(ctx, store, confirm)
	if err != nil {
		return nil, err
	}
	if len(missing) < len(confirm) {
		unlisted = append(unlisted, rest...)
	} else {
		missing = append(missing, rest...)
	}
	more, err := statMissing(ctx, store, unlisted)
	if err != nil {
		return nil, err
	}
	missing = append(missing, more...)
	slices.Sort(missing)
	return missing, nil
}

// statMissing lists the keys Stat does not find, in the order given. The
// first check that fails for another reason stops the rest and is returned.
func statMissing(ctx context.Context, store blobstore.Store, keys []string) ([]string, error) {
	gone := make([]bool, len(keys))
	g, gctx := errgroup.WithContext(ctx)
	g.SetLimit(missingHereConcurrency)
	for i, key := range keys {
		if gctx.Err() != nil {
			break
		}
		g.Go(func() error {
			_, err := store.Stat(gctx, key)
			gone[i] = errors.Is(err, blobstore.ErrNotFound)
			if err != nil && !gone[i] {
				return fmt.Errorf("checking %s here: %w", key, err)
			}
			return nil
		})
	}
	if err := g.Wait(); err != nil {
		return nil, err
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	var missing []string
	for i, key := range keys {
		if gone[i] {
			missing = append(missing, key)
		}
	}
	return missing, nil
}

// listMissing looks keys, sorted and distinct, up in the store's listing. It
// splits them into missingHereConcurrency ranges listed at once, and returns
// the ones the listing does not have, by range, and the ones a listing that
// failed or passed missingHereListTimeout did not reach.
func listMissing(ctx context.Context, store blobstore.Store, keys []string) (absent [][]string, unlisted []string) {
	listCtx, cancel := context.WithTimeout(ctx, missingHereListTimeout)
	defer cancel()
	size := (len(keys) + missingHereConcurrency - 1) / missingHereConcurrency
	ranges := slices.Collect(slices.Chunk(keys, size))
	absent = make([][]string, len(ranges))
	undecided := make([][]string, len(ranges))
	errs := make([]error, len(ranges))
	var wg sync.WaitGroup
	for i, r := range ranges {
		wg.Go(func() { absent[i], undecided[i], errs[i] = absentFromListing(listCtx, store, r) })
	}
	wg.Wait()
	unlisted = slices.Concat(undecided...)
	if err := errors.Join(errs...); err != nil && ctx.Err() == nil {
		slog.WarnContext(ctx, "listing storage to compare uploaded images did not finish; checking files one by one", "component", "backup", "files", len(unlisted), "error", err)
	}
	return absent, unlisted
}

// absentFromListing pages through the listing where keys, sorted and
// distinct, would be, and returns the ones not in it, and with an error the
// ones it did not decide. Each page starts at the directory of the first key
// not decided yet, so pages holding none of them are skipped.
func absentFromListing(ctx context.Context, store blobstore.Store, keys []string) (absent, undecided []string, err error) {
	all := keys
	prefix := sharedDirectory(keys[0], keys[len(keys)-1])
	after := ""
	for len(keys) > 0 {
		after = max(after, keys[0][:strings.LastIndexByte(keys[0], '/')+1])
		page, next, err := store.List(ctx, prefix, after, missingHerePage)
		if err != nil {
			return absent, keys, err
		}
		for _, obj := range page {
			// Keys out of order, or from before the page's start, are not
			// the listing asked for: a key it skips may still be stored.
			if obj.Key <= after {
				return nil, all, fmt.Errorf("the listing returned %s after %s", obj.Key, after)
			}
			after = obj.Key
			n, listed := slices.BinarySearch(keys, obj.Key)
			absent = append(absent, keys[:n]...)
			if listed {
				n++
			}
			keys = keys[n:]
		}
		if next == "" {
			return append(absent, keys...), nil, nil
		}
		if len(page) == 0 {
			return absent, keys, errors.New("the listing did not advance")
		}
	}
	return absent, nil, nil
}

// sharedDirectory is the deepest directory that holds both keys, without a
// trailing slash; empty when they share none.
func sharedDirectory(a, b string) string {
	n := 0
	for n < min(len(a), len(b)) && a[n] == b[n] {
		n++
	}
	return a[:max(strings.LastIndexByte(a[:n], '/'), 0)]
}
