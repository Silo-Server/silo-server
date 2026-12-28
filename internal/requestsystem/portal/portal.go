// Package portal stands between people and the active request system. It says
// who may see and do what, forwards only what they may do, and answers every
// read from the stored records, so a page never waits for the plugin.
package portal

import (
	"context"
	"errors"
	"slices"
	"strconv"

	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/structpb"

	pluginv1 "github.com/Silo-Server/silo-plugin-sdk/pkg/pluginproto/silo/plugin/v1"
	contract "github.com/Silo-Server/silo-plugin-sdk/pkg/pluginsdk/requestsystem"

	mediarequests "github.com/Silo-Server/silo-server/internal/requests"
	"github.com/Silo-Server/silo-server/internal/requestsystem"
)

const (
	kindCreate  = pluginv1.RequestActionKind_REQUEST_ACTION_KIND_CREATE
	kindApprove = pluginv1.RequestActionKind_REQUEST_ACTION_KIND_APPROVE
	kindDecline = pluginv1.RequestActionKind_REQUEST_ACTION_KIND_DECLINE
	kindCancel  = pluginv1.RequestActionKind_REQUEST_ACTION_KIND_CANCEL
	kindRetry   = pluginv1.RequestActionKind_REQUEST_ACTION_KIND_RETRY
	kindOther   = pluginv1.RequestActionKind_REQUEST_ACTION_KIND_OTHER

	levelApproval = pluginv1.RequestPermissionLevel_REQUEST_PERMISSION_LEVEL_APPROVAL
	levelAllowed  = pluginv1.RequestPermissionLevel_REQUEST_PERMISSION_LEVEL_ALLOWED
)

var (
	ErrInactive = errors.New("no request system plugin is active")
	// ErrNotReady means the active plugin is not set up.
	ErrNotReady = errors.New("the request system is not set up")
	// ErrNotFound also covers a request the viewer may not see.
	ErrNotFound = errors.New("request not found")
	// ErrForbidden means the viewer lacks the permission.
	ErrForbidden = errors.New("not allowed to do this with requests")
	// ErrUnsupported means the system does not take this kind of title.
	ErrUnsupported = errors.New("the request system does not take this kind of title")
)

// InvalidError reports values the viewer may not use or the form does not
// have, by field.
type InvalidError struct{ Fields map[string]string }

func (e *InvalidError) Error() string { return "a chosen value is not available" }

// System is the active request system as it last described itself.
type System struct {
	Owner      requestsystem.Owner
	Name       string
	MediaTypes []string
	// MediaTypeNames is what the plugin calls each type but movie and series,
	// also one it no longer takes.
	MediaTypeNames map[string]string
	Ready          bool
	Problem        string
	// ShareEmail is set when the plugin asks for requesters' email addresses
	// and an administrator allowed it.
	ShareEmail bool
	// SupportsRules is set while administrators can make rules for the plugin.
	SupportsRules   bool
	WholeSeriesOnly bool
}

// Systems finds the active request system.
type Systems interface {
	// Active reports the selection without starting the plugin.
	Active(ctx context.Context) (*System, error)
	// Plugin returns the running plugin, starting it when needed.
	Plugin(ctx context.Context, owner requestsystem.Owner) (requestsystem.Plugin, error)
}

// Access is Silo's own say, whichever system runs. *requests.Service
// implements it.
type Access interface {
	CheckRequestAccess(ctx context.Context, viewer mediarequests.Viewer) error
	CheckTitleAccess(ctx context.Context, viewer mediarequests.Viewer, mediaType mediarequests.MediaType, tmdbID int) error
	SeesHousehold(ctx context.Context, viewer mediarequests.Viewer) (bool, error)
	CheckTitleRequest(ctx context.Context, viewer mediarequests.Viewer, mediaType mediarequests.MediaType, tmdbID int) (*mediarequests.RequestTitle, error)
	// WithinRatingLimits returns which titles are within the viewer's rating
	// limit.
	WithinRatingLimits(ctx context.Context, viewer mediarequests.Viewer, titles []mediarequests.WatchlistKey) (map[mediarequests.WatchlistKey]bool, error)
	// WithinCeiling reports which of these ratings are within the viewer's
	// rating limit, false for an empty one.
	WithinCeiling(ctx context.Context, viewer mediarequests.Viewer, ratings ...string) ([]bool, error)
	TitleLookup
}

// Permissions says what a person holds. It must agree with what the store
// enforces on commit.
type Permissions interface {
	// Grants returns the permissions held, by media type.
	Grants(ctx context.Context, owner requestsystem.Owner, person requestsystem.Person) (map[string][]*pluginv1.RequestGrant, error)
}

// People looks accounts and profiles up.
type People interface {
	// Identity fills in who the person is: names, email, groups, and whether
	// theirs is the household's primary profile.
	Identity(ctx context.Context, person requestsystem.Person) (*pluginv1.RequestViewer, error)
	// Names returns what to call each person, by account and profile.
	Names(ctx context.Context, people []requestsystem.Person) (map[requestsystem.Person]string, error)
}

