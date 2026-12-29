package apiv2

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"math"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/Silo-Server/silo-server/internal/tv"
)

// Live access: who reaches which channels while the access mode is
// restricted, and why a profile does or does not.

// AdminTVAccessService reads and writes Live allowances.
type AdminTVAccessService interface {
	AdminTVAllowances(ctx context.Context, subject tv.AccessSubject) (tv.AllowanceSet, error)
	// ReplaceAdminTVAllowances runs guard on the subject's allowances
	// under the subject's lock, and writes nothing when it refuses.
	ReplaceAdminTVAllowances(ctx context.Context, subject tv.AccessSubject, targets []tv.AccessTarget, grantedByUserID int,
		guard func([]tv.Allowance) error) (tv.AllowanceSet, error)
	AdminTVAccessReach(ctx context.Context, sourceID, collectionID string, after *tv.AccessSubjectKey, limit int) (tv.AccessReach, error)
	ExplainAdminTVAccess(ctx context.Context, userID int, profileID, channelID string) (tv.AccessExplanation, error)
}

// AdminTVAccessTarget is what an allowance reaches.
type AdminTVAccessTarget struct {
	Kind         string    `json:"kind" enum:"all,source,source_group,collection" doc:"all: every channel. source: every channel of one live source. source_group: one group of a live source, its text as the source stores it, compared byte for byte. collection: a collection's channels"`
	SourceID     AdminTVID `json:"source_id,omitempty" doc:"The live source, for source and source_group"`
	Group        *string   `json:"group,omitempty" maxLength:"1000" doc:"The group's text as the source stores it, for source_group (at most 1000 bytes)"`
	CollectionID AdminTVID `json:"collection_id,omitempty" doc:"The collection, for collection"`
}

// AdminTVAccessSubject is who holds an allowance.
type AdminTVAccessSubject struct {
	Kind      string `json:"kind" enum:"group,user,profile" doc:"An access group, an account, or one profile of an account"`
	GroupID   *ID    `json:"group_id,omitempty" doc:"The access group, for group"`
	UserID    *ID    `json:"user_id,omitempty" doc:"The account, for user and profile"`
	ProfileID *ID    `json:"profile_id,omitempty" doc:"The profile, for profile"`
	Name      string `json:"name" doc:"The group's, account's or profile's name"`
	UserName  string `json:"user_name,omitempty" doc:"A profile's account's name"`
	Child     *bool  `json:"child,omitempty" doc:"Whether a profile is a child profile, which sees only the collections allowed to it itself"`
}

// AdminTVAccessAllowance is one allowance of a subject.
type AdminTVAccessAllowance struct {
	Target          AdminTVAccessTarget `json:"target"`
	SourceName      string              `json:"source_name,omitempty" doc:"The target's source's name"`
	CollectionName  string              `json:"collection_name,omitempty" doc:"The target's collection's name"`
	Channels        int                 `json:"channels" doc:"Enabled channels the target holds now, before ratings: 0 for a group its source no longer lists"`
	GrantedByUserID *ID                 `json:"granted_by_user_id,omitempty" doc:"The account that gave it; absent once that account is gone"`
	GrantedAt       Instant             `json:"granted_at"`
}

// AdminTVAccessAllowances are one subject's allowances.
type AdminTVAccessAllowances struct {
	Subject    AdminTVAccessSubject     `json:"subject"`
	Mode       string                   `json:"mode" enum:"everyone,restricted" doc:"The access mode in force: allowances decide only while it is restricted, except that a profile's own collection allowances are its grants in both"`
	Allowances []AdminTVAccessAllowance `json:"allowances" doc:"By kind (every channel, sources, groups, collections), then source, group and collection. Empty, never null"`
}

// AdminTVAccessAllowancesBody replaces a subject's allowances.
type AdminTVAccessAllowancesBody struct {
	Allowances []AdminTVAccessTarget `json:"allowances" maxItems:"200" doc:"The whole set; each target once. Empty takes every allowance away"`
}

// adminTVAccessPreconditions are a replacement's If-Match and If-None-Match.
type adminTVAccessPreconditions struct {
	IfMatch, IfNoneMatch string
}

