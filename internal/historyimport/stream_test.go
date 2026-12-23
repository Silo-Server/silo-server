package historyimport

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
)

// peakHeapDuring returns the most heap in use, sampled while fn runs, after a
// collection, so garbage awaiting collection does not count.
func peakHeapDuring(fn func(sample func())) uint64 {
	var peak uint64
	sample := func() {
		runtime.GC()
		var stats runtime.MemStats
		runtime.ReadMemStats(&stats)
		peak = max(peak, stats.HeapAlloc)
	}
	sample()
	fn(sample)
	return peak
}

// syntheticSource serves a synthetic source of total watched items. Each page is
// generated on request, so the fake's own memory does not grow with total.
type syntheticSource struct {
	total int
	// episodesPerSeries is how many consecutive episodes share a series; zero
	// cycles through 2000 series.
	episodesPerSeries int
	// seriesTitleBytes is the length of every series title.
	seriesTitleBytes int
	// plexMoviesWithoutIDs lists Plex movies that carry no external ids, which
	// the admin history looks up one by one.
	plexMoviesWithoutIDs bool
}

func (s syntheticSource) series(i int) int {
	if s.episodesPerSeries > 0 {
		return i / s.episodesPerSeries
	}
	return i % 2000
}

func (s syntheticSource) slice(start, limit int) (int, int) {
	start = min(max(start, 0), s.total)
	return start, min(start+limit, s.total)
}

func (s syntheticSource) plexHandler(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "application/json")
	q := r.URL.Query()
	switch {
	case r.URL.Path == "/library/sections":
		_, _ = io.WriteString(w, `{"MediaContainer":{"Directory":[{"key":"1","type":"show","title":"TV"}]}}`)
	case strings.HasPrefix(r.URL.Path, "/library/metadata/"):
		parts := strings.Split(strings.TrimPrefix(r.URL.Path, "/library/metadata/"), ",")
		title := strings.Repeat("s", s.seriesTitleBytes)
		var items []string
		for _, key := range parts {
			items = append(items, fmt.Sprintf(`{"ratingKey":%q,"type":"show","title":%q,"year":2001,"Guid":[{"id":"tvdb://%s"}]}`, key, title, key))
		}
		_, _ = fmt.Fprintf(w, `{"MediaContainer":{"Metadata":[%s]}}`, strings.Join(items, ","))
	case q.Get("inProgress") == "1", q.Get(plexFilterRated) != "":
		_, _ = io.WriteString(w, `{"MediaContainer":{"totalSize":0,"Metadata":[]}}`)
	default:
		offset, _ := strconv.Atoi(q.Get("X-Plex-Container-Start"))
		size, _ := strconv.Atoi(q.Get("X-Plex-Container-Size"))
		s.plexPage(w, r, offset, size)
	}
}

// A title large enough to distinguish retained records from a few live pages.
var syntheticEpisodeTitle = strings.Repeat("episode ", 64)

func (s syntheticSource) plexPage(w http.ResponseWriter, _ *http.Request, offset, size int) {
	start, end := s.slice(offset, size)
	_, _ = fmt.Fprintf(w, `{"MediaContainer":{"totalSize":%d,"Metadata":[`, s.total)
	for i := start; i < end; i++ {
		if i > start {
			_, _ = io.WriteString(w, ",")
		}
		if s.plexMoviesWithoutIDs {
			_, _ = fmt.Fprintf(w, `{"ratingKey":"%d","type":"movie","title":"Movie","duration":1000,"viewCount":1,"lastViewedAt":1700000000,"viewedAt":1700000000}`, i+1)
			continue
		}
		_, _ = fmt.Fprintf(w, `{"ratingKey":"%d","type":"episode","title":%q,"grandparentTitle":"Show","grandparentRatingKey":"%d","parentIndex":1,"index":%d,"duration":1000,"viewCount":1,"lastViewedAt":1700000000,"viewedAt":1700000000,"Guid":[{"id":"tvdb://%d"}]}`, i+1, syntheticEpisodeTitle, s.series(i)+1000000, i+1, i+1)
	}
	_, _ = io.WriteString(w, `]}}`)
}

func (s syntheticSource) adminHandler(w http.ResponseWriter, r *http.Request) {
	if strings.HasPrefix(r.URL.Path, "/status/sessions/history") {
		w.Header().Set("Content-Type", "application/json")
		q := r.URL.Query()
		offset, _ := strconv.Atoi(q.Get("X-Plex-Container-Start"))
		size, _ := strconv.Atoi(q.Get("X-Plex-Container-Size"))
		s.plexPage(w, r, offset, size)
		return
	}
	s.plexHandler(w, r)
}

