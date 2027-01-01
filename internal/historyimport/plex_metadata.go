package historyimport

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"strings"
)

// plexMetadataSweep is the best-effort result of resolving many rating keys.
// Keys that failed or no longer exist are absent from items; firstErr names the
// first upstream failure so a systematic cause shows up in the run summary.
// aborted reports that the sweep gave up before reading every key.
type plexMetadataSweep struct {
	items    map[string]*PlexItem
	firstErr error
	aborted  bool
}

// release ends the run's retained-budget charge for the sweep's items.
func (s plexMetadataSweep) release(ctx context.Context) {
	for _, item := range s.items {
		releaseBytes(ctx, item.retainedSize())
	}
}

// plexMetadataFailureStreakLimit ends a sweep after this many consecutive batch
// failures that are not the deleted-key 404 case. A PMS that rejects or times out
// one batch answers the next one the same way, so a large sweep would otherwise
// spend one 30s client timeout per batch — over an hour for a few thousand keys —
// and resolve nothing, all while the run's heartbeat keeps it out of the stale sweep.
const plexMetadataFailureStreakLimit = 3

// fetchMetadataByKey resolves full metadata for each distinct key, in batches.
// Individual failures stay best-effort so other records can still import; context
// cancellation aborts the sweep, and so does a run of systematic batch failures.
// streak carries that run across calls, since a streamed import looks keys up a
// page at a time and one page rarely needs enough batches to reach the limit.
// The items are charged to the run's retained budget until the caller releases
// the sweep.
func (c *PlexClient) fetchMetadataByKey(ctx context.Context, baseURL, token string, keys []string, streak *int) (plexMetadataSweep, error) {
	sweep := plexMetadataSweep{items: make(map[string]*PlexItem, len(keys))}
	pending := uniqueNonEmpty(keys)
	noteErr := func(err error, keys []string) {
		err = errors.New(boundedText(err.Error()))
		slog.WarnContext(ctx, "plex history import: failed to fetch item metadata",
			"component", "historyimport", "rating_keys", boundedText(strings.Join(keys, ",")), "error", err)
		if sweep.firstErr == nil {
			sweep.firstErr = err
		}
	}

	for start := 0; start < len(pending); start += plexMetadataBatchSize {
		batch := pending[start:min(start+plexMetadataBatchSize, len(pending))]
		metas, err := c.FetchMetadataBatch(ctx, baseURL, token, batch)
		if err == nil {
			err = retainItems(ctx, metas)
		}
		if err == nil {
			*streak = 0
			for i := range metas {
				sweep.items[metas[i].RatingKey] = &metas[i]
			}
			continue
		}
		if ctx.Err() != nil {
			return plexMetadataSweep{}, ctx.Err()
		}
		// Unlike other failures, a source over the size limits fails the run.
		if errors.Is(err, ErrUpstreamResponseTooLarge) {
			return plexMetadataSweep{}, err
		}
		noteErr(err, batch)
		// Older PMS releases answered 404 for a whole batch when only one key was
		// deleted. Retry that case per key, but do not multiply systematic failures
		// such as authentication errors, outages, or timeouts into one request per item.
		if !isPlexHTTPStatus(err, http.StatusNotFound) {
			*streak++
			if *streak >= plexMetadataFailureStreakLimit {
				// Only an early stop that left keys unasked is worth reporting as
				// one; the same streak ending on the last batch skipped nothing.
				sweep.aborted = start+plexMetadataBatchSize < len(pending)
				if sweep.aborted {
					slog.WarnContext(ctx, "plex history import: giving up on item metadata after repeated failures",
						"component", "historyimport", "consecutive_failures", *streak,
						"resolved", len(sweep.items), "requested", len(pending), "error", err)
				}
				return sweep, nil
			}
			continue
		}
		// A 404 means the server answered, so it breaks the run of failures even
		// though the keys it named are gone.
		*streak = 0
		if len(batch) == 1 {
			continue
		}
		for _, key := range batch {
			meta, err := c.FetchMetadata(ctx, baseURL, token, key)
			if err == nil && meta != nil {
				err = retainBytes(ctx, meta.retainedSize())
			}
			if err != nil {
				if ctx.Err() != nil {
					return plexMetadataSweep{}, ctx.Err()
				}
				if errors.Is(err, ErrUpstreamResponseTooLarge) {
					return plexMetadataSweep{}, err
				}
				noteErr(err, []string{key})
				continue
			}
			if meta != nil {
				sweep.items[key] = meta
			}
		}
	}
	return sweep, nil
}

// plexSeriesLookup resolves the shows episodes belong to, a page at a time
// through a fixed-size cache, so episodes can match on series ids plus
// season/episode numbers when they carry no usable ids of their own. It stops
// asking after a sweep gives up, so a broken server does not cost a run of
// timeouts on every page.
type plexSeriesLookup struct {
	client         *PlexClient
	baseURL, token string
	cache          *lookupCache[*PlexItem]
	asked, missing int
	firstErr       error
	aborted        bool
	failureStreak  int
}

func newPlexSeriesLookup(client *PlexClient, baseURL, token string) *plexSeriesLookup {
	return &plexSeriesLookup{client: client, baseURL: baseURL, token: token, cache: newLookupCache(seriesLookupCacheEntries, plexSeriesSize)}
}

// plexSeriesSize sizes a cached show, which is nil when Plex does not know it.
func plexSeriesSize(series *PlexItem) int64 {
	if series == nil {
		return 0
	}
	return series.retainedSize()
}

// resolve returns the shows for keys. The caller ends the page with the cache's
// releasePage.
func (l *plexSeriesLookup) resolve(ctx context.Context, keys []string) (map[string]*PlexItem, error) {
	result, pending, err := l.cache.startPage(ctx, keys)
	if err != nil || len(pending) == 0 || l.aborted {
		return result, err
	}
	sweep, err := l.client.fetchMetadataByKey(ctx, l.baseURL, l.token, pending, &l.failureStreak)
	if err != nil {
		return nil, err
	}
	defer sweep.release(ctx)
	l.asked += len(pending)
	if sweep.firstErr != nil {
		l.missing += len(pending) - len(sweep.items)
		if l.firstErr == nil {
			l.firstErr = sweep.firstErr
		}
	}
	if sweep.aborted || l.failureStreak >= plexMetadataFailureStreakLimit {
		l.aborted = true
	}
	for _, key := range pending {
		// A failed key is not cached, so a later page can still resolve it.
		meta, ok := sweep.items[key]
		if !ok && sweep.firstErr != nil {
			continue
		}
		if ok {
			meta = &PlexItem{RatingKey: meta.RatingKey, Title: meta.Title, Year: meta.Year, Guid: meta.Guid}
		}
		if err := l.cache.put(ctx, result, key, meta); err != nil {
			return nil, err
		}
	}
	return result, nil
}

// warning summarizes the run's failed lookups, or "" when none failed.
func (l *plexSeriesLookup) warning() string {
	if l.missing == 0 || l.firstErr == nil {
		return ""
	}
	return fmt.Sprintf(warnPlexSeriesMetadataUnavailable+"; their episodes can only match on their own ids%s (first error: %v)",
		l.missing, l.asked, plexSweepAbortedSuffix(l.aborted), l.firstErr)
}

func uniqueNonEmpty(values []string) []string {
	seen := make(map[string]struct{}, len(values))
	out := make([]string, 0, len(values))
	for _, value := range values {
		if value == "" {
			continue
		}
		if _, ok := seen[value]; ok {
			continue
		}
		seen[value] = struct{}{}
		out = append(out, value)
	}
	return out
}
