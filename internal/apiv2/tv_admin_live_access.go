package apiv2

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"net/http"
	"slices"
	"strings"

	"github.com/Silo-Server/silo-server/internal/api/handlers"
	"github.com/Silo-Server/silo-server/internal/tv"
	"github.com/Silo-Server/silo-server/internal/tv/liveaccess"
)

// Live access settings: what an access group, an account or a limited
// profile has (docs/architecture/tv-live-access.md).

// AdminTVLiveAccessService reads and writes live access settings.
type AdminTVLiveAccessService interface {
	LiveAccessReviewer
	AdminTVLiveAccessActive() bool
	// AdminTVLiveAccess is who has which channels, in one snapshot.
	AdminTVLiveAccess(ctx context.Context) (*tv.AccessState, error)
	AdminTVLiveAccessSetting(ctx context.Context, subject tv.AccessSubject) (tv.AccessSetting, *tv.AccessState, error)
	ReplaceAdminTVLiveAccessSetting(ctx context.Context, subject tv.AccessSubject, in tv.AccessSettingWrite, byUserID int,
		guard func(tv.AccessSetting) error) (tv.AccessSetting, *tv.AccessState, error)
	// AllowAdminTVCollectionChannels answers for channels that wait in a
	// collection.
	AllowAdminTVCollectionChannels(ctx context.Context, collectionID string, channelIDs []string) error
	// AdminTVUpgradeNotice is nil when there is nothing to tell.
	AdminTVUpgradeNotice(ctx context.Context) (*tv.UpgradeNotice, error)
	DismissAdminTVUpgradeNotice(ctx context.Context) error
}

// LiveAccessTarget is what someone has access to.
type LiveAccessTarget struct {
	Kind         string    `json:"kind" enum:"virtual,source,source_group,collection,channel" doc:"virtual: every channel made from the library. source: a tuner or playlist. source_group: a playlist group. collection: a collection's channels. channel: one channel. All but the last include channels added later"`
	SourceID     AdminTVID `json:"source_id,omitempty" doc:"For source and source_group"`
	Group        *string   `json:"group,omitempty" maxLength:"1000" doc:"For source_group: the group's text as the source stores it"`
	CollectionID AdminTVID `json:"collection_id,omitempty" doc:"For collection"`
	ChannelID    AdminTVID `json:"channel_id,omitempty" doc:"For channel"`
	Name         string    `json:"name,omitempty" doc:"The source's, collection's or channel's name. Ignored in a request"`
}

func (t LiveAccessTarget) target() liveaccess.Target {
	out := liveaccess.Target{Kind: liveaccess.TargetKind(t.Kind), SourceID: string(t.SourceID), CollectionID: string(t.CollectionID), ChannelID: string(t.ChannelID)}
	if t.Group != nil {
		out.Group = *t.Group
	}
	return out
}

// AdminTVLiveAccess says whether live access settings decide.
type AdminTVLiveAccess struct {
	Active bool `json:"active" doc:"Live access settings decide who has which channels, can be written, and changes are reviewed. False only where TV channels are not available"`
}
type AdminTVLiveAccessOutput struct{ Body AdminTVLiveAccess }

// AdminTVLiveAccessUpgrade is what the upgrade from allowances changed.
type AdminTVLiveAccessUpgrade struct {
	At                 Instant                           `json:"at" doc:"When the server was upgraded"`
	Collections        []AdminTVLiveAccessNamed          `json:"collections" nullable:"false" doc:"Collections made to keep what limited profiles could watch"`
	Profiles           []AdminTVLiveAccessUpgradeProfile `json:"profiles" nullable:"false" maxItems:"100" doc:"Profiles it changed something for, those that lost the most channels first"`
	ProfileCount       int                               `json:"profile_count" doc:"How many there are, also those not listed"`
	NoLiveStreamsCount int                               `json:"no_live_streams_count" doc:"Accounts with a live stream limit of 0. They were shown no live channels before and now see theirs, which they can't play"`
}

// AdminTVLiveAccessNamed is a channel or collection and its name.
type AdminTVLiveAccessNamed struct {
	ID   ID     `json:"id"`
	Name string `json:"name"`
}

// AdminTVLiveAccessUpgradeProfile is what it changed for one profile.
type AdminTVLiveAccessUpgradeProfile struct {
	UserID         ID                       `json:"user_id"`
	UserName       string                   `json:"user_name"`
	ProfileID      ID                       `json:"profile_id"`
	ProfileName    string                   `json:"profile_name"`
	Removed        []AdminTVLiveAccessNamed `json:"removed" nullable:"false" doc:"The first 50 channels it can't watch any longer, without those deleted since"`
	RemovedCount   int                      `json:"removed_count"`
	Restorable     bool                     `json:"restorable" doc:"Some of the removed channels come back when the account is given them. The others are above the profile's rating limit"`
	Automatic      []AdminTVLiveAccessNamed `json:"automatic" nullable:"false" doc:"The first 50 virtual channels its rating limit now gives it, without those deleted since"`
	AutomaticCount int                      `json:"automatic_count"`
	ContentRating  string                   `json:"content_rating,omitempty" doc:"The rating TV channels now limit it to: that of a kids profile without a limit of its own"`
}
type AdminTVLiveAccessUpgradeOutput struct {
	Body struct {
		Upgrade *AdminTVLiveAccessUpgrade `json:"upgrade,omitempty" doc:"Absent when there is nothing to tell, or an administrator dismissed it"`
	}
}

// AdminTVLiveAccessSettingTarget is a target as it is stored.
type AdminTVLiveAccessSettingTarget struct {
	LiveAccessTarget
	Channels       int  `json:"channels" doc:"Channels it holds now, those that are off left out. 0 for a playlist group its source no longer lists"`
	UnratedBlocked bool `json:"unrated_blocked,omitempty" doc:"Carried over by the update: programs without a rating stay blocked on its channels, as before, until a save says open_unrated"`
}

