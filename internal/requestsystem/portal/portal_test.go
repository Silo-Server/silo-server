package portal_test

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"slices"
	"testing"

	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/structpb"

	pluginv1 "github.com/Silo-Server/silo-plugin-sdk/pkg/pluginproto/silo/plugin/v1"

	"github.com/Silo-Server/silo-server/internal/metadata/tmdb"
	mediarequests "github.com/Silo-Server/silo-server/internal/requests"
	"github.com/Silo-Server/silo-server/internal/requests/conditions"
	"github.com/Silo-Server/silo-server/internal/requestsystem"
	"github.com/Silo-Server/silo-server/internal/requestsystem/portal"
	"github.com/Silo-Server/silo-server/internal/requestsystem/rules"
)

const (
	allowed = pluginv1.RequestPermissionLevel_REQUEST_PERMISSION_LEVEL_ALLOWED

	create  = pluginv1.RequestActionKind_REQUEST_ACTION_KIND_CREATE
	approve = pluginv1.RequestActionKind_REQUEST_ACTION_KIND_APPROVE
	cancel  = pluginv1.RequestActionKind_REQUEST_ACTION_KIND_CANCEL
	retry   = pluginv1.RequestActionKind_REQUEST_ACTION_KIND_RETRY
	other   = pluginv1.RequestActionKind_REQUEST_ACTION_KIND_OTHER
)

// desk fakes everything around the portal: one active system, the records in
// it, what each account holds, and a plugin that answers with form.
type desk struct {
	followed string
	system   *portal.System
	records  []*pluginv1.RequestRecord
	holds    map[int][]string                    // permission keys by account
	refuse   error                               // Silo's own check
	above    error                               // the rating limit on a title
	within   map[mediarequests.WatchlistKey]bool // titles within the limit, instead of above
	alone    bool                                // the profile sees only its own requests
	paged    bool                                // lists give one record at a time
	app      string                              // the connected app that made every record
	form     *pluginv1.RequestForm
	// acted are the calls that would have changed something, asked the ones
	// that only looked.
	acted, asked []*pluginv1.RequestActionRequest
	answered     *pluginv1.RequestActionResponse
	late         bool                          // answered while the plugin was asked for the form
	left         *int32                        // requests left of every permission
	ceiling      string                        // the only rating the viewer may see
	rating       string                        // of every record
	kept         *conditions.Facts             // with every record
	ratings      map[string]string             // of some records, by ID
	finds        []*pluginv1.RequestTitleMatch // what the plugin finds
	looked       []*pluginv1.FindRequestTitlesRequest
	source       requestsystem.Source // of the last action
	rules        []rules.Rule
	facts        *conditions.Facts // of any movie or series; nil when it cannot be looked up
	factsRead    int
}

func (d *desk) Active(context.Context) (*portal.System, error) { return d.system, nil }
func (d *desk) Plugin(context.Context, requestsystem.Owner) (requestsystem.Plugin, error) {
	return finder{desk: d}, nil
}
func (d *desk) WithinCeiling(_ context.Context, _ mediarequests.Viewer, ratings ...string) ([]bool, error) {
	out := make([]bool, len(ratings))
	for i, rating := range ratings {
		out[i] = d.ceiling == "" || rating == d.ceiling
	}
	return out, nil
}

// finder is the plugin as a source of titles.
type finder struct {
	requestsystem.Plugin
	desk *desk
}

