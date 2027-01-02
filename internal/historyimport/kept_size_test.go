package historyimport

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"runtime"
	"strconv"
	"strings"
	"testing"
	"time"
)

// The lookup caches hold a fixed number of series for the whole run, and the
// source decides how large each one is. Without a size per series, a source with
// long titles fills the server's memory.
func TestLookedUpSeriesKeepABoundedSize(t *testing.T) {
	t.Parallel()
	const long, maxKept = 64 << 10, 1 << 10
	title, id := strings.Repeat("t", long), strings.Repeat("7", long)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.HasPrefix(r.URL.Path, "/library/metadata/") {
			_, _ = fmt.Fprintf(w, `{"MediaContainer":{"Metadata":[{"ratingKey":"1","type":"show","title":%q,"year":2001,"duration":9,"Guid":[{"id":"tvdb://%s"},{"id":"tmdb://42"},{"id":"other://%s"}]}]}}`, title, id, id)
			return
		}
		_, _ = fmt.Fprintf(w, `{"Items":[{"Id":"1","Type":%q,"Name":%q,"ProductionYear":2001,"ProviderIds":{"Tvdb":%q,"Tmdb":"42","Other":%q},"UserData":{"UnplayedItemCount":3}}]}`, title, title, id, id)
	}))
	t.Cleanup(server.Close)
	ctx := trustLoopback(t.Context())
	check := func(t *testing.T, size int64, record Record) {
		t.Helper()
		if size > maxKept {
			t.Errorf("series keeps %d bytes, want at most %d", size, maxKept)
		}
		if record.SeriesTitle == "" || record.SeriesYear != 2001 || record.SeriesTMDBID != "42" || record.SeriesTVDBID != "" {
			t.Errorf("episode got title of %d bytes, year %d, TMDB %q and a TVDB id of %d bytes; want a title, 2001, 42 and none",
				len(record.SeriesTitle), record.SeriesYear, record.SeriesTMDBID, len(record.SeriesTVDBID))
		}
	}
	t.Run("plex", func(t *testing.T) {
		got, err := newPlexSeriesLookup(newUnthrottledPlexClient(), server.URL, "t").resolve(ctx, []string{"1"})
		if err != nil || got["1"] == nil {
			t.Fatalf("resolve = %v, %v", got, err)
		}
		check(t, got["1"].retainedSize(), NormalizePlexItem(PlexItem{Type: KindEpisode}, got["1"]))
	})
	t.Run("emby", func(t *testing.T) {
		client := NewEmbyClient()
		client.limiter = nil
		got, err := client.FetchItemsByIDs(ctx, embyLocalAuth{BaseURL: server.URL, UserID: "u", AccessToken: "t"}, []string{"1"}, "Series")
		if err != nil || len(got) != 1 {
			t.Fatalf("lookup = %d items, %v", len(got), err)
		}
		if unplayed := got[0].UserData.UnplayedItemCount; unplayed == nil || *unplayed != 3 {
			t.Error("lost the unplayed count the Continue Watching pass reads")
		}
		check(t, got[0].retainedSize(), normalizeEmbyItem(embyItem{Type: "Episode"}, got[0]))
	})
	t.Run("jellyfin", func(t *testing.T) {
		got, err := newUnthrottledJellyfinClient().FetchItemsByIDs(ctx, jellyfinLocalAuth{BaseURL: server.URL, UserID: "u", AccessToken: "t"}, []string{"1"}, "Series")
		if err != nil || len(got) != 1 {
			t.Fatalf("lookup = %d items, %v", len(got), err)
		}
		check(t, got[0].retainedSize(), normalizeJellyfinItem(jellyfinItem{Type: "Episode"}, got[0]))
	})
}

// What a run keeps for its summary, and the ids it copies per episode, must not
// grow with the length of the source's text.
func TestKeptSourceTextIsCut(t *testing.T) {
	t.Parallel()
	long := strings.Repeat("x", 64<<10)
	applier := &runApplier{summary: &ExecutionSummary{Unmatched: maxUnmatchedLogSamples}}
	applier.recordUnmatched(Record{Kind: long, Title: long}, missingProviderIDsReason)
	addRunWarning(applier.summary, long)
	for name, kept := range map[string]struct {
		text  string
		limit int
	}{
		"sample title": {applier.summary.UnmatchedSamples[0].Title, maxKeptTitleBytes},
		"sample kind":  {applier.summary.UnmatchedSamples[0].Kind, maxKeptTitleBytes},
		"warning":      {applier.summary.Warnings[0], maxKeptTextBytes},
		"logged error": {warningLogError("emby", errors.New(long)), maxKeptTextBytes},
	} {
		if kept.text == "" || len(kept.text) > kept.limit {
			t.Errorf("%s keeps %d bytes, want 1 to %d", name, len(kept.text), kept.limit)
		}
	}
	if got := episodeRangeRecords(Record{Kind: KindEpisode, Played: true}, long, 1, 2); len(got) != 1 {
		t.Errorf("repeated a long item id across %d records, want 1", len(got))
	}
	cache := newLookupCache[int](1)
	if _, pending := cache.split([]string{long, "1"}); len(pending) != 1 {
		t.Errorf("looking up %d ids, want only the one of a real length", len(pending))
	}
	shows := newImportedShows()
	shows.add(t.Context(), &fakeSeriesDrops{seriesOf: map[string]string{"e": "s"}}, []importedEpisode{{itemID: "e", sourceSeriesID: long}})
	if shows.failed == nil {
		t.Error("kept a source series id too long to be real")
	}
}

