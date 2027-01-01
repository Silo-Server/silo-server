package apiv2

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"reflect"
	"slices"
	"strconv"
	"strings"

	"github.com/danielgtaylor/huma/v2"
	"github.com/danielgtaylor/huma/v2/adapters/humachi"

	"github.com/Silo-Server/silo-server/internal/tv"
	"github.com/Silo-Server/silo-server/internal/tv/programkind"
)

// The admin channel list: every source's channels together. A live source
// has no bound on its channels, so the list is filtered, searched, ordered
// and counted by the server, from its index of the lineup, and a client
// reads only the page it shows.

// AdminTVChannelFilterParams are the list's filters, as query parameters.
type AdminTVChannelFilterParams struct {
	Search        string      `query:"q" maxLength:"200" doc:"Keep the channels a viewer's search of the same text keeps: every word in the name or the call sign, case and accents aside, or at the start of the number. Words after the eighth are ignored"`
	Enabled       string      `query:"enabled" enum:"true,false" doc:"Keep the channels turned on (true) or off (false)"`
	Kind          string      `query:"kind" enum:"scheduled,live" doc:"Keep the scheduled channels, or the channels of live sources"`
	SourceID      string      `query:"source_id" maxLength:"64" doc:"Keep one source's channels: a live source's id, or scheduled for the scheduled channels"`
	SourceGroup   string      `query:"source_group" maxLength:"2048" doc:"Keep the channels a live source puts in this group, as listAdminTVSourceGroups names it. Without source_id, of every source that names a group so"`
	CollectionID  string      `query:"collection_id" maxLength:"64" doc:"Keep the channels this collection lists"`
	Uncollected   bool        `query:"uncollected" doc:"Keep the channels no collection lists. It cannot be sent with collection_id"`
	IDs           []AdminTVID `query:"ids,explode" maxItems:"200" doc:"Keep only these channels, one ids parameter per id. How a page that holds a list of ids of its own, such as a collection's draft, reads the rows of the part it shows; an id that names no channel is not in the answer. An ids parameter with no value is refused (422): an empty list of ids is never read as no filter" example:"[\"ch-1\"]"`
	HasRule       string      `query:"has_rule" enum:"true,false" doc:"Keep the scheduled channels that have a schedule rule (true), or those that have none and so nothing to play (false). A live channel plays its source and is kept by neither"`
	SourceEnabled string      `query:"source_enabled" enum:"true,false" doc:"Keep the live channels whose source is on (true) or off (false), whatever their own switch says. A channel of a source that is off is in no lineup. A scheduled channel is kept by neither"`
	Available     bool        `query:"available" doc:"Keep the channels turned on whose source is on too, and the scheduled channels turned on: those no switch keeps out of every lineup"`
	Listed        bool        `query:"listed" doc:"Leave out the live channels their source no longer lists, which are in no lineup until it lists them again"`
	Mostly        string      `query:"mostly" enum:"movie,series,sports,news,kids,music,documentary,shopping" doc:"Keep the channels that mostly show this kind of program: those an administrator set to it, and those with no kind set whose guide gives it more than half of its time over the next day"`
	SharesNumber  bool        `query:"shares_number" doc:"Keep the channels available keeps whose number another of them has too. Numbers are labels: channels that share one are listed next to each other"`
}

// Resolve refuses an ids parameter with no value. The framework reads it as
// no ids at all, which would answer the whole lineup to a page that asked
// for the rows of an empty list.
func (p *AdminTVChannelFilterParams) Resolve(ctx huma.Context) []error {
	if r, _ := humachi.Unwrap(ctx); r != nil && len(p.IDs) == 0 && r.URL.Query().Has("ids") {
		return []error{&huma.ErrorDetail{Location: "query.ids", Message: "expected a channel id; leave ids out to name none"}}
	}
	return nil
}