func (f finder) FindTitles(_ context.Context, req *pluginv1.FindRequestTitlesRequest) (*pluginv1.FindRequestTitlesResponse, error) {
	f.desk.looked = append(f.desk.looked, req)
	return &pluginv1.FindRequestTitlesResponse{Titles: f.desk.finds, NextPageToken: "2"}, nil
}
func (d *desk) List(_ context.Context, _ requestsystem.Owner, mediaType string) ([]rules.Rule, error) {
	return slices.DeleteFunc(slices.Clone(d.rules), func(rule rules.Rule) bool { return mediaType != "" && rule.MediaType != mediaType }), nil
}
func (d *desk) TitleFacts(context.Context, mediarequests.MediaType, int) (conditions.Facts, error) {
	d.factsRead++
	if d.facts == nil {
		return conditions.Facts{}, mediarequests.ErrTitleUnavailable
	}
	return *d.facts, nil
}
func (d *desk) CheckRequestAccess(context.Context, mediarequests.Viewer) error { return d.refuse }
func (d *desk) CheckTitleAccess(context.Context, mediarequests.Viewer, mediarequests.MediaType, int) error {
	return errors.Join(d.refuse, d.above)
}
func (d *desk) WithinRatingLimits(_ context.Context, _ mediarequests.Viewer, titles []mediarequests.WatchlistKey) (map[mediarequests.WatchlistKey]bool, error) {
	if d.within != nil {
		return d.within, nil
	}
	out := map[mediarequests.WatchlistKey]bool{}
	for _, title := range titles {
		out[title] = d.above == nil
	}
	return out, nil
}
func (d *desk) SeesHousehold(context.Context, mediarequests.Viewer) (bool, error) {
	return !d.alone, nil
}
func (d *desk) Sources(_ context.Context, _ requestsystem.Owner, ids []string) (map[string]requestsystem.Source, error) {
	out := map[string]requestsystem.Source{}
	for _, id := range ids {
		out[id] = requestsystem.Source{AppKeyID: d.app, ContentRating: cmp.Or(d.ratings[id], d.rating), Facts: d.kept}
	}
	return out, nil
}
func (d *desk) CheckTitleRequest(_ context.Context, _ mediarequests.Viewer, media mediarequests.MediaType, _ int) (*mediarequests.RequestTitle, error) {
	if d.refuse != nil {
		return nil, d.refuse
	}
	return &mediarequests.RequestTitle{MediaType: media, Name: "Silo's name", Year: 2026, ExternalIDs: map[string]string{"tmdb": "1"},
		Seasons: []tmdb.SeasonSummary{{Number: 0, Name: "Specials"}, {Number: 1, Name: "Season 1", EpisodeCount: 8, AirDate: "2026-01-02"}},
		Facts:   mediarequests.RoutingFacts{Anime: true, OriginalLanguage: "ja", GenreIDs: []int{16}, ContentRating: new("TV-14"), SeriesStatus: new("ended")}}, nil
}
func (d *desk) Grants(_ context.Context, _ requestsystem.Owner, person requestsystem.Person) (map[string][]*pluginv1.RequestGrant, error) {
	var out []*pluginv1.RequestGrant
	for _, key := range d.holds[person.AccountID] {
		out = append(out, &pluginv1.RequestGrant{Key: key, Level: allowed, Remaining: d.left})
	}
	return map[string][]*pluginv1.RequestGrant{"movie": out, "music": out}, nil
}
func (d *desk) Identity(context.Context, requestsystem.Person) (*pluginv1.RequestViewer, error) {
	return &pluginv1.RequestViewer{DisplayName: "Someone", Email: "someone@example.test"}, nil
}
func (d *desk) Names(context.Context, []requestsystem.Person) (map[requestsystem.Person]string, error) {
	return nil, nil
}
func (d *desk) GetRecords(_ context.Context, _ requestsystem.Owner, ids []string) ([]*pluginv1.RequestRecord, error) {
	return slices.DeleteFunc(slices.Clone(d.records), func(r *pluginv1.RequestRecord) bool { return !slices.Contains(ids, r.GetId()) }), nil
}
func (d *desk) Followed(context.Context, requestsystem.Owner, requestsystem.Person, []string) (map[string]bool, error) {
	if d.followed == "" {
		return nil, nil
	}
	return map[string]bool{d.followed: true}, nil
}
func (d *desk) SetFollow(_ context.Context, _ requestsystem.Owner, _ requestsystem.Person, _ mediarequests.FollowTarget, id string) error {
	d.followed = id
	return nil
}
func (d *desk) TitleRecords(_ context.Context, _ requestsystem.Owner, titles []*pluginv1.RequestTitle) ([][]*pluginv1.RequestRecord, error) {
	out := make([][]*pluginv1.RequestRecord, len(titles))
	for i := range out {
		out[i] = slices.Clone(d.records) // the caller may shorten its list
	}
	return out, nil
}
func (d *desk) ListRecords(_ context.Context, _ requestsystem.Owner, filter requestsystem.ListFilter, after *requestsystem.Cursor, _ int) ([]*pluginv1.RequestRecord, *requestsystem.Cursor, error) {
	if d.paged {
		at := 0
		if after != nil {
			at = 1 + slices.IndexFunc(d.records, func(r *pluginv1.RequestRecord) bool { return r.GetId() == after.ID })
		}
		if at == len(d.records)-1 {
			return d.records[at:], nil, nil
		}
		return d.records[at : at+1], &requestsystem.Cursor{ID: d.records[at].GetId()}, nil
	}
	return slices.DeleteFunc(slices.Clone(d.records), func(r *pluginv1.RequestRecord) bool {
		return filter.ProfileID != "" && r.GetProfileId() != filter.ProfileID
	}), nil, nil
}
func (d *desk) CountRecords(_ context.Context, _ requestsystem.Owner, filter requestsystem.ListFilter) (int, error) {
	if !filter.OpenOnly || filter.Approval != pluginv1.RequestApproval_REQUEST_APPROVAL_PENDING || !slices.Contains(filter.MediaTypes, "movie") {
		return 0, fmt.Errorf("counted %+v", filter)
	}
	return len(d.records), nil
}
func (d *desk) Answered(context.Context, requestsystem.Owner, *pluginv1.RequestActionRequest, requestsystem.Source) (*pluginv1.RequestActionResponse, error) {
	if d.late && len(d.asked) == 0 {
		return nil, nil
	}
	return d.answered, nil
}
func (d *desk) Act(_ context.Context, _ requestsystem.Owner, _ requestsystem.Plugin, req *pluginv1.RequestActionRequest, source requestsystem.Source) (*pluginv1.RequestActionResponse, error) {
	d.source = source
	if req.GetPreview() {
		d.asked = append(d.asked, req)
		return &pluginv1.RequestActionResponse{Result: &pluginv1.RequestActionResponse_Form{Form: proto.CloneOf(d.form)}}, nil
	}
	d.acted = append(d.acted, req)
	return &pluginv1.RequestActionResponse{Result: &pluginv1.RequestActionResponse_Done{Done: &pluginv1.RequestDone{}}}, nil
}

const (
	requester = 1
	stranger  = 2
	approver  = 3
	admin     = 4
)

