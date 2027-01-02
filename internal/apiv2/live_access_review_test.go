package apiv2

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/url"
	"os"
	"strings"
	"testing"

	"github.com/Silo-Server/silo-server/internal/tv"
	"github.com/Silo-Server/silo-server/internal/tv/liveaccess"
)

// fakeLiveAccess is a server where group 3 has the tuner src-1 and account 7
// follows it, with the child p-child. A write is refused with a fixed review
// until it carries its token.
type fakeLiveAccess struct {
	inactive  bool
	dismissed bool
	requests  []string // what named each write
	saved     []tv.AccessSettingWrite
	review    *tv.AccessReview
}

type fakeReviewKey struct{}

func newFakeLiveAccess(channels int) *fakeLiveAccess {
	f := &fakeLiveAccess{}
	state := f.state()
	child := liveaccess.ProfileKey{UserID: 7, ProfileID: "p-child"}
	change := liveaccess.ProfileChange{Profile: child, Before: 1, After: 1 + channels,
		Limits: &liveaccess.LimitChange{Before: liveaccess.ProgramLimits{Ceiling: "G"}, After: liveaccess.ProgramLimits{Ceiling: "PG"}},
		Stays:  []liveaccess.Stay{{ChannelID: "news", Via: []liveaccess.Target{{Kind: liveaccess.TargetSource, SourceID: "src-1"}}}}}
	for i := range channels {
		id := fmt.Sprintf("ch-%03d", i)
		change.Added.Count++
		if change.Added.Count <= liveaccess.ListedChannels {
			change.Added.IDs = append(change.Added.IDs, id)
		}
		state.Names.Channels[id] = tv.Channel{ID: id, Name: "Channel " + id, SourceID: "src-1"}
	}
	f.review = &tv.AccessReview{Token: "lar1-token", Changes: []liveaccess.ProfileChange{change},
		Approvals: []liveaccess.Approval{{CollectionID: "col-1", ChannelIDs: []string{"news"}}}, Names: state.Names}
	return f
}

func (f *fakeLiveAccess) state() *tv.AccessState {
	target := liveaccess.Target{Kind: liveaccess.TargetSource, SourceID: "src-1"}
	return &tv.AccessState{State: liveaccess.State{
		Channels: []liveaccess.Channel{{ID: "news", SourceID: "src-1"}, {ID: "weather", SourceID: "src-1", Off: true}},
		Groups:   map[int64]liveaccess.Setting{3: {Mode: liveaccess.ModeChosen, Targets: []liveaccess.Target{target}}},
		Accounts: map[int]liveaccess.Account{7: {GroupID: 3}},
		Profiles: map[liveaccess.ProfileKey]liveaccess.Profile{
			{UserID: 7, ProfileID: "p-child"}: {Child: true, Limited: true}, {UserID: 7, ProfileID: "p-main"}: {}},
	}, Names: tv.AccessNames{
		Channels:    map[string]tv.Channel{"news": {ID: "news", Number: "4", Name: "News", SourceID: "src-1"}, "weather": {ID: "weather", Name: "Weather", SourceID: "src-1"}},
		Collections: map[string]string{"col-1": "Cartoons"}, Sources: map[string]string{"src-1": "Rooftop antenna"},
		Groups: map[int64]string{3: "Family"}, Accounts: map[int]string{7: "parent"},
		Profiles: map[liveaccess.ProfileKey]string{{UserID: 7, ProfileID: "p-child"}: "Teen", {UserID: 7, ProfileID: "p-main"}: "Parent"},
	}}
}

func (f *fakeLiveAccess) AdminTVLiveAccessActive() bool { return !f.inactive }

func (f *fakeLiveAccess) AdminTVLiveAccess(context.Context) (*tv.AccessState, error) {
	return f.state(), nil
}

func (f *fakeLiveAccess) ReviewLiveAccess(ctx context.Context, token string, preview bool) context.Context {
	return context.WithValue(ctx, fakeReviewKey{}, [2]any{token, preview})
}