// Records is the slice of *requestsystem.Store the portal uses.
type Records interface {
	Followed(ctx context.Context, owner requestsystem.Owner, person requestsystem.Person, ids []string) (map[string]bool, error)
	SetFollow(ctx context.Context, owner requestsystem.Owner, person requestsystem.Person, target mediarequests.FollowTarget, id string) error
	GetRecords(ctx context.Context, owner requestsystem.Owner, ids []string) ([]*pluginv1.RequestRecord, error)
	TitleRecords(ctx context.Context, owner requestsystem.Owner, titles []*pluginv1.RequestTitle) ([][]*pluginv1.RequestRecord, error)
	ListRecords(ctx context.Context, owner requestsystem.Owner, filter requestsystem.ListFilter, after *requestsystem.Cursor, limit int) ([]*pluginv1.RequestRecord, *requestsystem.Cursor, error)
	CountRecords(ctx context.Context, owner requestsystem.Owner, filter requestsystem.ListFilter) (int, error)
	Sources(ctx context.Context, owner requestsystem.Owner, ids []string) (map[string]requestsystem.Source, error)
	Answered(ctx context.Context, owner requestsystem.Owner, req *pluginv1.RequestActionRequest, source requestsystem.Source) (*pluginv1.RequestActionResponse, error)
	Act(ctx context.Context, owner requestsystem.Owner, plugin requestsystem.Plugin, req *pluginv1.RequestActionRequest, source requestsystem.Source) (*pluginv1.RequestActionResponse, error)
}

// Service is the portal.
type Service struct {
	systems Systems
	records Records
	access  Access
	perms   Permissions
	people  People
	rules   Rules
	wake    func()
}

// New builds the portal.
// wake is called after an action, which may have left the plugin work to do.
func New(systems Systems, records Records, access Access, perms Permissions, people People, rules Rules, wake func()) *Service {
	return &Service{systems: systems, records: records, access: access, perms: perms, people: people, rules: rules, wake: wake}
}

// Viewer is who is asking, verified by the caller.
type Viewer struct {
	mediarequests.Viewer
	Locale     string
	Vocabulary uint32
}

func (v Viewer) person() requestsystem.Person {
	return requestsystem.Person{AccountID: v.UserID, ProfileID: v.ProfileID}
}

// connectedApp reports a session of an app the person connected. It acts for
// one profile and never as an approver.
func (v Viewer) connectedApp() bool { return v.GrantedAppKeyID != "" }

// held is what the viewer holds for each media type.
type held map[string][]*pluginv1.RequestGrant

// reach is which records count as the viewer's own to see and manage.
type reach struct {
	viewer    Viewer
	household bool // every profile of the account, not just theirs
	sources   map[string]requestsystem.Source
	// aboveLimit are the requests of others an approver is not shown, by ID:
	// the title is above their own rating limit.
	aboveLimit map[string]bool
}

func (s *Service) reach(ctx context.Context, system *System, viewer Viewer, grants held, records ...*pluginv1.RequestRecord) (reach, error) {
	out := reach{viewer: viewer}
	var err error
	if !viewer.connectedApp() {
		if out.household, err = s.access.SeesHousehold(ctx, viewer.Viewer); err != nil {
			return out, err
		}
	}
	if len(records) == 0 {
		return out, nil
	}
	ids := make([]string, len(records))
	for i, record := range records {
		ids[i] = record.GetId()
	}
	if out.sources, err = s.records.Sources(ctx, system.Owner, ids); err != nil {
		return out, err
	}
	out.aboveLimit, err = s.aboveLimit(ctx, out, grants, records)
	return out, err
}

// aboveLimit finds the requests an approver may decide on by permission but
// not see. An administrator sees every request because
// someone has to be able to decide on it.
func (s *Service) aboveLimit(ctx context.Context, own reach, grants held, records []*pluginv1.RequestRecord) (map[string]bool, error) {
	if own.viewer.IsAdmin {
		return nil, nil
	}
	var ids []string
	var titles []rated
	for _, record := range records {
		if !own.owns(record) && mayApprove(grants, record.GetTitle().GetMediaType()) {
			ids = append(ids, record.GetId())
			titles = append(titles, rated{record.GetTitle(), own.sources[record.GetId()].ContentRating})
		}
	}
	within, err := s.withinLimits(ctx, own.viewer, titles)
	if err != nil {
		return nil, err
	}
	out := map[string]bool{}
	for i, id := range ids {
		out[id] = !within[i]
	}
	return out, nil
}

func (r reach) owns(record *pluginv1.RequestRecord) bool {
	if record.GetAccountId() != strconv.Itoa(r.viewer.UserID) {
		return false
	}
	if r.viewer.connectedApp() && r.sources[record.GetId()].AppKeyID != r.viewer.GrantedAppKeyID {
		return false
	}
	return r.household || record.GetProfileId() == r.viewer.ProfileID
}

func (h held) level(mediaType, key string) pluginv1.RequestPermissionLevel {
	for _, grant := range h[mediaType] {
		if grant.GetKey() == key {
			return grant.GetLevel()
		}
	}
	return 0
}

func (h held) has(mediaType, key string) bool {
	level := h.level(mediaType, key)
	return level == levelAllowed || level == levelApproval
}