func newDesk() (*desk, *portal.Service) {
	d := &desk{
		app:    "app",
		system: &portal.System{Owner: requestsystem.Owner{PluginID: "p", CapabilityID: "c"}, MediaTypes: []string{"movie"}, Ready: true},
		holds: map[int][]string{
			requester: {"request", "vote"}, stranger: {"request", "vote"}, approver: {"request.approve"}, admin: {"request", "request.4k", "request.approve", "vote"},
		},
		form: &pluginv1.RequestForm{Fields: []*pluginv1.RequestField{{
			Id: "version", Type: "select", DefaultValue: structpb.NewStringValue("4k"), Options: []*pluginv1.RequestFieldOption{
				{Value: "standard", Label: "Standard"}, {Value: "4k", Label: "4K", Permission: "request.4k"},
				{Value: "taken", Label: "Extended", DisabledReason: "Already in your library"},
				{Value: "hidden", Label: "8K", Permission: "request.8k", DisabledReason: "Requested by Sam"},
			},
		}}},
	}
	d.records = []*pluginv1.RequestRecord{{
		Id: "r1", Revision: 3, AccountId: "1", ProfileId: "one", Title: &pluginv1.RequestTitle{MediaType: "movie", Name: "Film"},
		Phase: pluginv1.RequestPhase_REQUEST_PHASE_WAITING, Label: "Waiting for approval", Reason: "private words", Data: []byte("secret"),
		Actions: []*pluginv1.RequestAction{
			{Id: "approve", Kind: approve}, {Id: "cancel", Kind: cancel}, {Id: "retry", Kind: retry},
			{Id: "vote", Kind: other, Permission: "vote"}, {Id: "upgrade", Kind: other, Permission: "request.4k"}, {Id: "unguarded", Kind: other},
			{Id: "approve_extra", Kind: approve, Permission: "vote"}, {Id: "cancel_extra", Kind: cancel, Permission: "request.4k"},
		},
	}}
	return d, portal.New(d, d, d, d, d, d, func() {})
}

func viewer(account int, profile string) portal.Viewer {
	return portal.Viewer{Viewer: mediarequests.Viewer{UserID: account, ProfileID: profile, IsAdmin: account == admin}}
}

func app(account int, profile string) portal.Viewer {
	v := viewer(account, profile)
	v.GrantedAppKeyID = "app"
	return v
}

// Each person sees and may take the actions that are theirs, and what they
// are not shown they cannot take either.
func TestActionsByPerson(t *testing.T) {
	for name, tc := range map[string]struct {
		who  portal.Viewer
		sees bool
		may  []string
	}{
		"requester":                     {viewer(requester, "one"), true, []string{"cancel", "retry", "vote"}},
		"another profile, same account": {viewer(requester, "two"), true, []string{"cancel", "retry", "vote"}},
		"stranger":                      {viewer(stranger, "one"), false, nil},
		"approver, not an admin":        {viewer(approver, "one"), true, []string{"approve", "cancel", "retry"}},
		"admin":                         {viewer(admin, "one"), true, []string{"approve", "cancel", "retry", "vote", "upgrade", "approve_extra", "cancel_extra"}},
		"app of the requester":          {app(requester, "one"), true, []string{"cancel", "retry", "vote"}},
		"app of another profile":        {app(requester, "two"), false, nil},
		"app of an admin":               {app(admin, "one"), false, nil},
	} {
		t.Run(name, func(t *testing.T) {
			d, s := newDesk()
			record, err := s.Get(t.Context(), tc.who, "r1")
			if !tc.sees {
				if !errors.Is(err, portal.ErrNotFound) {
					t.Fatalf("Get = %v, %v; want not found", record, err)
				}
			} else if err != nil {
				t.Fatal(err)
			}
			var shown []string
			if record != nil {
				if len(record.GetData()) != 0 {
					t.Error("the plugin's private data left the server")
				}
				for _, action := range record.GetActions() {
					shown = append(shown, action.GetId())
				}
			}
			if !slices.Equal(shown, tc.may) {
				t.Errorf("shown %v, want %v", shown, tc.may)
			}
			for _, action := range d.records[0].GetActions() {
				id, kind := action.GetId(), action.GetKind()
				before := len(d.acted)
				_, err := s.Act(t.Context(), tc.who, portal.Action{SubmissionID: "submission", ID: id, Kind: kind, RecordID: "r1", RecordRevision: 3})
				if forwarded := len(d.acted) > before; forwarded != slices.Contains(tc.may, id) || forwarded != (err == nil) {
					t.Errorf("%s: forwarded %v, error %v", id, forwarded, err)
				}
			}
		})
	}
}

// An app a person connected works with what it made itself, not with what they
// or another app of theirs asked for.
func TestConnectedAppKeepsToItsOwnRequests(t *testing.T) {
	d, s := newDesk()
	d.app = "another app"
	if record, err := s.Get(t.Context(), app(requester, "one"), "r1"); !errors.Is(err, portal.ErrNotFound) {
		t.Errorf("Get = %v, %v; want not found", record, err)
	}
	if _, err := s.Act(t.Context(), app(requester, "one"), portal.Action{ID: "cancel", Kind: cancel, RecordID: "r1"}); !errors.Is(err, portal.ErrNotFound) || len(d.acted) != 0 {
		t.Errorf("cancel = %v, want not found", err)
	}
	got, err := s.Titles(t.Context(), app(requester, "one"), []*pluginv1.RequestTitle{{MediaType: "movie"}})
	if err != nil || got[0].Records[0].GetId() != "" {
		t.Errorf("Titles = %v, %v; want no id", got, err)
	}
}

// The right to approve stays with the person, also where a plugin guards
// something else with it, and the plugin is not told the app has it.
func TestConnectedAppNeverApproves(t *testing.T) {
	d, s := newDesk()
	d.records[0].AccountId = "4" // the administrator's own, made through the app
	d.records[0].Actions = []*pluginv1.RequestAction{{Id: "approve", Kind: approve}, {Id: "force", Kind: other, Permission: "request.approve"}, {Id: "vote", Kind: other, Permission: "vote"}}
	d.form.Fields[0].Options[1].Permission = "request.approve"
	who := app(admin, "one")
	for id, kind := range map[string]pluginv1.RequestActionKind{"approve": approve, "force": other} {
		if _, err := s.Act(t.Context(), who, portal.Action{ID: id, Kind: kind, RecordID: "r1"}); !errors.Is(err, portal.ErrForbidden) {
			t.Errorf("%s = %v, want forbidden", id, err)
		}
	}
	ask := portal.Action{ID: "create", Kind: create, MediaType: "movie", TMDBID: 1, Values: &structpb.Struct{
		Fields: map[string]*structpb.Value{"version": structpb.NewStringValue("4k")},
	}}
	if _, err := s.Act(t.Context(), who, ask); err == nil {
		t.Error("a choice guarded by the right to approve was accepted")
	}
	if len(d.acted) != 0 {
		t.Fatalf("forwarded %v", d.acted)
	}
	if _, err := s.Act(t.Context(), who, portal.Action{ID: "vote", Kind: other, RecordID: "r1"}); err != nil {
		t.Fatal(err)
	}
	if slices.ContainsFunc(d.acted[0].GetViewer().GetGrants(), func(g *pluginv1.RequestGrant) bool { return g.GetKey() == "request.approve" }) {
		t.Error("the plugin was told the app may approve")
	}
}

