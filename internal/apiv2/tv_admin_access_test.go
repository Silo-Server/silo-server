package apiv2

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/Silo-Server/silo-server/internal/api/handlers"
	"github.com/Silo-Server/silo-server/internal/tv"
)

// fakeTVAccess holds allowances in memory: subject group 3, account 7 and
// its profile p-child exist, with one allowance each to start.
type fakeTVAccess struct {
	// mode is the access mode the documents carry; empty is restricted.
	mode tv.AccessMode
	mu   sync.Mutex
	sets map[string][]tv.Allowance
	// refuse, when set, refuses a write at this index.
	refuse *tv.AllowanceError
}

var fakeTVAccessAt = time.Date(2026, 12, 1, 9, 30, 0, 0, time.UTC)

func newFakeTVAccess() *fakeTVAccess {
	by := 1
	return &fakeTVAccess{sets: map[string][]tv.Allowance{
		"group/3": {{Target: tv.AccessTarget{Kind: tv.AccessTargetSource, SourceID: "src-1"}, SourceName: "Rooftop antenna", Channels: 42,
			GrantedByUserID: &by, GrantedAt: fakeTVAccessAt}},
		"user/7": {{Target: tv.AccessTarget{Kind: tv.AccessTargetSourceGroup, SourceID: "src-2", Group: "Weather"}, SourceName: "City playlist",
			Channels: 3, GrantedByUserID: &by, GrantedAt: fakeTVAccessAt}},
		"profile/7/p-child": {{Target: tv.AccessTarget{Kind: tv.AccessTargetCollection, CollectionID: "col-1"}, CollectionName: "Cartoons",
			Channels: 6, GrantedByUserID: &by, GrantedAt: fakeTVAccessAt}},
	}}
}

// modeNow is the mode the fake reads: restricted unless a test set another.
func (f *fakeTVAccess) modeNow() tv.AccessMode {
	if f.mode == "" {
		return tv.AccessRestricted
	}
	return f.mode
}

func (f *fakeTVAccess) info(subject tv.AccessSubject) (tv.AccessSubjectInfo, bool) {
	switch subject.ID() {
	case "group/3":
		return tv.AccessSubjectInfo{AccessSubject: subject, Name: "Family"}, true
	case "user/7":
		return tv.AccessSubjectInfo{AccessSubject: subject, Name: "sam"}, true
	case "profile/7/p-child":
		return tv.AccessSubjectInfo{AccessSubject: subject, Name: "Robin", UserName: "sam", Child: true}, true
	}
	return tv.AccessSubjectInfo{}, false
}

func (f *fakeTVAccess) AdminTVAllowances(_ context.Context, subject tv.AccessSubject) (tv.AllowanceSet, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	info, ok := f.info(subject)
	if !ok {
		return tv.AllowanceSet{}, tv.ErrNotFound
	}
	return tv.AllowanceSet{Subject: info, Mode: f.modeNow(), Allowances: f.sets[subject.ID()]}, nil
}

func (f *fakeTVAccess) ReplaceAdminTVAllowances(_ context.Context, subject tv.AccessSubject, targets []tv.AccessTarget, by int,
	guard func([]tv.Allowance) error) (tv.AllowanceSet, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	info, ok := f.info(subject)
	if !ok {
		return tv.AllowanceSet{}, tv.ErrNotFound
	}
	if f.refuse != nil {
		return tv.AllowanceSet{}, f.refuse
	}
	if err := guard(f.sets[subject.ID()]); err != nil {
		return tv.AllowanceSet{}, err
	}
	next := make([]tv.Allowance, 0, len(targets))
	for _, target := range targets {
		next = append(next, tv.Allowance{Target: target, Channels: 1, GrantedByUserID: &by, GrantedAt: fakeTVAccessAt})
	}
	f.sets[subject.ID()] = next
	return tv.AllowanceSet{Subject: info, Mode: f.modeNow(), Allowances: next}, nil
}