// limitReached reports whether no request of the media type is left.
func (h held) limitReached(mediaType string) bool {
	return slices.ContainsFunc(h[mediaType], func(grant *pluginv1.RequestGrant) bool {
		return grant.GetKey() == requestsystem.PermissionRequest && grant.Remaining != nil && grant.GetRemaining() <= 0
	})
}

// grants returns what the viewer holds here. A connected app never gets the
// person's right to approve, whatever an action or a choice asks for: every
// check, and what the plugin is told, follows from this.
func (s *Service) grants(ctx context.Context, system *System, viewer Viewer) (held, error) {
	all, err := s.perms.Grants(ctx, system.Owner, viewer.person())
	if err != nil || !viewer.connectedApp() {
		return all, err
	}
	out := make(held, len(all))
	for mediaType, grants := range all {
		out[mediaType] = slices.DeleteFunc(slices.Clone(grants), func(grant *pluginv1.RequestGrant) bool {
			return grant.GetKey() == requestsystem.PermissionApprove
		})
	}
	return out, nil
}

func mayApprove(grants held, mediaType string) bool {
	return grants.level(mediaType, requestsystem.PermissionApprove) == levelAllowed
}

// Status is what a client needs to know before it offers requests.
type Status struct {
	System *System
	// Allowed says the viewer may ask for something.
	Allowed bool
	// Approves lists the media types whose requests the viewer may decide on.
	Approves []string
	// Waiting is how many requests wait for their decision.
	Waiting int
}

// Status reports the active system and what the viewer may do with it.
func (s *Service) Status(ctx context.Context, viewer Viewer) (*Status, error) {
	system, err := s.active(ctx)
	if err != nil {
		return nil, err
	}
	grants, err := s.grants(ctx, system, viewer)
	if err != nil {
		return nil, err
	}
	out := &Status{System: system}
	for _, mediaType := range system.MediaTypes {
		out.Allowed = out.Allowed || grants.has(mediaType, requestsystem.PermissionRequest)
		if mayApprove(grants, mediaType) {
			out.Approves = append(out.Approves, mediaType)
		}
	}
	if len(out.Approves) > 0 {
		if out.Waiting, err = s.waiting(ctx, system, viewer, grants); err != nil {
			return nil, err
		}
	}
	if out.Allowed {
		err := s.access.CheckRequestAccess(ctx, viewer.Viewer)
		if err != nil && !errors.Is(err, mediarequests.ErrForbidden) && !errors.Is(err, mediarequests.ErrRequestsDisabled) {
			return nil, err
		}
		out.Allowed = err == nil
	}
	return out, nil
}

// waiting counts what the queue shows the approver. With a rating limit that
// takes looking at the requests.
func (s *Service) waiting(ctx context.Context, system *System, viewer Viewer, grants held) (int, error) {
	own, err := s.reach(ctx, system, viewer, grants)
	if err != nil {
		return 0, err
	}
	if own.household || viewer.IsAdmin {
		filter, err := s.filter(ctx, system, viewer, grants, ViewQueue)
		if err != nil {
			return 0, err
		}
		return s.records.CountRecords(ctx, system.Owner, filter)
	}
	waiting := 0
	var after *requestsystem.Cursor
	for {
		shown, next, err := s.List(ctx, viewer, ViewQueue, after, requestsystem.MaxPage)
		waiting += len(shown)
		if err != nil || next == nil {
			return waiting, err
		}
		after = next
	}
}

// Active returns the selected request system.
func (s *Service) Active(ctx context.Context) (*System, error) { return s.systems.Active(ctx) }

// Delivered returns the newest delivered requests of one person, or of
// everyone, without the plugin's private data. It is for lists that show
// titles, not requests: the caller applies what a viewer may see.
func (s *Service) Delivered(ctx context.Context, person *requestsystem.Person, limit int) ([]*pluginv1.RequestRecord, error) {
	system, err := s.active(ctx)
	if err != nil {
		return nil, err
	}
	filter := requestsystem.ListFilter{Phase: pluginv1.RequestPhase_REQUEST_PHASE_DONE}
	if person != nil {
		filter.AccountID, filter.ProfileID = person.AccountID, person.ProfileID
	}
	records, _, err := s.records.ListRecords(ctx, system.Owner, filter, nil, limit)
	return records, err
}

func (s *Service) active(ctx context.Context) (*System, error) {
	system, err := s.systems.Active(ctx)
	if err == nil && system == nil {
		err = ErrInactive
	}
	return system, err
}

// Record is a request as one viewer may see it.
type Record struct {
	// followID stays inside the portal even when the request itself is private.
	followID  string
	Following bool
	*pluginv1.RequestRecord
	// Mine is set when the viewer's own profile made it.
	Mine bool
	// Requester names who made it, for people who see others' requests.
	Requester string
	// PosterPath is the TMDB image path of a movie or series, ImageURL where
	// the plugin says the picture of any other title is.
	PosterPath string
	ImageURL   string
}