// A blocked or rating limited profile neither sees nor manages what the rest
// of the household asked for, and asks for no more of a title above its limit.
func TestLimitedProfileKeepsToItself(t *testing.T) {
	d, s := newDesk()
	d.alone = true
	if _, err := s.Get(t.Context(), viewer(requester, "two"), "r1"); !errors.Is(err, portal.ErrNotFound) {
		t.Errorf("Get of a sibling's request = %v, want not found", err)
	}
	if records, _, err := s.List(t.Context(), viewer(requester, "two"), portal.ViewMine, nil, 10); err != nil || len(records) != 0 {
		t.Errorf("List = %v, %v; want nothing", records, err)
	}
	if _, err := s.Act(t.Context(), viewer(requester, "two"), portal.Action{ID: "cancel", Kind: cancel, RecordID: "r1"}); !errors.Is(err, portal.ErrNotFound) {
		t.Errorf("cancel of a sibling's request = %v, want not found", err)
	}
	d.above = mediarequests.ErrForbidden
	for id, kind := range map[string]pluginv1.RequestActionKind{"retry": retry, "vote": other} {
		if _, err := s.Act(t.Context(), viewer(requester, "one"), portal.Action{ID: id, Kind: kind, RecordID: "r1"}); !errors.Is(err, mediarequests.ErrForbidden) {
			t.Errorf("%s above the rating limit = %v, want forbidden", id, err)
		}
	}
	// Being an approver as well does not lift it.
	d.holds[requester] = append(d.holds[requester], "request.approve")
	if _, err := s.Act(t.Context(), viewer(requester, "two"), portal.Action{ID: "retry", Kind: retry, RecordID: "r1"}); !errors.Is(err, portal.ErrNotFound) {
		t.Errorf("retry as an approver above the rating limit = %v, want not found", err)
	}
	if len(d.acted) != 0 {
		t.Fatalf("forwarded %v", d.acted)
	}
	if _, err := s.Act(t.Context(), viewer(requester, "one"), portal.Action{ID: "cancel", Kind: cancel, RecordID: "r1"}); err != nil {
		t.Errorf("cancel of one's own request: %v", err)
	}
}

// An action the record does not offer is not forwarded, whatever it claims to
// be: an approve sent as a cancel would pass the wrong rule.
func TestActionNotOfferedIsStale(t *testing.T) {
	d, s := newDesk()
	for _, action := range []portal.Action{
		{ID: "approve", Kind: cancel, RecordID: "r1"}, {ID: "delete", Kind: cancel, RecordID: "r1"},
	} {
		response, err := s.Act(t.Context(), viewer(requester, "one"), action)
		if err != nil || response.GetStale().GetRecordId() != "r1" {
			t.Errorf("Act(%s as %s) = %v, %v; want stale", action.ID, action.Kind, response, err)
		}
	}
	if len(d.acted) != 0 {
		t.Fatalf("forwarded %v", d.acted)
	}
}

// An approver sees how many requests wait for them, and nobody else does.
func TestStatusCountsWhatWaits(t *testing.T) {
	d, s := newDesk()
	for who, want := range map[int]int{requester: 0, approver: len(d.records)} {
		status, err := s.Status(t.Context(), viewer(who, "one"))
		if err != nil || status.Waiting != want {
			t.Errorf("account %d: %+v, %v; want %d waiting", who, status, err, want)
		}
	}
}

// An approver with a rating limit of their own decides on what is within it and
// is not told of the rest. An administrator can decide on everything.
func TestLimitedApproverSeesOnlyWithinTheLimit(t *testing.T) {
	d, s := newDesk()
	d.alone = true
	titles := []*pluginv1.RequestTitle{{MediaType: "movie", ExternalIds: map[string]string{"tmdb": "1"}}}
	for name, tc := range map[string]struct {
		who   int
		above error
		sees  int
	}{
		"above the limit":  {approver, mediarequests.ErrForbidden, 0},
		"within the limit": {approver, nil, 1},
		"an administrator": {admin, mediarequests.ErrForbidden, 1},
	} {
		d.above = tc.above
		who := viewer(tc.who, "one")
		status, err := s.Status(t.Context(), who)
		if err != nil || status.Waiting != tc.sees {
			t.Errorf("%s: %+v, %v; want %d waiting", name, status, err, tc.sees)
		}
		for _, view := range []portal.View{portal.ViewQueue, portal.ViewAll} {
			if records, _, err := s.List(t.Context(), who, view, nil, 10); err != nil || len(records) != tc.sees {
				t.Errorf("%s: %s lists %v, %v; want %d", name, view, records, err, tc.sees)
			}
		}
		if got, err := s.Titles(t.Context(), who, titles); err != nil || len(got[0].Records) != tc.sees {
			t.Errorf("%s: Titles = %+v, %v; want %d", name, got, err, tc.sees)
		}
		if _, err := s.Get(t.Context(), who, "r1"); errors.Is(err, portal.ErrNotFound) != (tc.sees == 0) {
			t.Errorf("%s: Get = %v", name, err)
		}
		if _, err := s.Act(t.Context(), who, portal.Action{ID: "approve", Kind: approve, RecordID: "r1"}); errors.Is(err, portal.ErrNotFound) != (tc.sees == 0) {
			t.Errorf("%s: approve = %v", name, err)
		}
	}
	if len(d.acted) != 2 {
		t.Fatalf("forwarded %v, want the two allowed approvals", d.acted)
	}
}