type AdminTVGroupAccessInput struct {
	GroupID ID `path:"group_id" pattern:"^[1-9][0-9]*$" doc:"The access group" example:"3"`
}
type AdminTVGroupAccessUpdateInput struct {
	RawBody     []byte
	GroupID     ID     `path:"group_id" pattern:"^[1-9][0-9]*$" doc:"The access group" example:"3"`
	IfMatch     string `header:"If-Match"`
	IfNoneMatch string `header:"If-None-Match"`
	Body        AdminTVAccessAllowancesBody
}
type AdminTVUserAccessInput struct {
	UserID ID `path:"user_id" pattern:"^[1-9][0-9]*$" doc:"The account" example:"7"`
}
type AdminTVUserAccessUpdateInput struct {
	RawBody     []byte
	UserID      ID     `path:"user_id" pattern:"^[1-9][0-9]*$" doc:"The account" example:"7"`
	IfMatch     string `header:"If-Match"`
	IfNoneMatch string `header:"If-None-Match"`
	Body        AdminTVAccessAllowancesBody
}
type AdminTVProfileAccessInput struct {
	UserID    ID     `path:"user_id" pattern:"^[1-9][0-9]*$" doc:"The account" example:"7"`
	ProfileID string `path:"profile_id" minLength:"1" maxLength:"128" doc:"A profile of the account" example:"p-owner"`
}
type AdminTVProfileAccessUpdateInput struct {
	RawBody     []byte
	UserID      ID     `path:"user_id" pattern:"^[1-9][0-9]*$" doc:"The account" example:"7"`
	ProfileID   string `path:"profile_id" minLength:"1" maxLength:"128" doc:"A profile of the account" example:"p-owner"`
	IfMatch     string `header:"If-Match"`
	IfNoneMatch string `header:"If-None-Match"`
	Body        AdminTVAccessAllowancesBody
}
type AdminTVAccessAllowancesOutput struct {
	Status int
	ETag   string `header:"ETag"`
	Body   AdminTVAccessAllowances
}

// AdminTVAccessReachItem is a subject whose allowances reach some of a
// target's channels.
type AdminTVAccessReachItem struct {
	Subject AdminTVAccessSubject  `json:"subject"`
	Via     []AdminTVAccessTarget `json:"via" doc:"Its allowances that name the target or reach any of its channels"`
	Whole   bool                  `json:"whole" doc:"True when the target has enabled channels and the allowances cover all of them, before profile rules"`
}

// AdminTVAccessReach lists configured allowances for a source or collection.
type AdminTVAccessReach struct {
	Mode     string                   `json:"mode" enum:"everyone,restricted" doc:"The access mode in force. In everyone, only a child profile needs its own collection grants. Ratings still apply"`
	Target   AdminTVAccessTarget      `json:"target"`
	Channels int                      `json:"channels" doc:"The target's enabled channels now"`
	Items    []AdminTVAccessReachItem `json:"items" doc:"Groups, then accounts, then profiles, each by id. A group is listed once, not under each member"`
	Page     *PageInfo                `json:"page"`
}

type AdminTVAccessReachInput struct {
	CursorListInput
	SourceID     string `query:"source_id" maxLength:"64" doc:"A live source; exactly one of source_id and collection_id"`
	CollectionID string `query:"collection_id" maxLength:"64" doc:"A collection; exactly one of source_id and collection_id"`
}
type AdminTVAccessReachOutput struct {
	Body AdminTVAccessReach
}

// AdminTVAccessRule is one rule's verdict on a channel for a profile.
type AdminTVAccessRule struct {
	Rule   string                  `json:"rule" enum:"profile,channel_state,access_mode,child,rating" doc:"In the order the rules apply"`
	Result string                  `json:"result" enum:"pass,deny,skipped" doc:"skipped follows a denial"`
	Reason string                  `json:"reason,omitempty" doc:"A code: everyone, administrator, allowance, no_allowance, live_not_allowed (the account may have neither a reserved nor a conditional live stream), not_child, granted, not_granted, unrated, within_ceiling, above_ceiling, nothing_rated (a live channel on which a profile with a rating limit may watch nothing: it has no rating, nor has any program its guide lists that the limit allows), enabled, disabled, not_listed, source_disabled, live_off"`
	Via    []AdminTVAccessGrantRef `json:"via,omitempty" doc:"The allowances that passed access_mode or child"`
}