func (f *fakeTVAccess) AdminTVAccessReach(_ context.Context, sourceID, collectionID string, after *tv.AccessSubjectKey, limit int) (tv.AccessReach, error) {
	if sourceID != "src-1" && collectionID != "col-1" {
		return tv.AccessReach{}, tv.ErrNotFound
	}
	all := []tv.AccessReachItem{
		{Subject: tv.AccessSubjectInfo{AccessSubject: tv.AccessSubject{Kind: tv.AccessSubjectGroup, GroupID: 3}, Name: "Family"},
			Via: []tv.AccessTarget{{Kind: tv.AccessTargetSource, SourceID: "src-1"}}, Whole: true},
		{Subject: tv.AccessSubjectInfo{AccessSubject: tv.AccessSubject{Kind: tv.AccessSubjectUser, UserID: 7}, Name: "sam"},
			Via: []tv.AccessTarget{{Kind: tv.AccessTargetSourceGroup, SourceID: "src-1", Group: "News"}}},
	}
	page := tv.AccessReach{Mode: tv.AccessRestricted, Channels: 42}
	for _, item := range all {
		if after != nil && tv.CompareAccessSubjectKeys(item.Subject.Key(), *after) <= 0 {
			continue
		}
		if len(page.Items) == limit {
			page.More = true
			break
		}
		page.Items = append(page.Items, item)
	}
	return page, nil
}

func (f *fakeTVAccess) ExplainAdminTVAccess(_ context.Context, userID int, profileID, channelID string) (tv.AccessExplanation, error) {
	if userID != 7 || profileID != "p-child" || (channelID != "" && channelID != "ch-1") {
		return tv.AccessExplanation{}, tv.ErrNotFound
	}
	group := int64(3)
	grant := tv.AccessGrantRef{Subject: tv.AccessSubject{Kind: tv.AccessSubjectProfile, UserID: 7, ProfileID: "p-child"},
		Target: tv.AccessTarget{Kind: tv.AccessTargetCollection, CollectionID: "col-1"}}
	out := tv.AccessExplanation{Mode: tv.AccessRestricted, UserName: "sam", GroupID: &group, GroupName: "Family", ProfileName: "Robin", Child: true,
		Allowances: []tv.AccessGrantRef{grant}, Allowed: true, Channels: 6}
	if channelID != "" {
		out.Channel = &tv.AccessChannelExplanation{Channel: tv.Channel{ID: "ch-1", Name: "Cartoons", Number: "4", SourceID: "src-1", SourceGroup: "Kids"},
			Visible: false, Rules: []tv.AccessRuleStep{
				{Rule: "profile", Result: tv.RulePass},
				{Rule: "channel_state", Result: tv.RulePass, Reason: "enabled"},
				{Rule: "access_mode", Result: tv.RulePass, Reason: "allowance", Via: []tv.AccessGrantRef{grant}},
				{Rule: "child", Result: tv.RulePass, Reason: "granted", Via: []tv.AccessGrantRef{grant}},
				{Rule: "rating", Result: tv.RuleDeny, Reason: "above_ceiling"},
			}}
	}
	return out, nil
}