// A page of the queue can hold nothing a limited approver may see.
func TestLimitedApproverCountsBeyondHiddenRequests(t *testing.T) {
	d, s := newDesk()
	d.alone, d.paged = true, true
	d.records = nil
	for _, tmdb := range []string{"1", "2", "3"} {
		d.records = append(d.records, &pluginv1.RequestRecord{Id: "r" + tmdb, AccountId: "1", ProfileId: "one", Title: &pluginv1.RequestTitle{
			MediaType: "movie", ExternalIds: map[string]string{"tmdb": tmdb},
		}})
	}
	d.within = map[mediarequests.WatchlistKey]bool{{MediaType: "movie", TMDBID: 2}: true, {MediaType: "movie", TMDBID: 3}: true}
	if status, err := s.Status(t.Context(), viewer(approver, "one")); err != nil || status.Waiting != 2 {
		t.Fatalf("Status = %+v, %v; want 2 waiting", status, err)
	}
}

// A repeated submission gets its first answer, though the title it asked for
// is taken by now and the action it chose is no longer offered.
func TestRepeatedSubmissionGetsItsAnswer(t *testing.T) {
	d, s := newDesk()
	d.answered = &pluginv1.RequestActionResponse{Result: &pluginv1.RequestActionResponse_Done{Done: &pluginv1.RequestDone{RecordIds: []string{"r9"}}}}
	d.form.Fields[0].Options[0].DisabledReason = "Requested by you"
	d.refuse = mediarequests.ErrTitleUnavailable
	for _, action := range []portal.Action{
		{ID: "create", Kind: create, MediaType: "movie", TMDBID: 1, SubmissionID: "submission", Values: &structpb.Struct{Fields: map[string]*structpb.Value{"version": structpb.NewStringValue("standard")}}},
		{ID: "approve", Kind: cancel, RecordID: "r1", SubmissionID: "submission"},
	} {
		response, err := s.Act(t.Context(), viewer(requester, "one"), action)
		if err != nil || !proto.Equal(response, d.answered) {
			t.Errorf("%s: %v, %v; want the first answer", action.ID, response, err)
		}
	}
	if len(d.acted)+len(d.asked) != 0 {
		t.Fatalf("the plugin was called: %v %v", d.acted, d.asked)
	}
}

// The first attempt can go through while the form is asked for to check the
// second.
func TestRepeatBesideTheFirstGetsItsAnswer(t *testing.T) {
	d, s := newDesk()
	d.answered = &pluginv1.RequestActionResponse{Result: &pluginv1.RequestActionResponse_Done{Done: &pluginv1.RequestDone{RecordIds: []string{"r9"}}}}
	d.late, d.form.Fields[0].Options[0].DisabledReason = true, "Requested by you"
	response, err := s.Act(t.Context(), viewer(requester, "one"), portal.Action{ID: "create", Kind: create, MediaType: "movie", TMDBID: 1, SubmissionID: "submission",
		Values: &structpb.Struct{Fields: map[string]*structpb.Value{"version": structpb.NewStringValue("standard")}}})
	if err != nil || !proto.Equal(response, d.answered) || len(d.asked) != 1 || len(d.acted) != 0 {
		t.Fatalf("Act = %v, %v; want the first answer", response, err)
	}
}

func TestTitleLimitReached(t *testing.T) {
	d, s := newDesk()
	for _, left := range []*int32{nil, new(int32(0)), new(int32(1))} {
		d.left = left
		titles, err := s.Titles(t.Context(), viewer(requester, "one"), []*pluginv1.RequestTitle{{MediaType: "movie", ExternalIds: map[string]string{"tmdb": "1"}}})
		if want := left != nil && *left == 0; err != nil || titles[0].LimitReached != want {
			t.Errorf("title limit reached = %+v, %v, want %v", titles, err, want)
		}
	}
}

// Someone who may only have Standard is not shown 4K, is not left with 4K as
// a hidden default, and cannot send it anyway.
func TestOptionsNeedTheirPermission(t *testing.T) {
	d, s := newDesk()
	ask := portal.Action{ID: "create", Kind: create, MediaType: "movie", TMDBID: 1, Preview: true, Interactive: true}
	response, err := s.Act(t.Context(), viewer(requester, "one"), ask)
	if err != nil {
		t.Fatal(err)
	}
	field := response.GetForm().GetFields()[0]
	if len(field.GetOptions()) != 2 || field.GetOptions()[0].GetValue() != "standard" || field.GetOptions()[1].GetValue() != "taken" || field.GetDefaultValue() != nil {
		t.Fatalf("form = %v, want what needs no permission and no default", field)
	}

	send := ask
	send.Preview, send.SubmissionID = false, "submission"
	for value, ok := range map[string]bool{"standard": true, "4k": false, "8k": false} {
		send.Values = &structpb.Struct{Fields: map[string]*structpb.Value{"version": structpb.NewStringValue(value)}}
		before := len(d.acted)
		_, err := s.Act(t.Context(), viewer(requester, "one"), send)
		_, invalid := errors.AsType[*portal.InvalidError](err)
		if forwarded := len(d.acted) > before; forwarded != ok || invalid == ok {
			t.Errorf("%s: forwarded %v, error %v", value, forwarded, err)
		}
	}
	// A choice that was taken meanwhile says why. One the viewer may not see
	// says nothing of it.
	for value, want := range map[string]string{"taken": "Already in your library", "hidden": "This choice is not available."} {
		send.Values = &structpb.Struct{Fields: map[string]*structpb.Value{"version": structpb.NewStringValue(value)}}
		_, err := s.Act(t.Context(), viewer(requester, "one"), send)
		if invalid, ok := errors.AsType[*portal.InvalidError](err); !ok || invalid.Fields["version"] != want {
			t.Errorf("%s: %v, want %q", value, err, want)
		}
	}
	send.Values = &structpb.Struct{Fields: map[string]*structpb.Value{"version": structpb.NewStringValue("4k")}}
	if _, err := s.Act(t.Context(), viewer(admin, "one"), send); err != nil {
		t.Errorf("4K by someone who holds it: %v", err)
	}
	send.Values = &structpb.Struct{Fields: map[string]*structpb.Value{"version": structpb.NewListValue(&structpb.ListValue{
		Values: []*structpb.Value{structpb.NewStringValue("standard"), structpb.NewStringValue("4k")},
	})}}
	if _, err := s.Act(t.Context(), viewer(requester, "one"), send); err == nil {
		t.Error("4K among several choices was accepted")
	}
	// Values no form can offer are refused, not passed on unread.
	before := len(d.acted)
	for name, value := range map[string]any{"number": 4, "true": true, "null": nil, "object": map[string]any{"v": "4k"}, "nested": []any{[]any{"4k"}}, "mixed": []any{"standard", 4}} {
		values, err := structpb.NewStruct(map[string]any{"version": value})
		if err != nil {
			t.Fatal(err)
		}
		send.Values = values
		if _, err := s.Act(t.Context(), viewer(admin, "one"), send); err == nil {
			t.Errorf("a %s was accepted as a version", name)
		}
	}
	if len(d.acted) != before {
		t.Errorf("forwarded %v", d.acted[before:])
	}
}