// A failed lookup's error names every key it asked for and can quote the response.
// The run keeps the first one and logs each.
func TestPlexLookupErrorIsCut(t *testing.T) {
	t.Parallel()
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusInternalServerError)
	}))
	t.Cleanup(server.Close)
	var streak int
	sweep, err := newUnthrottledPlexClient().fetchMetadataByKey(trustLoopback(t.Context()), server.URL, "t", []string{strings.Repeat("k", 8<<10)}, &streak)
	if err != nil || sweep.firstErr == nil {
		t.Fatalf("lookup = %v, %v, want the failed batch's error", sweep.firstErr, err)
	}
	if got := len(sweep.firstErr.Error()); got > maxKeptTextBytes {
		t.Fatalf("kept a %d-byte error, want at most %d", got, maxKeptTextBytes)
	}
}

// Emby's Continue Watching row is read to its end, and its shows are held until
// the import finishes, outside the lookup cache. They must use the run's budget.
func TestEmbyRowSeriesCountAsRetained(t *testing.T) {
	t.Parallel()
	const shows, room = 200, 100 << 10 // room for the row's episodes, not for its shows
	name := strings.Repeat("n", 1<<10)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		ids := strings.Split(r.URL.Query().Get("Ids"), ",")
		var items []string
		switch {
		case ids[0] != "":
			for _, id := range ids {
				items = append(items, fmt.Sprintf(`{"Id":%q,"Type":"Series","Name":%q}`, id, name))
			}
		case strings.HasSuffix(r.URL.Path, embyEndpointResume):
			for i := range shows {
				items = append(items, fmt.Sprintf(`{"Id":"e%d","Type":"Episode","SeriesId":"s%d"}`, i, i))
			}
		}
		_, _ = fmt.Fprintf(w, `{"Items":[%s]}`, strings.Join(items, ","))
	}))
	t.Cleanup(server.Close)
	client := NewEmbyClient()
	client.limiter = nil
	ctx := withRunBudget(trustLoopback(t.Context()))
	runBudgetFrom(ctx).retained = maxRunRetainedBytes - room
	err := NewEmbyProvider(client, embyLocalAuth{BaseURL: server.URL, UserID: "u", AccessToken: "t"}).
		Stream(ctx, nil, func(RecordBatch) error { return nil })
	if got := exceededLimit(err); got != "run_retained_bytes" {
		t.Fatalf("Stream err = %v, want the retained-memory limit", err)
	}
}

// A held in-progress item is charged for its trimmed id, so it must not keep the
// padding the source sent around it. Not parallel, because it measures the heap.
func TestPlexGuidDropsItsPadding(t *testing.T) {
	const items, padding = 32, 1 << 20
	heap := func() uint64 {
		runtime.GC()
		var stats runtime.MemStats
		runtime.ReadMemStats(&stats)
		return stats.HeapAlloc
	}
	payload := []byte(strconv.Quote("tvdb://1" + strings.Repeat(" ", padding)))
	kept := make([]PlexGuids, items)
	before := heap()
	for i := range kept {
		if err := json.Unmarshal(payload, &kept[i]); err != nil {
			t.Fatal(err)
		}
	}
	if after := heap(); after > before+items*padding/4 {
		t.Fatalf("%d short ids hold %d MiB", items, (after-before)>>20)
	}
	runtime.KeepAlive(kept)
	runtime.KeepAlive(payload)
}