func (s syntheticSource) mediaBrowserItems(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "application/json")
	q := r.URL.Query()
	if ids := q.Get("Ids"); ids != "" {
		name := strings.Repeat("s", s.seriesTitleBytes)
		var items []string
		for _, id := range strings.Split(ids, ",") {
			items = append(items, fmt.Sprintf(`{"Id":%q,"Type":"Series","Name":%q,"ProviderIds":{"Tvdb":"1"},"UserData":{"UnplayedItemCount":1}}`, id, name))
		}
		_, _ = fmt.Fprintf(w, `{"Items":[%s]}`, strings.Join(items, ","))
		return
	}
	if q.Get("Filters") != "IsPlayed" {
		_, _ = io.WriteString(w, `{"Items":[],"TotalRecordCount":0}`)
		return
	}
	offset, _ := strconv.Atoi(q.Get("StartIndex"))
	limit, _ := strconv.Atoi(q.Get("Limit"))
	start, end := s.slice(offset, limit)
	_, _ = fmt.Fprintf(w, `{"TotalRecordCount":%d,"Items":[`, s.total)
	for i := start; i < end; i++ {
		if i > start {
			_, _ = io.WriteString(w, ",")
		}
		_, _ = fmt.Fprintf(w, `{"Id":"item-%d","Name":%q,"Type":"Episode","SeriesId":"series-%d","SeriesName":"Show","ParentIndexNumber":1,"IndexNumber":%d,"RunTimeTicks":1000000000,"UserData":{"Played":true,"PlayCount":1,"LastPlayedDate":"2026-09-02T00:00:00Z"},"ProviderIds":{"Tvdb":"%d"}}`, i, syntheticEpisodeTitle, s.series(i), i+1, i)
	}
	_, _ = io.WriteString(w, `]}`)
}

// syntheticProviders builds every provider against a syntheticSource.
var syntheticProviders = []struct {
	name    string
	handler func(syntheticSource) http.HandlerFunc
	make    func(url string) Provider
}{
	{"plex", func(s syntheticSource) http.HandlerFunc { return s.plexHandler },
		func(url string) Provider {
			return NewPlexServerProvider(newUnthrottledPlexClient(), []string{url}, "t")
		}},
	{"plex admin", func(s syntheticSource) http.HandlerFunc { return s.adminHandler },
		func(url string) Provider { return NewPlexAdminProvider(newUnthrottledPlexClient(), url, "t", "1") }},
	{"emby", func(s syntheticSource) http.HandlerFunc { return s.mediaBrowserItems },
		func(url string) Provider {
			client := NewEmbyClient()
			client.limiter = nil
			return NewEmbyProvider(client, embyLocalAuth{BaseURL: url, UserID: "u", AccessToken: "t"})
		}},
	{"jellyfin", func(s syntheticSource) http.HandlerFunc { return s.mediaBrowserItems },
		func(url string) Provider {
			return NewJellyfinProvider(newUnthrottledJellyfinClient(), jellyfinLocalAuth{BaseURL: url, UserID: "u", AccessToken: "t"})
		}},
}

// Watched records are released as pages are applied. Plex admin also keeps
// compact deduplication keys. Run serially so heap samples include little
// unrelated activity.
func TestProviderPeakHeapIsIndependentOfHistorySize(t *testing.T) {
	ctx := trustLoopback(context.Background())
	for _, tc := range syntheticProviders {
		t.Run(tc.name, func(t *testing.T) {
			peak := func(total int) (uint64, int) {
				server := httptest.NewServer(tc.handler(syntheticSource{total: total}))
				defer server.Close()
				delivered := 0
				heap := peakHeapDuring(func(sample func()) {
					err := tc.make(server.URL).Stream(withRunBudget(ctx), nil, func(batch RecordBatch) error {
						delivered += len(batch.Records)
						if len(batch.Records) > 0 && (delivered == total || delivered%5_000 < len(batch.Records)) {
							sample()
						}
						return nil
					})
					if err != nil {
						t.Fatal(err)
					}
				})
				return heap, delivered
			}
			const smallHistory, largeHistory = 2_000, 25_000
			small, n := peak(smallHistory)
			if n != smallHistory {
				t.Fatalf("delivered %d of %d", n, smallHistory)
			}
			large, n := peak(largeHistory)
			if n != largeHistory {
				t.Fatalf("delivered %d of %d", n, largeHistory)
			}
			t.Logf("peak heap: %d records=%d MiB, %d records=%d MiB", smallHistory, small>>20, largeHistory, large>>20)
			if large > small+5<<20 {
				t.Fatalf("peak heap grew with history: %d records=%d MiB, %d records=%d MiB", smallHistory, small>>20, largeHistory, large>>20)
			}
		})
	}
}

