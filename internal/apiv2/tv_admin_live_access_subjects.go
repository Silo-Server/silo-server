package apiv2

import (
	"cmp"
	"context"
	"net/http"
	"slices"
	"strings"

	"github.com/Silo-Server/silo-server/internal/tv"
	"github.com/Silo-Server/silo-server/internal/tv/liveaccess"
)

const (
	liveAccessHas  = "has"
	liveAccessNone = "none"
	// liveAccessNamed is how many holders and followers are named where a
	// count says how many there are.
	liveAccessNamed = 3
	// liveAccessWaiting is how many waiting channels are named.
	liveAccessWaiting = 1000
)

// AdminTVLiveAccessSubject names who has a setting of their own.
type AdminTVLiveAccessSubject struct {
	Kind      string `json:"kind" enum:"group,user,profile" doc:"user: an account. profile: a kids profile, or one with a limit"`
	GroupID   *ID    `json:"group_id,omitempty" doc:"The group, or the access group an account has"`
	UserID    *ID    `json:"user_id,omitempty"`
	ProfileID *ID    `json:"profile_id,omitempty"`
	Name      string `json:"name"`
	UserName  string `json:"user_name,omitempty" doc:"The account of a profile"`
}

// AdminTVLiveAccessSubjectRow is a subject and what it has of what was asked.
type AdminTVLiveAccessSubjectRow struct {
	AdminTVLiveAccessSubject
	Mode         string             `json:"mode" enum:"group,all,chosen,none"`
	GroupName    string             `json:"group_name,omitempty" doc:"For an account: its access group, also while it has a setting of its own"`
	Channels     int                `json:"channels" doc:"How many of the channels asked about it can watch now. 0 when nothing was asked about"`
	Via          []LiveAccessTarget `json:"via" doc:"What gives them, empty with mode all. Never null"`
	UsedBy       []string           `json:"used_by" doc:"For a group: accounts that follow it, at most 3. Empty, never null"`
	UsedByCount  int                `json:"used_by_count" doc:"How many accounts follow the group"`
	NotInAccount int                `json:"not_in_account" doc:"For a profile: those its account has no access to"`
	AboveLimit   int                `json:"above_limit" doc:"For a profile: those above its rating limit"`
	Waiting      int                `json:"waiting" doc:"For a profile: those that wait until an administrator allows them"`
}

type AdminTVLiveAccessSubjectsInput struct {
	CursorListInput
	SourceID     string `query:"source_id" maxLength:"64" doc:"A tuner or playlist, or scheduled for the virtual channels. At most one of source_id and collection_id"`
	CollectionID string `query:"collection_id" maxLength:"64" doc:"A collection"`
	Access       string `query:"access" enum:"has,none" doc:"With source_id or collection_id: only who has access, or only who has none. For a collection, has means that the collection itself, or every channel, was given"`
	Search       string `query:"search" maxLength:"100" doc:"Keeps names that hold this, without regard to case"`
}

type AdminTVLiveAccessSubjects struct {
	Channels        int                           `json:"channels" doc:"How many channels were asked about, those that are off left out"`
	Has             int                           `json:"has" doc:"How many have access, whatever access and search keep"`
	None            int                           `json:"none" doc:"How many have none"`
	Waiting         LiveAccessChannelList         `json:"waiting" doc:"For a collection that a kids or limited profile has: its channels that wait until an administrator allows them. At most 1000 are named, as many as one request can allow"`
	LimitedProfiles int                           `json:"limited_profiles,omitempty" doc:"How many kids and limited profiles were given the source or collection, whatever access and search keep"`
	ChannelDetails  []LiveAccessChannel           `json:"channel_details" doc:"The channels waiting names. Empty, never null"`
	Items           []AdminTVLiveAccessSubjectRow `json:"items" doc:"Access groups, then accounts, then profiles. With source_id or collection_id, accounts that follow their group are left out. Administrators always are. Empty, never null"`
	Page            *PageInfo                     `json:"page"`
}
type AdminTVLiveAccessSubjectsOutput struct{ Body AdminTVLiveAccessSubjects }

