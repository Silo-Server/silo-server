package requests

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"reflect"
	"slices"
	"strconv"
	"sync"
	"testing"

	"github.com/Silo-Server/silo-server/internal/access"
	"github.com/Silo-Server/silo-server/internal/catalog"
	"github.com/Silo-Server/silo-server/internal/metadata/tmdb"
	"github.com/Silo-Server/silo-server/internal/userstore"
)

// creditsTMDBClient layers person credits onto the certification fake.
type creditsTMDBClient struct {
	certTMDBClient
	credits   []tmdb.PersonCredit
	err       error
	gotPerson int
	// byTVDB and byIMDb answer FindTMDBID, TVDB first: provider ID -> TMDB ID.
	byTVDB    map[string]int
	byIMDb    map[string]int
	findErr   error
	findCalls int
	// certFails fails the rating lookup of these TMDB IDs; certAsked records
	// every ID a rating was asked for.
	certFails map[int]bool
	// certMissing answers these TMDB IDs' rating lookups as not found.
	certMissing map[int]bool
	certMu      sync.Mutex
	certAsked   []int
}

func (f *creditsTMDBClient) GetCertification(ctx context.Context, mediaType string, id int) (string, error) {
	f.certMu.Lock()
	f.certAsked = append(f.certAsked, id)
	f.certMu.Unlock()
	if f.certFails[id] {
		return "", errors.New("tmdb unavailable")
	}
	if f.certMissing[id] {
		return "", fmt.Errorf("certification %d: %w", id, tmdb.ErrNotFound)
	}
	return f.certTMDBClient.GetCertification(ctx, mediaType, id)
}

func (f *creditsTMDBClient) FindTMDBID(_ context.Context, _ string, imdbID, tvdbID string) (int, error) {
	f.certMu.Lock()
	f.findCalls++
	f.certMu.Unlock()
	return cmp.Or(f.byTVDB[tvdbID], f.byIMDb[imdbID]), f.findErr
}

func (f *creditsTMDBClient) PersonCredits(_ context.Context, personID int) ([]tmdb.PersonCredit, error) {
	f.gotPerson = personID
	return f.credits, f.err
}

// listMissing reads a person's whole missing list as one page.
func listMissing(service *Service, viewer Viewer, tmdbPersonID int, mediaType MediaType) ([]PersonTitle, error) {
	page, err := service.PersonMissingTitles(context.Background(), viewer, PersonTitlesQuery{TMDBPersonID: tmdbPersonID, MediaType: mediaType})
	return page.Titles, err
}

func datedCredit(id int, mediaType, date string) tmdb.PersonCredit {
	credit := personCredit(id, mediaType, "Title "+strconv.Itoa(id), "Lead")
	credit.ReleaseDate = date
	return credit
}

func personCredit(id int, mediaType, title string, roles ...string) tmdb.PersonCredit {
	return tmdb.PersonCredit{MediaResult: tmdb.MediaResult{ID: id, MediaType: mediaType, Title: title}, Roles: roles}
}

func newPersonTitlesService(store *fakeStore, client *creditsTMDBClient, presence *fakePresence) *Service {
	service := NewService(store, client, presence)
	service.SetUserRepository(requestUserRepo{})
	service.SetGroupPolicyProvider(requestGroupProvider{group: &access.GroupPolicy{RequestsAllowed: true}})
	service.SetProfileStores(profileBlockStores{profiles: map[string]*userstore.Profile{
		"parent": {ID: "parent"},
		"kid":    {ID: "kid", RequestsBlocked: true},
	}})
	return service
}

type personTitleRow struct {
	TMDBID      int
	MediaType   MediaType
	Roles       []string
	Requestable bool
	Reason      string
}

func personTitleRows(titles []PersonTitle) []personTitleRow {
	rows := make([]personTitleRow, 0, len(titles))
	for _, title := range titles {
		rows = append(rows, personTitleRow{title.TMDBID, title.MediaType, title.Roles, title.Request.Requestable, title.Request.Reason})
	}
	return rows
}