// What a run looks up counts against the memory it may keep, so a source that
// answers with heavy series ends the run instead of filling the lookup cache or a
// single page's lookup. Everything is released once it is dropped, or a large
// library would run out of room.
func TestProviderLookupsCountAsRetained(t *testing.T) {
	t.Parallel()
	const heavyTitle, room = 64 << 10, 1 << 20
	for _, tc := range []struct {
		name   string
		source syntheticSource
		room   int64
		// lookups is how many lookup requests a run that hits the limit makes.
		lookups int64
	}{
		{name: "heavy series across pages", source: syntheticSource{total: 4_000, episodesPerSeries: 64, seriesTitleBytes: heavyTitle}, room: room},
		// Two lookup requests' worth of series, of which the first is too much.
		{name: "heavy series on one page", source: syntheticSource{total: 2 * embyIDChunkSize, episodesPerSeries: 1, seriesTitleBytes: heavyTitle}, room: room, lookups: 1},
		{name: "more series than the cache holds", source: syntheticSource{total: 3 * seriesLookupCacheEntries, episodesPerSeries: 1, seriesTitleBytes: 16}, room: maxRunRetainedBytes},
		{name: "many items without ids", source: syntheticSource{total: 4_000, plexMoviesWithoutIDs: true, seriesTitleBytes: 1 << 10}, room: maxRunRetainedBytes},
	} {
		for _, provider := range syntheticProviders {
			t.Run(tc.name+"/"+provider.name, func(t *testing.T) {
				t.Parallel()
				var lookups atomic.Int64
				handler := provider.handler(tc.source)
				server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					if r.URL.Query().Has("Ids") || strings.HasPrefix(r.URL.Path, "/library/metadata/") {
						lookups.Add(1)
					}
					handler(w, r)
				}))
				defer server.Close()
				ctx := withRunBudget(trustLoopback(t.Context()))
				budget := runBudgetFrom(ctx)
				start := maxRunRetainedBytes - tc.room
				budget.retained = start
				err := provider.make(server.URL).Stream(ctx, nil, func(RecordBatch) error { return nil })
				if tc.room == room {
					if got := exceededLimit(err); got != "run_retained_bytes" {
						t.Fatalf("Stream err = %v, want the retained-memory limit", err)
					}
					if tc.lookups > 0 && lookups.Load() != tc.lookups {
						t.Fatalf("source got %d lookup requests, want %d", lookups.Load(), tc.lookups)
					}
					return
				}
				if err != nil {
					t.Fatal(err)
				}
				if budget.retained != start {
					t.Fatalf("run still counts %d bytes as retained after the stream", budget.retained-start)
				}
			})
		}
	}
}

// A kept string can be a small part of a much longer one from the source. The run
// must hold only the part it kept, or what it holds has no limit.
func TestKeptSourceTextDropsTheRest(t *testing.T) {
	const pieces, padding = 32, 1 << 20
	padded := func(i int) string { return strconv.Itoa(i) + strings.Repeat(" ", padding) }
	ctx := withRunBudget(t.Context())
	drops := &fakeSeriesDrops{seriesOf: map[string]string{"episode": "series"}}
	shows := newImportedShows()
	guids := make([]PlexGuids, pieces)
	var summary ExecutionSummary
	// Past the logged samples, so the test does not log the long titles.
	applier := &runApplier{summary: &ExecutionSummary{Unmatched: maxUnmatchedLogSamples}}
	for name, keep := range map[string]func(i int) error{
		"plex guids": func(i int) error {
			return json.Unmarshal([]byte(strconv.Quote("tvdb://"+padded(i))), &guids[i])
		},
		"series links": func(i int) error {
			shows.add(ctx, drops, []importedEpisode{{itemID: "episode", sourceSeriesID: strings.TrimSpace(padded(i))}})
			return shows.failed
		},
		"warnings": func(i int) error {
			addRunWarning(&summary, padded(i))
			if want := min(i+1, maxStoredWarnings); len(summary.Warnings) != want {
				return fmt.Errorf("kept %d warnings, want %d", len(summary.Warnings), want)
			}
			return nil
		},
		"unmatched samples": func(i int) error {
			applier.recordUnmatched(Record{Kind: padded(i), Title: padded(i)}, missingProviderIDsReason)
			return nil
		},
	} {
		t.Run(name, func(t *testing.T) {
			liveHeap := func() uint64 { return peakHeapDuring(func(func()) {}) }
			before := liveHeap()
			for i := range pieces {
				if err := keep(i); err != nil {
					t.Fatal(err)
				}
			}
			if after := liveHeap(); after > before+4*padding {
				t.Fatalf("kept %d MiB for %d short strings", (after-before)>>20, pieces)
			}
		})
	}
	runtime.KeepAlive(guids)
	runtime.KeepAlive(shows)
	runtime.KeepAlive(applier)
	runtime.KeepAlive(&summary)
}