// AdminTVLiveAccessSetting is a subject's setting.
type AdminTVLiveAccessSetting struct {
	Subject  AdminTVAccessSubject             `json:"subject"`
	Mode     string                           `json:"mode" enum:"group,all,chosen,none" doc:"group: the account has what its access group has. all: every channel, those added later included. chosen: what targets name. none: no channel. A profile is always chosen"`
	Targets  []AdminTVLiveAccessSettingTarget `json:"targets" doc:"Empty, never null"`
	Channels int                              `json:"channels" doc:"How many channels this gives now, those that are off left out. For a profile, what it can watch"`
	Group    *AdminTVLiveAccessSettingGroup   `json:"group,omitempty" doc:"For an account with an access group: the group and its setting. While the account follows it, a change to either changes the ETag"`
}

// AdminTVLiveAccessSettingGroup is the access group of an account and what is
// set for it.
type AdminTVLiveAccessSettingGroup struct {
	GroupID ID                               `json:"group_id"`
	Name    string                           `json:"name"`
	Mode    string                           `json:"mode" enum:"all,chosen,none"`
	Targets []AdminTVLiveAccessSettingTarget `json:"targets" doc:"Empty, never null"`
}

// AdminTVLiveAccessSettingBody replaces a setting.
type AdminTVLiveAccessSettingBody struct {
	Mode        string             `json:"mode" enum:"group,all,chosen,none" doc:"group only for an account. chosen for a profile. chosen with no targets is saved as none"`
	Targets     []LiveAccessTarget `json:"targets,omitempty" doc:"With chosen: the whole set, each once, at most 200 or as many as it has already. A profile takes collections and single channels only"`
	OpenUnrated bool               `json:"open_unrated,omitempty" doc:"For a profile: also let programs without a rating play on channels the update carried over"`
}

type AdminTVLiveAccessGroupInput struct {
	GroupID ID `path:"group_id" pattern:"^[1-9][0-9]*$" doc:"The access group" example:"3"`
}
type AdminTVLiveAccessUserInput struct {
	UserID ID `path:"user_id" pattern:"^[1-9][0-9]*$" doc:"The account" example:"7"`
}
type AdminTVLiveAccessProfileInput struct {
	UserID    ID     `path:"user_id" pattern:"^[1-9][0-9]*$" doc:"The account" example:"7"`
	ProfileID string `path:"profile_id" minLength:"1" maxLength:"128" doc:"A kids profile, or one with a rating or required advisory age limit" example:"p-owner"`
}
type AdminTVLiveAccessGroupUpdateInput struct {
	AdminTVLiveAccessGroupInput
	RawBody     []byte
	IfMatch     string `header:"If-Match"`
	IfNoneMatch string `header:"If-None-Match"`
	Body        AdminTVLiveAccessSettingBody
}
type AdminTVLiveAccessUserUpdateInput struct {
	AdminTVLiveAccessUserInput
	RawBody     []byte
	IfMatch     string `header:"If-Match"`
	IfNoneMatch string `header:"If-None-Match"`
	Body        AdminTVLiveAccessSettingBody
}
type AdminTVLiveAccessProfileUpdateInput struct {
	AdminTVLiveAccessProfileInput
	RawBody     []byte
	IfMatch     string `header:"If-Match"`
	IfNoneMatch string `header:"If-None-Match"`
	Body        AdminTVLiveAccessSettingBody
}
type AdminTVLiveAccessSettingOutput struct {
	ETag string `header:"ETag"`
	Body AdminTVLiveAccessSetting
}

// AdminTVLiveAccessPeopleInput asks who has a source, a collection or a channel.
type AdminTVLiveAccessPeopleInput struct {
	CursorListInput
	SourceID     string `query:"source_id" maxLength:"64" doc:"A tuner or playlist, or scheduled for the virtual channels. Exactly one of source_id, collection_id and channel_id"`
	CollectionID string `query:"collection_id" maxLength:"64" doc:"A collection"`
	ChannelID    string `query:"channel_id" maxLength:"64" doc:"A channel"`
	Access       string `query:"access" enum:"has,none" doc:"Only the profiles that can watch any of them now, or only those that can't"`
}

// AdminTVLiveAccessPerson is one profile's access to what was asked about.
type AdminTVLiveAccessPerson struct {
	UserID      ID                 `json:"user_id"`
	UserName    string             `json:"user_name"`
	GroupID     *ID                `json:"group_id,omitempty" doc:"The access group whose setting the account has; absent when it has its own, or is an administrator"`
	GroupName   string             `json:"group_name,omitempty"`
	ProfileID   ID                 `json:"profile_id"`
	ProfileName string             `json:"profile_name"`
	Limited     bool               `json:"limited" doc:"A kids profile, or one with a limit: it has access of its own"`
	Channels    int                `json:"channels" doc:"How many of the channels asked about it can watch now"`
	Via         []LiveAccessTarget `json:"via" doc:"What gives it any of them. Empty, never null"`
	All         bool               `json:"all" doc:"Its account has every channel"`
	Automatic   bool               `json:"automatic" doc:"It has virtual channels among them through its rating limit"`
	Waiting     int                `json:"waiting" doc:"How many wait until an administrator allows them"`
	Reason      string             `json:"reason,omitempty" enum:"empty,off,account,group,rating,waiting,not_added" doc:"Why it has none: there are no channels, they are off, its account or access group has none of them, they are above its rating limit, they wait, or none was added to it"`
}

type AdminTVLiveAccessPeople struct {
	Channels int                       `json:"channels" doc:"How many channels were asked about, those that are off left out"`
	Has      int                       `json:"has" doc:"How many profiles can watch any of them now, whatever access keeps"`
	None     int                       `json:"none" doc:"How many can't"`
	Items    []AdminTVLiveAccessPerson `json:"items" doc:"Every profile, or those access keeps, by account and profile. Empty, never null"`
	Page     *PageInfo                 `json:"page"`
}
type AdminTVLiveAccessPeopleOutput struct{ Body AdminTVLiveAccessPeople }

