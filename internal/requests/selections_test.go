package requests

import (
	"context"
	"errors"
	"slices"
	"testing"

	"github.com/Silo-Server/silo-server/internal/catalog"
)

func TestDifferentVersionWhilePending(t *testing.T) {
	s, st, _ := versionsFixture()
	st.trackActive = true
	ctx := t.Context()
	v := Viewer{UserID: 1, ProfileID: "one"}
	first, err := s.RequesterOptions(ctx, v, MediaTypeMovie, 550)
	if err != nil {
		t.Fatal(err)
	}
	input := fightClubInput
	input.Intent = &CreateVersionIntent{Version: 1, Selection: "uhd", Offer: first.Versions[1].Token}
	uhd, err := s.CreateRequest(ctx, v, input)
	if err != nil {
		t.Fatal(err)
	}
	other := Viewer{UserID: 2, ProfileID: "two"}
	offer, err := s.RequesterOptions(ctx, other, MediaTypeMovie, 550)
	if err != nil || !offer.Upgrade || len(offer.Selections) != 1 || offer.Selections[0].ID != uhd.ID || offer.Selections[0].CanCancel || len(offer.Versions) != 1 || offer.Versions[0].Selection != "standard" {
		t.Fatalf("pending upgrade: %+v %v", offer, err)
	}
	if _, err = s.CreateRequest(ctx, v, input); !errors.Is(err, ErrAlreadyRequested) {
		t.Fatalf("duplicate: %v", err)
	}
	input.Intent = &CreateVersionIntent{Version: 1, Selection: "standard", Offer: offer.Versions[0].Token}
	sibling, err := s.CreateRequest(ctx, other, input)
	if err != nil || sibling.ID == uhd.ID || sibling.Status != StatusQueued || uhd.Status != StatusPending {
		t.Fatalf("sibling %v %v", sibling, err)
	}
}

type selectionCatalog struct {
	fakePresenceLookup
	hd, uhd bool
}

func (c *selectionCatalog) DeliveredMovies(_ context.Context, _ []string, d catalog.DeliveryRequirements) (map[string]bool, error) {
	if d.Height == 0 && !d.Standard {
		return map[string]bool{"movie": c.hd || c.uhd}, nil
	}
	return map[string]bool{"movie": d.Standard && c.hd || d.Height == 2160 && c.uhd}, nil
}
func (c *selectionCatalog) DeliveredSeasons(_ context.Context, _ []string, d catalog.DeliveryRequirements) (map[string]map[int]catalog.SeasonAvailability, error) {
	if d.Standard {
		return map[string]map[int]catalog.SeasonAvailability{"series": {1: {Have: 9, HaveAired: 9, Aired: 9}}}, nil
	}
	return nil, nil
}

func TestUpgradeChecksExactLibraryVersion(t *testing.T) {
	s, _, _ := versionsFixture()
	ctx := t.Context()
	v := Viewer{UserID: 1, ProfileID: "one"}
	files := &selectionCatalog{hd: true}
	files.rows = []catalog.ExternalIDMatchRow{{QueryTMDBID: "550", MediaID: "movie", LibraryID: "1", MatchedProvider: "tmdb"}}
	s.presence = &CatalogPresence{items: files}
	offer, err := s.RequesterOptions(ctx, v, MediaTypeMovie, 550)
	if err != nil || !offer.Upgrade || len(offer.Versions) != 1 || offer.Versions[0].Selection != "uhd" {
		t.Fatalf("HD in library: %+v %v", offer, err)
	}
	input := fightClubInput
	input.Intent = &CreateVersionIntent{Version: 1, Selection: "uhd", Offer: offer.Versions[0].Token}
	files.uhd = true
	if _, err = s.CreateRequest(ctx, v, input); !errors.Is(err, ErrAlreadyAvailable) {
		t.Fatalf("file arrived: %v", err)
	}
	files.uhd = false
	got, err := s.CreateRequest(ctx, v, input)
	if err != nil || got.Status != StatusPending || got.State() == StateAvailable {
		t.Fatalf("UHD upgrade: %+v %v", got, err)
	}
	files.uhd, files.hd = true, false
	offer, err = s.RequesterOptions(ctx, v, MediaTypeMovie, 550)
	if err != nil || len(offer.Versions) != 1 || offer.Versions[0].Selection != "standard" {
		t.Fatalf("removed HD: %v %v", offer, err)
	}
}