// The missing list is the person's credits the library does not have, each
// with the request state the viewer would see on discovery. Turning requests
// off keeps the list and only takes the request action away.
func TestPersonMissingTitlesListsCreditsTheLibraryLacks(t *testing.T) {
	client := &creditsTMDBClient{credits: []tmdb.PersonCredit{
		personCredit(10, "movie", "Owned Movie", "Lead"),
		personCredit(20, "series", "Missing Series", "Guest", "Writer"),
		personCredit(30, "movie", "Missing Movie", "Director"),
	}}
	presence := &fakePresence{available: map[MediaType]map[int]bool{MediaTypeMovie: {10: true}}}

	for _, tc := range []struct {
		name    string
		enabled bool
		scope   MediaType
		want    []personTitleRow
	}{
		{"requests on", true, "", []personTitleRow{
			{30, MediaTypeMovie, []string{"Director"}, true, ""},
			{20, MediaTypeSeries, []string{"Guest", "Writer"}, true, ""},
		}},
		{"requests off", false, "", []personTitleRow{
			{30, MediaTypeMovie, []string{"Director"}, false, "requests_disabled"},
			{20, MediaTypeSeries, []string{"Guest", "Writer"}, false, "requests_disabled"},
		}},
		{"movies only", true, MediaTypeMovie, []personTitleRow{
			{30, MediaTypeMovie, []string{"Director"}, true, ""},
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			store := newFakeStore()
			store.settings.RequestsEnabled = tc.enabled
			service := newPersonTitlesService(store, client, presence)

			titles, err := listMissing(service, parentViewer, 1223786, tc.scope)
			if err != nil {
				t.Fatalf("PersonMissingTitles: %v", err)
			}
			if client.gotPerson != 1223786 {
				t.Fatalf("asked TMDB for person %d", client.gotPerson)
			}
			if got := personTitleRows(titles); !reflect.DeepEqual(got, tc.want) {
				t.Fatalf("titles =\n%+v\nwant\n%+v", got, tc.want)
			}
			// The library is matched by TMDB ID alone: a person page must not
			// ask TMDB for every credit's IMDb and TVDB IDs.
			if len(client.externalIDCalls) != 0 || client.findCalls != 0 {
				t.Fatalf("looked up external IDs for %v and made %d find calls", client.externalIDCalls, client.findCalls)
			}
		})
	}
}

// A profile kept out of requests is kept out of TMDB browsing, and a
// rating ceiling hides titles above it, as on discovery.
func TestPersonMissingTitlesFollowsTheProfileLimits(t *testing.T) {
	client := &creditsTMDBClient{
		certTMDBClient: certTMDBClient{certs: map[int]string{20: "R", 30: "PG"}},
		credits: []tmdb.PersonCredit{
			personCredit(20, "movie", "Rated R", "Lead"),
			personCredit(30, "movie", "Rated PG", "Lead"),
		},
	}
	store := newFakeStore()
	store.settings.RequestsEnabled = true

	service := newPersonTitlesService(store, client, &fakePresence{})
	if _, err := listMissing(service, kidViewer, 1, ""); !errors.Is(err, ErrForbidden) {
		t.Fatalf("blocked profile err = %v, want ErrForbidden", err)
	}
	for viewer, want := range map[Viewer]bool{parentViewer: true, kidViewer: false} {
		if allowed, err := service.PersonMissingTitlesAllowed(t.Context(), viewer); err != nil || allowed != want {
			t.Fatalf("PersonMissingTitlesAllowed(%s) = %v, %v; want %v", viewer.ProfileID, allowed, err, want)
		}
	}

	// Under a ceiling, only the titles the library lacks have their rating
	// looked up, and a title whose rating cannot be fetched is hidden rather
	// than failing the list.
	client.credits = append(client.credits,
		personCredit(40, "movie", "Owned", "Lead"),
		personCredit(50, "movie", "Rating unavailable", "Lead"),
	)
	client.certs[40], client.certs[50] = "PG", "PG"
	client.certFails = map[int]bool{50: true}
	service = newPersonTitlesService(store, client, &fakePresence{available: map[MediaType]map[int]bool{MediaTypeMovie: {40: true}}})
	service.SetEntitlementResolver(ratedCeiling{rating: "PG-13"})
	titles, err := listMissing(service, parentViewer, 1, "")
	if err != nil {
		t.Fatalf("PersonMissingTitles: %v", err)
	}
	if len(titles) != 1 || titles[0].TMDBID != 30 {
		t.Fatalf("titles under a PG-13 ceiling = %+v, want only 30", personTitleRows(titles))
	}
	slices.Sort(client.certAsked)
	if want := []int{20, 30, 50}; !slices.Equal(client.certAsked, want) {
		t.Fatalf("ratings asked for %v, want %v", client.certAsked, want)
	}
}