func (p AdminTVChannelFilterParams) filter() tv.AdminChannelFilter {
	f := tv.AdminChannelFilter{Search: p.Search, Enabled: adminTVTriState(p.Enabled), Kind: p.Kind, SourceID: p.SourceID, SourceGroup: p.SourceGroup,
		CollectionID: p.CollectionID, Uncollected: p.Uncollected, HasRule: adminTVTriState(p.HasRule),
		SourceEnabled: adminTVTriState(p.SourceEnabled), Available: p.Available, SharesNumber: p.SharesNumber, Listed: p.Listed, Mostly: programkind.Kind(p.Mostly)}
	if p.IDs != nil {
		f.IDs = adminTVIDs(p.IDs)
	}
	return f
}

// scope is the filter as a cursor is bound to it: each member by name and
// length, and the search as it is compared (tv.SearchKey), so two spellings
// of one search, in case or spacing, share their cursors.
func (p AdminTVChannelFilterParams) scope() string {
	var f cursorFilter
	f.add("q", tv.SearchKey(p.Search))
	f.add("enabled", p.Enabled)
	f.add("kind", p.Kind)
	f.add("source_id", p.SourceID)
	f.add("source_group", p.SourceGroup)
	f.add("collection_id", p.CollectionID)
	f.add("uncollected", strconv.FormatBool(p.Uncollected))
	f.add("has_rule", p.HasRule)
	f.add("source_enabled", p.SourceEnabled)
	f.add("available", strconv.FormatBool(p.Available))
	f.add("shares_number", strconv.FormatBool(p.SharesNumber))
	f.add("listed", strconv.FormatBool(p.Listed))
	f.add("mostly", p.Mostly)
	for _, id := range p.IDs {
		f.add("ids", string(id))
	}
	return f.String()
}

// AdminTVChannelsInput asks for a page of the admin channel list.
type AdminTVChannelsInput struct {
	AdminTVChannelFilterParams
	Sort string `query:"sort" enum:"created_at,-created_at,number,name" default:"created_at" doc:"created_at lists oldest first and -created_at newest first; number is the lineup's order, exactly as a viewer's channel list is ordered; name is by name as the lineup compares names"`
	LimitParam
	Cursor string `query:"cursor" doc:"Opaque cursor from page.next_cursor, sent with the same filters and sort" example:"eyJpIjo1MH0"`
}

// AdminTVChannelCounts count the list a page is of.
type AdminTVChannelCounts struct {
	Matching  int `json:"matching" minimum:"0" doc:"Channels the filters keep in all"`
	Total     int `json:"total" minimum:"0" doc:"Channels of the whole lineup, whatever the filters"`
	Enabled   int `json:"enabled" minimum:"0" doc:"Of the whole lineup, the channels turned on"`
	Available int `json:"available" minimum:"0" doc:"Of those, the channels whose source is on too: what the available filter keeps of the whole lineup"`
}

// AdminTVChannelList is a page of the admin channel list.
type AdminTVChannelList struct {
	Items  []AdminTVChannel     `json:"items" doc:"The page's channels; empty, never null"`
	Page   *PageInfo            `json:"page,omitempty" doc:"Cursor state"`
	Counts AdminTVChannelCounts `json:"counts" doc:"The list's counts, of the same moment as the page's channels"`
}
type AdminTVChannelListOutput struct {
	Body AdminTVChannelList
}

// AdminTVChannelFilter is the list's filter in a body; each member is the
// list's query parameter of the same name. A member is sent with a value or
// left out: null and an empty text are refused, so that a filter never
// widens to every channel by accident.
type AdminTVChannelFilter struct {
	Search        string `json:"q,omitempty" minLength:"1" maxLength:"200" doc:"As the list's q"`
	Enabled       *bool  `json:"enabled,omitempty" doc:"As the list's enabled"`
	Kind          string `json:"kind,omitempty" enum:"scheduled,live" doc:"As the list's kind"`
	SourceID      string `json:"source_id,omitempty" minLength:"1" maxLength:"64" doc:"As the list's source_id"`
	SourceGroup   string `json:"source_group,omitempty" minLength:"1" maxLength:"2048" doc:"As the list's source_group"`
	CollectionID  string `json:"collection_id,omitempty" minLength:"1" maxLength:"64" doc:"As the list's collection_id"`
	Uncollected   bool   `json:"uncollected,omitempty" doc:"As the list's uncollected"`
	HasRule       *bool  `json:"has_rule,omitempty" doc:"As the list's has_rule"`
	SourceEnabled *bool  `json:"source_enabled,omitempty" doc:"As the list's source_enabled"`
	Available     bool   `json:"available,omitempty" doc:"As the list's available"`
	SharesNumber  bool   `json:"shares_number,omitempty" doc:"As the list's shares_number"`
}