// The section list is read once and kept for the whole run.
func TestPlexSectionsCountAsRetained(t *testing.T) {
	t.Parallel()
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = fmt.Fprintf(w, `{"MediaContainer":{"Directory":[{"key":"1","type":"photo","title":%q}]}}`, strings.Repeat("t", 64<<10))
	}))
	defer server.Close()
	ctx := withRunBudget(trustLoopback(t.Context()))
	runBudgetFrom(ctx).retained = maxRunRetainedBytes - 32<<10
	err := NewPlexServerProvider(newUnthrottledPlexClient(), []string{server.URL}, "t").Stream(ctx, nil, func(RecordBatch) error { return nil })
	if got := exceededLimit(err); got != "run_retained_bytes" {
		t.Fatalf("Stream err = %v, want the retained-memory limit", err)
	}
}

// Every episode's reason repeats its show's ids, so one page must not be able to
// multiply a long id. A lookup error names the keys it asked for.
func TestLongSourceIDsAreNotRepeated(t *testing.T) {
	t.Parallel()
	const maxText = 2 << 10
	long := strings.Repeat("1", 65)
	series := embyItem{ProviderIDs: map[string]string{"Tvdb": long, "Tmdb": "42"}}
	if got := normalizeEmbyItem(embyItem{Type: "Episode"}, series); got.SeriesTVDBID != "" || got.SeriesTMDBID != "42" {
		t.Fatalf("series ids = %q and %q, want only the TMDB id", got.SeriesTVDBID, got.SeriesTMDBID)
	}
	if hasMatchablePlexGuid(PlexGuids{{ID: "tvdb://" + long}}) {
		t.Fatal("a Plex id too long to be real was kept")
	}
	if got := episodeRangeRecords(Record{Kind: KindEpisode, Played: true}, strings.Repeat("i", 1<<10), 1, 2); len(got) != 1 {
		t.Fatalf("copied a 1 KiB item id into %d records, want 1", len(got))
	}

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusInternalServerError)
	}))
	defer server.Close()
	var streak int
	sweep, err := newUnthrottledPlexClient().fetchMetadataByKey(trustLoopback(t.Context()), server.URL, "t", []string{strings.Repeat("k", 2*maxText)}, &streak)
	if err != nil {
		t.Fatal(err)
	}
	if sweep.firstErr == nil || len(sweep.firstErr.Error()) > maxText {
		t.Fatalf("lookup error = %.80v..., want one cut to %d bytes", sweep.firstErr, maxText)
	}
}

// A failed lookup only costs a side listing its series, and the run goes on, so
// the chunks read before the failure must stop counting as retained.
func TestFetchItemsByIDsReleasesOnFailure(t *testing.T) {
	t.Parallel()
	ids := make([]string, 2*embyIDChunkSize)
	for i := range ids {
		ids[i] = strconv.Itoa(i)
	}
	for name, fetch := range map[string]func(ctx context.Context, url string) error{
		"emby": func(ctx context.Context, url string) error {
			_, err := newUnthrottledEmbyClient().FetchItemsByIDs(ctx, embyLocalAuth{BaseURL: url, UserID: "u", AccessToken: "t"}, ids, "Series")
			return err
		},
		"jellyfin": func(ctx context.Context, url string) error {
			_, err := newUnthrottledJellyfinClient().FetchItemsByIDs(ctx, jellyfinLocalAuth{BaseURL: url, UserID: "u", AccessToken: "t"}, ids, "Series")
			return err
		},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			var retainedByFirst int64
			ctx := withRunBudget(trustLoopback(t.Context()))
			budget := runBudgetFrom(ctx)
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if !strings.HasPrefix(r.URL.Query().Get("Ids"), "0,") {
					budget.mu.Lock()
					retainedByFirst = budget.retained
					budget.mu.Unlock()
					w.WriteHeader(http.StatusInternalServerError)
					return
				}
				syntheticSource{}.mediaBrowserItems(w, r)
			}))
			defer server.Close()
			if err := fetch(ctx, server.URL); err == nil {
				t.Fatal("lookup succeeded, want the second chunk's failure")
			}
			if retainedByFirst == 0 || budget.retained != 0 {
				t.Fatalf("retained %d bytes for the first chunk and %d after the failure, want some and none", retainedByFirst, budget.retained)
			}
		})
	}
}