func TestOnlyRequesterCanWithdrawSelection(t *testing.T) {
	s, st, _ := versionsFixture()
	req := activeRequestFor(st, 550)
	sibling := Viewer{UserID: 2, ProfileID: "sibling"}
	if _, err := s.Cancel(t.Context(), sibling, req.ID, ""); !errors.Is(err, ErrForbidden) {
		t.Fatalf("sibling cancel: %v", err)
	}
	req.RequestedByProfileID = ""
	if _, err := s.CancelSelection(t.Context(), sibling, req.ID, ""); !errors.Is(err, ErrForbidden) {
		t.Fatalf("unattributed selection: %v", err)
	}
}

func TestOnlyMatchingSelectionNotifies(t *testing.T) {
	s, st, _ := versionsFixture()
	files := &selectionCatalog{hd: true}
	files.rows = []catalog.ExternalIDMatchRow{{QueryTMDBID: "550", MediaID: "movie", LibraryID: "1", MatchedProvider: "tmdb"}}
	s.presence = &CatalogPresence{items: files}
	notifier := &fakeNotifier{}
	s.SetFulfillmentNotifier(notifier)
	for _, v := range []string{"standard", "uhd"} {
		r := completedRequestFixture(v, 550)
		r.RequesterChoices.Intent = &VersionIntent{Selection: v}
		st.requests[v] = r
		st.unnotified = append(st.unnotified, v)
	}
	s.notifyFulfilledPending(t.Context())
	if len(notifier.requestIDs) != 1 || notifier.requestIDs[0] != "standard" {
		t.Fatalf("HD file notified: %v", notifier.requestIDs)
	}
	if err := s.attachLibraryContent(t.Context(), st.requests["standard"], st.requests["uhd"]); err != nil {
		t.Fatal(err)
	}
	if st.requests["standard"].State() != StateAvailable || st.requests["uhd"].State() == StateAvailable {
		t.Fatal("missing UHD shown as available from HD alone")
	}
}

func TestApprovedUpgradeAlreadyScanned(t *testing.T) {
	s, st, _ := versionsFixture()
	files := &selectionCatalog{uhd: true}
	files.rows = []catalog.ExternalIDMatchRow{{QueryTMDBID: "550", MediaID: "movie", LibraryID: "1", MatchedProvider: "tmdb"}}
	s.presence = &CatalogPresence{items: files}
	req := activeRequestFor(st, 550)
	req.Status = StatusApproved
	req.RequesterChoices.Intent = &VersionIntent{Selection: "uhd"}
	got, err := s.submitApprovedRequest(t.Context(), *req, Viewer{}, nil)
	if err != nil || got.Status != StatusCompleted || len(st.targets[req.ID]) != 0 {
		t.Fatalf("already delivered: %v %v", got, err)
	}
}

func TestAutomaticReservationAllowsDifferentVersion(t *testing.T) {
	s, st, _ := versionsFixture()
	st.trackActive = true
	st.settings.GlobalAutoApprovalEnabled = false
	v := Viewer{UserID: 1, ProfileID: "one"}
	r, err := s.CreateRequest(t.Context(), v, fightClubInput)
	if err != nil || r.Status != StatusPending {
		t.Fatalf("automatic pending: %+v %v", r, err)
	}
	offer, err := s.RequesterOptions(t.Context(), v, MediaTypeMovie, 550)
	if err != nil || len(offer.Versions) != 1 || offer.Versions[0].Selection != "uhd" {
		t.Fatalf("available upgrades: %+v %v", offer, err)
	}
	if len(offer.Selections) != 1 || offer.Selections[0].Version != "automatic" {
		t.Fatalf("unapproved automatic route promised a specific version: %+v", offer.Selections)
	}
	approved, err := s.Approve(t.Context(), Viewer{UserID: 2, IsAdmin: true}, r.ID)
	if err != nil || approved.RequesterChoices.AutomaticVersion != "standard" || approved.Status != StatusQueued {
		t.Fatalf("automatic approval: %+v %v", approved, err)
	}
}