// AdminTVAccessGrantRef is an allowance that applies to a profile.
type AdminTVAccessGrantRef struct {
	Subject AdminTVAccessSubjectRef `json:"subject"`
	Target  AdminTVAccessTarget     `json:"target"`
}

// AdminTVAccessSubjectRef names a subject by its ids alone.
type AdminTVAccessSubjectRef struct {
	Kind      string `json:"kind" enum:"group,user,profile"`
	GroupID   *ID    `json:"group_id,omitempty"`
	UserID    *ID    `json:"user_id,omitempty"`
	ProfileID *ID    `json:"profile_id,omitempty"`
}

// AdminTVAccessExplanationChannel is why a profile sees a channel or not.
type AdminTVAccessExplanationChannel struct {
	ID       ID                  `json:"id"`
	Name     string              `json:"name"`
	Number   string              `json:"number"`
	SourceID ID                  `json:"source_id"`
	Group    string              `json:"group,omitempty" doc:"The channel's group as the source stores it"`
	Visible  bool                `json:"visible" doc:"Every rule passed: the profile sees the channel. Its programs are then decided one by one, by their own ratings and advisory age, which this does not cover"`
	Rules    []AdminTVAccessRule `json:"rules"`
}

// AdminTVAccessExplanationUser is the account explained.
type AdminTVAccessExplanationUser struct {
	ID            ID     `json:"id"`
	Name          string `json:"name"`
	Administrator bool   `json:"administrator"`
	GroupID       *ID    `json:"group_id,omitempty"`
}

// AdminTVAccessExplanationProfile is the profile explained.
type AdminTVAccessExplanationProfile struct {
	ID    ID     `json:"id"`
	Name  string `json:"name"`
	Child bool   `json:"child"`
}

// AdminTVAccessExplanation is why a profile does or does not see Live.
type AdminTVAccessExplanation struct {
	Mode       string                           `json:"mode" enum:"everyone,restricted"`
	User       AdminTVAccessExplanationUser     `json:"user"`
	Profile    AdminTVAccessExplanationProfile  `json:"profile"`
	Allowances []AdminTVAccessGrantRef          `json:"allowances" doc:"Those of the profile's access group, its account and its own: the union that applies. Empty, never null"`
	Allowed    bool                             `json:"allowed" doc:"Whether the profile may use Live: the capability's allowed"`
	Channels   int                              `json:"channels" doc:"How many channels the profile sees now"`
	Channel    *AdminTVAccessExplanationChannel `json:"channel,omitempty" doc:"With channel_id"`
}

type AdminTVAccessExplainInput struct {
	UserID    ID     `query:"user_id" required:"true" pattern:"^[1-9][0-9]*$" doc:"The account"`
	ProfileID string `query:"profile_id" required:"true" minLength:"1" maxLength:"128" doc:"A profile of the account"`
	ChannelID string `query:"channel_id" maxLength:"64" doc:"A channel to explain"`
}
type AdminTVAccessExplainOutput struct {
	Body AdminTVAccessExplanation
}

const (
	opGetAdminTVAccessReach  = "getAdminTVAccessReach"
	adminTVProfileNoun       = "Profile"
	adminTVAccessGroupNoun   = "Access group"
	adminTVAccessUserNoun    = "Account"
	adminTVAccessTargetNoun  = "Source or collection"
	adminTVAccessExplainNoun = "Profile or channel"
)

func (reg *Registry) adminTVAccess() (AdminTVAccessService, *Problem) {
	if reg.deps.AdminTVAccess == nil {
		return nil, unavailable(tvDomain)
	}
	return reg.deps.AdminTVAccess, nil
}

// adminTVAccessOperations are the read and the replacement of one kind of
// subject's allowances at path; what says whose they are.
func adminTVAccessOperations(path, getID, putID, what string) (get, put Operation) {
	get = adminTVOperation(http.MethodGet, path, getID,
		"Read the Live allowances of "+what+". They decide what it reaches while the access mode is restricted. Readable while TV channels are turned off. The ETag guards a replacement of the allowances; the names, channel counts and mode change without one, so a read is always answered in full.")
	get.Errors = append(get.Errors, http.StatusNotFound)
	put = adminTVGuardedOperation(http.MethodPut, path, putID,
		"Replace the whole set of Live allowances of "+what+". An allowance kept keeps who gave it and when. A target that names no source or collection, the scheduled source, an empty or too long group, a member its kind does not take, or a target given twice is refused at its place and nothing changes. Works while TV channels are turned off.",
		http.StatusNotFound)
	return get, put
}