// narrows reports a filter that keeps less than every channel.
func (f AdminTVChannelFilter) narrows() bool {
	return tv.SearchKey(f.Search) != "" || f.Enabled != nil || f.Kind != "" || f.SourceID != "" || f.SourceGroup != "" || f.CollectionID != "" || f.Uncollected || f.HasRule != nil || f.SourceEnabled != nil || f.Available || f.SharesNumber
}

// AdminTVChannelSwitch turns the channels a filter keeps on or off.
type AdminTVChannelSwitch struct {
	Enabled  bool                  `json:"enabled" doc:"true turns the channels on, false off"`
	Filter   *AdminTVChannelFilter `json:"filter,omitempty" doc:"Which channels: the filters of listAdminTVChannels, at least one of them. Exactly one of filter and all is sent"`
	All      bool                  `json:"all,omitempty" doc:"true for every channel of the lineup. A switch of everything is asked for by name, never by a filter left empty"`
	Expected *int                  `json:"expected_matched,omitempty" minimum:"0" doc:"With filter or all: how many channels the caller believes the switch selects, the matching count of the list it is looking at. When it would select a different number now, nothing is switched and the answer is 409 with errors[0].code count_changed, so that what is switched is what was shown"`
}
type AdminTVChannelSwitchInput struct {
	RawBody []byte
	Body    AdminTVChannelSwitch
}

// AdminTVChannelSwitchFailure is a run of channels a switch did not change.
type AdminTVChannelSwitchFailure struct {
	Kind     string `json:"kind" enum:"scheduled,live" doc:"Scheduled channels, or channels of one live source"`
	SourceID *ID    `json:"source_id,omitempty" doc:"The live source; absent for scheduled channels"`
	Count    int    `json:"count" minimum:"1" doc:"Channels that should have been turned on or off and were not"`
	Reason   string `json:"reason" enum:"changed_meanwhile,source_gone,live_unavailable,out_of_time,error" doc:"changed_meanwhile: another write changed the channel while the switch ran; send the switch again. out_of_time: the run's time was spent before it reached them; send the switch again for the rest. source_gone: the live source was deleted meanwhile. live_unavailable: the server has no live channels part. error: the write failed; the server's log says why"`
}

// AdminTVChannelSwitchResult says what a switch did.
type AdminTVChannelSwitchResult struct {
	Matched  int                           `json:"matched" minimum:"0" doc:"Channels the filter kept"`
	Changed  int                           `json:"changed" minimum:"0" doc:"Of those, the channels it turned on or off"`
	Failed   int                           `json:"failed" minimum:"0" doc:"Of those, the channels it should have turned on or off and did not; 0 when the switch did all it was asked. matched less changed less failed already were as asked"`
	Failures []AdminTVChannelSwitchFailure `json:"failures" doc:"Which channels were not changed and why, an entry a source and reason; empty when failed is 0"`
	Warnings []string                      `json:"warnings" doc:"What rebuilding the scheduled channels it turned on found, each once; empty when there is nothing to say"`
}
type AdminTVChannelSwitchOutput struct {
	Body AdminTVChannelSwitchResult
}

// AdminTVChannelsDelete deletes the channels a filter keeps.
type AdminTVChannelsDelete struct {
	Filter   *AdminTVChannelFilter `json:"filter,omitempty" doc:"Which channels: the filters of listAdminTVChannels, at least one of them. Exactly one of filter and all is sent"`
	All      bool                  `json:"all,omitempty" doc:"true for every channel of the lineup"`
	Expected int                   `json:"expected_matched" minimum:"1" doc:"How many channels the caller was shown it deletes: the matching count of the list it is looking at. When it would delete a different number now, nothing is deleted (409, errors[0].code count_changed)"`
}
type AdminTVChannelsDeleteInput struct {
	RawBody []byte
	Body    AdminTVChannelsDelete
}