func TestSeriesSelectionScopes(t *testing.T) {
	t.Run("provider result", testResultSeasonUpgrade)
	s, st, _ := versionsFixture()
	s.store.(*previewActivationStore).settings.PlanSeries = true
	st.routes[0].MediaType = MediaTypeSeries
	s.tmdb = &fakeTMDBClient{detail: severanceDetail()}
	files := &selectionCatalog{}
	files.rows = []catalog.ExternalIDMatchRow{{QueryTMDBID: "95396", MediaID: "series", LibraryID: "1", MatchedProvider: "tmdb"}}
	s.presence = &CatalogPresence{items: files}
	v := Viewer{UserID: 1, ProfileID: "one"}
	o, err := s.RequesterOptions(t.Context(), v, MediaTypeSeries, 95396)
	if err != nil || len(o.Versions) != 3 || !slices.Equal(o.Versions[0].AvailableSeasons, []int{2, 3}) || !slices.Equal(o.Versions[1].AvailableSeasons, []int{1, 2, 3}) {
		t.Fatalf("series offers: %+v %v", o, err)
	}
	o, err = s.RequesterOptions(t.Context(), v, MediaTypeSeries, 95396, 1)
	if err != nil || len(o.Versions) != 1 || o.Versions[0].Selection != "uhd" {
		t.Fatalf("season 1: %+v %v", o, err)
	}
	r, err := s.CreateRequest(t.Context(), v, CreateRequestInput{MediaType: MediaTypeSeries, TMDBID: 95396, Title: "Severance", Seasons: []int{1}, Intent: &CreateVersionIntent{Version: 1, Selection: "uhd", Offer: o.Versions[0].Token}})
	if err != nil || r.Status != StatusPending || !slices.Equal(r.Seasons, []int{1}) {
		t.Fatalf("season upgrade: %+v %v", r, err)
	}
}

func testResultSeasonUpgrade(t *testing.T) {
	primary := languageSelection("dub", "fr", 1, 125, 1)
	original := languageSelection("original", "ja", 1, 125, 2)
	playing := original.RequesterChoices.RequiredResults[0]
	req := Request{MediaType: MediaTypeSeries, TMDBID: 125}
	active := []*Request{{ID: "original", Seasons: []int{2}, RequesterChoices: original.RequesterChoices}}
	offer := VersionOffer{VersionIntent: *primary.RequesterChoices.Intent, required: primary.RequesterChoices.RequiredResults}
	files := versionFiles{fileRequirement(playing.Attributes, false): {seasons: map[int]catalog.SeasonAvailability{1: {Have: 2, HaveAired: 2, Aired: 2}}}}
	check := func(want ...int) {
		t.Helper()
		got := filterUpgradeOffers(req, []VersionOffer{offer}, []int{1, 2}, active, files)
		if len(got) != 1 || !slices.Equal(got[0].AvailableSeasons, want) {
			t.Errorf("available seasons=%v, want %v", got, want)
		}
	}
	check(1, 2)
	// The original is already present in season 1 and reserved by another
	// request in season 2. Only the latter blocks it as a companion.
	offer.required = append(offer.required, playing)
	offer.Includes = []string{playing.Label}
	offer.ResultRefs = append(offer.ResultRefs, original.RequesterChoices.Intent.Selection)
	check(1)
}

type householdSelections struct {
	*fakeStore
	rows []*Request
}

func (h *householdSelections) ListActiveSelections(context.Context, MediaType, []int) (map[int][]*Request, error) {
	return map[int][]*Request{h.rows[0].TMDBID: h.rows}, nil
}

func TestSeasonRequestStateDoesNotOfferAmbiguousTitleFollow(t *testing.T) {
	st := newFakeStore()
	s := seasonService(st, severanceInLibrary())
	title := severanceSeasonTitle(2)
	first := &Request{ID: "first", MediaType: MediaTypeSeries, TMDBID: title.TMDBID, RequestedByUserID: 2, Status: StatusPending, Seasons: []int{2}}
	other := *first
	other.ID, other.Seasons = "other", []int{3}
	st.active[MediaTypeSeries][title.TMDBID] = first
	s.store = &householdSelections{st, []*Request{first, &other}}
	got, err := s.SeasonRequestState(t.Context(), testViewer(1), title)
	if err != nil || got.State != SeasonRequestNone {
		t.Fatalf("season card offered an ambiguous follow: %+v, %v", got, err)
	}
	other.Status = StatusCompleted
	got, err = s.SeasonRequestState(t.Context(), testViewer(1), title)
	if err != nil || got.State != SeasonRequestRequested || got.TMDBID != title.TMDBID {
		t.Fatalf("one open selection should remain followable: %+v, %v", got, err)
	}
}