// show returns the record without the plugin's private data and with only the
// actions the viewer may take, or nil when they may not see it.
func (s *Service) show(own reach, grants held, record *pluginv1.RequestRecord) *Record {
	viewer := own.viewer
	if !own.owns(record) && (!mayApprove(grants, record.GetTitle().GetMediaType()) || own.aboveLimit[record.GetId()]) {
		return nil
	}
	out := proto.CloneOf(record)
	out.Data = nil
	out.UniqueKeys = nil
	out.DueAt = nil
	out.Actions = slices.DeleteFunc(out.Actions, func(action *pluginv1.RequestAction) bool {
		return !mayAct(own, grants, record, action)
	})
	source := own.sources[record.GetId()]
	return &Record{
		RequestRecord: out, Mine: own.owns(record) && record.GetProfileId() == viewer.ProfileID, PosterPath: source.PosterPath, ImageURL: source.ImageURL,
	}
}

// mayAct applies the rule of an action's kind, and the permission it names.
func mayAct(own reach, grants held, record *pluginv1.RequestRecord, action *pluginv1.RequestAction) bool {
	mediaType := record.GetTitle().GetMediaType()
	if key := action.GetPermission(); key != "" && !grants.has(mediaType, key) {
		return false
	}
	approver := mayApprove(grants, mediaType)
	switch action.GetKind() {
	case kindApprove, kindDecline:
		return approver
	case kindCancel, kindRetry, kindOther:
		if action.GetKind() == kindOther && action.GetPermission() == "" {
			return false
		}
		return own.owns(record) || approver
	}
	return false
}

// View is a list of requests.
type View string

const (
	// ViewMine lists the household's requests,
	// or only the profile's own (see reach).
	ViewMine View = "mine"
	// ViewQueue lists what waits for an approver.
	ViewQueue View = "queue"
	// ViewAll lists every request, for approvers.
	ViewAll View = "all"
)

// List returns one page of a view, newest first.
func (s *Service) List(ctx context.Context, viewer Viewer, view View, after *requestsystem.Cursor, limit int) ([]*Record, *requestsystem.Cursor, error) {
	system, err := s.active(ctx)
	if err != nil {
		return nil, nil, err
	}
	grants, err := s.grants(ctx, system, viewer)
	if err != nil {
		return nil, nil, err
	}
	filter, err := s.filter(ctx, system, viewer, grants, view)
	if err != nil {
		return nil, nil, err
	}
	records, next, err := s.records.ListRecords(ctx, system.Owner, filter, after, limit)
	if err != nil {
		return nil, nil, err
	}
	own, err := s.reach(ctx, system, viewer, grants, records...)
	if err != nil {
		return nil, nil, err
	}
	out := make([]*Record, 0, len(records))
	for _, record := range records {
		if shown := s.show(own, grants, record); shown != nil {
			out = append(out, shown)
		}
	}
	return out, next, s.name(ctx, out)
}

func (s *Service) filter(ctx context.Context, system *System, viewer Viewer, grants held, view View) (requestsystem.ListFilter, error) {
	out := requestsystem.ListFilter{}
	if view == ViewMine {
		own, err := s.reach(ctx, system, viewer, grants)
		if err != nil {
			return out, err
		}
		out.AccountID, out.AppKeyID = viewer.UserID, viewer.GrantedAppKeyID
		if !own.household {
			out.ProfileID = viewer.ProfileID
		}
		return out, nil
	}
	out.MediaTypes = slices.DeleteFunc(system.types(), func(mediaType string) bool {
		return !mayApprove(grants, mediaType)
	})
	if len(out.MediaTypes) == 0 {
		return out, ErrForbidden
	}
	if view == ViewQueue {
		out.Approval, out.OpenOnly = pluginv1.RequestApproval_REQUEST_APPROVAL_PENDING, true
	}
	return out, nil
}

// Get returns one request the viewer may see.
func (s *Service) Get(ctx context.Context, viewer Viewer, id string) (*Record, error) {
	system, err := s.active(ctx)
	if err != nil {
		return nil, err
	}
	_, shown, _, _, err := s.find(ctx, system, viewer, id)
	if err != nil {
		return nil, err
	}
	return shown, s.name(ctx, []*Record{shown})
}

func (s *Service) find(ctx context.Context, system *System, viewer Viewer, id string) (*pluginv1.RequestRecord, *Record, held, reach, error) {
	records, err := s.records.GetRecords(ctx, system.Owner, []string{id})
	if err != nil {
		return nil, nil, nil, reach{}, err
	}
	if len(records) == 0 {
		return nil, nil, nil, reach{}, ErrNotFound
	}
	grants, err := s.grants(ctx, system, viewer)
	if err != nil {
		return nil, nil, nil, reach{}, err
	}
	own, err := s.reach(ctx, system, viewer, grants, records[0])
	if err != nil {
		return nil, nil, nil, reach{}, err
	}
	shown := s.show(own, grants, records[0])
	if shown == nil {
		return nil, nil, nil, reach{}, ErrNotFound
	}
	return records[0], shown, grants, own, nil
}