// A TMDB ID that TMDB no longer knows (the person was merged or removed)
// has no filmography to list, which is an empty list rather than a failure.
func TestPersonMissingTitlesOfAPersonTMDBDoesNotHave(t *testing.T) {
	client := &creditsTMDBClient{err: fmt.Errorf("person 9: %w", tmdb.ErrNotFound)}
	store := newFakeStore()
	store.settings.RequestsEnabled = true
	titles, err := listMissing(newPersonTitlesService(store, client, &fakePresence{}), parentViewer, 9, "")
	if err != nil || titles == nil || len(titles) != 0 {
		t.Fatalf("titles = %+v, %v; want an empty list", titles, err)
	}
}

// TMDB failing is an outage the viewer can retry, not an empty filmography:
// the credits call failing, or every rating a page looked up failing.
func TestPersonMissingTitlesReportsTMDBUnavailable(t *testing.T) {
	store := newFakeStore()
	store.settings.RequestsEnabled = true
	down := &creditsTMDBClient{err: errors.New("tmdb: 502 bad gateway")}
	if _, err := listMissing(newPersonTitlesService(store, down, &fakePresence{}), parentViewer, 1, ""); !errors.Is(err, ErrTMDBUnavailable) {
		t.Fatalf("credits failing: err = %v, want ErrTMDBUnavailable", err)
	}

	client := &creditsTMDBClient{
		certTMDBClient: certTMDBClient{certs: map[int]string{20: "PG", 30: "PG"}},
		credits:        []tmdb.PersonCredit{personCredit(20, "movie", "A", "Lead"), personCredit(30, "movie", "B", "Lead")},
		certFails:      map[int]bool{20: true, 30: true},
	}
	service := newPersonTitlesService(store, client, &fakePresence{})
	service.SetEntitlementResolver(ratedCeiling{rating: "PG-13"})
	if _, err := listMissing(service, parentViewer, 1, ""); !errors.Is(err, ErrTMDBUnavailable) {
		t.Fatalf("every rating failing: err = %v, want ErrTMDBUnavailable", err)
	}

	// A page gives up after its first round of lookups fails entirely,
	// rather than rating the whole filmography against a TMDB that is down.
	client.credits, client.certFails, client.certAsked = nil, map[int]bool{}, nil
	for id := 100; id < 120; id++ {
		client.credits = append(client.credits, datedCredit(id, "movie", "2000-01-01"))
		client.certFails[id] = true
	}
	_, err := service.PersonMissingTitles(t.Context(), parentViewer, PersonTitlesQuery{TMDBPersonID: 1, Limit: 1})
	if !errors.Is(err, ErrTMDBUnavailable) || len(client.certAsked) != certificationHydrationConcurrency {
		t.Fatalf("page of 1 with TMDB down: err = %v after %d lookups, want ErrTMDBUnavailable after %d", err, len(client.certAsked), certificationHydrationConcurrency)
	}

	// One rating still answered (cached, above the ceiling) does not turn the
	// outage into an empty page; a title TMDB no longer has is not an outage.
	client.certAsked, client.certs[100] = nil, "R"
	delete(client.certFails, 100)
	if _, err := service.PersonMissingTitles(t.Context(), parentViewer, PersonTitlesQuery{TMDBPersonID: 1, Limit: 50}); !errors.Is(err, ErrTMDBUnavailable) || len(client.certAsked) > 2*certificationHydrationConcurrency {
		t.Fatalf("one cached rating, TMDB down: err = %v after %d lookups, want ErrTMDBUnavailable within two rounds", err, len(client.certAsked))
	}
	client.credits, client.certFails, client.certMissing = client.credits[:1], map[int]bool{}, map[int]bool{100: true}
	page, err := service.PersonMissingTitles(t.Context(), parentViewer, PersonTitlesQuery{TMDBPersonID: 1, Limit: 1})
	if err != nil || len(page.Titles) != 0 {
		t.Fatalf("title gone from TMDB: page = %+v, %v; want it hidden", page.Titles, err)
	}

	// TMDB going down once a page holds titles ends the page there: the
	// titles rated so far are kept, and the next page, which starts at the
	// first unrated title, reports the outage.
	client.credits, client.certFails, client.certMissing = nil, map[int]bool{}, nil
	for id := 200; id < 230; id++ {
		client.credits = append(client.credits, datedCredit(id, "movie", "2000-01-01"))
		client.certs[id] = "PG"
		if id >= 210 {
			client.certFails[id] = true
		}
	}
	page, err = service.PersonMissingTitles(t.Context(), parentViewer, PersonTitlesQuery{TMDBPersonID: 1, Limit: 50})
	if err != nil || len(page.Titles) != 10 || !page.More {
		t.Fatalf("TMDB down mid-page: %d titles more=%v err=%v; want the 10 rated, more=true", len(page.Titles), page.More, err)
	}
	after := page.Titles[len(page.Titles)-1].Key()
	if _, err := service.PersonMissingTitles(t.Context(), parentViewer, PersonTitlesQuery{TMDBPersonID: 1, Limit: 50, After: &after}); !errors.Is(err, ErrTMDBUnavailable) {
		t.Fatalf("page after the outage began: err = %v, want ErrTMDBUnavailable", err)
	}

	// Ratings an earlier page cached (above the ceiling) do not hide the
	// outage from the page that starts among them.
	client.credits, client.certFails = nil, map[int]bool{}
	for id := 300; id < 310; id++ {
		client.credits = append(client.credits, datedCredit(id, "movie", "2000-01-01"))
		switch {
		case id < 302:
			client.certs[id] = "PG"
		case id < 308:
			client.certs[id] = "R"
		default:
			client.certFails[id] = true
		}
	}
	page, err = service.PersonMissingTitles(t.Context(), parentViewer, PersonTitlesQuery{TMDBPersonID: 1, Limit: 50})
	if err != nil || len(page.Titles) != 2 || !page.More {
		t.Fatalf("first page: %d titles more=%v err=%v; want 300 and 301, more=true", len(page.Titles), page.More, err)
	}
	after = page.Titles[1].Key()
	if _, err := service.PersonMissingTitles(t.Context(), parentViewer, PersonTitlesQuery{TMDBPersonID: 1, Limit: 50, After: &after}); !errors.Is(err, ErrTMDBUnavailable) {
		t.Fatalf("page among cached ratings: err = %v, want ErrTMDBUnavailable", err)
	}

	// One title whose rating keeps failing, in a round whose other titles
	// are above the ceiling, costs that title only: a later round still
	// finds the titles the viewer may see.
	client.credits, client.certFails = nil, map[int]bool{}
	for id := 400; id <= 400+certificationHydrationConcurrency; id++ {
		client.credits = append(client.credits, datedCredit(id, "movie", "2000-01-01"))
		client.certs[id] = "R"
	}
	client.certFails[400] = true
	last := 400 + certificationHydrationConcurrency
	client.certs[last] = "PG"
	page, err = service.PersonMissingTitles(t.Context(), parentViewer, PersonTitlesQuery{TMDBPersonID: 1, Limit: 50})
	if err != nil || len(page.Titles) != 1 || page.Titles[0].TMDBID != last {
		t.Fatalf("one failing rating among titles above the ceiling: page = %+v, %v; want only %d", personTitleRows(page.Titles), err, last)
	}
}