// write is a reviewed write of a store.
func (f *fakeLiveAccess) write(ctx context.Context) error {
	f.requests = append(f.requests, tv.ReviewedRequest(ctx))
	if sent, _ := ctx.Value(fakeReviewKey{}).([2]any); sent[1] == true || sent[0] != f.review.Token {
		return tv.RefuseAccessReview(ctx, f.review)
	}
	return nil
}

func (f *fakeLiveAccess) AdminTVLiveAccessSetting(_ context.Context, subject tv.AccessSubject) (tv.AccessSetting, *tv.AccessState, error) {
	setting, err := f.setting(subject)
	return setting, f.state(), err
}

func (f *fakeLiveAccess) setting(subject tv.AccessSubject) (tv.AccessSetting, error) {
	switch subject.ID() {
	case "group/3":
		return tv.AccessSetting{Subject: subject, Mode: liveaccess.ModeChosen,
			Targets: []liveaccess.ProfileTarget{{Target: liveaccess.Target{Kind: liveaccess.TargetSource, SourceID: "src-1"}}}}, nil
	case "user/7":
		return tv.AccessSetting{Subject: subject, Follows: true}, nil
	case "profile/7/p-child":
		return tv.AccessSetting{Subject: subject, Targets: []liveaccess.ProfileTarget{{Target: liveaccess.Target{Kind: liveaccess.TargetChannel, ChannelID: "news"}, Strict: true}}}, nil
	}
	return tv.AccessSetting{}, tv.ErrAccessNotSettable
}

func (f *fakeLiveAccess) ReplaceAdminTVLiveAccessSetting(ctx context.Context, subject tv.AccessSubject, in tv.AccessSettingWrite, _ int,
	guard func(tv.AccessSetting) error) (tv.AccessSetting, *tv.AccessState, error) {
	current, err := f.setting(subject)
	if err != nil {
		return tv.AccessSetting{}, nil, err
	}
	if err := guard(current); err != nil {
		return tv.AccessSetting{}, nil, err
	}
	if err := f.write(ctx); err != nil {
		return tv.AccessSetting{}, nil, err
	}
	f.saved = append(f.saved, in)
	return current, f.state(), nil
}

func (f *fakeLiveAccess) AllowAdminTVCollectionChannels(ctx context.Context, _ string, _ []string) error {
	return f.write(ctx)
}

func (f *fakeLiveAccess) AdminTVUpgradeNotice(context.Context) (*tv.UpgradeNotice, error) {
	if f.dismissed {
		return nil, nil
	}
	return &tv.UpgradeNotice{At: fakeTVTime, Collections: []tv.NamedID{{ID: "col-1", Name: "Teen's channels"}}, Total: 1, NoLiveStreams: 2,
		Profiles: []tv.UpgradeNoticeProfile{{Profile: liveaccess.ProfileKey{UserID: 7, ProfileID: "p-child"}, UserName: "parent", ProfileName: "Teen", ChildCeiling: true,
			Lost: []tv.NamedID{{ID: "ch-1", Name: "Late Night"}}, LostCount: 1, AutomaticCount: 0}}}, nil
}

func (f *fakeLiveAccess) DismissAdminTVUpgradeNotice(context.Context) error {
	f.dismissed = true
	return nil
}