// AdminTVChannelsDeleteResult says what a delete by filter did.
type AdminTVChannelsDeleteResult struct {
	Matched int `json:"matched" minimum:"0" doc:"Channels the filter kept"`
	Deleted int `json:"deleted" minimum:"0" doc:"Of those, the channels deleted, one another write deleted meanwhile included"`
	Failed  int `json:"failed" minimum:"0" doc:"Of those, the channels still there: the run's time was up, a write failed, or the filter no longer keeps them. Send it again for the rest"`
}
type AdminTVChannelsDeleteOutput struct {
	Body AdminTVChannelsDeleteResult
}

// AdminTVChannelIDsInput asks for the ids a filter keeps.
type AdminTVChannelIDsInput struct {
	AdminTVChannelFilterParams
	Limit int `query:"limit" minimum:"1" maximum:"10000" default:"10000" doc:"How many ids at most; default and maximum 10000, as many channels as a collection holds"`
}

// AdminTVChannelIDs is the ids a filter keeps.
type AdminTVChannelIDs struct {
	IDs      []ID `json:"ids" doc:"The channels the filters keep, in the lineup's order, up to limit of them; empty, never null"`
	Matching int  `json:"matching" minimum:"0" doc:"Channels the filters keep in all; more than ids holds when the limit cut them"`
}
type AdminTVChannelIDsOutput struct {
	Body AdminTVChannelIDs
}

func registerAdminTVChannelList(reg *Registry) {
	cursors := NewCursors(reg.deps.CursorSecret)
	ids := adminTVOperation(http.MethodGet, "/channel-ids", "listAdminTVChannelIDs",
		"List the ids of the channels the filters of listAdminTVChannels keep, in the lineup's order, with how many they keep in all: what a page that builds a list of its own, such as a collection's draft, adds when it is asked for every channel of a search. It reads the server's index of the lineup and no channel; at most 10000 ids, as many as a collection holds. Readable while TV channels are turned off.")
	Register(reg, ids, func(ctx context.Context, in *AdminTVChannelIDsInput) (*AdminTVChannelIDsOutput, error) {
		svc, p := reg.adminTV()
		if p != nil {
			return nil, p
		}
		found, matching, err := svc.ListAdminTVChannelIDs(ctx, in.filter(), in.Limit)
		if err != nil {
			return nil, adminTVProblem(err, adminTVChannelNoun, "query")
		}
		body := AdminTVChannelIDs{IDs: make([]ID, 0, len(found)), Matching: matching}
		for _, id := range found {
			body.IDs = append(body.IDs, ID(id))
		}
		return &AdminTVChannelIDsOutput{Body: body}, nil
	})

	list := adminTVOperation(http.MethodGet, "/channels", opListAdminTVChannels,
		"List the server's TV channels, scheduled and live together, each with its schedule rule. This is the one lineup every profile's view is cut from, disabled channels included. A live source has no bound on its channels, so the list is paged, at most 200 a page, and the server filters, searches, orders and counts it: q, enabled, kind, source_id, collection_id (or uncollected) and has_rule narrow it, sort orders it (number is the lineup's own order, and q the viewers' own search), and every page carries counts, how many channels the filters keep and how many the lineup has, of the same moment as its rows. A page's rows are read as they are stored now. A cursor is sent with the filters and sort that made it. switchAdminTVChannels turns every channel a filter keeps on or off. Readable while TV channels are turned off.")
	list.Errors = append(list.Errors, http.StatusBadRequest)
	Register(reg, list, func(ctx context.Context, in *AdminTVChannelsInput) (*AdminTVChannelListOutput, error) {
		svc, p := reg.adminTV()
		if p != nil {
			return nil, p
		}
		query := tv.AdminChannelQuery{AdminChannelFilter: in.filter(), Sort: tv.AdminChannelSort(in.Sort), Limit: in.Limit}
		scope := CursorScope{OperationID: opListAdminTVChannels, Security: adminTVScope(ctx, "channels"),
			Filter: "v3;" + in.scope(), Sort: in.Sort, Tiebreaker: "id"}
		if in.Cursor != "" {
			query.After = new(tv.AdminChannelKey)
			if p := cursors.Decode(scope, in.Cursor, query.After); p != nil {
				return nil, p
			}
		}
		page, err := svc.ListAdminTVChannels(ctx, query)
		if err != nil {
			return nil, adminTVProblem(err, adminTVChannelNoun, "query")
		}
		items := make([]AdminTVChannel, 0, len(page.Channels))
		for _, channel := range page.Channels {
			items = append(items, adminTVChannelOf(ctx, channel))
		}
		body := AdminTVChannelList{Items: items, Page: &PageInfo{}}
		// The cursor is the place the store cut the page at, not the last
		// row as it reads now.
		if page.More && page.Next != nil {
			next, err := cursors.Encode(scope, *page.Next)
			if err != nil {
				return nil, serviceProblem(err)
			}
			body.Page = &PageInfo{NextCursor: next, HasMore: true}
		}
		body.Counts = AdminTVChannelCounts{Matching: page.Counts.Matching, Total: page.Counts.Total, Enabled: page.Counts.Enabled, Available: page.Counts.Available}
		return &AdminTVChannelListOutput{Body: body}, nil
	})

	registerAdminTVChannelSwitch(reg)
	registerAdminTVChannelsDelete(reg)
	registerAdminTVChannelNumbering(reg)
}