// AdminTVLiveAccessChannelsInput asks what one profile has.
type AdminTVLiveAccessChannelsInput struct {
	CursorListInput
	AdminTVLiveAccessProfileInput
	Search string `query:"search" maxLength:"100" doc:"Keeps channels whose name or number holds this, without regard to case"`
}

// AdminTVLiveAccessDraftBody is a setting as an editor holds it.
type AdminTVLiveAccessDraftBody struct {
	UserID    *ID                `json:"user_id,omitempty" doc:"With profile_id: the profile's account"`
	ProfileID *ID                `json:"profile_id,omitempty" doc:"The limited profile the draft is for; absent for an access group or an account"`
	Mode      string             `json:"mode" enum:"all,chosen,none" doc:"chosen for a profile. For an account that follows its group, send the group's setting"`
	Targets   []LiveAccessTarget `json:"targets,omitempty" maxItems:"2000"`
	Expand    *LiveAccessTarget  `json:"expand,omitempty" doc:"A target to list the channels of, to choose them one by one in its place"`
}
type AdminTVLiveAccessDraftInput struct{ Body AdminTVLiveAccessDraftBody }

// AdminTVLiveAccessDraftCollection is what a collection would give.
type AdminTVLiveAccessDraftCollection struct {
	CollectionID ID     `json:"collection_id"`
	Name         string `json:"name"`
	Channels     int    `json:"channels" doc:"All the channels it holds"`
	Ready        int    `json:"ready" doc:"Those the subject has through it once it is added"`
	Off          int    `json:"off" doc:"Those that are switched off"`
	Adds         int    `json:"adds" doc:"Those of ready the subject would not have anyway: a limited profile has virtual channels within its rating limit automatically"`
	NotInAccount int    `json:"not_in_account" doc:"For a profile: those its account has no access to"`
	AboveLimit   int    `json:"above_limit" doc:"For a profile: those above its rating limit"`
	Waiting      int    `json:"waiting" doc:"For a profile: those that wait until an administrator allows them"`
	CoveredBy    string `json:"covered_by,omitempty" doc:"A chosen source that has all its channels already: its id, or virtual"`
}

// AdminTVLiveAccessDraft is what a draft would give.
type AdminTVLiveAccessDraft struct {
	Channels       int                                `json:"channels" doc:"How many channels it gives now"`
	ContentRating  string                             `json:"content_rating,omitempty" doc:"For a profile: the rating limit Live applies, PG for a kids profile without one"`
	Virtual        int                                `json:"virtual_channels" doc:"How many virtual channels there are"`
	Single         LiveAccessChannelList              `json:"single" doc:"With expand: the channels it gives the subject beside automatic ones. At most 200 are named"`
	Automatic      LiveAccessChannelList              `json:"automatic" doc:"For a profile: virtual channels it has through its rating limit"`
	Collections    []AdminTVLiveAccessDraftCollection `json:"collections" doc:"Every collection, in guide order. Empty, never null"`
	ChannelDetails []LiveAccessChannel                `json:"channel_details" doc:"The channels automatic and single name. Empty, never null"`
}
type AdminTVLiveAccessDraftOutput struct{ Body AdminTVLiveAccessDraft }

// AdminTVLiveAccessProfileChannel is a channel and whether a profile has it.
type AdminTVLiveAccessProfileChannel struct {
	LiveAccessChannel
	Access    bool               `json:"access" doc:"It can watch the channel now. Each program is still judged by its own rating"`
	Automatic bool               `json:"automatic" doc:"Through its rating limit"`
	Via       []LiveAccessTarget `json:"via" doc:"What gives it the channel. Empty, never null"`
	Reason    string             `json:"reason,omitempty" enum:"off,account,group,rating,waiting,not_added" doc:"Why it can't watch it"`
}
type AdminTVLiveAccessChannels struct {
	Channels int                               `json:"channels" doc:"How many it can watch now"`
	Items    []AdminTVLiveAccessProfileChannel `json:"items" doc:"Every channel, in lineup order. Empty, never null"`
	Page     *PageInfo                         `json:"page"`
}
type AdminTVLiveAccessChannelsOutput struct{ Body AdminTVLiveAccessChannels }

// AdminTVCollectionAllowInput allows waiting channels.
type AdminTVCollectionAllowInput struct {
	CollectionID string `path:"collection_id" minLength:"1" maxLength:"64" doc:"The collection"`
	Body         struct {
		ChannelIDs []AdminTVID `json:"channel_ids" minItems:"1" maxItems:"1000" doc:"Channels the collection has from a playlist group. One that doesn't wait is no error"`
	}
}

// AdminTVLiveAccessGroupSummary is an access group's access in short.
type AdminTVLiveAccessGroupSummary struct {
	GroupID  ID     `json:"group_id"`
	Mode     string `json:"mode" enum:"all,chosen,none"`
	Channels int    `json:"channels" doc:"How many channels it has now"`
}
type AdminTVLiveAccessGroupsOutput struct {
	Body struct {
		Items []AdminTVLiveAccessGroupSummary `json:"items" doc:"Every access group, by id. Empty, never null"`
	}
}

// AdminTVLiveAccessProfileSummary is a profile's access in short.
type AdminTVLiveAccessProfileSummary struct {
	ProfileID     ID     `json:"profile_id"`
	Limited       bool   `json:"limited" doc:"A kids profile, or one with a limit: it has access of its own. Any other has what its account has"`
	ContentRating string `json:"content_rating,omitempty" doc:"The rating limit Live applies, PG for a kids profile without one"`
	Channels      int    `json:"channels" doc:"How many channels it can watch now"`
	Automatic     int    `json:"automatic" doc:"For a limited profile: how many of them it has through its rating limit. The rest was added to it"`
	Waiting       int    `json:"waiting" doc:"For a limited profile: how many more wait until an administrator allows them"`
}
type AdminTVLiveAccessProfilesOutput struct {
	Body struct {
		Items []AdminTVLiveAccessProfileSummary `json:"items" doc:"Every profile of the account, by id. Empty, never null"`
	}
}