func (s *Service) name(ctx context.Context, records []*Record) error {
	people := make([]requestsystem.Person, len(records))
	for i, record := range records {
		account, _ := strconv.Atoi(record.GetAccountId())
		people[i] = requestsystem.Person{AccountID: account, ProfileID: record.GetProfileId()}
	}
	names, err := s.people.Names(ctx, people)
	if err != nil {
		return err
	}
	for i, record := range records {
		record.Requester = names[people[i]]
	}
	return nil
}

// Title is what a card or a title page shows about requests.
type Title struct {
	// Owner ties compatibility reads to the same system as the records.
	Owner requestsystem.Owner
	// Following means the profile requested or follows an open record.
	Following bool
	// Records are the title's requests, open ones first. One the viewer may
	// not see in full keeps only its phase, label, seasons and parts, and is
	// left out for a title they may not ask for themselves: its name alone
	// would tell them of it.
	Records []*Record
	// Requestable says the viewer may ask for the title, or for more of it.
	// The form then says what is left to ask for.
	Requestable bool
	// LimitReached says the viewer has no request of this media type left.
	LimitReached bool
}

// Titles answers up to requestsystem.MaxTitles titles in the order given.
func (s *Service) Titles(ctx context.Context, viewer Viewer, titles []*pluginv1.RequestTitle) ([]Title, error) {
	system, err := s.active(ctx)
	if err != nil {
		return nil, err
	}
	asked := make([]rated, len(titles))
	for i, title := range titles {
		asked[i].title = title
	}
	return s.titles(ctx, system, viewer, asked)
}

// titles answers for titles whose rating is known, or taken from the requests
// for them.
func (s *Service) titles(ctx context.Context, system *System, viewer Viewer, asked []rated) ([]Title, error) {
	titles := make([]*pluginv1.RequestTitle, len(asked))
	for i, one := range asked {
		titles[i] = one.title
	}
	found, err := s.titleRecords(ctx, system, titles)
	if err != nil {
		return nil, err
	}
	grants, err := s.grants(ctx, system, viewer)
	if err != nil {
		return nil, err
	}
	allowed := true
	if err := s.access.CheckRequestAccess(ctx, viewer.Viewer); errors.Is(err, mediarequests.ErrForbidden) || errors.Is(err, mediarequests.ErrRequestsDisabled) {
		allowed = false
	} else if err != nil {
		return nil, err
	}
	own, err := s.reach(ctx, system, viewer, grants, slices.Concat(found...)...)
	if err != nil {
		return nil, err
	}
	suitable := make([]bool, len(titles))
	if allowed {
		if suitable, err = s.withinLimits(ctx, viewer, asked); err != nil {
			return nil, err
		}
	}
	var ids []string
	if !viewer.connectedApp() {
		for i, records := range found {
			if !suitable[i] || !requestsystem.LooksUp(titles[i].GetMediaType()) {
				continue
			}
			for _, r := range records {
				if contract.OpenPhase(r.GetPhase()) {
					ids = append(ids, r.GetId())
				}
			}
		}
	}
	followed, err := s.records.Followed(ctx, system.Owner, viewer.person(), ids)
	if err != nil {
		return nil, err
	}
	out := make([]Title, len(titles))
	for i, title := range titles {
		// Editions of a book can be rated apart, so each request is held to
		// its own rating.
		within := slices.Repeat([]bool{suitable[i]}, len(found[i]))
		if allowed && !requestsystem.LooksUp(title.GetMediaType()) && len(found[i]) > 0 {
			if within, err = s.recordsWithin(ctx, viewer, own, found[i]); err != nil {
				return nil, err
			}
			suitable[i] = suitable[i] || asked[i].rating == "" && !slices.Contains(within, false)
		}
		out[i].Owner = system.Owner
		out[i].Requestable = suitable[i] && system.Ready && slices.Contains(system.MediaTypes, title.GetMediaType()) &&
			grants.has(title.GetMediaType(), requestsystem.PermissionRequest)
		out[i].LimitReached = grants.limitReached(title.GetMediaType())
		out[i].Records = s.showTitle(own, grants, found[i], within)
		for _, r := range out[i].Records {
			r.Following = followed[r.followID]
			if contract.OpenPhase(r.GetPhase()) && (r.Mine || r.Following) {
				out[i].Following = true
			}
		}
	}
	return out, nil
}

// titleRecords returns the requests for each title.
func (s *Service) titleRecords(ctx context.Context, system *System, titles []*pluginv1.RequestTitle) ([][]*pluginv1.RequestRecord, error) {
	found, err := s.records.TitleRecords(ctx, system.Owner, titles)
	if err != nil {
		return nil, err
	}
	for i, title := range titles {
		if !requestsystem.LooksUp(title.GetMediaType()) {
			// The records share one of the IDs the client gave, which may be
			// those of two titles.
			found[i] = slices.DeleteFunc(found[i], func(record *pluginv1.RequestRecord) bool { return !requestsystem.SameTitle(title, record.GetTitle()) })
		}
	}
	return found, nil
}