// tvdbOnlyCatalog is a library holding one series, s-held, under TVDB ID 555
// alone, with gaps as its series without a TMDB ID. With heldTMDBID, s-held
// also has a TMDB ID of its own, another one than the credit's. With
// imdbTwin, a second entry, s-twin, holds the series under IMDb ID tt555
// alone.
type tvdbOnlyCatalog struct {
	gaps       []catalog.TitleWithoutTMDBID
	heldTMDBID bool
	imdbTwin   bool
}

// match returns the entry a candidate names, a TVDB match first as in the
// catalog query, among all entries or only those without a TMDB ID.
func (c tvdbOnlyCatalog) match(candidate catalog.ExternalIDLookupCandidate, withoutTMDBID bool) (catalog.ExternalIDMatchRow, bool) {
	if candidate.TVDBID == "555" && (!withoutTMDBID || !c.heldTMDBID) {
		return catalog.ExternalIDMatchRow{QueryTMDBID: candidate.TMDBID, MediaID: "s-held", MatchedProvider: "tvdb"}, true
	}
	if c.imdbTwin && candidate.IMDbID == "tt555" {
		return catalog.ExternalIDMatchRow{QueryTMDBID: candidate.TMDBID, MediaID: "s-twin", MatchedProvider: "imdb"}, true
	}
	return catalog.ExternalIDMatchRow{}, false
}