func registerAdminTVChannelsDelete(reg *Registry) {
	remove := adminTVOperation(http.MethodPost, "/channels/delete", "deleteAdminTVChannels",
		"Delete every channel a filter keeps, with its schedule, its favorites and its places in collections, as deleteAdminTVChannel deletes one: how an administrator clears a whole filtered list. filter, all and the refusals are switchAdminTVChannels's, and the two never run at once; expected_matched is required. It is not one write, and it does not end with the request: a run lasts at most 90 seconds. A live channel its source still lists is added again, as a new channel, by the source's next refresh: turn it off to keep it away.")
	remove.DefaultStatus = http.StatusOK
	remove.Errors = append(remove.Errors, http.StatusConflict)
	Register(reg, remove, func(ctx context.Context, in *AdminTVChannelsDeleteInput) (*AdminTVChannelsDeleteOutput, error) {
		svc, p := reg.adminTV()
		if p != nil {
			return nil, p
		}
		filter, p := adminTVFilterOfBody(in.RawBody, adminTVChannelsDeleteMembers, in.Body.Filter, in.Body.All)
		if p != nil {
			return nil, p
		}
		result, err := svc.DeleteAdminTVChannels(ctx, filter, in.Body.Expected)
		switch {
		case errors.Is(err, tv.ErrSwitchRunning):
			return nil, switchRunning()
		case errors.Is(err, tv.ErrSwitchCountChanged):
			return nil, switchCountChanged()
		case err != nil:
			return nil, adminTVProblem(err, adminTVChannelNoun, locationBody+".filter")
		}
		return &AdminTVChannelsDeleteOutput{Body: AdminTVChannelsDeleteResult{Matched: result.Matched, Deleted: result.Deleted, Failed: result.Failed}}, nil
	})
}