func adminTVAccessFixtureCases() []fixtureCase {
	star := with(actingRequestAdmin, "If-Match", "*")
	c := adminTVFixtureCase
	refused := c("admin_tv_access_refused", "replaceAdminTVUserAccess", http.MethodPut, "/tv/access/users/7",
		`{"allowances":[{"kind":"all"},{"kind":"source","source_id":"scheduled"}]}`, star, http.StatusUnprocessableEntity, "",
		"A target that cannot be allowed is refused at its place and nothing changes: scheduled channels have no source.")
	refused.deps = func(_ *testing.T, deps *Dependencies) {
		access := newFakeTVAccess()
		access.refuse = &tv.AllowanceError{Index: 1, Detail: "scheduled channels have no source: allow them through a collection or every channel"}
		deps.AdminTVAccess = access
	}
	return []fixtureCase{
		c("admin_tv_group_access_read", "getAdminTVGroupAccess", http.MethodGet, "/tv/access/groups/3", "", actingRequestAdmin, http.StatusOK, "AdminTVAccessAllowances",
			"An access group's Live TV allowances: every channel of one live source, for every account in the group."),
		c("admin_tv_group_access_replaced", "replaceAdminTVGroupAccess", http.MethodPut, "/tv/access/groups/3",
			`{"allowances":[{"kind":"source","source_id":"src-1"},{"kind":"collection","collection_id":"col-1"}]}`, star, http.StatusOK, "AdminTVAccessAllowances",
			"Replacing a group's allowances with a source and a collection."),
		c("admin_tv_user_access_read", "getAdminTVUserAccess", http.MethodGet, "/tv/access/users/7", "", actingRequestAdmin, http.StatusOK, "AdminTVAccessAllowances",
			"An account's allowances: one group of a live source, for every profile of the account."),
		c("admin_tv_user_access_replaced", "replaceAdminTVUserAccess", http.MethodPut, "/tv/access/users/7", `{"allowances":[{"kind":"all"}]}`, star, http.StatusOK, "AdminTVAccessAllowances",
			"Allowing an account every channel."),
		refused,
		c("admin_tv_profile_access_read", "getAdminTVProfileAccess", http.MethodGet, "/tv/access/users/7/profiles/p-child", "", actingRequestAdmin, http.StatusOK, "AdminTVAccessAllowances",
			"A child profile's own allowances: a collection, which is also its grant."),
		c("admin_tv_profile_access_replaced", "replaceAdminTVProfileAccess", http.MethodPut, "/tv/access/users/7/profiles/p-child", `{"allowances":[]}`, star, http.StatusOK, "AdminTVAccessAllowances",
			"Taking every allowance away from a profile."),
		c("admin_tv_access_not_found", "getAdminTVProfileAccess", http.MethodGet, "/tv/access/users/7/profiles/p-other", "", actingRequestAdmin, http.StatusNotFound, "",
			"A profile the account does not have: not found."),
		c("admin_tv_access_reach", "getAdminTVAccessReach", http.MethodGet, "/tv/access/reach?source_id=src-1", "", actingRequestAdmin, http.StatusOK, "AdminTVAccessReach",
			"Who can watch a live source: a group that reaches all of it, an account that reaches one of its groups."),
		c("admin_tv_access_explain", "explainAdminTVAccess", http.MethodGet, "/tv/access/explain?user_id=7&profile_id=p-child&channel_id=ch-1", "", actingRequestAdmin, http.StatusOK, "AdminTVAccessExplanation",
			"Why a child profile does not see a channel its grant reaches: the channel's rating is above its ceiling."),
	}
}

func TestAdminTVAccessInput(t *testing.T) {
	deps := fixtureDeps()
	deps.AdminTVAccess = newFakeTVAccess()
	h := newTestHandler(t, deps)
	if rec := do(t, h, http.MethodGet, adminTV+"/access/users/2147483648/profiles/p-child", "", actingRequestAdmin); rec.Code != http.StatusUnprocessableEntity || !strings.Contains(rec.Body.String(), "path.user_id") {
		t.Errorf("oversized account id = %d %s", rec.Code, rec.Body.String())
	}
	if rec := do(t, h, http.MethodPut, adminTV+"/access/groups/3", `{"allowances":[{"kind":"all","group":""}]}`, with(actingRequestAdmin, "If-Match", "*")); rec.Code != http.StatusUnprocessableEntity || !strings.Contains(rec.Body.String(), "body.allowances[0]") {
		t.Errorf("unexpected target member = %d %s", rec.Code, rec.Body.String())
	}
}