// Both user_profiles and tv_access_allowances store user_id as an integer.
func adminTVAccessUserID(id ID, location string) (int, *Problem) {
	n, problem := id.positive(location)
	if n > math.MaxInt32 {
		return 0, validationProblem(location, codeOutOfRange, "account identifier exceeds the supported range")
	}
	return n, problem
}

func registerAdminTVAccess(reg *Registry) {
	get, put := adminTVAccessOperations("/access/groups/{group_id}", "getAdminTVGroupAccess", "replaceAdminTVGroupAccess", "an access group: every account in it")
	Register(reg, get, func(ctx context.Context, in *AdminTVGroupAccessInput) (*AdminTVAccessAllowancesOutput, error) {
		id, p := in.GroupID.positive64("path.group_id")
		if p != nil {
			return nil, p
		}
		return readAdminTVAccess(ctx, reg, tv.AccessSubject{Kind: tv.AccessSubjectGroup, GroupID: id}, adminTVAccessGroupNoun)
	})
	Register(reg, put, func(ctx context.Context, in *AdminTVGroupAccessUpdateInput) (*AdminTVAccessAllowancesOutput, error) {
		id, p := in.GroupID.positive64("path.group_id")
		if p != nil {
			return nil, p
		}
		return replaceAdminTVAccess(ctx, reg, tv.AccessSubject{Kind: tv.AccessSubjectGroup, GroupID: id}, in.RawBody, in.Body, adminTVAccessPreconditions{in.IfMatch, in.IfNoneMatch}, adminTVAccessGroupNoun)
	})

	get, put = adminTVAccessOperations("/access/users/{user_id}", "getAdminTVUserAccess", "replaceAdminTVUserAccess", "an account: every profile of it")
	Register(reg, get, func(ctx context.Context, in *AdminTVUserAccessInput) (*AdminTVAccessAllowancesOutput, error) {
		id, p := adminTVAccessUserID(in.UserID, "path.user_id")
		if p != nil {
			return nil, p
		}
		return readAdminTVAccess(ctx, reg, tv.AccessSubject{Kind: tv.AccessSubjectUser, UserID: id}, adminTVAccessUserNoun)
	})
	Register(reg, put, func(ctx context.Context, in *AdminTVUserAccessUpdateInput) (*AdminTVAccessAllowancesOutput, error) {
		id, p := adminTVAccessUserID(in.UserID, "path.user_id")
		if p != nil {
			return nil, p
		}
		return replaceAdminTVAccess(ctx, reg, tv.AccessSubject{Kind: tv.AccessSubjectUser, UserID: id}, in.RawBody, in.Body, adminTVAccessPreconditions{in.IfMatch, in.IfNoneMatch}, adminTVAccessUserNoun)
	})

	get, put = adminTVAccessOperations("/access/users/{user_id}/profiles/{profile_id}", "getAdminTVProfileAccess", "replaceAdminTVProfileAccess",
		"one profile (its collection allowances are its grants)")
	Register(reg, get, func(ctx context.Context, in *AdminTVProfileAccessInput) (*AdminTVAccessAllowancesOutput, error) {
		id, p := adminTVAccessUserID(in.UserID, "path.user_id")
		if p != nil {
			return nil, p
		}
		subject := tv.AccessSubject{Kind: tv.AccessSubjectProfile, UserID: id, ProfileID: in.ProfileID}
		return readAdminTVAccess(ctx, reg, subject, adminTVProfileNoun)
	})
	Register(reg, put, func(ctx context.Context, in *AdminTVProfileAccessUpdateInput) (*AdminTVAccessAllowancesOutput, error) {
		id, p := adminTVAccessUserID(in.UserID, "path.user_id")
		if p != nil {
			return nil, p
		}
		subject := tv.AccessSubject{Kind: tv.AccessSubjectProfile, UserID: id, ProfileID: in.ProfileID}
		return replaceAdminTVAccess(ctx, reg, subject, in.RawBody, in.Body, adminTVAccessPreconditions{in.IfMatch, in.IfNoneMatch}, adminTVProfileNoun)
	})

	registerAdminTVAccessReach(reg)
	registerAdminTVAccessExplain(reg)
}