func (c tvdbOnlyCatalog) lookup(candidates []catalog.ExternalIDLookupCandidate, withoutTMDBID bool) []catalog.ExternalIDMatchRow {
	var rows []catalog.ExternalIDMatchRow
	for _, candidate := range candidates {
		if row, ok := c.match(candidate, withoutTMDBID); ok {
			rows = append(rows, row)
		}
	}
	return rows
}

func (c tvdbOnlyCatalog) LookupExternalIDs(_ context.Context, _ string, candidates []catalog.ExternalIDLookupCandidate) ([]catalog.ExternalIDMatchRow, error) {
	return c.lookup(candidates, false), nil
}

func (c tvdbOnlyCatalog) LookupExternalIDsWithoutTMDBID(_ context.Context, _ string, candidates []catalog.ExternalIDLookupCandidate) ([]catalog.ExternalIDMatchRow, error) {
	return c.lookup(candidates, true), nil
}

func (c tvdbOnlyCatalog) TitlesWithoutTMDBIDSharing(_ context.Context, _ string, imdbIDs, tvdbIDs []string) ([]catalog.TitleWithoutTMDBID, error) {
	var titles []catalog.TitleWithoutTMDBID
	for _, title := range c.gaps {
		if slices.Contains(imdbIDs, title.IMDbID) || slices.Contains(tvdbIDs, title.TVDBID) {
			titles = append(titles, title)
		}
	}
	return titles, nil
}

func (c tvdbOnlyCatalog) TitlesWithoutTMDBID(_ context.Context, itemType string, limit int) ([]catalog.TitleWithoutTMDBID, error) {
	if itemType != string(MediaTypeSeries) {
		return nil, nil
	}
	return c.gaps[:min(limit, len(c.gaps))], nil
}