// TestAdminTVAccessRoutes pins what the fixtures do not: a stale validator
// is 412 with the current one, and a reach read takes exactly one target
// and pages.
func TestAdminTVAccessRoutes(t *testing.T) {
	deps := fixtureDeps()
	deps.AdminTVAccess = newFakeTVAccess()
	h := newTestHandler(t, deps)
	admin := func(path string) string { return Prefix + "/admin" + path }
	headers := func(k, v string) map[string]string { return with(actingRequestAdmin, k, v) }

	read := do(t, h, http.MethodGet, admin("/tv/access/groups/3"), "", actingRequestAdmin)
	tag := read.Header().Get("ETag")
	if read.Code != http.StatusOK || tag == "" {
		t.Fatalf("read: %d %q", read.Code, tag)
	}
	// The mode, names and channel counts change without a write of the
	// allowances, so a read is answered in full whatever it sends, and the
	// validator still guards the write.
	deps.AdminTVAccess.(*fakeTVAccess).mode = tv.AccessEveryone
	if rec := do(t, h, http.MethodGet, admin("/tv/access/groups/3"), "", headers("If-None-Match", tag)); rec.Code != http.StatusOK ||
		!strings.Contains(rec.Body.String(), `"mode":"everyone"`) || rec.Header().Get("ETag") != tag {
		t.Errorf("a read after the mode changed, with the validator: %d %s, ETag %q; want 200 in everyone mode with %q", rec.Code, rec.Body.String(), rec.Header().Get("ETag"), tag)
	}
	body := `{"allowances":[{"kind":"all"}]}`
	if rec := do(t, h, http.MethodPut, admin("/tv/access/groups/3"), body, actingRequestAdmin); rec.Code != http.StatusPreconditionRequired {
		t.Errorf("a write without If-Match: %d, want 428", rec.Code)
	}
	written := do(t, h, http.MethodPut, admin("/tv/access/groups/3"), body, headers("If-Match", tag))
	if written.Code != http.StatusOK || written.Header().Get("ETag") == tag {
		t.Fatalf("a write with the current validator: %d %s", written.Code, written.Body.String())
	}
	stale := do(t, h, http.MethodPut, admin("/tv/access/groups/3"), body, headers("If-Match", tag))
	if stale.Code != http.StatusPreconditionFailed || stale.Header().Get("ETag") != written.Header().Get("ETag") {
		t.Errorf("a write with a stale validator: %d, ETag %q; want 412 with %q", stale.Code, stale.Header().Get("ETag"), written.Header().Get("ETag"))
	}
	for _, query := range []string{"", "?source_id=src-1&collection_id=col-1"} {
		if rec := do(t, h, http.MethodGet, admin("/tv/access/reach"+query), "", actingRequestAdmin); rec.Code != http.StatusUnprocessableEntity {
			t.Errorf("reach %q: %d, want 422", query, rec.Code)
		}
	}
	if rec := do(t, h, http.MethodGet, admin("/tv/access/reach?collection_id=col-9"), "", actingRequestAdmin); rec.Code != http.StatusNotFound {
		t.Errorf("reach of an unknown collection: %d, want 404", rec.Code)
	}
	var page struct {
		Items []AdminTVAccessReachItem `json:"items"`
		Page  PageInfo                 `json:"page"`
	}
	first := do(t, h, http.MethodGet, admin("/tv/access/reach?source_id=src-1&limit=1"), "", actingRequestAdmin)
	if err := json.NewDecoder(first.Body).Decode(&page); err != nil || len(page.Items) != 1 || !page.Page.HasMore {
		t.Fatalf("reach first page: %+v, %v", page, err)
	}
	second := do(t, h, http.MethodGet, admin("/tv/access/reach?source_id=src-1&limit=1&cursor="+page.Page.NextCursor), "", actingRequestAdmin)
	page.Items, page.Page = nil, PageInfo{}
	if err := json.NewDecoder(second.Body).Decode(&page); err != nil || len(page.Items) != 1 || page.Items[0].Subject.Kind != "user" || page.Page.HasMore {
		t.Errorf("reach second page: %+v, %v", page, err)
	}
	if rec := do(t, h, http.MethodGet, admin("/tv/access/explain?user_id=7&profile_id=p-child&channel_id=ch-404"), "", actingRequestAdmin); rec.Code != http.StatusNotFound {
		t.Errorf("explain of an unknown channel: %d, want 404", rec.Code)
	}
	if rec := do(t, h, http.MethodPatch, admin("/tv/settings"), `{"access_mode":"sometimes"}`, headers("If-Match", "*")); rec.Code != http.StatusUnprocessableEntity {
		t.Errorf("an unknown access mode: %d, want 422", rec.Code)
	}
}