func (reg *Registry) adminTVLiveAccess() (AdminTVLiveAccessService, *Problem) {
	if reg.deps.AdminTVLiveAccess == nil {
		return nil, unavailable(tvDomain)
	}
	return reg.deps.AdminTVLiveAccess, nil
}

func liveAccessUpgradeOf(n *tv.UpgradeNotice) AdminTVLiveAccessUpgrade {
	named := func(in []tv.NamedID) []AdminTVLiveAccessNamed {
		out := make([]AdminTVLiveAccessNamed, len(in))
		for i, c := range in {
			out[i] = AdminTVLiveAccessNamed{ID: ID(c.ID), Name: c.Name}
		}
		return out
	}
	out := AdminTVLiveAccessUpgrade{At: NewInstant(n.At), Collections: named(n.Collections), Profiles: make([]AdminTVLiveAccessUpgradeProfile, len(n.Profiles)),
		ProfileCount: n.Total, NoLiveStreamsCount: n.NoLiveStreams}
	for i, p := range n.Profiles {
		out.Profiles[i] = AdminTVLiveAccessUpgradeProfile{UserID: IDFromInt(int64(p.Profile.UserID)), UserName: p.UserName, ProfileID: ID(p.Profile.ProfileID), ProfileName: p.ProfileName,
			Removed: named(p.Lost), RemovedCount: p.LostCount, Restorable: p.Restorable, Automatic: named(p.Automatic), AutomaticCount: p.AutomaticCount}
		if p.ChildCeiling {
			out.Profiles[i].ContentRating = liveaccess.ChildCeiling
		}
	}
	return out
}

func registerAdminTVLiveAccess(reg *Registry) {
	Register(reg, adminTVOperation(http.MethodGet, "/live-access", "getAdminTVLiveAccess",
		"Whether live access settings decide who has which TV channels on this server."),
		func(_ context.Context, _ *struct{}) (*AdminTVLiveAccessOutput, error) {
			svc := reg.deps.AdminTVLiveAccess
			return &AdminTVLiveAccessOutput{Body: AdminTVLiveAccess{Active: svc != nil && svc.AdminTVLiveAccessActive()}}, nil
		})

	Register(reg, adminTVOperation(http.MethodGet, "/live-access/upgrade", "getAdminTVLiveAccessUpgrade",
		"What the upgrade from allowances to live access settings changed for whom, until an administrator dismisses it."),
		func(ctx context.Context, _ *struct{}) (*AdminTVLiveAccessUpgradeOutput, error) {
			svc, p := reg.adminTVLiveAccess()
			if p != nil {
				return nil, p
			}
			notice, err := svc.AdminTVUpgradeNotice(ctx)
			if err != nil {
				return nil, serviceProblem(err)
			}
			out := new(AdminTVLiveAccessUpgradeOutput)
			if notice != nil {
				out.Body.Upgrade = new(liveAccessUpgradeOf(notice))
			}
			return out, nil
		})
	dismiss := adminTVOperation(http.MethodPost, "/live-access/upgrade/dismiss", "dismissAdminTVLiveAccessUpgrade",
		"Put away what the upgrade changed, for every administrator.")
	dismiss.RetrySafety = RetrySafetyNaturalIdempotent
	dismiss.DefaultStatus = http.StatusNoContent
	Register(reg, dismiss, func(ctx context.Context, _ *struct{}) (*struct{}, error) {
		svc, p := reg.adminTVLiveAccess()
		if p != nil {
			return nil, p
		}
		if err := svc.DismissAdminTVUpgradeNotice(ctx); err != nil {
			return nil, serviceProblem(err)
		}
		return nil, nil
	})

	get, put := adminTVLiveAccessOperations("/live-access/groups/{group_id}", "getAdminTVLiveAccessGroup", "replaceAdminTVLiveAccessGroup", "an access group: every account that follows it")
	group := func(id ID) (tv.AccessSubject, *Problem) {
		n, p := id.positive64("path.group_id")
		return tv.AccessSubject{Kind: tv.AccessSubjectGroup, GroupID: n}, p
	}
	Register(reg, get, func(ctx context.Context, in *AdminTVLiveAccessGroupInput) (*AdminTVLiveAccessSettingOutput, error) {
		subject, p := group(in.GroupID)
		return readLiveAccessSetting(ctx, reg, subject, p, adminTVAccessGroupNoun)
	})
	Register(reg, put, func(ctx context.Context, in *AdminTVLiveAccessGroupUpdateInput) (*AdminTVLiveAccessSettingOutput, error) {
		subject, p := group(in.GroupID)
		return replaceLiveAccessSetting(ctx, reg, subject, p, in.RawBody, in.Body, adminTVAccessPreconditions{in.IfMatch, in.IfNoneMatch}, adminTVAccessGroupNoun)
	})

	get, put = adminTVLiveAccessOperations("/live-access/users/{user_id}", "getAdminTVLiveAccessUser", "replaceAdminTVLiveAccessUser", "an account. Its own setting replaces its access group's. An administrator has every channel and no setting: 404")
	user := func(id ID) (tv.AccessSubject, *Problem) {
		n, p := adminTVAccessUserID(id, "path.user_id")
		return tv.AccessSubject{Kind: tv.AccessSubjectUser, UserID: n}, p
	}
	Register(reg, get, func(ctx context.Context, in *AdminTVLiveAccessUserInput) (*AdminTVLiveAccessSettingOutput, error) {
		subject, p := user(in.UserID)
		return readLiveAccessSetting(ctx, reg, subject, p, adminTVAccessUserNoun)
	})
	Register(reg, put, func(ctx context.Context, in *AdminTVLiveAccessUserUpdateInput) (*AdminTVLiveAccessSettingOutput, error) {
		subject, p := user(in.UserID)
		return replaceLiveAccessSetting(ctx, reg, subject, p, in.RawBody, in.Body, adminTVAccessPreconditions{in.IfMatch, in.IfNoneMatch}, adminTVAccessUserNoun)
	})

	get, put = adminTVLiveAccessOperations("/live-access/users/{user_id}/profiles/{profile_id}", "getAdminTVLiveAccessProfile", "replaceAdminTVLiveAccessProfile",
		"a kids profile, or one with a rating or required advisory age limit: the collections and channels added to it. Any other profile has what its account has and no setting: 404")
	profile := func(in AdminTVLiveAccessProfileInput) (tv.AccessSubject, *Problem) {
		n, p := adminTVAccessUserID(in.UserID, "path.user_id")
		return tv.AccessSubject{Kind: tv.AccessSubjectProfile, UserID: n, ProfileID: in.ProfileID}, p
	}
	Register(reg, get, func(ctx context.Context, in *AdminTVLiveAccessProfileInput) (*AdminTVLiveAccessSettingOutput, error) {
		subject, p := profile(*in)
		return readLiveAccessSetting(ctx, reg, subject, p, adminTVProfileNoun)
	})
	Register(reg, put, func(ctx context.Context, in *AdminTVLiveAccessProfileUpdateInput) (*AdminTVLiveAccessSettingOutput, error) {
		subject, p := profile(in.AdminTVLiveAccessProfileInput)
		return replaceLiveAccessSetting(ctx, reg, subject, p, in.RawBody, in.Body, adminTVAccessPreconditions{in.IfMatch, in.IfNoneMatch}, adminTVProfileNoun)
	})

	allow := adminTVOperation(http.MethodPost, "/collections/{collection_id}/allowed-channels", "allowAdminTVCollectionChannels",
		"Allow channels that wait in a collection for kids and limited profiles. One answer counts for every such profile that has the collection.")
	allow.RetrySafety = RetrySafetyNaturalIdempotent
	allow.ReviewsLiveAccess = true
	allow.DefaultStatus = http.StatusNoContent
	allow.Errors = append(allow.Errors, http.StatusNotFound)
	Register(reg, allow, func(ctx context.Context, in *AdminTVCollectionAllowInput) (*struct{}, error) {
		svc, p := reg.adminTVLiveAccess()
		if p != nil {
			return nil, p
		}
		ids := make([]string, len(in.Body.ChannelIDs))
		for i, id := range in.Body.ChannelIDs {
			ids[i] = string(id)
		}
		if err := svc.AllowAdminTVCollectionChannels(ctx, in.CollectionID, ids); err != nil {
			return nil, liveAccessProblem(err, "Collection")
		}
		return nil, nil
	})
	registerAdminTVLiveAccessLists(reg)
	registerAdminTVLiveAccessSubjects(reg)
}