// A resumed admin import reads earlier pages again to learn which items it has
// imported, so an older play past the checkpoint stays out of history.
func TestPlexAdminResumeKeepsOlderPlaysOut(t *testing.T) {
	t.Parallel()
	rows := []string{
		`{"ratingKey":"1","type":"movie","viewedAt":300,"Guid":[{"id":"tmdb://1"}]}`,
		`{"ratingKey":"1","type":"movie","viewedAt":200,"Guid":[{"id":"tmdb://1"}]}`,
		`{"ratingKey":"2","type":"movie","viewedAt":100,"Guid":[{"id":"tmdb://2"}]}`,
	}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		start, _ := strconv.Atoi(r.URL.Query().Get("X-Plex-Container-Start"))
		w.Header().Set("Content-Type", "application/json")
		_, _ = fmt.Fprintf(w, `{"MediaContainer":{"totalSize":%d,"Metadata":[%s]}}`, len(rows), rows[start])
	}))
	t.Cleanup(server.Close)

	var got []string
	provider := NewPlexAdminProvider(newUnthrottledPlexClient(), server.URL, "t", "1")
	err := provider.Stream(trustLoopback(context.Background()), &StreamPosition{Stage: plexStageHistory, Offset: 1}, func(batch RecordBatch) error {
		for _, record := range batch.Records {
			got = append(got, record.ExternalID)
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 1 || got[0] != "2" {
		t.Fatalf("records = %v, want only the item first seen past the checkpoint", got)
	}
}

// A Plex import carries the account's ratings on its watch records and then
// lists the rated movies and shows, so a title rated without being watched
// still arrives. A rated movie a watch listing delivered is a repeat, unless
// that listing failed in this run. A resume at the watchlist goes on into the
// rated listing, and a resume inside it skips the stages before it.
func TestPlexStreamDeliversRatings(t *testing.T) {
	t.Parallel()
	listings := map[string]string{
		"watched/1":     `{"ratingKey":"a","type":"movie","title":"Watched","viewCount":1,"lastViewedAt":1700000000,"userRating":7.6,"lastRatedAt":1690000000,"Guid":[{"id":"tmdb://1"}]}`,
		"watched/4":     `{"ratingKey":"e","type":"episode","title":"Pilot","grandparentRatingKey":"s","parentIndex":1,"index":1,"viewCount":1,"lastViewedAt":1700000000,"userRating":6,"Guid":[{"id":"tvdb://5"}]}`,
		"in-progress/1": `{"ratingKey":"d","type":"movie","title":"Started","viewOffset":60000,"duration":120000,"lastViewedAt":1700000000,"userRating":5,"Guid":[{"id":"tmdb://4"}]}`,
		"rated/1": `{"ratingKey":"a","type":"movie","title":"Watched","viewCount":1,"userRating":7.6,"lastRatedAt":1690000000,"Guid":[{"id":"tmdb://1"}]},` +
			`{"ratingKey":"b","type":"movie","title":"Unwatched","userRating":4,"Guid":[{"id":"tmdb://2"}]},` +
			`{"ratingKey":"c","type":"movie","title":"Unrated","Guid":[{"id":"tmdb://3"}]},` +
			`{"ratingKey":"d","type":"movie","title":"Started","viewOffset":60000,"userRating":5,"Guid":[{"id":"tmdb://4"}]}`,
		"rated/2": `{"ratingKey":"s","type":"show","title":"Show","userRating":9,"lastRatedAt":1690000000,"Guid":[{"id":"tvdb://4"}]}`,
	}
	// failing names the listing that answers HTTP 500, such as "watched/1".
	var failing atomic.Value
	failing.Store("")
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch {
		case r.URL.Path == "/library/sections":
			_, _ = io.WriteString(w, `{"MediaContainer":{"Directory":[{"key":"1","type":"movie","title":"Movies"},{"key":"2","type":"show","title":"TV"}]}}`)
			return
		case strings.HasPrefix(r.URL.Path, "/library/metadata/"):
			_, _ = io.WriteString(w, `{"MediaContainer":{"Metadata":[{"ratingKey":"s","type":"show","title":"Show","Guid":[{"id":"tvdb://4"}]}]}}`)
			return
		}
		q := r.URL.Query()
		var name string
		switch {
		case q.Get(plexFilterWatched) == "0":
			name = "watched/" + q.Get("type")
		case q.Get(plexFilterInProgress) == "1":
			name = "in-progress/" + q.Get("type")
		case q.Get(plexFilterRated) == "0":
			name = "rated/" + q.Get("type")
		}
		if name == failing.Load() {
			w.WriteHeader(http.StatusInternalServerError)
			return
		}
		listing := listings[name]
		_, _ = fmt.Fprintf(w, `{"MediaContainer":{"totalSize":%d,"Metadata":[%s]}}`, strings.Count(listing, "ratingKey"), listing)
	}))
	t.Cleanup(server.Close)
	stream := func(from *StreamPosition) []Record {
		t.Helper()
		var records []Record
		provider := NewPlexServerProvider(newUnthrottledPlexClient(), []string{server.URL}, "t")
		err := provider.Stream(trustLoopback(context.Background()), from, func(batch RecordBatch) error {
			records = append(records, batch.Records...)
			return nil
		})
		if err != nil {
			t.Fatal(err)
		}
		return records
	}
	// rating is what a record says about its rating; ratedAt is in Unix
	// seconds, 0 when the source gave no time.
	type rating struct {
		id, kind                string
		score                   int
		ratedAt                 int64
		noWatchState, repeating bool
	}
	ratingsOf := func(records []Record) []rating {
		out := make([]rating, 0, len(records))
		for _, r := range records {
			var ratedAt int64
			if r.RatedAt != nil {
				ratedAt = r.RatedAt.Unix()
			}
			out = append(out, rating{r.ExternalID, r.Kind, r.Rating, ratedAt, r.NoWatchState, r.RepeatOfWatch})
		}
		return out
	}
	watchedA := rating{"a", KindMovie, 8, 1690000000, false, false}
	startedD := rating{"d", KindMovie, 5, 0, false, false}
	episode := rating{"e", KindEpisode, 6, 0, false, false}
	unwatchedB := rating{"b", KindMovie, 4, 0, true, false}
	show := rating{"s", KindSeries, 9, 1690000000, true, false}
	ratedA := func(repeating bool) rating { return rating{"a", KindMovie, 8, 1690000000, true, repeating} }
	ratedD := func(repeating bool) rating { return rating{"d", KindMovie, 5, 0, true, repeating} }
	want := []rating{watchedA, startedD, episode, ratedA(true), unwatchedB, ratedD(true), show}
	if got := ratingsOf(stream(nil)); !slices.Equal(got, want) {
		t.Fatalf("records = %+v, want %+v", got, want)
	}
	// A checkpoint saved before the rated stage existed continues into it. The
	// resumed run did not read the watch listings, so it takes them as read.
	if got := ratingsOf(stream(&StreamPosition{Stage: plexStageWatchlist})); !slices.Equal(got, want[3:]) {
		t.Fatalf("records resumed at the watchlist = %+v, want the rated stage's", got)
	}
	if got := ratingsOf(stream(&StreamPosition{Stage: plexStageRated, Section: "2"})); !slices.Equal(got, []rating{show}) {
		t.Fatalf("resumed records = %+v, want only the rated show", got)
	}
	// A watch listing that failed delivered nothing, so a rated movie it holds
	// arrives first in the rated stage and counts as new.
	for _, tc := range []struct {
		failing string
		want    []rating
	}{
		{"watched/1", []rating{startedD, episode, ratedA(false), unwatchedB, ratedD(true), show}},
		{"in-progress/1", []rating{watchedA, episode, ratedA(true), unwatchedB, ratedD(false), show}},
	} {
		failing.Store(tc.failing)
		if got := ratingsOf(stream(nil)); !slices.Equal(got, tc.want) {
			t.Fatalf("records with %s failing = %+v, want %+v", tc.failing, got, tc.want)
		}
	}
}