// What Silo refuses never reaches the plugin, and what does carries Silo's own
// facts about the title and the person.
func TestCreateIsCheckedFirst(t *testing.T) {
	ask := portal.Action{SubmissionID: "submission", ID: "create", Kind: create, MediaType: "movie", TMDBID: 1}
	for name, change := range map[string]func(*desk, *portal.Action){
		"rating limit or blocked profile": func(d *desk, _ *portal.Action) { d.refuse = mediarequests.ErrForbidden },
		"requests are off":                func(d *desk, _ *portal.Action) { d.refuse = mediarequests.ErrRequestsDisabled },
		"no request permission":           func(d *desk, _ *portal.Action) { d.holds[requester] = nil },
		"unsupported kind of title":       func(_ *desk, a *portal.Action) { a.MediaType = "series" },
		"plugin not set up":               func(d *desk, _ *portal.Action) { d.system.Ready = false },
		"built-in system active":          func(d *desk, _ *portal.Action) { d.system = nil },
	} {
		t.Run(name, func(t *testing.T) {
			d, s := newDesk()
			action := ask
			change(d, &action)
			if _, err := s.Act(t.Context(), viewer(requester, "one"), action); err == nil || len(d.acted)+len(d.asked) != 0 {
				t.Fatalf("error %v, forwarded %d", err, len(d.acted)+len(d.asked))
			}
		})
	}

	d, s := newDesk()
	if _, err := s.Act(t.Context(), viewer(requester, "one"), ask); err != nil {
		t.Fatal(err)
	}
	sent := d.acted[0]
	if sent.GetTitle().GetName() != "Silo's name" || sent.GetViewer().GetAccountId() != "1" || sent.GetViewer().GetProfileId() != "one" {
		t.Fatalf("sent %v", sent)
	}
	if seasons := sent.GetTitleSeasons(); len(seasons) != 2 || seasons[1].GetNumber() != 1 || seasons[1].GetEpisodeCount() != 8 || seasons[1].GetAirDate() != "2026-01-02" {
		t.Fatalf("the plugin can offer the seasons %v", seasons)
	}
	if facts := sent.GetTitleFacts(); !facts.GetAnime() || facts.GetOriginalLanguage() != "ja" || !slices.Equal(facts.GetGenreIds(), []int32{16}) || facts.GetContentRating() != "TV-14" {
		t.Errorf("the plugin's rules can go by %v", facts)
	}
	if sent.GetViewer().GetEmail() != "" {
		t.Error("an email address was shared without permission")
	}
	d.system.ShareEmail = true
	if _, err := s.Act(t.Context(), viewer(requester, "one"), ask); err != nil || d.acted[1].GetViewer().GetEmail() == "" {
		t.Errorf("email with permission = %q, %v", d.acted[1].GetViewer().GetEmail(), err)
	}
}

// A person can still withdraw a request after losing access, and cannot use
// it to ask for more.
func TestLosingAccessLeavesCancel(t *testing.T) {
	d, s := newDesk()
	d.refuse = mediarequests.ErrForbidden
	if _, err := s.Act(t.Context(), viewer(requester, "one"), portal.Action{ID: "cancel", Kind: cancel, RecordID: "r1"}); err != nil {
		t.Errorf("cancel: %v", err)
	}
	if _, err := s.Act(t.Context(), viewer(requester, "one"), portal.Action{ID: "retry", Kind: retry, RecordID: "r1"}); !errors.Is(err, mediarequests.ErrForbidden) {
		t.Errorf("retry = %v, want forbidden", err)
	}
}