// A series the library holds under its TVDB ID alone (TMDB had no link when
// it was scanned) is in the library, not missing. TMDB
// finds its TMDB ID from the title's own IDs; when the library has more such
// titles than the person has unmatched credits, only for those sharing an ID
// with one. A series sharing the TVDB ID
// but holding another TMDB ID is another TMDB entry, so the credit stays
// missing whichever side the lookup works from, unless another library
// entry without a TMDB ID holds it.
func TestPersonMissingTitlesKnowsSeriesHeldByTVDBID(t *testing.T) {
	gap := func(contentID, tvdbID string) catalog.TitleWithoutTMDBID {
		return catalog.TitleWithoutTMDBID{ContentID: contentID, TVDBID: tvdbID}
	}
	for _, tc := range []struct {
		name          string
		gaps          []catalog.TitleWithoutTMDBID
		heldTMDBID    bool
		imdbTwin      bool
		wantMissing   []int
		wantFind      int
		wantExternals []int
	}{
		// One library title without a TMDB ID against two unmatched series:
		// ask TMDB for that title's TMDB ID.
		{"few library gaps", []catalog.TitleWithoutTMDBID{gap("s-held", "555")}, false, false, []int{21, 30}, 1, nil},
		// More such titles than unmatched series: ask TMDB for the two
		// credits' TVDB IDs first, then only for the title sharing one.
		{"many library gaps", []catalog.TitleWithoutTMDBID{gap("s-held", "555"), gap("s-2", "556"), gap("s-3", "557")}, false, false, []int{21, 30}, 1, []int{20, 21}},
		// The series sharing credit 20's TVDB ID has its own TMDB ID, so it
		// is no gap: with no gaps the credit is missing, and other gaps that
		// send the lookup through the credits' TVDB IDs must not change that.
		{"held under another TMDB ID, no gaps", nil, true, false, []int{20, 21, 30}, 0, nil},
		{"held under another TMDB ID, many gaps", []catalog.TitleWithoutTMDBID{gap("s-2", "556"), gap("s-3", "557"), gap("s-4", "558")}, true, false, []int{20, 21, 30}, 0, []int{20, 21}},
		// The only gap sharing credit 20's TVDB ID sits in a disabled
		// library, so the library does not hold it; the entry with another
		// TMDB ID must not stand in for it on the library-gap side either.
		{"disabled gap beside an entry with another TMDB ID", []catalog.TitleWithoutTMDBID{gap("s-off", "555")}, true, false, []int{20, 21, 30}, 1, nil},
		// A second entry holds the series by IMDb ID alone: it is held even
		// though the entry sharing its TVDB ID has another TMDB ID and would
		// win a lookup across every entry.
		{"held by IMDb beside an entry with another TMDB ID", []catalog.TitleWithoutTMDBID{{ContentID: "s-twin", IMDbID: "tt555"}, gap("s-2", "556"), gap("s-3", "557")}, true, true, []int{21, 30}, 1, []int{20, 21}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			client := &creditsTMDBClient{
				credits: []tmdb.PersonCredit{
					personCredit(20, "series", "Held By TVDB", "Lead"),
					personCredit(21, "series", "Missing Series", "Lead"),
					personCredit(30, "movie", "Missing Movie", "Lead"),
				},
				byTVDB: map[string]int{"555": 20},
				byIMDb: map[string]int{"tt555": 20},
			}
			client.externalIDsByID = map[int]*tmdb.ExternalIDs{20: {TVDBID: 555, IMDbID: "tt555"}, 21: {TVDBID: 999}}
			backfill := &fakeTMDBBackfiller{}
			presence := &CatalogPresence{items: tvdbOnlyCatalog{gaps: tc.gaps, heldTMDBID: tc.heldTMDBID, imdbTwin: tc.imdbTwin}, tmdbBackfill: backfill}
			store := newFakeStore()
			store.settings.RequestsEnabled = true
			service := NewService(store, client, presence)
			service.SetUserRepository(requestUserRepo{})
			service.SetGroupPolicyProvider(requestGroupProvider{group: &access.GroupPolicy{RequestsAllowed: true}})

			titles, err := listMissing(service, parentViewer, 1, "")
			if err != nil {
				t.Fatalf("PersonMissingTitles: %v", err)
			}
			got := make([]int, 0, len(titles))
			for _, title := range titles {
				got = append(got, title.TMDBID)
			}
			slices.Sort(got)
			if !reflect.DeepEqual(got, tc.wantMissing) {
				t.Fatalf("missing = %v, want %v", got, tc.wantMissing)
			}
			externals := slices.Sorted(slices.Values(client.externalIDCalls))
			if client.findCalls != tc.wantFind || !reflect.DeepEqual(externals, tc.wantExternals) {
				t.Fatalf("find calls %d, external-ID calls %v; want %d, %v", client.findCalls, externals, tc.wantFind, tc.wantExternals)
			}
			// Listing is a read: the TVDB match must not write a TMDB ID.
			if backfill.contentID != "" {
				t.Fatalf("wrote TMDB ID %d to %s", backfill.tmdbID, backfill.contentID)
			}
		})
	}
}