func TestWatchlistShowsOwnSelectionFirst(t *testing.T) {
	st := newFakeStore()
	s := newWatchlistTestService(st)
	first := activeRequestFor(st, 550)
	mine := *first
	mine.ID = "mine"
	mine.RequestedByProfileID = "mine"
	mine.Source = SourceWatchlist
	st.requests[mine.ID] = &mine
	s.store = &householdSelections{st, []*Request{first, &mine}}
	v := Viewer{UserID: 2, ProfileID: "mine"}
	states, err := s.WatchlistRequestStates(t.Context(), v, []WatchlistTitle{{MediaType: MediaTypeMovie, TMDBID: 550}})
	state := states[WatchlistKey{MediaType: MediaTypeMovie, TMDBID: 550}]
	if err != nil || !state.RequestedByViewer || state.RequestID != "mine" {
		t.Fatalf("watchlist state: %+v %v", state, err)
	}
	if err = s.WithdrawWatchlistRequest(t.Context(), v, MediaTypeMovie, 550); err != nil || mine.Outcome != OutcomeCancelled || first.Outcome != OutcomeActive {
		t.Fatalf("watchlist withdrawal: %v %v %v", mine.Outcome, first.Outcome, err)
	}
}

func TestPlannedStandardOrderRequiresStandardFile(t *testing.T) {
	s, _, _ := versionsFixture()
	files := &selectionCatalog{uhd: true}
	files.rows = []catalog.ExternalIDMatchRow{{QueryTMDBID: "550", MediaID: "movie", LibraryID: "1", MatchedProvider: "tmdb"}}
	s.presence = &CatalogPresence{items: files}
	req := Request{MediaType: MediaTypeMovie, TMDBID: 550, Targets: []Target{{OperationKey: "before-upgrade"}}}
	if ok, err := s.plannedPresence(t.Context(), req, nil); err != nil || ok {
		t.Fatalf("4K sibling delivered Standard order: %t %v", ok, err)
	}
	files.hd = true
	if ok, err := s.plannedPresence(t.Context(), req, nil); err != nil || !ok {
		t.Fatalf("Standard file ignored: %t %v", ok, err)
	}
}

func TestOnlyRequiredCopiesDetermineSelectionDelivery(t *testing.T) {
	s, st, _ := versionsFixture()
	files := &selectionCatalog{uhd: true}
	files.rows = []catalog.ExternalIDMatchRow{{QueryTMDBID: "550", MediaID: "movie", LibraryID: "1", MatchedProvider: "tmdb"}}
	s.presence = &CatalogPresence{items: files}
	notifier := &fakeNotifier{}
	s.SetFulfillmentNotifier(notifier)
	required := Target{OperationKey: "standard", Status: StatusCompleted}
	optional := Target{OperationKey: "extra", Quality: Quality2160p, Optional: true, Status: StatusQueued}
	st.targets = map[string][]Target{
		"standard":   {required},
		"olderHD":    {{OperationKey: "hd", Quality: Quality1080p, Status: StatusCompleted}},
		"legacyHD":   {{Quality: Quality1080p, Status: StatusCompleted}},
		"legacyPair": {{Quality: Quality1080p, Status: StatusCompleted}, {Quality: Quality2160p, Status: StatusCompleted}},
		"pair":       {required, optional},
		"uhd":        {{OperationKey: "4k", Quality: Quality2160p, Status: StatusCompleted}},
		"unknown":    {{Status: StatusCompleted}},
	}
	active := activeRequestFor(st, 550)
	active.Targets = st.targets["pair"]
	active.Status = StatusQueued
	offer, err := s.RequesterOptions(t.Context(), Viewer{UserID: 1, ProfileID: "tester"}, MediaTypeMovie, 550)
	if err != nil || len(offer.Selections) != 1 || offer.Selections[0].Version != "standard" || len(offer.Versions) != 0 {
		t.Fatalf("required version or live reservation incorrect: %+v %v", offer, err)
	}
	st.unnotified = []string{"standard", "pair", "uhd", "unknown", "legacyHD", "legacyPair", "olderHD"}
	for _, id := range st.unnotified {
		st.requests[id] = completedRequestFixture(id, 550)
	}
	s.notifyFulfilledPending(t.Context())
	if !slices.Equal(notifier.requestIDs, []string{"uhd", "unknown", "legacyHD", "legacyPair"}) {
		t.Errorf("4K file notified: %v", notifier.requestIDs)
	}
	for _, id := range []string{"standard", "pair"} {
		req, err := s.GetRequest(t.Context(), Viewer{UserID: 1, IsAdmin: true}, id)
		if err != nil {
			t.Fatal(err)
		}
		if req.State() == StateAvailable {
			t.Errorf("missing %s available", id)
		}
	}
	files.uhd, files.hd = false, true
	s.notifyFulfilledPending(t.Context())
	if !slices.Equal(notifier.requestIDs, []string{"uhd", "unknown", "legacyHD", "legacyPair", "standard", "pair", "olderHD"}) {
		t.Fatalf("Standard file notified: %v", notifier.requestIDs)
	}
}