// readAdminTVAccess answers a subject's allowances in full every time: the
// ETag guards a write of them (adminTVAccessTag), and the names, channel
// counts and mode the document also carries change without one, so a read
// is never answered 304.
func readAdminTVAccess(ctx context.Context, reg *Registry, subject tv.AccessSubject, noun string) (*AdminTVAccessAllowancesOutput, error) {
	svc, p := reg.adminTVAccess()
	if p != nil {
		return nil, p
	}
	set, err := svc.AdminTVAllowances(ctx, subject)
	if err != nil {
		return nil, adminTVProblem(err, noun, locationBody)
	}
	return &AdminTVAccessAllowancesOutput{ETag: adminTVAccessTag(ctx, subject, set.Allowances).String(), Body: adminTVAccessAllowancesOf(set)}, nil
}

func replaceAdminTVAccess(ctx context.Context, reg *Registry, subject tv.AccessSubject, raw []byte, body AdminTVAccessAllowancesBody, h adminTVAccessPreconditions, noun string) (*AdminTVAccessAllowancesOutput, error) {
	svc, p := reg.adminTVAccess()
	if p != nil {
		return nil, p
	}
	if p := rejectNonNullableNulls(raw, nil); p != nil {
		return nil, p
	}
	targets := make([]tv.AccessTarget, len(body.Allowances))
	for i, t := range body.Allowances {
		targets[i] = tv.AccessTarget{Kind: tv.AccessTargetKind(t.Kind), SourceID: string(t.SourceID), CollectionID: string(t.CollectionID)}
		if t.Group != nil {
			if *t.Group == "" {
				return nil, validationProblem(fmt.Sprintf("body.allowances[%d]", i), codeInvalid, "omit group or supply a nonempty group name")
			}
			targets[i].Group = *t.Group
		}
	}
	// The set is judged where it is locked, so no other write can land
	// between the precondition and the replacement.
	set, err := svc.ReplaceAdminTVAllowances(ctx, subject, targets, claimsFrom(ctx).UserID, func(current []tv.Allowance) error {
		tag := adminTVAccessTag(ctx, subject, current)
		if p := EvaluateGuardedPreconditions(h.IfMatch, h.IfNoneMatch, tag); p != nil {
			if p.Status == http.StatusPreconditionFailed {
				return StaleVersionProblem(tag)
			}
			return p
		}
		return nil
	})
	if refused, ok := errors.AsType[*tv.AllowanceError](err); ok {
		return nil, NewProblem(TypeValidationFailed, validationSummary).
			WithErrors(ProblemError{Location: fmt.Sprintf("body.allowances[%d]", refused.Index), Code: codeInvalid, Detail: refused.Detail})
	}
	if err != nil {
		return nil, adminTVProblem(err, noun, locationBody)
	}
	tag := adminTVAccessTag(ctx, subject, set.Allowances)
	return &AdminTVAccessAllowancesOutput{ETag: tag.String(), Body: adminTVAccessAllowancesOf(set)}, nil
}

// adminTVAccessTag is the validator of a subject's allowances: what each
// reaches, who gave it and when. The subject's names, the mode and the
// channel counts are read with it and are not part of it: they change
// without any write of the allowances.
func adminTVAccessTag(ctx context.Context, subject tv.AccessSubject, allowances []tv.Allowance) EntityTag {
	lines := make([]string, len(allowances))
	for i, a := range allowances {
		by := ""
		if a.GrantedByUserID != nil {
			by = strconv.Itoa(*a.GrantedByUserID)
		}
		// A key is JSON: it holds no raw tab or line break.
		lines[i] = a.Target.Key() + "\t" + by + "\t" + a.GrantedAt.UTC().Format(time.RFC3339Nano)
	}
	digest := sha256.Sum256([]byte(subject.ID() + "\n" + strings.Join(lines, "\n")))
	return RenderETag(adminTVScope(ctx, "admin-tv-access"), hex.EncodeToString(digest[:]), 1)
}