// A canceled read starts no rating lookups: the TMDB client runs each one
// detached, so a lookup started after the viewer left still spends the
// shared TMDB budget.
func TestPersonMissingTitlesRatingsStopWhenCancelled(t *testing.T) {
	client := &creditsTMDBClient{}
	store := newFakeStore()
	service := newPersonTitlesService(store, client, &fakePresence{})
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	results := []MediaResult{{MediaType: MediaTypeMovie, TMDBID: 1}, {MediaType: MediaTypeMovie, TMDBID: 2}}
	if _, _, err := service.withinCeiling(ctx, results, "PG-13"); !errors.Is(err, context.Canceled) {
		t.Fatalf("err = %v, want context.Canceled", err)
	}
	if len(client.certAsked) != 0 {
		t.Fatalf("looked up ratings for %v after the read was canceled", client.certAsked)
	}
}

// The list pages newest first by a keyset that does not move: equal dates
// order by media type, then TMDB ID, and undated titles come last. Under a
// rating ceiling, a page rates only the titles it reads.
func TestPersonMissingTitlesPages(t *testing.T) {
	credits := []tmdb.PersonCredit{
		datedCredit(5, "movie", ""),
		datedCredit(3, "series", "2022-03-01"),
		datedCredit(2, "movie", "2023-01-01"),
		datedCredit(1, "movie", "2024-05-01"),
		datedCredit(4, "movie", "2022-03-01"),
	}
	owned := &fakePresence{available: map[MediaType]map[int]bool{MediaTypeMovie: {2: true}}}
	store := newFakeStore()
	store.settings.RequestsEnabled = true
	ids := func(page PersonTitlesPage) []int {
		out := []int{}
		for _, title := range page.Titles {
			out = append(out, title.TMDBID)
		}
		return out
	}

	client := &creditsTMDBClient{credits: credits}
	service := newPersonTitlesService(store, client, owned)
	query := PersonTitlesQuery{TMDBPersonID: 1, Limit: 2}
	var got [][]int
	for {
		page, err := service.PersonMissingTitles(t.Context(), parentViewer, query)
		if err != nil {
			t.Fatalf("PersonMissingTitles: %v", err)
		}
		got = append(got, ids(page))
		if !page.More {
			break
		}
		last := page.Titles[len(page.Titles)-1].Key()
		query.After = &last
		owned.got = nil
	}
	// The last page checked the library for its own titles only.
	for _, candidate := range owned.got {
		if candidate.TMDBID != 3 && candidate.TMDBID != 5 {
			t.Fatalf("last page checked the library for %d, which is before its cursor", candidate.TMDBID)
		}
	}
	if want := [][]int{{1, 4}, {3, 5}}; !reflect.DeepEqual(got, want) {
		t.Fatalf("pages = %v, want %v", got, want)
	}

	// Older titles enough that a page cannot need them all.
	certs := map[int]string{1: "PG", 3: "PG", 4: "R", 5: "PG"}
	longer := slices.Clone(credits)
	for id := 100; id < 112; id++ {
		longer = append(longer, datedCredit(id, "movie", "2000-01-01"))
		certs[id] = "PG"
	}
	client = &creditsTMDBClient{certTMDBClient: certTMDBClient{certs: certs}, credits: longer}
	service = newPersonTitlesService(store, client, owned)
	service.SetEntitlementResolver(ratedCeiling{rating: "PG-13"})
	page, err := service.PersonMissingTitles(t.Context(), parentViewer, PersonTitlesQuery{TMDBPersonID: 1, Limit: 1})
	if err != nil {
		t.Fatalf("PersonMissingTitles under a ceiling: %v", err)
	}
	if !reflect.DeepEqual(ids(page), []int{1}) || !page.More {
		t.Fatalf("first rated page = %v more=%v, want [1] more=true", ids(page), page.More)
	}
	// One round of concurrent lookups fills the page and its probe; the
	// rest of the filmography, the undated 5 included, is not rated.
	if len(client.certAsked) != certificationHydrationConcurrency || slices.Contains(client.certAsked, 5) {
		t.Fatalf("rated %v for a one-title page", client.certAsked)
	}
}