func registerAdminTVChannelSwitch(reg *Registry) {
	change := adminTVOperation(http.MethodPost, "/channels/switch", "switchAdminTVChannels",
		"Turn every channel a filter keeps on or off: how an administrator acts on a whole filtered list, whatever its length, without reading its channels. filter takes the filters of listAdminTVChannels, at least one; every channel of the lineup is asked for with all, never with an empty filter. expected_matched, the count the caller was shown, makes the switch refuse (409, errors[0].code count_changed) when the filter, or all, keeps a different number now. One switch runs at a time on all the servers; a second answers 409 with errors[0].code switch_running: try again later. It is not one write: scheduled channels are edited as bulkUpdateAdminTVChannels edits them, and each live source's channels are switched as switchAdminTVSourceChannels switches them, the whole source in one write when the filter keeps all of it. The run does not end with the request: canceled or timed out, it goes on to its own limit of 90 seconds. A write that fails does not stop the rest, and the answer is 200 whenever the switch ran: it says how many channels the filter kept (matched), how many it turned on or off (changed), how many it should have and did not (failed), with failures naming which and why. warnings says schedule_not_built when a scheduled channel's schedule was left to the background build. The same is written to the audit log as tv_channel.switched, which is where to find what a run did after its request is gone. A client must read failed before it tells anyone the switch was done.")
	change.Errors = append(change.Errors, http.StatusConflict)
	Register(reg, change, func(ctx context.Context, in *AdminTVChannelSwitchInput) (*AdminTVChannelSwitchOutput, error) {
		svc, p := reg.adminTV()
		if p != nil {
			return nil, p
		}
		filter, p := adminTVFilterOfBody(in.RawBody, adminTVChannelSwitchMembers, in.Body.Filter, in.Body.All)
		if p != nil {
			return nil, p
		}
		result, err := svc.SwitchAdminTVChannels(ctx, filter, in.Body.Enabled, in.Body.Expected)
		switch {
		case errors.Is(err, tv.ErrSwitchRunning):
			return nil, switchRunning()
		case errors.Is(err, tv.ErrSwitchCountChanged):
			return nil, switchCountChanged()
		case err != nil:
			return nil, adminTVProblem(err, adminTVChannelNoun, locationBody+".filter")
		}
		body := AdminTVChannelSwitchResult{Matched: result.Matched, Changed: result.Changed, Failed: result.Failed,
			Failures: make([]AdminTVChannelSwitchFailure, 0, len(result.Failures)), Warnings: adminTVWarnings(result.Warnings)}
		for _, failure := range result.Failures {
			entry := AdminTVChannelSwitchFailure{Kind: tv.AdminChannelsScheduled, Count: failure.Count, Reason: failure.Reason}
			if failure.SourceID != "" {
				entry.Kind = tv.AdminChannelsLive
				entry.SourceID = new(ID(failure.SourceID))
			}
			body.Failures = append(body.Failures, entry)
		}
		return &AdminTVChannelSwitchOutput{Body: body}, nil
	})
}

// adminTVFilterOfBody reads which channels a body that acts on a whole
// filtered list means: its filter, at least one member of it, or all. known
// are the members the body has.
func adminTVFilterOfBody(raw []byte, known []string, filter *AdminTVChannelFilter, all bool) (tv.AdminChannelFilter, *Problem) {
	// The body is read exactly before anything it says is believed:
	// the decoder that filled the body matches a member's name whatever
	// its case and, of a member sent twice, merges or keeps the last,
	// so a check of the raw members and the values acted on could
	// differ, and a switch widen by the difference.
	members, p := exactMembers(raw, locationBody, known)
	if p != nil {
		return tv.AdminChannelFilter{}, p
	}
	sent, p := exactMembers(members["filter"], locationBody+".filter", adminTVChannelFilterMembers)
	if p != nil {
		return tv.AdminChannelFilter{}, p
	}
	refuse := func(member, detail string) (tv.AdminChannelFilter, *Problem) {
		return tv.AdminChannelFilter{}, NewProblem(TypeValidationFailed, validationSummary).
			WithErrors(ProblemError{Location: locationBody + "." + member, Code: codeInvalid, Detail: detail})
	}
	// A search that is sent is a search that narrows. One that reads
	// as nothing once it is read as searches are (spaces, invisible,
	// control or combining characters alone) is refused, never taken
	// as "no search": beside another filter it would widen the switch
	// without a word, and alone it would mean every channel. Both the
	// member as sent and the value as read are asked, so that neither
	// can say "no search" for the other.
	if filter != nil {
		_, present := sent["q"]
		if (present || filter.Search != "") && tv.SearchKey(filter.Search) == "" {
			return refuse("filter.q", "a search of no words; leave q out to search for nothing")
		}
	}
	var f AdminTVChannelFilter
	switch {
	case all && filter != nil:
		return refuse("all", "exactly one of filter and all")
	case all:
	case filter == nil:
		return refuse("filter", "a filter, or all for every channel")
	case !filter.narrows():
		return refuse("filter", "at least one filter; every channel is asked for with all")
	default:
		f = *filter
	}
	return tv.AdminChannelFilter{Search: f.Search, Enabled: f.Enabled, Kind: f.Kind,
		SourceID: f.SourceID, SourceGroup: f.SourceGroup, CollectionID: f.CollectionID, Uncollected: f.Uncollected, HasRule: f.HasRule, SourceEnabled: f.SourceEnabled, Available: f.Available, SharesNumber: f.SharesNumber}, nil
}