// heldTVSettings holds the settings and counts a test changes between
// requests, as another administrator or an allowance write would.
type heldTVSettings struct {
	settings   tv.Settings
	counts     tv.AccessCounts
	guideRated *int
	countsErr  error
}

func (f *heldTVSettings) ReadAdminTVSettings(context.Context) (tv.AdminSettings, error) {
	return tv.AdminSettings{Settings: f.settings, RestrictedAccess: f.counts, GuideRatedLiveChannels: f.guideRated}, f.countsErr
}

func (f *heldTVSettings) UpdateAdminTVSettings(ctx context.Context, patch tv.SettingsPatch, guard func(tv.AdminSettings) error) (tv.AdminSettings, error) {
	current, err := f.ReadAdminTVSettings(ctx)
	if err != nil {
		return tv.AdminSettings{}, err
	}
	if err := guard(current); err != nil {
		return tv.AdminSettings{}, err
	}
	updated, err := f.settings.Apply(patch)
	if field, ok := errors.AsType[*tv.SettingsFieldError](err); ok {
		return tv.AdminSettings{}, &handlers.APIError{Status: http.StatusBadRequest, Code: "bad_request", Field: field.Setting, Message: field.Detail()}
	}
	if err != nil {
		return tv.AdminSettings{}, err
	}
	f.settings = updated
	current.Settings = updated
	return current, nil
}

// TestAdminTVSettingsSaveReadsTheCountsFirst: a save whose counts cannot be
// read fails before it changes anything, never after the change commits.
func TestAdminTVSettingsSaveReadsTheCountsFirst(t *testing.T) {
	deps := fixtureDeps()
	held := &heldTVSettings{settings: tv.DefaultSettings(), counts: tv.AccessCounts{Accounts: 1}}
	deps.AdminTVSettings = held
	h := newTestHandler(t, deps)
	path := Prefix + "/admin/tv/settings"
	tag := do(t, h, http.MethodGet, path, "", actingRequestAdmin).Header().Get("ETag")
	held.countsErr = errors.New("the counts cannot be read")
	saved := do(t, h, http.MethodPatch, path, `{"access_mode":"restricted"}`, with(actingRequestAdmin, "If-Match", tag))
	if saved.Code < 500 {
		t.Fatalf("a save whose counts cannot be read: %d, want a server error", saved.Code)
	}
	if held.settings.AccessMode == tv.AccessRestricted {
		t.Error("the save changed the mode though it failed")
	}
}

// TestAdminTVSourceLimitSettings: both source limits are saved and read
// back, and a value that is not a whole number in range is refused at the
// field it was sent in, with nothing saved.
func TestAdminTVSourceLimitSettings(t *testing.T) {
	deps := fixtureDeps()
	held := &heldTVSettings{settings: tv.DefaultSettings()}
	deps.AdminTVSettings = held
	h := newTestHandler(t, deps)
	path := Prefix + "/admin/tv/settings"
	patch := func(body string) *httptest.ResponseRecorder {
		return do(t, h, http.MethodPatch, path, body, with(actingRequestAdmin, "If-Match", "*"))
	}
	if rec := patch(`{"max_live_sources":200,"max_guide_sources":400}`); rec.Code != http.StatusOK {
		t.Fatalf("save = %d %s", rec.Code, rec.Body.String())
	}
	read := do(t, h, http.MethodGet, path, "", actingRequestAdmin).Body.String()
	if !strings.Contains(read, `"max_live_sources":200`) || !strings.Contains(read, `"max_guide_sources":400`) {
		t.Errorf("read back: %s", read)
	}
	before := held.settings
	for _, field := range []struct{ name, past string }{{"max_live_sources", "201"}, {"max_guide_sources", "401"}} {
		for _, value := range []string{"0", field.past, `"many"`, "1.5", "null"} {
			rec := patch(`{"show_source_groups":true,"` + field.name + `":` + value + `}`)
			var doc problemDoc
			decodeBody(t, rec.Body, &doc)
			if rec.Code < 400 || rec.Code >= 500 || !slices.ContainsFunc(doc.Errors, func(e ProblemError) bool { return e.Location == "body."+field.name }) {
				t.Errorf("%s = %s: %d %+v; want a refusal at the field", field.name, value, rec.Code, doc)
			}
			if held.settings != before {
				t.Fatalf("%s = %s changed the settings to %+v", field.name, value, held.settings)
			}
		}
	}
}