// A page matches the credits it reads, not the rest of the filmography: with
// more library titles without a TMDB ID than credits, each credit matched
// costs a TMDB call for its external IDs.
func TestPersonMissingTitlesMatchesOnlyThePageItReads(t *testing.T) {
	client := &creditsTMDBClient{byTVDB: map[string]int{"555": 39}}
	client.externalIDsByID = map[int]*tmdb.ExternalIDs{}
	library := tvdbOnlyCatalog{gaps: []catalog.TitleWithoutTMDBID{{ContentID: "s-held", TVDBID: "555"}}}
	// Out of list order, so matching the first credits TMDB sent would show.
	for id := 1; id <= 40; id++ {
		client.credits = append(client.credits, datedCredit(id, "series", fmt.Sprintf("20%02d-01-01", id)))
		client.externalIDsByID[id] = &tmdb.ExternalIDs{TVDBID: 9000 + id}
	}
	client.externalIDsByID[39] = &tmdb.ExternalIDs{TVDBID: 555} // held as s-held
	for i := range 50 {
		library.gaps = append(library.gaps, catalog.TitleWithoutTMDBID{ContentID: "s-" + strconv.Itoa(i), TVDBID: strconv.Itoa(700 + i)})
	}
	store := newFakeStore()
	store.settings.RequestsEnabled = true
	service := newPersonTitlesService(store, client, nil)
	service.presence = &CatalogPresence{items: library}

	query := PersonTitlesQuery{TMDBPersonID: 1, Limit: 2}
	var got []int
	for page := 1; ; page++ {
		client.externalIDCalls, client.findCalls = nil, 0
		answer, err := service.PersonMissingTitles(t.Context(), parentViewer, query)
		if err != nil {
			t.Fatalf("page %d: %v", page, err)
		}
		// Two titles and the probe for a next page, and on the page that
		// skips the held title one more, doubled, round and that title's own
		// lookup.
		if calls := len(client.externalIDCalls) + client.findCalls; calls > 10 {
			t.Fatalf("page %d made %d TMDB lookups, external IDs of %v", page, calls, client.externalIDCalls)
		}
		for _, title := range answer.Titles {
			got = append(got, title.TMDBID)
		}
		if !answer.More {
			break
		}
		last := answer.Titles[len(answer.Titles)-1].Key()
		query.After = &last
	}
	want := []int{40}
	for id := 38; id >= 1; id-- {
		want = append(want, id)
	}
	if !slices.Equal(got, want) {
		t.Fatalf("pages = %v, want %v", got, want)
	}
}

// A library title known only by TVDB ID cannot be told from a missing one
// while TMDB does not answer the lookup that links them, from either side: the
// list reports the outage instead of offering a held title for request. A
// credit TMDB no longer has is an answer, not an outage.
func TestPersonMissingTitlesReportsFailedLibraryMatching(t *testing.T) {
	down := errors.New("tmdb: server error 502")
	gone := fmt.Errorf("external ids: %w", tmdb.ErrNotFound)
	few := []catalog.TitleWithoutTMDBID{{ContentID: "s-held", TVDBID: "555"}}
	many := append(slices.Clone(few), catalog.TitleWithoutTMDBID{ContentID: "s-2", TVDBID: "556"})
	for _, tc := range []struct {
		name                 string
		gaps                 []catalog.TitleWithoutTMDBID
		findErr, externalErr error
		want                 error
	}{
		{"library titles' TMDB IDs", few, down, nil, ErrTMDBUnavailable},
		{"credits' external IDs", many, nil, down, ErrTMDBUnavailable},
		{"credit gone from TMDB", many, nil, gone, nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			client := &creditsTMDBClient{credits: []tmdb.PersonCredit{personCredit(20, "series", "Series", "Lead")}, findErr: tc.findErr}
			client.externalIDsErr = tc.externalErr
			store := newFakeStore()
			store.settings.RequestsEnabled = true
			service := newPersonTitlesService(store, client, nil)
			service.presence = &CatalogPresence{items: tvdbOnlyCatalog{gaps: tc.gaps}}
			titles, err := listMissing(service, parentViewer, 1, "")
			if !errors.Is(err, tc.want) || (tc.want == nil && len(titles) != 1) {
				t.Fatalf("titles = %+v, err = %v; want err %v", personTitleRows(titles), err, tc.want)
			}
		})
	}
}