func adminTVAccessTargetOf(t tv.AccessTarget) AdminTVAccessTarget {
	return AdminTVAccessTarget{Kind: string(t.Kind), SourceID: AdminTVID(t.SourceID), Group: optionalString(t.Group), CollectionID: AdminTVID(t.CollectionID)}
}

func adminTVAccessSubjectRefOf(s tv.AccessSubject) AdminTVAccessSubjectRef {
	out := AdminTVAccessSubjectRef{Kind: string(s.Kind)}
	switch s.Kind {
	case tv.AccessSubjectGroup:
		out.GroupID = new(IDFromInt(s.GroupID))
	case tv.AccessSubjectUser:
		out.UserID = new(IDFromInt(int64(s.UserID)))
	default:
		out.UserID, out.ProfileID = new(IDFromInt(int64(s.UserID))), new(ID(s.ProfileID))
	}
	return out
}

func adminTVAccessSubjectOf(s tv.AccessSubjectInfo) AdminTVAccessSubject {
	ref := adminTVAccessSubjectRefOf(s.AccessSubject)
	out := AdminTVAccessSubject{Kind: ref.Kind, GroupID: ref.GroupID, UserID: ref.UserID, ProfileID: ref.ProfileID, Name: s.Name}
	if s.Kind == tv.AccessSubjectProfile {
		out.UserName, out.Child = s.UserName, new(s.Child)
	}
	return out
}

func adminTVAccessAllowancesOf(set tv.AllowanceSet) AdminTVAccessAllowances {
	out := AdminTVAccessAllowances{Subject: adminTVAccessSubjectOf(set.Subject), Mode: string(set.Mode),
		Allowances: make([]AdminTVAccessAllowance, 0, len(set.Allowances))}
	for _, a := range set.Allowances {
		item := AdminTVAccessAllowance{Target: adminTVAccessTargetOf(a.Target), SourceName: a.SourceName, CollectionName: a.CollectionName,
			Channels: a.Channels, GrantedAt: NewInstant(a.GrantedAt)}
		if a.GrantedByUserID != nil {
			item.GrantedByUserID = new(IDFromInt(int64(*a.GrantedByUserID)))
		}
		out.Allowances = append(out.Allowances, item)
	}
	return out
}

func registerAdminTVAccessReach(reg *Registry) {
	cursors := NewCursors(reg.deps.CursorSecret)
	reach := adminTVOperation(http.MethodGet, "/access/reach", opGetAdminTVAccessReach,
		"Configured allowances for a source or collection. Lists access groups, accounts and profiles whose allowances name the target or reach its enabled channels. Child and rating rules can further limit what a profile sees. Exactly one of source_id and collection_id. An unknown source or collection answers 404. Readable while TV channels are turned off.")
	reach.Errors = append(reach.Errors, http.StatusNotFound)
	Register(reg, reach, func(ctx context.Context, in *AdminTVAccessReachInput) (*AdminTVAccessReachOutput, error) {
		svc, p := reg.adminTVAccess()
		if p != nil {
			return nil, p
		}
		if (in.SourceID == "") == (in.CollectionID == "") {
			return nil, NewProblem(TypeValidationFailed, validationSummary).
				WithErrors(ProblemError{Location: "query.source_id", Code: codeInvalid, Detail: "give exactly one of source_id and collection_id"})
		}
		scope := CursorScope{OperationID: opGetAdminTVAccessReach, Security: adminTVScope(ctx, "access-reach"),
			Filter: "v1;" + in.SourceID + ";" + in.CollectionID, Sort: "kind,id", Tiebreaker: "id"}
		var after *tv.AccessSubjectKey
		if in.Cursor != "" {
			after = new(tv.AccessSubjectKey)
			if p := cursors.Decode(scope, in.Cursor, after); p != nil {
				return nil, p
			}
		}
		reached, err := svc.AdminTVAccessReach(ctx, in.SourceID, in.CollectionID, after, in.Limit)
		if err != nil {
			return nil, adminTVProblem(err, adminTVAccessTargetNoun, locationBody)
		}
		target := AdminTVAccessTarget{Kind: string(tv.AccessTargetSource), SourceID: AdminTVID(in.SourceID)}
		if in.CollectionID != "" {
			target = AdminTVAccessTarget{Kind: string(tv.AccessTargetCollection), CollectionID: AdminTVID(in.CollectionID)}
		}
		out := AdminTVAccessReach{Mode: string(reached.Mode), Target: target, Channels: reached.Channels, Items: []AdminTVAccessReachItem{}, Page: &PageInfo{}}
		if reached.More && len(reached.Items) > 0 {
			last := reached.Items[len(reached.Items)-1].Subject.Key()
			next, err := cursors.Encode(scope, last)
			if err != nil {
				return nil, serviceProblem(err)
			}
			out.Page = &PageInfo{NextCursor: next, HasMore: true}
		}
		for _, item := range reached.Items {
			via := make([]AdminTVAccessTarget, len(item.Via))
			for i, t := range item.Via {
				via[i] = adminTVAccessTargetOf(t)
			}
			out.Items = append(out.Items, AdminTVAccessReachItem{Subject: adminTVAccessSubjectOf(item.Subject), Via: via, Whole: item.Whole})
		}
		return &AdminTVAccessReachOutput{Body: out}, nil
	})
}