// showTitle returns what the viewer may see of a title's requests. within says
// which are within their rating limit.
func (s *Service) showTitle(own reach, grants held, records []*pluginv1.RequestRecord, within []bool) []*Record {
	var out []*Record
	for i, record := range records {
		shown := s.show(own, grants, record)
		if shown == nil {
			// Someone else asked. What is on its way is no secret; who asked
			// and why it was declined is.
			if record.GetPhase() == pluginv1.RequestPhase_REQUEST_PHASE_ENDED || !within[i] {
				continue
			}
			shown = &Record{RequestRecord: &pluginv1.RequestRecord{
				Title: record.GetTitle(), Seasons: record.GetSeasons(), Phase: record.GetPhase(), Label: record.GetLabel(), Parts: record.GetParts(),
			}}
		}
		shown.followID = record.GetId()
		out = append(out, shown)
	}
	return out
}

// OpenRecord returns a title's open request for the given season, or for
// any season when the caller asked about a whole title.
func (t Title) OpenRecord(season *int) *Record {
	// Records are newest first. Preserve an existing subscription when a
	// later request for another version arrives.
	var selected *Record
	for _, r := range t.Records {
		if !contract.OpenPhase(r.GetPhase()) {
			continue
		}
		if season != nil && len(r.GetSeasons()) != 0 && !slices.ContainsFunc(r.GetSeasons(), func(n int32) bool { return int(n) == *season }) {
			continue
		}
		if r.Mine {
			return r
		}
		if selected == nil || r.Following && !selected.Following {
			selected = r
		}
	}
	return selected
}

// SetFollowing chooses among the records the caller may see using the
// same permissions and rating checks as the title card.
func (s *Service) SetFollowing(ctx context.Context, viewer Viewer, target mediarequests.FollowTarget, on bool) (*Record, error) {
	if viewer.connectedApp() || viewer.UserID <= 0 || viewer.ProfileID == "" {
		return nil, ErrForbidden
	}
	media := string(target.MediaType)
	if !requestsystem.LooksUp(media) || target.TMDBID <= 0 {
		return nil, mediarequests.ErrInvalidInput
	}
	system, err := s.active(ctx)
	if err != nil {
		return nil, err
	}
	if !on {
		return nil, s.records.SetFollow(ctx, system.Owner, viewer.person(), target, "")
	}
	found, err := s.titles(ctx, system, viewer, []rated{{title: &pluginv1.RequestTitle{MediaType: media, ExternalIds: map[string]string{"tmdb": strconv.Itoa(target.TMDBID)}}}})
	if err != nil {
		return nil, err
	}
	if !found[0].Requestable {
		return nil, ErrForbidden
	}
	selected := found[0].OpenRecord(target.Season)
	if selected == nil {
		return nil, mediarequests.ErrInvalidState
	}
	if selected.Mine {
		return selected, nil
	}
	if err := s.records.SetFollow(ctx, system.Owner, viewer.person(), target, selected.followID); err != nil {
		return nil, err
	}
	return selected, nil
}

// Action is one thing a person wants done.
type Action struct {
	// CheckSeason revalidates a catalog season after any replay was answered.
	CheckSeason func(context.Context) error
	// SubmissionID names this attempt. A repeated one gets the first result.
	SubmissionID string
	ID           string
	Kind         pluginv1.RequestActionKind
	// A create names a title: a movie or series by its TMDB ID, any other type
	// by the IDs the plugin found it with.
	MediaType   string
	TMDBID      int
	ExternalIDs map[string]string
	Seasons     []int32
	// Anything else names a record and the revision that was on screen.
	RecordID       string
	RecordRevision int64
	Values         *structpb.Struct
	// Preview asks what the action needs and changes nothing.
	Preview     bool
	Interactive bool
	Origin      string
}