func adminTVLiveAccessOperations(path, getID, putID, what string) (get, put Operation) {
	get = adminTVOperation(http.MethodGet, path, getID, "Read which TV channels are set for "+what+". The ETag guards a replacement; names and channel counts change without one, so a read is always answered in full.")
	get.Errors = append(get.Errors, http.StatusNotFound)
	put = adminTVGuardedOperation(http.MethodPut, path, putID, "Replace which TV channels are set for "+what+".", http.StatusNotFound)
	put.ReviewsLiveAccess = true
	return get, put
}

// liveAccessProblem is adminTVProblem with what only these operations answer.
func liveAccessProblem(err error, noun string) *Problem {
	if refused, ok := errors.AsType[*tv.AccessTargetError](err); ok {
		return NewProblem(TypeValidationFailed, validationSummary).
			WithErrors(ProblemError{Location: fmt.Sprintf("body.targets[%d]", refused.Index), Code: codeInvalid, Detail: refused.Detail})
	}
	switch {
	case errors.Is(err, tv.ErrAccessNotSettable):
		return NewProblem(TypeNotFound, noun+" has no live access of its own to set.")
	case errors.Is(err, handlers.ErrTVLiveAccessInactive):
		return CapabilityProblem(StateDisabled, tvDomain)
	}
	return adminTVProblem(err, noun, locationBody)
}

func readLiveAccessSetting(ctx context.Context, reg *Registry, subject tv.AccessSubject, p *Problem, noun string) (*AdminTVLiveAccessSettingOutput, error) {
	if p != nil {
		return nil, p
	}
	svc, p := reg.adminTVLiveAccess()
	if p != nil {
		return nil, p
	}
	setting, state, err := svc.AdminTVLiveAccessSetting(ctx, subject)
	if err != nil {
		return nil, liveAccessProblem(err, noun)
	}
	return liveAccessSettingOutput(ctx, setting, state), nil
}

func replaceLiveAccessSetting(ctx context.Context, reg *Registry, subject tv.AccessSubject, p *Problem, raw []byte, body AdminTVLiveAccessSettingBody,
	h adminTVAccessPreconditions, noun string) (*AdminTVLiveAccessSettingOutput, error) {
	if p != nil {
		return nil, p
	}
	svc, p := reg.adminTVLiveAccess()
	if p != nil {
		return nil, p
	}
	if p := rejectNonNullableNulls(raw, nil); p != nil {
		return nil, p
	}
	in := tv.AccessSettingWrite{OpenUnrated: body.OpenUnrated, Targets: make([]liveaccess.Target, len(body.Targets))}
	switch {
	case subject.Kind == tv.AccessSubjectProfile && body.Mode != string(liveaccess.ModeChosen):
		return nil, validationProblem("body.mode", codeInvalid, "a profile is always chosen")
	case subject.Kind == tv.AccessSubjectProfile:
	case body.Mode == "group":
		in.Follows = true
	default:
		in.Mode = liveaccess.Mode(body.Mode)
	}
	for i, t := range body.Targets {
		in.Targets[i] = t.target()
	}
	setting, state, err := svc.ReplaceAdminTVLiveAccessSetting(ctx, subject, in, claimsFrom(ctx).UserID, func(current tv.AccessSetting) error {
		tag := liveAccessSettingTag(ctx, current)
		if p := EvaluateGuardedPreconditions(h.IfMatch, h.IfNoneMatch, tag); p != nil {
			if p.Status == http.StatusPreconditionFailed {
				return StaleVersionProblem(tag)
			}
			return p
		}
		return nil
	})
	if err != nil {
		return nil, liveAccessProblem(err, noun)
	}
	return liveAccessSettingOutput(ctx, setting, state), nil
}