// AdminTVLiveAccessCollection is who has a collection, in short.
type AdminTVLiveAccessCollection struct {
	CollectionID ID                         `json:"collection_id"`
	Holders      []AdminTVLiveAccessSubject `json:"holders" doc:"Who was given the collection, or every channel, at most 3. Empty, never null"`
	HolderCount  int                        `json:"holder_count"`
	Waiting      int                        `json:"waiting" doc:"Channels that wait until an administrator allows them for kids and limited profiles"`
}
type AdminTVLiveAccessCollectionsOutput struct {
	Body struct {
		Items []AdminTVLiveAccessCollection `json:"items" doc:"Every collection, in guide order. Empty, never null"`
	}
}

func liveAccessSubjectOf(s liveaccess.Subject, names tv.AccessNames) AdminTVLiveAccessSubject {
	if s.GroupID != 0 {
		return AdminTVLiveAccessSubject{Kind: "group", GroupID: new(IDFromInt(s.GroupID)), Name: names.Groups[s.GroupID]}
	}
	out := AdminTVLiveAccessSubject{Kind: "user", UserID: new(IDFromInt(int64(s.UserID))), Name: names.Accounts[s.UserID]}
	if s.ProfileID != "" {
		out.Kind, out.ProfileID, out.UserName = "profile", new(ID(s.ProfileID)), out.Name
		out.Name = names.Profiles[liveaccess.ProfileKey{UserID: s.UserID, ProfileID: s.ProfileID}]
	}
	return out
}