// TestLiveAccessIsSavedAsReviewed follows a setting through the API: refused
// with a review that is cut short but counts everything, never saved by a
// preview, saved with the review's token. Every operation that names itself
// reviewed exists.
func TestLiveAccessIsSavedAsReviewed(t *testing.T) {
	deps := fixtureDeps()
	access := newFakeLiveAccess(60)
	deps.AdminTVLiveAccess, deps.LiveAccessReviewer = access, access
	h := newTestHandler(t, deps)
	path := Prefix + "/admin/tv/live-access/groups/3"
	read := do(t, h, http.MethodGet, path, "", actingRequestAdmin)
	var setting AdminTVLiveAccessSetting
	if err := json.Unmarshal(read.Body.Bytes(), &setting); err != nil || read.Code != http.StatusOK || setting.Mode != "chosen" || setting.Channels != 1 ||
		setting.Targets[0].Name != "Rooftop antenna" || setting.Targets[0].Channels != 1 {
		t.Fatalf("read: %d %s %v", read.Code, read.Body.String(), err)
	}
	put := func(token string) (int, *Problem) {
		t.Helper()
		headers := with(actingRequestAdmin, "If-Match", read.Header().Get("ETag"))
		if token != "" {
			headers = with(headers, liveAccessReviewHeader, token)
		}
		rec := do(t, h, http.MethodPut, path, `{"mode":"all"}`, headers)
		p := new(Problem)
		if rec.Code != http.StatusOK {
			if err := json.Unmarshal(rec.Body.Bytes(), p); err != nil {
				t.Fatal(err)
			}
		}
		return rec.Code, p
	}
	for _, token := range []string{"", "lar1-older", liveAccessPreview} {
		code, p := put(token)
		if code != http.StatusConflict || p.Type != TypeLiveAccessReviewRequired.URI() || p.LiveAccessReview == nil {
			t.Fatalf("with %q: %d %+v; want 409 with a review", token, code, p)
		}
		review := p.LiveAccessReview
		child := review.Profiles[0]
		if review.Token != "lar1-token" || !review.ChangesAccess || child.ProfileName != "Teen" || child.Added.Count != 60 || len(child.Added.ChannelIDs) != liveAccessReviewChannels ||
			child.LimitsAfter.ContentRating != "PG" || child.Stays[0].Via[0].Name != "Rooftop antenna" || review.Allowed[0].CollectionName != "Cartoons" || len(review.Channels) != liveAccessReviewChannels+1 {
			t.Errorf("with %q: review %+v", token, review)
		}
	}
	if len(access.saved) != 0 {
		t.Fatalf("saved without its review: %+v", access.saved)
	}
	if code, p := put("lar1-token"); code != http.StatusOK || len(access.saved) != 1 || access.saved[0].Mode != liveaccess.ModeAll {
		t.Errorf("with the review's token: %d %+v, saved %+v", code, p, access.saved)
	}
	if want := "PUT " + path + "\n" + `{"mode":"all"}`; access.requests[0] != want {
		t.Errorf("a review is of %q, want %q", access.requests[0], want)
	}

	user := do(t, h, http.MethodGet, Prefix+"/admin/tv/live-access/users/7", "", actingRequestAdmin)
	requireContains(t, user.Body.String(), `"mode":"group"`)
	requireContains(t, do(t, h, http.MethodGet, Prefix+"/admin/tv/live-access/users/7/profiles/p-child", "", actingRequestAdmin).Body.String(), `"unrated_blocked":true`)
	requireProblem(t, do(t, h, http.MethodGet, Prefix+"/admin/tv/live-access/users/7/profiles/p-main", "", actingRequestAdmin), TypeNotFound)
	people := do(t, h, http.MethodGet, Prefix+"/admin/tv/live-access/people?channel_id=news", "", actingRequestAdmin)
	requireContains(t, people.Body.String(), `"group_name":"Family"`)
	requireContains(t, people.Body.String(), `"reason":"not_added"`)
	requireProblem(t, do(t, h, http.MethodGet, Prefix+"/admin/tv/live-access/people", "", actingRequestAdmin), TypeValidationFailed)
	requireContains(t, do(t, h, http.MethodGet, Prefix+"/admin/tv/live-access/users/7/profiles/p-main/channels", "", actingRequestAdmin).Body.String(), `"access":true`)

	requireContains(t, do(t, h, http.MethodGet, Prefix+"/admin/tv/live-access/users/7/profiles/p-main/channels?search=WEA", "", actingRequestAdmin).Body.String(), `"items":[{"id":"weather"`)
	draft := do(t, h, http.MethodPost, Prefix+"/admin/tv/live-access/draft", `{"user_id":"7","profile_id":"p-child","mode":"chosen","targets":[{"kind":"channel","channel_id":"news"}]}`, actingRequestAdmin)
	requireContains(t, draft.Body.String(), `"channels":1`)
	requireProblem(t, do(t, h, http.MethodPost, Prefix+"/admin/tv/live-access/draft", `{"user_id":"7","profile_id":"p-main","mode":"chosen"}`, actingRequestAdmin), TypeNotFound)

	only := do(t, h, http.MethodGet, Prefix+"/admin/tv/live-access/people?channel_id=news&access=has", "", actingRequestAdmin).Body.String()
	requireContains(t, only, `"has":1`)
	if strings.Contains(only, `"reason"`) {
		t.Errorf("who has the channel lists who doesn't: %s", only)
	}
	// Pages of one follow on, and a search keeps a profile by its account.
	list := func(query string) (out AdminTVLiveAccessSubjects) {
		t.Helper()
		rec := do(t, h, http.MethodGet, Prefix+"/admin/tv/live-access/subjects?"+query, "", actingRequestAdmin)
		if err := json.Unmarshal(rec.Body.Bytes(), &out); err != nil || rec.Code != http.StatusOK {
			t.Fatalf("%s: %d %s", query, rec.Code, rec.Body)
		}
		return out
	}
	var kinds []string
	for query := ""; ; {
		page := list("limit=1" + query)
		for _, item := range page.Items {
			kinds = append(kinds, item.Kind+":"+item.Name)
		}
		if !page.Page.HasMore {
			break
		}
		query = "&cursor=" + url.QueryEscape(page.Page.NextCursor)
	}
	if got := strings.Join(kinds, " "); got != "group:Family user:parent profile:Teen" {
		t.Errorf("whose access can be set: %s", got)
	}
	requireContains(t, do(t, h, http.MethodGet, Prefix+"/admin/tv/live-access/collections", "", actingRequestAdmin).Body.String(), `"items":[`)
	requireProblem(t, do(t, h, http.MethodGet, Prefix+"/admin/tv/live-access/subjects?access=has", "", actingRequestAdmin), TypeValidationFailed)
	requireContains(t, do(t, h, http.MethodGet, Prefix+"/admin/tv/live-access/groups", "", actingRequestAdmin).Body.String(), `{"group_id":"3","mode":"chosen","channels":1}`)
	requireContains(t, do(t, h, http.MethodGet, Prefix+"/admin/tv/live-access/users/7/profiles", "", actingRequestAdmin).Body.String(), `{"profile_id":"p-main","limited":false,"channels":1`)

	declared := map[string]bool{}
	for _, op := range declaredForLiveAccess(t) {
		declared[op] = true
	}
	for id := range liveAccessReviewed {
		if !declared[id] {
			t.Errorf("%s is reviewed and is no operation", id)
		}
	}
}