func liveAccessSettingTag(ctx context.Context, s tv.AccessSetting) EntityTag {
	return RenderETag(adminTVScope(ctx, "admin-tv-live-access"), s.Version(), 1)
}

func liveAccessSettingOutput(ctx context.Context, setting tv.AccessSetting, state *tv.AccessState) *AdminTVLiveAccessSettingOutput {
	subject := setting.Subject
	info := tv.AccessSubjectInfo{AccessSubject: subject}
	x := liveaccess.NewIndex(state.Channels, state.Collections)
	on := func(set liveaccess.Set) int { return set.Without(x.Off()).Len() }
	described := func(t liveaccess.ProfileTarget) AdminTVLiveAccessSettingTarget {
		return AdminTVLiveAccessSettingTarget{LiveAccessTarget: liveAccessTargetOf(t.Target, state.Names), UnratedBlocked: t.Strict,
			Channels: on(x.Reach(liveaccess.Setting{Mode: liveaccess.ModeChosen, Targets: []liveaccess.Target{t.Target}}))}
	}
	out := AdminTVLiveAccessSetting{Mode: string(setting.Mode), Targets: make([]AdminTVLiveAccessSettingTarget, len(setting.Targets))}
	switch subject.Kind {
	case tv.AccessSubjectGroup:
		info.Name = state.Names.Groups[subject.GroupID]
		out.Channels = on(x.Reach(state.Groups[subject.GroupID]))
	case tv.AccessSubjectUser:
		info.Name = state.Names.Accounts[subject.UserID]
		if setting.Follows {
			out.Mode = "group"
		}
		out.Channels = on(x.Reach(state.AccountSetting(subject.UserID)))
		if id := state.Accounts[subject.UserID].GroupID; id != 0 {
			group := state.Groups[id]
			out.Group = &AdminTVLiveAccessSettingGroup{GroupID: IDFromInt(id), Name: state.Names.Groups[id], Mode: string(group.Mode), Targets: make([]AdminTVLiveAccessSettingTarget, len(group.Targets))}
			for i, t := range group.Targets {
				out.Group.Targets[i] = described(liveaccess.ProfileTarget{Target: t})
			}
		}
	default:
		key := liveaccess.ProfileKey{UserID: subject.UserID, ProfileID: subject.ProfileID}
		p := state.Profiles[key]
		info.Name, info.UserName, info.Child = state.Names.Profiles[key], state.Names.Accounts[subject.UserID], p.Child
		out.Mode = string(liveaccess.ModeChosen)
		out.Channels = on(x.Profile(x.Reach(state.AccountSetting(subject.UserID)), p).Channels)
	}
	out.Subject = adminTVAccessSubjectOf(info)
	for i, t := range setting.Targets {
		out.Targets[i] = described(t)
	}
	return &AdminTVLiveAccessSettingOutput{ETag: liveAccessSettingTag(ctx, setting).String(), Body: out}
}

func liveAccessTargetOf(t liveaccess.Target, names tv.AccessNames) LiveAccessTarget {
	out := LiveAccessTarget{Kind: string(t.Kind), SourceID: AdminTVID(t.SourceID), Group: optionalString(t.Group),
		CollectionID: AdminTVID(t.CollectionID), ChannelID: AdminTVID(t.ChannelID)}
	switch {
	case t.SourceID != "":
		out.Name = names.Sources[t.SourceID]
	case t.CollectionID != "":
		out.Name = names.Collections[t.CollectionID]
	case t.ChannelID != "":
		out.Name = names.Channels[t.ChannelID].Name
	}
	return out
}

func liveAccessTargetsOf(targets []liveaccess.Target, names tv.AccessNames) []LiveAccessTarget {
	out := make([]LiveAccessTarget, len(targets))
	for i, t := range targets {
		out[i] = liveAccessTargetOf(t, names)
	}
	return out
}