func registerAdminTVLiveAccessSubjects(reg *Registry) {
	Register(reg, adminTVOperation(http.MethodGet, "/live-access/collections", "listAdminTVLiveAccessCollections",
		"Who has each TV collection, in short, and how many of its channels wait for an administrator."),
		func(ctx context.Context, _ *struct{}) (*AdminTVLiveAccessCollectionsOutput, error) {
			svc, p := reg.adminTVLiveAccess()
			if p != nil {
				return nil, p
			}
			state, err := svc.AdminTVLiveAccess(ctx)
			if err != nil {
				return nil, liveAccessProblem(err, "Collection")
			}
			held := state.CollectionSummaries()
			out := new(AdminTVLiveAccessCollectionsOutput)
			out.Body.Items = make([]AdminTVLiveAccessCollection, len(state.Collections))
			for i, c := range state.Collections {
				item := AdminTVLiveAccessCollection{CollectionID: ID(c.ID), Holders: []AdminTVLiveAccessSubject{}, HolderCount: len(held[c.ID].Holders), Waiting: held[c.ID].Waiting}
				for _, subject := range held[c.ID].Holders[:min(item.HolderCount, liveAccessNamed)] {
					item.Holders = append(item.Holders, liveAccessSubjectOf(subject, state.Names))
				}
				out.Body.Items[i] = item
			}
			return out, nil
		})

	cursors := NewCursors(reg.deps.CursorSecret)
	subjects := adminTVOperation(http.MethodGet, "/live-access/subjects", "listAdminTVLiveAccessSubjects",
		"Access groups, accounts, and kids and limited profiles, with what each has of a source's or a collection's channels when one is given.")
	subjects.Errors = append(subjects.Errors, http.StatusNotFound)
	Register(reg, subjects, func(ctx context.Context, in *AdminTVLiveAccessSubjectsInput) (*AdminTVLiveAccessSubjectsOutput, error) {
		asks := in.SourceID != "" || in.CollectionID != ""
		if in.SourceID != "" && in.CollectionID != "" {
			return nil, validationProblem("query.source_id", codeInvalid, "give at most one of source_id and collection_id")
		}
		if in.Access != "" && !asks {
			return nil, validationProblem("query.access", codeInvalid, "needs source_id or collection_id")
		}
		svc, p := reg.adminTVLiveAccess()
		if p != nil {
			return nil, p
		}
		search := strings.ToLower(strings.TrimSpace(in.Search))
		scope := CursorScope{OperationID: "listAdminTVLiveAccessSubjects", Security: adminTVScope(ctx, "live-access-subjects"),
			Filter: strings.Join([]string{"v1", in.SourceID, in.CollectionID, in.Access, search}, ";"), Sort: "subject", Tiebreaker: "id"}
		var after *liveaccess.Subject
		if in.Cursor != "" {
			after = new(liveaccess.Subject)
			if p := cursors.Decode(scope, in.Cursor, after); p != nil {
				return nil, p
			}
		}
		state, err := svc.AdminTVLiveAccess(ctx)
		if err != nil {
			return nil, liveAccessProblem(err, adminTVAccessTargetNoun)
		}
		out := AdminTVLiveAccessSubjects{Waiting: LiveAccessChannelList{ChannelIDs: []ID{}}, ChannelDetails: []LiveAccessChannel{},
			Items: []AdminTVLiveAccessSubjectRow{}, Page: &PageInfo{}}
		var rows []liveaccess.Holder
		if asks {
			target, ok := liveAccessAsked(state, &AdminTVLiveAccessPeopleInput{SourceID: in.SourceID, CollectionID: in.CollectionID})
			if !ok {
				return nil, NewProblem(TypeNotFound, "Source or collection not found.")
			}
			held := state.Holders(target)
			rows, out.Channels, out.Waiting.Count = held.Holders, held.Channels, len(held.Waiting)
			for _, h := range held.Holders {
				if h.Has && h.ProfileID != "" {
					out.LimitedProfiles++
				}
			}
			for _, id := range held.Waiting[:min(len(held.Waiting), liveAccessWaiting)] {
				c := state.Names.Channels[id]
				out.Waiting.ChannelIDs = append(out.Waiting.ChannelIDs, ID(id))
				out.ChannelDetails = append(out.ChannelDetails, LiveAccessChannel{ID: ID(id), Number: c.Number, Name: c.Name, SourceID: ID(c.SourceID)})
			}
		} else {
			for _, s := range state.Subjects() {
				rows = append(rows, liveaccess.Holder{Subject: s, Mode: liveAccessModeOf(state, s)})
			}
		}
		last := liveaccess.Subject{}
		for _, h := range rows {
			if asks && h.Has {
				out.Has++
			} else if asks {
				out.None++
			}
			if in.Access == liveAccessHas && !h.Has || in.Access == liveAccessNone && h.Has || after != nil && h.Compare(*after) <= 0 {
				continue
			}
			row := AdminTVLiveAccessSubjectRow{AdminTVLiveAccessSubject: liveAccessSubjectOf(h.Subject, state.Names), Mode: string(h.Mode), Channels: h.Channels,
				Via: liveAccessTargetsOf(h.Via, state.Names), UsedBy: []string{}, UsedByCount: len(h.UsedBy), NotInAccount: h.NotInAccount, AboveLimit: h.AboveLimit, Waiting: h.Waiting}
			if !strings.Contains(strings.ToLower(row.Name), search) && !strings.Contains(strings.ToLower(row.UserName), search) {
				continue
			}
			if len(out.Items) == in.Limit {
				out.Page.HasMore = true
				continue
			}
			for _, id := range h.UsedBy[:min(len(h.UsedBy), liveAccessNamed)] {
				row.UsedBy = append(row.UsedBy, state.Names.Accounts[id])
			}
			if group := state.Accounts[h.UserID].GroupID; row.Kind == "user" && group != 0 {
				row.GroupID, row.GroupName = new(IDFromInt(group)), state.Names.Groups[group]
			}
			out.Items, last = append(out.Items, row), h.Subject
		}
		if out.Page.HasMore {
			next, err := cursors.Encode(scope, last)
			if err != nil {
				return nil, serviceProblem(err)
			}
			out.Page.NextCursor = next
		}
		return &AdminTVLiveAccessSubjectsOutput{Body: out}, nil
	})
}

func liveAccessModeOf(state *tv.AccessState, s liveaccess.Subject) liveaccess.Mode {
	switch {
	case s.GroupID != 0:
		return cmp.Or(state.Groups[s.GroupID].Mode, liveaccess.ModeNone)
	case s.ProfileID != "":
		return liveaccess.ModeChosen
	}
	if own := state.Accounts[s.UserID].Own; own != nil {
		return own.Mode
	}
	return "group"
}

// withAccess is the access filter of a list: nil keeps everyone.
func withAccess(access string) *bool {
	if !slices.Contains([]string{liveAccessHas, liveAccessNone}, access) {
		return nil
	}
	return new(access == liveAccessHas)
}