// Act checks the viewer, forwards the action and returns the plugin's answer
// with only the choices the viewer may make.
func (s *Service) Act(ctx context.Context, viewer Viewer, action Action) (*pluginv1.RequestActionResponse, error) {
	system, err := s.active(ctx)
	if err != nil {
		return nil, err
	}
	if !system.Ready {
		return nil, ErrNotReady
	}
	req := &pluginv1.RequestActionRequest{
		ActionId: action.ID, Kind: action.Kind, Seasons: action.Seasons, Values: action.Values, IdempotencyKey: action.SubmissionID,
		Interactive: action.Interactive, Origin: action.Origin, Preview: action.Preview,
		Viewer: &pluginv1.RequestViewer{AccountId: strconv.Itoa(viewer.UserID), ProfileId: viewer.ProfileID},
	}
	if action.Kind == kindCreate {
		req.Title = &pluginv1.RequestTitle{MediaType: action.MediaType, ExternalIds: action.ExternalIDs}
		if requestsystem.LooksUp(action.MediaType) {
			req.Title.ExternalIds = map[string]string{"tmdb": strconv.Itoa(action.TMDBID)}
		}
	} else {
		req.RecordId, req.RecordRevision = action.RecordID, action.RecordRevision
	}
	source := requestsystem.Source{AppKeyID: viewer.GrantedAppKeyID}
	if !action.Preview {
		if answer, err := s.records.Answered(ctx, system.Owner, req, source); err != nil || answer != nil {
			return answer, err
		}
	}
	var grants held
	var about subject
	if action.Kind == kindCreate {
		if action.CheckSeason != nil {
			if err := action.CheckSeason(ctx); err != nil {
				return nil, err
			}
		}
		var want *wanted
		if want, grants, err = s.titleToRequest(ctx, system, viewer, action); err == nil {
			req.Title, req.TitleSeasons, req.TitleFacts = want.title, want.seasons, want.facts
			want.source.AppKeyID = source.AppKeyID
			source, about = want.source, subject{title: want.title, requester: viewer.UserID, facts: want.source.Facts}
		}
	} else {
		about, grants, err = s.recordToChange(ctx, system, viewer, action)
	}
	if errors.Is(err, mediarequests.ErrAlreadyRequested) {
		return &pluginv1.RequestActionResponse{Result: &pluginv1.RequestActionResponse_Refused{
			Refused: &pluginv1.RequestRefused{Code: contract.RefusedRequested, Message: "This title is already requested."},
		}}, nil
	}
	if errors.Is(err, errNotOffered) {
		return &pluginv1.RequestActionResponse{Result: &pluginv1.RequestActionResponse_Stale{
			Stale: &pluginv1.RequestStale{RecordId: action.RecordID},
		}}, nil
	}
	if err != nil {
		return nil, err
	}
	mediaType := about.title.GetMediaType()
	if req.Viewer, err = s.viewer(ctx, system, viewer, grants[mediaType]); err != nil {
		return nil, err
	}
	// Withdrawing or refusing a request orders nothing, so it does not wait
	// for a title to be looked up.
	if action.Kind != kindCancel && action.Kind != kindDecline {
		if req.Rules, err = s.matchingRules(ctx, system, about); err != nil {
			return nil, err
		}
	}
	plugin, err := s.systems.Plugin(ctx, system.Owner)
	if err != nil {
		return nil, err
	}
	may := func(permission string) bool { return permission == "" || grants.has(mediaType, permission) }
	if len(action.Values.GetFields()) > 0 && !action.Preview {
		if refused, err := s.checkValues(ctx, system, plugin, req, may); err != nil || refused != nil {
			// The form no longer offers what the first attempt chose if that
			// one went through meanwhile. Then its answer is the one to give.
			if answer, answeredErr := s.records.Answered(ctx, system.Owner, req, source); answeredErr != nil || answer != nil {
				return answer, answeredErr
			}
			return refused, err
		}
	}
	response, err := s.records.Act(ctx, system.Owner, plugin, req, source)
	if err != nil {
		return nil, err
	}
	hideOptions(response.GetForm(), may)
	if response.GetDone() != nil {
		s.wake()
	}
	return response, nil
}

func titleOf(title *mediarequests.RequestTitle) *pluginv1.RequestTitle {
	return &pluginv1.RequestTitle{
		MediaType: string(title.MediaType), Name: title.Name, Year: int32(title.Year), ExternalIds: title.ExternalIDs, //nolint:gosec // a year
	}
}

func seasonsOf(title *mediarequests.RequestTitle) []*pluginv1.RequestTitleSeason {
	out := make([]*pluginv1.RequestTitleSeason, len(title.Seasons))
	for i, season := range title.Seasons {
		out[i] = &pluginv1.RequestTitleSeason{
			Number: int32(season.Number), Name: season.Name, EpisodeCount: int32(season.EpisodeCount), AirDate: season.AirDate, //nolint:gosec // small counts
		}
	}
	return out
}

func factsOf(title *mediarequests.RequestTitle) *pluginv1.RequestTitleFacts {
	facts := title.Facts
	out := &pluginv1.RequestTitleFacts{
		Anime: facts.Anime, OriginalLanguage: facts.OriginalLanguage, OriginCountries: facts.OriginCountries,
		GenreIds: int32s(facts.GenreIDs), KeywordIds: int32s(facts.KeywordIDs), NetworkIds: int32s(facts.NetworkIDs), CompanyIds: int32s(facts.CompanyIDs),
	}
	if facts.ContentRating != nil {
		out.ContentRating = *facts.ContentRating
	}
	if facts.SeriesStatus != nil {
		out.SeriesStatus = *facts.SeriesStatus
	}
	return out
}

func int32s(ids []int) []int32 {
	out := make([]int32, len(ids))
	for i, id := range ids {
		out[i] = int32(id) //nolint:gosec // TMDB's IDs fit
	}
	return out
}

// errNotOffered means the record no longer offers the action, or never did.
var errNotOffered = errors.New("the request does not offer this action")

// recordToChange checks that the viewer may take the action on its record, and
// returns what it is for with what they hold.
func (s *Service) recordToChange(ctx context.Context, system *System, viewer Viewer, action Action) (subject, held, error) {
	record, _, grants, own, err := s.find(ctx, system, viewer, action.RecordID)
	if err != nil {
		return subject{}, nil, err
	}
	rating := own.sources[record.GetId()].ContentRating
	at := slices.IndexFunc(record.GetActions(), func(offered *pluginv1.RequestAction) bool {
		return offered.GetId() == action.ID && offered.GetKind() == action.Kind
	})
	if at < 0 {
		return subject{}, nil, errNotOffered
	}
	if !mayAct(own, grants, record, record.GetActions()[at]) {
		return subject{}, nil, ErrForbidden
	}
	// Asking for more needs what a new request needs, the rating limit
	// included. Giving a request up or deciding on one does not, nor does
	// helping someone else's along, which can create nothing for the viewer.
	if record.GetAccountId() == strconv.Itoa(viewer.UserID) && (action.Kind == kindRetry || action.Kind == kindOther) {
		if err := s.checkTitleAccess(ctx, viewer, record.GetTitle(), rating); err != nil {
			return subject{}, nil, err
		}
	}
	requester, _ := strconv.Atoi(record.GetAccountId())
	facts := own.sources[record.GetId()].Facts
	if facts == nil && !requestsystem.LooksUp(record.GetTitle().GetMediaType()) {
		facts = statedFacts(record.GetTitle(), rating)
	}
	return subject{title: record.GetTitle(), requester: requester, facts: facts}, grants, nil
}