func registerAdminTVLiveAccessLists(reg *Registry) {
	Register(reg, adminTVOperation(http.MethodGet, "/live-access/groups", "listAdminTVLiveAccessGroups", "How many TV channels each access group has."),
		func(ctx context.Context, _ *struct{}) (*AdminTVLiveAccessGroupsOutput, error) {
			svc, p := reg.adminTVLiveAccess()
			if p != nil {
				return nil, p
			}
			state, err := svc.AdminTVLiveAccess(ctx)
			if err != nil {
				return nil, liveAccessProblem(err, adminTVAccessGroupNoun)
			}
			out := new(AdminTVLiveAccessGroupsOutput)
			out.Body.Items = []AdminTVLiveAccessGroupSummary{}
			counts := state.GroupChannels()
			for _, id := range slices.Sorted(maps.Keys(counts)) {
				out.Body.Items = append(out.Body.Items, AdminTVLiveAccessGroupSummary{GroupID: IDFromInt(id), Mode: string(state.Groups[id].Mode), Channels: counts[id]})
			}
			return out, nil
		})
	profiles := adminTVOperation(http.MethodGet, "/live-access/users/{user_id}/profiles", "listAdminTVLiveAccessProfiles", "How many TV channels each profile of an account can watch.")
	profiles.Errors = append(profiles.Errors, http.StatusNotFound)
	Register(reg, profiles, func(ctx context.Context, in *AdminTVLiveAccessUserInput) (*AdminTVLiveAccessProfilesOutput, error) {
		userID, p := adminTVAccessUserID(in.UserID, "path.user_id")
		if p != nil {
			return nil, p
		}
		svc, p := reg.adminTVLiveAccess()
		if p != nil {
			return nil, p
		}
		state, err := svc.AdminTVLiveAccess(ctx)
		if err != nil {
			return nil, liveAccessProblem(err, adminTVAccessUserNoun)
		}
		if _, ok := state.Accounts[userID]; !ok {
			return nil, NewProblem(TypeNotFound, adminTVAccessUserNoun+" not found.")
		}
		out := new(AdminTVLiveAccessProfilesOutput)
		out.Body.Items = []AdminTVLiveAccessProfileSummary{}
		for _, s := range state.ProfileSummaries(userID) {
			out.Body.Items = append(out.Body.Items, AdminTVLiveAccessProfileSummary{ProfileID: ID(s.Profile.ProfileID), Limited: s.Limited, ContentRating: s.Ceiling,
				Channels: s.Channels, Automatic: s.Automatic, Waiting: s.Waiting})
		}
		return out, nil
	})

	draft := adminTVOperation(http.MethodPost, "/live-access/draft", "draftAdminTVLiveAccess",
		"What a setting would give, for an editor to show while it is made: how many channels, and how much of each collection. Saves nothing and answers also while live access settings are inactive.")
	draft.RetrySafety = RetrySafetyNaturalIdempotent
	draft.Errors = append(draft.Errors, http.StatusNotFound)
	Register(reg, draft, func(ctx context.Context, in *AdminTVLiveAccessDraftInput) (*AdminTVLiveAccessDraftOutput, error) {
		svc, p := reg.adminTVLiveAccess()
		if p != nil {
			return nil, p
		}
		state, err := svc.AdminTVLiveAccess(ctx)
		if err != nil {
			return nil, liveAccessProblem(err, adminTVProfileNoun)
		}
		targets := make([]liveaccess.Target, len(in.Body.Targets))
		for i, t := range in.Body.Targets {
			targets[i] = t.target()
		}
		var expand liveaccess.Target
		if in.Body.Expand != nil {
			expand = in.Body.Expand.target()
		}
		var out AdminTVLiveAccessDraft
		var made liveaccess.Draft
		if in.Body.ProfileID != nil {
			if in.Body.UserID == nil {
				return nil, validationProblem("body.user_id", codeInvalid, "a profile needs its account")
			}
			userID, p := adminTVAccessUserID(*in.Body.UserID, "body.user_id")
			if p != nil {
				return nil, p
			}
			key := liveaccess.ProfileKey{UserID: userID, ProfileID: string(*in.Body.ProfileID)}
			if !state.Profiles[key].Limited {
				return nil, liveAccessProblem(tv.ErrAccessNotSettable, adminTVProfileNoun)
			}
			made = state.DraftProfile(key, targets, expand)
			out.ContentRating = state.Profiles[key].Limits.MaxContentRating
		} else {
			made = state.DraftSetting(liveaccess.Setting{Mode: liveaccess.Mode(in.Body.Mode), Targets: targets}, expand)
		}
		out.Channels, out.Virtual = made.Channels, made.Virtual
		out.ChannelDetails = []LiveAccessChannel{}
		list := func(ids []string, most int) LiveAccessChannelList {
			l := LiveAccessChannelList{Count: len(ids), ChannelIDs: []ID{}}
			for _, id := range ids[:min(len(ids), most)] {
				c := state.Names.Channels[id]
				l.ChannelIDs = append(l.ChannelIDs, ID(id))
				out.ChannelDetails = append(out.ChannelDetails, LiveAccessChannel{ID: ID(id), Number: c.Number, Name: c.Name, SourceID: ID(c.SourceID)})
			}
			return l
		}
		out.Automatic, out.Single = list(made.Automatic, liveAccessReviewChannels), list(made.Single, tv.MaxAccessTargets)
		out.Collections = make([]AdminTVLiveAccessDraftCollection, len(made.Collections))
		for i, c := range made.Collections {
			out.Collections[i] = AdminTVLiveAccessDraftCollection{CollectionID: ID(c.CollectionID), Name: state.Names.Collections[c.CollectionID], Channels: c.Channels,
				Ready: c.Ready, Adds: c.Adds, Off: c.Off, NotInAccount: c.NotInAccount, AboveLimit: c.AboveLimit, Waiting: c.Waiting, CoveredBy: c.CoveredBy}
		}
		return &AdminTVLiveAccessDraftOutput{Body: out}, nil
	})

	cursors := NewCursors(reg.deps.CursorSecret)
	people := adminTVOperation(http.MethodGet, "/live-access/people", "listAdminTVLiveAccessPeople",
		"Who has a source's, a collection's or a channel, every profile with through what or why not.")
	people.Errors = append(people.Errors, http.StatusNotFound)
	Register(reg, people, func(ctx context.Context, in *AdminTVLiveAccessPeopleInput) (*AdminTVLiveAccessPeopleOutput, error) {
		given := slices.DeleteFunc([]string{in.SourceID, in.CollectionID, in.ChannelID}, func(s string) bool { return s == "" })
		if len(given) != 1 {
			return nil, validationProblem("query.source_id", codeInvalid, "give exactly one of source_id, collection_id and channel_id")
		}
		svc, p := reg.adminTVLiveAccess()
		if p != nil {
			return nil, p
		}
		scope := CursorScope{OperationID: "listAdminTVLiveAccessPeople", Security: adminTVScope(ctx, "live-access-people"),
			Filter: "v1;" + in.SourceID + ";" + in.CollectionID + ";" + in.ChannelID + ";" + in.Access, Sort: "user,profile", Tiebreaker: "profile"}
		var after *liveaccess.ProfileKey
		if in.Cursor != "" {
			after = new(liveaccess.ProfileKey)
			if p := cursors.Decode(scope, in.Cursor, after); p != nil {
				return nil, p
			}
		}
		state, err := svc.AdminTVLiveAccess(ctx)
		if err != nil {
			return nil, liveAccessProblem(err, adminTVAccessTargetNoun)
		}
		target, ok := liveAccessAsked(state, in)
		if !ok {
			return nil, NewProblem(TypeNotFound, "Source, collection or channel not found.")
		}
		rows, more := state.People(target, withAccess(in.Access), after, in.Limit)
		out := AdminTVLiveAccessPeople{Channels: rows.Channels, Has: rows.With, None: rows.Without, Items: make([]AdminTVLiveAccessPerson, len(rows.People)), Page: &PageInfo{}}
		for i, r := range rows.People {
			out.Items[i] = AdminTVLiveAccessPerson{UserID: IDFromInt(int64(r.Profile.UserID)), UserName: state.Names.Accounts[r.Profile.UserID],
				ProfileID: ID(r.Profile.ProfileID), ProfileName: state.Names.Profiles[r.Profile], Limited: r.Limited, Channels: r.Channels,
				Via: liveAccessTargetsOf(r.Via, state.Names), All: r.All, Automatic: r.Automatic, Waiting: r.Waiting, Reason: string(r.Reason)}
			if r.GroupID != 0 {
				out.Items[i].GroupID, out.Items[i].GroupName = new(IDFromInt(r.GroupID)), state.Names.Groups[r.GroupID]
			}
		}
		if more {
			next, err := cursors.Encode(scope, rows.People[len(rows.People)-1].Profile)
			if err != nil {
				return nil, serviceProblem(err)
			}
			out.Page = &PageInfo{NextCursor: next, HasMore: true}
		}
		return &AdminTVLiveAccessPeopleOutput{Body: out}, nil
	})

	channels := adminTVOperation(http.MethodGet, "/live-access/users/{user_id}/profiles/{profile_id}/channels", "listAdminTVLiveAccessProfileChannels",
		"Every TV channel and whether a profile, any profile, can watch it, with through what or why not.")
	channels.Errors = append(channels.Errors, http.StatusNotFound)
	Register(reg, channels, func(ctx context.Context, in *AdminTVLiveAccessChannelsInput) (*AdminTVLiveAccessChannelsOutput, error) {
		userID, p := adminTVAccessUserID(in.UserID, "path.user_id")
		if p != nil {
			return nil, p
		}
		svc, p := reg.adminTVLiveAccess()
		if p != nil {
			return nil, p
		}
		key := liveaccess.ProfileKey{UserID: userID, ProfileID: in.ProfileID}
		scope := CursorScope{OperationID: "listAdminTVLiveAccessProfileChannels", Security: adminTVScope(ctx, "live-access-channels"),
			Filter: fmt.Sprintf("v1;%d;%s;%s", userID, in.ProfileID, in.Search), Sort: "lineup", Tiebreaker: "id"}
		var after liveAccessChannelCursor
		if in.Cursor != "" {
			if p := cursors.Decode(scope, in.Cursor, &after); p != nil {
				return nil, p
			}
		}
		state, err := svc.AdminTVLiveAccess(ctx)
		if err != nil {
			return nil, liveAccessProblem(err, adminTVProfileNoun)
		}
		if _, ok := state.Profiles[key]; !ok {
			return nil, NewProblem(TypeNotFound, adminTVProfileNoun+" not found.")
		}
		var keep func(string) bool
		if search := strings.ToLower(strings.TrimSpace(in.Search)); search != "" {
			keep = func(id string) bool {
				c := state.Names.Channels[id]
				return strings.Contains(strings.ToLower(c.Name), search) || strings.Contains(strings.ToLower(c.Number), search)
			}
		}
		from := 0
		if in.Cursor != "" {
			from = state.PlaceAfter(tv.Channel{ID: after.ID, Number: after.Number, Name: after.Name})
		}
		rows, more := state.ProfileChannels(key, from, in.Limit, keep)
		out := AdminTVLiveAccessChannels{Channels: rows.Total, Items: make([]AdminTVLiveAccessProfileChannel, len(rows.Channels)), Page: &PageInfo{}}
		for i, r := range rows.Channels {
			c := state.Names.Channels[r.ID]
			out.Items[i] = AdminTVLiveAccessProfileChannel{LiveAccessChannel: LiveAccessChannel{ID: ID(r.ID), Number: c.Number, Name: c.Name, SourceID: ID(c.SourceID)},
				Access: r.Reason == "", Automatic: r.Automatic, Via: liveAccessTargetsOf(r.Via, state.Names), Reason: string(r.Reason)}
		}
		if more {
			last := state.Names.Channels[rows.Channels[len(rows.Channels)-1].ID]
			next, err := cursors.Encode(scope, liveAccessChannelCursor{ID: last.ID, Number: last.Number, Name: last.Name})
			if err != nil {
				return nil, serviceProblem(err)
			}
			out.Page = &PageInfo{NextCursor: next, HasMore: true}
		}
		return &AdminTVLiveAccessChannelsOutput{Body: out}, nil
	})
}

// liveAccessChannelCursor is the last channel of a page by what orders the
// lineup, so the next page is found also when that channel is gone.
type liveAccessChannelCursor struct{ ID, Number, Name string }

// liveAccessAsked is the target a people list is of, if it exists.
func liveAccessAsked(state *tv.AccessState, in *AdminTVLiveAccessPeopleInput) (liveaccess.Target, bool) {
	switch {
	case in.SourceID == tv.ScheduledSourceID:
		return liveaccess.Target{Kind: liveaccess.TargetVirtual}, true
	case in.SourceID != "":
		_, ok := state.Names.Sources[in.SourceID]
		return liveaccess.Target{Kind: liveaccess.TargetSource, SourceID: in.SourceID}, ok
	case in.CollectionID != "":
		_, ok := state.Names.Collections[in.CollectionID]
		return liveaccess.Target{Kind: liveaccess.TargetCollection, CollectionID: in.CollectionID}, ok
	}
	_, ok := state.Names.Channels[in.ChannelID]
	return liveaccess.Target{Kind: liveaccess.TargetChannel, ChannelID: in.ChannelID}, ok
}