func registerAdminTVAccessExplain(reg *Registry) {
	explain := adminTVOperation(http.MethodGet, "/access/explain", "explainAdminTVAccess",
		"Why a profile does or does not see Live: the access mode, the allowances that apply to it, whether it may use Live and how many channels it sees, and with channel_id each rule's verdict on that channel and through which allowance. An unknown account, profile or channel answers 404.")
	explain.Errors = append(explain.Errors, http.StatusNotFound)
	Register(reg, explain, func(ctx context.Context, in *AdminTVAccessExplainInput) (*AdminTVAccessExplainOutput, error) {
		svc, p := reg.adminTVAccess()
		if p != nil {
			return nil, p
		}
		userID, p := adminTVAccessUserID(in.UserID, "query.user_id")
		if p != nil {
			return nil, p
		}
		explained, err := svc.ExplainAdminTVAccess(ctx, userID, in.ProfileID, in.ChannelID)
		if err != nil {
			return nil, adminTVProblem(err, adminTVAccessExplainNoun, locationBody)
		}
		return &AdminTVAccessExplainOutput{Body: adminTVAccessExplanationOf(userID, in.ProfileID, explained)}, nil
	})
}

func adminTVAccessGrantRefsOf(refs []tv.AccessGrantRef) []AdminTVAccessGrantRef {
	out := make([]AdminTVAccessGrantRef, len(refs))
	for i, r := range refs {
		out[i] = AdminTVAccessGrantRef{Subject: adminTVAccessSubjectRefOf(r.Subject), Target: adminTVAccessTargetOf(r.Target)}
	}
	return out
}

func adminTVAccessExplanationOf(userID int, profileID string, e tv.AccessExplanation) AdminTVAccessExplanation {
	out := AdminTVAccessExplanation{Mode: string(e.Mode),
		User:       AdminTVAccessExplanationUser{ID: IDFromInt(int64(userID)), Name: e.UserName, Administrator: e.Administrator},
		Profile:    AdminTVAccessExplanationProfile{ID: ID(profileID), Name: e.ProfileName, Child: e.Child},
		Allowances: adminTVAccessGrantRefsOf(e.Allowances), Allowed: e.Allowed, Channels: e.Channels}
	if e.GroupID != nil {
		out.User.GroupID = new(IDFromInt(*e.GroupID))
	}
	if c := e.Channel; c != nil {
		ch := &AdminTVAccessExplanationChannel{ID: ID(c.Channel.ID), Name: c.Channel.Name, Number: c.Channel.Number,
			SourceID: ID(c.Channel.SourceID), Group: c.Channel.SourceGroup, Visible: c.Visible, Rules: make([]AdminTVAccessRule, len(c.Rules))}
		for i, r := range c.Rules {
			ch.Rules[i] = AdminTVAccessRule{Rule: r.Rule, Result: r.Result, Reason: r.Reason}
			if len(r.Via) > 0 {
				ch.Rules[i].Via = adminTVAccessGrantRefsOf(r.Via)
			}
		}
		out.Channel = ch
	}
	return out
}