// A source can ignore the page size and send everything at once. Each visit looks
// up the page's series before it is applied, so the page must reach the import in
// parts, with every play once and one offset to resume from.
func TestOversizedPageIsAppliedInParts(t *testing.T) {
	t.Parallel()
	const plays = 2*plexPageSize + 1
	var items, history strings.Builder
	for i := range plays {
		if i > 0 {
			items.WriteByte(',')
			history.WriteByte(',')
		}
		_, _ = fmt.Fprintf(&items, `{"Id":"%d","Type":"Movie","UserData":{"Played":true,"LastPlayedDate":"2026-09-02T00:00:00Z"}}`, i)
		_, _ = fmt.Fprintf(&history, `{"ratingKey":"%d","type":"movie","viewCount":1,"viewedAt":9,"Guid":[{"id":"tmdb://1"}]}`, i)
	}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		q := r.URL.Query()
		switch {
		case r.URL.Path == "/library/sections":
			_, _ = io.WriteString(w, `{"MediaContainer":{"Directory":[{"key":"1","type":"movie","title":"Movies"}]}}`)
		case strings.Contains(r.URL.Path, "history"), q.Get(plexFilterWatched) != "":
			_, _ = fmt.Fprintf(w, `{"MediaContainer":{"totalSize":%d,"Metadata":[%s]}}`, plays, history.String())
		case q.Get("Filters") == "IsPlayed":
			_, _ = fmt.Fprintf(w, `{"TotalRecordCount":%d,"Items":[%s]}`, plays, items.String())
		default:
			_, _ = io.WriteString(w, `{}`)
		}
	}))
	t.Cleanup(server.Close)
	emby := NewEmbyClient()
	emby.limiter = nil
	since := time.Date(2026, 9, 1, 0, 0, 0, 0, time.UTC)
	jellyfinAuth := jellyfinLocalAuth{BaseURL: server.URL, UserID: "u", AccessToken: "t"}
	lookback := NewJellyfinProvider(newUnthrottledJellyfinClient(), jellyfinAuth)
	lookback.playedSince = &since
	for name, tc := range map[string]struct {
		provider Provider
		pageSize int
	}{
		"plex":              {NewPlexServerProvider(newUnthrottledPlexClient(), []string{server.URL}, "t"), plexPageSize},
		"plex admin":        {NewPlexAdminProvider(newUnthrottledPlexClient(), server.URL, "t", "1"), plexPageSize},
		"emby":              {NewEmbyProvider(emby, embyLocalAuth{BaseURL: server.URL, UserID: "u", AccessToken: "t"}), embyPageSize},
		"jellyfin":          {NewJellyfinProvider(newUnthrottledJellyfinClient(), jellyfinAuth), jellyfinPageSize},
		"jellyfin lookback": {lookback, jellyfinPageSize},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			seen := map[string]int{}
			err := tc.provider.Stream(trustLoopback(t.Context()), nil, func(batch RecordBatch) error {
				if len(batch.Records) > tc.pageSize {
					t.Errorf("one batch has %d records, want at most %d", len(batch.Records), tc.pageSize)
				}
				if batch.Resume.Offset != 0 {
					t.Errorf("a part resumes from offset %d, want the page's own 0", batch.Resume.Offset)
				}
				for _, record := range batch.Records {
					seen[record.ExternalID]++
				}
				return nil
			})
			if err != nil {
				t.Fatal(err)
			}
			for i := range plays {
				if id := strconv.Itoa(i); seen[id] != 1 {
					t.Fatalf("play %s was delivered %d times, want once", id, seen[id])
				}
			}
		})
	}
}

// Plex can leave the ids off an item's newest play and keep them on an older one.
// Applying an oversized page in parts must not separate the two.
func TestPlexAdminBorrowsIDsAcrossAnOversizedPage(t *testing.T) {
	t.Parallel()
	rows := []string{`{"ratingKey":"newest","type":"movie","viewedAt":9}`}
	for i := range plexPageSize {
		rows = append(rows, fmt.Sprintf(`{"ratingKey":"%d","type":"movie","viewedAt":8,"Guid":[{"id":"tmdb://1"}]}`, i))
	}
	rows = append(rows, `{"ratingKey":"newest","type":"movie","viewedAt":7,"Guid":[{"id":"tmdb://42"}]}`)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.HasPrefix(r.URL.Path, "/library/metadata/") {
			w.WriteHeader(http.StatusInternalServerError)
			return
		}
		_, _ = fmt.Fprintf(w, `{"MediaContainer":{"totalSize":%d,"Metadata":[%s]}}`, len(rows), strings.Join(rows, ","))
	}))
	t.Cleanup(server.Close)
	var got []Record
	err := NewPlexAdminProvider(newUnthrottledPlexClient(), server.URL, "t", "1").Stream(trustLoopback(t.Context()), nil, func(batch RecordBatch) error {
		for _, record := range batch.Records {
			if record.ExternalID == "newest" {
				got = append(got, record)
			}
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 1 || got[0].UpdatedAt.Unix() != 9 || got[0].TMDBID != "42" {
		t.Fatalf("records = %+v, want the newest play with the older play's id", got)
	}
}