// switchCountChanged is a switch that did nothing, because it would select
// another number of channels than the caller was shown.
func switchCountChanged() *Problem {
	detail := "The list changed since it was shown: a different number of channels would be changed now. Nothing was changed. Read the list again."
	return NewProblem(TypeConflict, detail).WithErrors(ProblemError{Location: locationBody + ".expected_matched", Code: codeCountChanged, Detail: detail})
}

// switchRunning is a switch, or a delete, that did not start because another
// runs.
func switchRunning() *Problem {
	detail := "Another change of many channels is running. Wait for it to finish, then try again."
	return NewProblem(TypeConflict, detail).WithErrors(ProblemError{Location: locationBody, Code: codeSwitchRunning, Detail: detail})
}

// errors[0].code of the two conflicts a switch of channels answers.
const (
	codeCountChanged  = "count_changed"
	codeSwitchRunning = "switch_running"
)

// The members of a switch's body and of its filter, as they are named: read
// off the types the body is decoded into, so the two cannot differ.
var (
	adminTVChannelSwitchMembers  = jsonMemberNames(reflect.TypeFor[AdminTVChannelSwitch]())
	adminTVChannelsDeleteMembers = jsonMemberNames(reflect.TypeFor[AdminTVChannelsDelete]())
	adminTVChannelFilterMembers  = jsonMemberNames(reflect.TypeFor[AdminTVChannelFilter]())
)

// jsonMemberNames is the name each field of a struct is sent under.
func jsonMemberNames(t reflect.Type) []string {
	names := make([]string, 0, t.NumField())
	for i := range t.NumField() {
		if name, _, _ := strings.Cut(t.Field(i).Tag.Get("json"), ","); name != "" && name != "-" {
			names = append(names, name)
		}
	}
	return names
}

// exactMembers reads the members of one JSON object as they were sent and
// refuses what a lenient reading would let pass: a name that is not one of
// known exactly, case and all (a name spelt with escapes is the name it
// spells); a name sent twice, whatever its two values; and a null, which is
// not "not sent". Each refusal names the member by its place under
// location. raw that is not an object has no members to judge: the
// framework has already judged its shape.
func exactMembers(raw json.RawMessage, location string, known []string) (map[string]json.RawMessage, *Problem) {
	dec := json.NewDecoder(bytes.NewReader(raw))
	if open, _ := dec.Token(); open != json.Delim('{') {
		return nil, nil //nolint:nilnil // not an object: nothing to read, nothing to refuse
	}
	members := map[string]json.RawMessage{}
	var errs []ProblemError
	refuse := func(name, detail string) {
		errs = append(errs, ProblemError{Location: location + "." + name, Code: codeInvalid, Detail: detail})
	}
	for dec.More() {
		token, err := dec.Token()
		name, isName := token.(string)
		var value json.RawMessage
		if err != nil || !isName || dec.Decode(&value) != nil {
			return nil, NewProblem(TypeValidationFailed, validationSummary).
				WithErrors(ProblemError{Location: location, Code: codeInvalid, Detail: "not a JSON object"})
		}
		_, twice := members[name]
		switch {
		case !slices.Contains(known, name):
			refuse(name, "not a member of this object; names are matched exactly")
		case twice:
			refuse(name, "sent twice")
		case len(value) > 0 && value[0] == 'n': // the one JSON value that begins so is null
			refuse(name, "null; leave the member out instead")
		}
		members[name] = value
	}
	if len(errs) > 0 {
		return nil, NewProblem(TypeValidationFailed, validationSummary).WithErrors(errs...)
	}
	return members, nil
}