// Everyone learns that a title is on its way. Who asked, why it was declined
// and what can be done about it stay with those who may see the request.
func TestTitlesHideWhoAsked(t *testing.T) {
	d, s := newDesk()
	titles := []*pluginv1.RequestTitle{{MediaType: "movie", ExternalIds: map[string]string{"tmdb": "1"}}}
	got, err := s.Titles(t.Context(), viewer(stranger, "one"), titles)
	if err != nil || len(got[0].Records) != 1 {
		t.Fatalf("Titles = %v, %v", got, err)
	}
	shown := got[0].Records[0]
	if shown.GetLabel() == "" || shown.GetId() != "" || shown.GetAccountId() != "" || shown.GetReason() != "" || len(shown.GetActions()) != 0 || shown.Mine {
		t.Fatalf("a stranger is shown %v", shown)
	}
	// Not to someone who may not ask for it: they are kept from the title.
	for name, keep := range map[string]*error{"above the rating limit": &d.above, "blocked from requests": &d.refuse} {
		*keep = mediarequests.ErrForbidden
		if got, err := s.Titles(t.Context(), viewer(stranger, "one"), titles); err != nil || len(got[0].Records) != 0 || got[0].Requestable {
			t.Errorf("%s = %+v, %v; want nothing", name, got, err)
		}
		if got, err := s.Titles(t.Context(), viewer(requester, "one"), titles); err != nil || len(got[0].Records) != 1 {
			t.Errorf("one's own request, %s = %+v, %v", name, got, err)
		}
		*keep = nil
	}
	d.records[0].Phase = pluginv1.RequestPhase_REQUEST_PHASE_ENDED
	if got, err = s.Titles(t.Context(), viewer(stranger, "one"), titles); err != nil || len(got[0].Records) != 0 || !got[0].Requestable {
		t.Fatalf("a declined request of someone else = %+v, %v", got, err)
	}
	if _, _, err := s.List(t.Context(), viewer(stranger, "one"), portal.ViewQueue, nil, 10); !errors.Is(err, portal.ErrForbidden) {
		t.Errorf("the queue for a stranger = %v, want forbidden", err)
	}
}

// A type Silo knows nothing about comes from the plugin: found by a search,
// named by the IDs it gave, and kept from whom its rating keeps it.
func TestTitlesOfAnyType(t *testing.T) {
	album := func(id, rating string) *pluginv1.RequestTitleMatch {
		return &pluginv1.RequestTitleMatch{
			Title:    &pluginv1.RequestTitle{MediaType: "music", ExternalIds: map[string]string{"musicbrainz": id, "discogs": "d" + id}, Name: "Album " + id, Creator: "Artist"},
			ImageUrl: "https://covers.example/" + id, ContentRating: rating,
		}
	}
	start := func() (*desk, *portal.Service) {
		d, s := newDesk()
		d.system.MediaTypes, d.system.MediaTypeNames = []string{"movie", "music"}, map[string]string{"music": "Music"}
		d.records, d.finds = nil, []*pluginv1.RequestTitleMatch{album("1", "PG"), album("2", "")}
		return d, s
	}
	names := func(found []portal.Match) (out []string) {
		for _, one := range found {
			out = append(out, fmt.Sprintf("%s %v", one.GetTitle().GetName(), one.Requestable))
		}
		return out
	}
	ask := portal.Action{SubmissionID: "sub-1", ID: "create", Kind: create, MediaType: "music", ExternalIDs: map[string]string{"musicbrainz": "1"}}

	d, s := start()
	found, next, err := s.Search(t.Context(), viewer(requester, "one"), "music", "alb", "")
	if got := names(found); err != nil || next != "2" || !slices.Equal(got, []string{"Album 1 true", "Album 2 true"}) {
		t.Fatalf("found %v, %q, %v", got, next, err)
	}
	if d.looked[0].GetQuery() != "alb" || d.looked[0].GetMediaType() != "music" {
		t.Fatalf("the plugin was asked for %v", d.looked[0])
	}
	// The plugin gets the title as it named it, not as the client did, and the
	// client's own words tell a repeated attempt from another one.
	if _, err := s.Act(t.Context(), viewer(requester, "one"), ask); err != nil {
		t.Fatal(err)
	}
	if got := d.acted[0].GetTitle(); !proto.Equal(got, d.finds[0].GetTitle()) || d.source.ImageURL != "https://covers.example/1" || d.source.ContentRating != "PG" || len(d.source.AskedIDs) != 1 {
		t.Fatalf("asked for %v from %+v", got, d.source)
	}

	// A rating limit leaves out what is above it or not rated.
	d, s = start()
	d.ceiling = "PG"
	if found, _, err = s.Search(t.Context(), viewer(requester, "one"), "music", "alb", ""); err != nil || !slices.Equal(names(found), []string{"Album 1 true"}) {
		t.Fatalf("a limited profile found %v, %v", names(found), err)
	}
	refusals := map[string]struct {
		change func(*desk, *portal.Action) int
		want   error
	}{
		"above the limit": {func(d *desk, _ *portal.Action) int { d.ceiling = "G"; return requester }, portal.ErrForbidden},
		"not rated": {func(d *desk, a *portal.Action) int {
			d.ceiling, a.ExternalIDs = "PG", map[string]string{"musicbrainz": "2"}
			return requester
		}, portal.ErrForbidden},
		"not found": {func(_ *desk, a *portal.Action) int {
			a.ExternalIDs = map[string]string{"musicbrainz": "9"}
			return requester
		}, mediarequests.ErrTitleUnavailable},
		"requests off":     {func(d *desk, _ *portal.Action) int { d.refuse = mediarequests.ErrRequestsDisabled; return requester }, mediarequests.ErrRequestsDisabled},
		"no permission":    {func(*desk, *portal.Action) int { return approver }, portal.ErrForbidden},
		"a type not taken": {func(_ *desk, a *portal.Action) int { a.MediaType = "book"; return requester }, portal.ErrUnsupported},
		"an answer amiss":  {func(d *desk, _ *portal.Action) int { d.finds[0].ImageUrl = "file:///etc"; return requester }, requestsystem.ErrPluginFailed},
		"of another type":  {func(d *desk, _ *portal.Action) int { d.finds[0].Title.MediaType = "book"; return requester }, requestsystem.ErrPluginFailed},
	}
	for name, tc := range refusals {
		d, s := start()
		action := ask
		who := tc.change(d, &action)
		if _, err := s.Act(t.Context(), viewer(who, "one"), action); !errors.Is(err, tc.want) || len(d.acted) != 0 {
			t.Errorf("%s: %v, want %v", name, err, tc.want)
		}
	}
	for _, mediaType := range []string{"movie", "book"} {
		if _, _, err := s.Search(t.Context(), viewer(requester, "one"), mediaType, "x", ""); !errors.Is(err, portal.ErrUnsupported) {
			t.Errorf("searching a %s: %v", mediaType, err)
		}
	}

	// Later the request's own rating counts.
	d, s = start()
	d.rating = "PG"
	d.records = []*pluginv1.RequestRecord{{Id: "r1", AccountId: "1", ProfileId: "one", Title: d.finds[0].GetTitle(), Phase: pluginv1.RequestPhase_REQUEST_PHASE_DONE,
		Actions: []*pluginv1.RequestAction{{Id: "retry", Kind: retry}}}}
	again := portal.Action{SubmissionID: "sub-2", ID: "retry", Kind: retry, RecordID: "r1"}
	title := []*pluginv1.RequestTitle{{MediaType: "music", ExternalIds: map[string]string{"musicbrainz": "1"}}}
	for ceiling, open := range map[string]bool{"PG": true, "G": false} {
		d.ceiling = ceiling
		cards, err := s.Titles(t.Context(), viewer(requester, "one"), title)
		if err != nil || cards[0].Requestable != open {
			t.Errorf("limit %s: %+v, %v", ceiling, cards, err)
		}
		if _, err := s.Act(t.Context(), viewer(requester, "one"), again); (err == nil) != open {
			t.Errorf("limit %s, asking for more: %v", ceiling, err)
		}
	}
}