func (s *Service) viewer(ctx context.Context, system *System, viewer Viewer, grants []*pluginv1.RequestGrant) (*pluginv1.RequestViewer, error) {
	out, err := s.people.Identity(ctx, viewer.person())
	if err != nil {
		return nil, err
	}
	out.AccountId, out.ProfileId, out.Admin = strconv.Itoa(viewer.UserID), viewer.ProfileID, viewer.IsAdmin && !viewer.connectedApp()
	out.Grants, out.Locale, out.Vocabulary = grants, viewer.Locale, viewer.Vocabulary
	if !system.ShareEmail {
		out.Email = ""
	}
	return out, nil
}

// checkValues holds the values against the form the plugin shows this person,
// so an option they were never offered cannot be sent anyway. The commit
// checks the permissions of the record as well; this covers what a plugin
// guards with a permission without putting it in a record.
func (s *Service) checkValues(ctx context.Context, system *System, plugin requestsystem.Plugin, req *pluginv1.RequestActionRequest, may func(string) bool) (*pluginv1.RequestActionResponse, error) {
	ask := proto.CloneOf(req)
	ask.Preview, ask.Interactive, ask.IdempotencyKey = true, true, ""
	response, err := s.records.Act(ctx, system.Owner, plugin, ask, requestsystem.Source{})
	if err != nil {
		return nil, err
	}
	form := response.GetForm()
	if form == nil {
		return response, nil // refused, stale or invalid already
	}
	problems := map[string]string{}
	for id, value := range req.GetValues().GetFields() {
		at := slices.IndexFunc(form.GetFields(), func(field *pluginv1.RequestField) bool { return field.GetId() == id })
		if at < 0 {
			problems[id] = unavailable
			continue
		}
		if problem := choiceProblem(form.GetFields()[at], value, may); problem != "" {
			problems[id] = problem
		}
	}
	if len(problems) > 0 {
		return nil, &InvalidError{Fields: problems}
	}
	return nil, nil
}

const unavailable = "This choice is not available."

// choiceProblem says why a field does not take the value, "" when it does.
func choiceProblem(field *pluginv1.RequestField, value *structpb.Value, may func(string) bool) string {
	if len(field.GetOptions()) == 0 && field.GetType() != "select" && field.GetType() != "multiselect" {
		return ""
	}
	chosen, ok := chosenOptions(value)
	if !ok {
		return unavailable
	}
	for _, choice := range chosen {
		at := slices.IndexFunc(field.GetOptions(), func(o *pluginv1.RequestFieldOption) bool { return o.GetValue() == choice })
		if at < 0 || !may(field.GetOptions()[at].GetPermission()) {
			return unavailable
		}
		if reason := field.GetOptions()[at].GetDisabledReason(); reason != "" {
			return reason
		}
	}
	return ""
}

// chosenOptions returns the options a value names. A value that is neither a
// string nor a list of strings names none a form can offer, and is refused
// rather than passed on unread.
func chosenOptions(value *structpb.Value) (chosen []string, ok bool) {
	items := []*structpb.Value{value}
	if list := value.GetListValue(); list != nil {
		items = list.GetValues()
	}
	for _, item := range items {
		text, isText := item.GetKind().(*structpb.Value_StringValue)
		if !isText {
			return nil, false
		}
		chosen = append(chosen, text.StringValue)
	}
	return chosen, true
}

// hideOptions removes the choices the viewer may not make. A default that
// went with them is cleared, so a client cannot submit it unseen.
func hideOptions(form *pluginv1.RequestForm, may func(string) bool) {
	for _, field := range form.GetFields() {
		if len(field.GetOptions()) == 0 {
			continue
		}
		field.Options = slices.DeleteFunc(field.Options, func(option *pluginv1.RequestFieldOption) bool { return !may(option.GetPermission()) })
		offered := func(value string) bool {
			return slices.ContainsFunc(field.Options, func(option *pluginv1.RequestFieldOption) bool { return option.GetValue() == value })
		}
		if list := field.GetDefaultValue().GetListValue(); list != nil {
			list.Values = slices.DeleteFunc(list.Values, func(item *structpb.Value) bool { return !offered(item.GetStringValue()) })
		} else if field.GetDefaultValue() != nil && !offered(field.GetDefaultValue().GetStringValue()) {
			field.DefaultValue = nil
		}
	}
}