// TestAdminTVSettingsReadCoversTheWholeAnswer: the settings read is
// conditional and its validator covers the whole answer, so an unchanged
// read is 304 and one after the counts or the mode changed is 200 with them;
// a write is guarded by the settings only, so counts that moved since the
// read never refuse it, and a stale one is 412 with the tag a read gives.
func TestAdminTVSettingsReadCoversTheWholeAnswer(t *testing.T) {
	deps := fixtureDeps()
	held := &heldTVSettings{settings: tv.DefaultSettings(), counts: tv.AccessCounts{Accounts: 3, Administrators: 1}}
	deps.AdminTVSettings = held
	h := newTestHandler(t, deps)
	path := Prefix + "/admin/tv/settings"
	readTag := func() string {
		t.Helper()
		read := do(t, h, http.MethodGet, path, "", actingRequestAdmin)
		if read.Code != http.StatusOK || read.Header().Get("ETag") == "" {
			t.Fatalf("read: %d %q", read.Code, read.Header().Get("ETag"))
		}
		return read.Header().Get("ETag")
	}
	first := readTag()
	if same := do(t, h, http.MethodGet, path, "", with(actingRequestAdmin, "If-None-Match", first)); same.Code != http.StatusNotModified {
		t.Errorf("an unchanged read with its validator: %d, want 304", same.Code)
	}

	held.counts.Accounts = 4
	counted := do(t, h, http.MethodGet, path, "", with(actingRequestAdmin, "If-None-Match", first))
	if counted.Code != http.StatusOK || !strings.Contains(counted.Body.String(), `"accounts":4`) || counted.Header().Get("ETag") == first {
		t.Errorf("a read after the counts changed, with the old validator: %d %s; want 200 with the new count and tag", counted.Code, counted.Body.String())
	}

	held.guideRated = new(7)
	if rated := do(t, h, http.MethodGet, path, "", with(actingRequestAdmin, "If-None-Match", counted.Header().Get("ETag"))); rated.Code != http.StatusOK ||
		!strings.Contains(rated.Body.String(), `"guide_rated_live_channel_count":7`) {
		t.Errorf("a read after the guide began to rate programs, with the old validator: %d %s; want 200 with the count", rated.Code, rated.Body.String())
	}

	beforeFlip := readTag()
	held.settings.AccessMode = tv.AccessRestricted
	flipped := do(t, h, http.MethodGet, path, "", with(actingRequestAdmin, "If-None-Match", beforeFlip))
	if flipped.Code != http.StatusOK || !strings.Contains(flipped.Body.String(), `"access_mode":"restricted"`) {
		t.Errorf("a read after the mode changed, with the old validator: %d %s; want 200 with the new mode", flipped.Code, flipped.Body.String())
	}

	// Counts move between this administrator's read and save: the save stands.
	current := readTag()
	held.counts.Accounts = 5
	saved := do(t, h, http.MethodPatch, path, `{"enabled":true}`, with(actingRequestAdmin, "If-Match", current))
	if saved.Code != http.StatusOK {
		t.Fatalf("a save after only the counts moved: %d %s; want 200", saved.Code, saved.Body.String())
	}
	if got, want := saved.Header().Get("ETag"), readTag(); got != want {
		t.Errorf("the save's tag %s, want the tag a read now gives, %s", got, want)
	}

	// A save against settings that changed since is refused with the tag to retry with.
	stale := do(t, h, http.MethodPatch, path, `{"enabled":false}`, with(actingRequestAdmin, "If-Match", current))
	if stale.Code != http.StatusPreconditionFailed || stale.Header().Get("ETag") != readTag() {
		t.Errorf("a save against changed settings: %d, ETag %q; want 412 with the current read's tag", stale.Code, stale.Header().Get("ETag"))
	}
}