func requireContains(t *testing.T, body, want string) {
	t.Helper()
	if !strings.Contains(body, want) {
		t.Errorf("answer lacks %s: %s", want, body)
	}
}

// declaredForLiveAccess are the operations of the committed contract that
// take a review.
func declaredForLiveAccess(t *testing.T) (ids []string) {
	t.Helper()
	data, err := os.ReadFile("../../contracts/api/v2/openapi.json")
	if err != nil {
		t.Fatal(err)
	}
	var spec struct {
		Paths map[string]map[string]struct {
			OperationID string `json:"operationId"`
			Parameters  []struct{ Name string }
		}
	}
	if err := json.Unmarshal(data, &spec); err != nil {
		t.Fatal(err)
	}
	for _, path := range spec.Paths {
		for _, op := range path {
			for _, parameter := range op.Parameters {
				if parameter.Name == liveAccessReviewHeader {
					ids = append(ids, op.OperationID)
				}
			}
		}
	}
	return ids
}

// TestAReviewIsOfTheWholeBody holds what names a request to its body: the same
// members in another order are the same write, and null is not the same as
// absent.
func TestAReviewIsOfTheWholeBody(t *testing.T) {
	body := func(s string) string { return requestBody([]byte(s)) }
	if body(`{"a":1,"b":[2]}`) != body(`{ "b":[2], "a":1 }`) {
		t.Error("the order of members makes another request")
	}
	if body(`{"role":"user","access_group_id":null}`) == body(`{"role":"user"}`) || body(`{"targets":[]}`) == body(`{"targets":["sports"]}`) {
		t.Error("two bodies that store something else are one request")
	}
}