// A profile with a rating limit learns of someone else's request only when
// that one is within it, whatever else shares an ID or was asked for with it.
func TestLimitedProfileSeesNoEditionAboveItsLimit(t *testing.T) {
	d, s := newDesk()
	d.system.MediaTypes, d.ceiling, d.ratings = []string{"music"}, "PG", map[string]string{"adult": "R", "family": "PG", "unrelated": "PG"}
	edition := func(id string, ids map[string]string) *pluginv1.RequestRecord {
		return &pluginv1.RequestRecord{Id: id, AccountId: "9", ProfileId: "else", Phase: pluginv1.RequestPhase_REQUEST_PHASE_WORKING,
			Title: &pluginv1.RequestTitle{MediaType: "music", ExternalIds: ids, Name: id}}
	}
	d.records = []*pluginv1.RequestRecord{
		edition("family", map[string]string{"album": "1", "press": "a"}), edition("adult", map[string]string{"album": "1", "press": "b"}),
		edition("unrelated", map[string]string{"album": "2", "press": "c"}),
	}
	for name, tc := range map[string]struct {
		ids  map[string]string
		want []string
	}{
		"two editions of one album": {map[string]string{"album": "1"}, []string{"family"}},
		"the IDs of two titles":     {map[string]string{"album": "1", "press": "c"}, nil},
	} {
		cards, err := s.Titles(t.Context(), viewer(requester, "one"), []*pluginv1.RequestTitle{{MediaType: "music", ExternalIds: tc.ids}})
		if err != nil {
			t.Fatal(err)
		}
		var got []string
		for _, record := range cards[0].Records {
			got = append(got, record.GetTitle().GetName())
		}
		if !slices.Equal(got, tc.want) || cards[0].Requestable {
			t.Errorf("%s: shown %v, requestable %v; want %v and not", name, got, cards[0].Requestable, tc.want)
		}
	}
}

// The private request ID stays on the server. Following never requires a
// spare quota slot, but it does require access to the title.
func TestFollowByTitleKeepsTheRequesterPrivate(t *testing.T) {
	d, s := newDesk()
	who := viewer(stranger, "two")
	target := mediarequests.FollowTarget{MediaType: "movie", TMDBID: 1}
	d.left = new(int32)
	visible, err := s.SetFollowing(t.Context(), who, target, true)
	if err != nil || visible.GetId() != "" || visible.GetAccountId() != "" || d.followed != "r1" {
		t.Fatalf("follow = %v, %v, id %q", visible, err, d.followed)
	}
	other := proto.CloneOf(d.records[0])
	other.Id = "newer"
	d.records = append([]*pluginv1.RequestRecord{other}, d.records...)
	cards, err := s.Titles(t.Context(), who, []*pluginv1.RequestTitle{{MediaType: "movie", ExternalIds: map[string]string{"tmdb": "1"}}})
	if err != nil || !cards[0].Following || cards[0].Records[0].Following || !cards[0].Records[1].Following || cards[0].Records[1].GetId() != "" {
		t.Fatalf("followed title = %v, %v", cards, err)
	}
	if _, err = s.SetFollowing(t.Context(), who, target, true); err != nil || d.followed != "r1" {
		t.Fatalf("a repeated follow moved to %q, %v", d.followed, err)
	}
	d.above = mediarequests.ErrForbidden
	if _, err = s.SetFollowing(t.Context(), who, target, false); err != nil || d.followed != "" {
		t.Fatalf("a withdrawn follow remained after rating limits changed: %v", err)
	}
	if _, err = s.SetFollowing(t.Context(), who, target, true); !errors.Is(err, portal.ErrForbidden) {
		t.Fatalf("follow above rating limit: %v", err)
	}
	d.above = nil
	for _, blocked := range []portal.Viewer{app(stranger, "two"), viewer(approver, "one")} {
		if _, err = s.SetFollowing(t.Context(), blocked, target, true); !errors.Is(err, portal.ErrForbidden) || d.followed != "" {
			t.Fatalf("follow without permission: %v", err)
		}
	}
}
