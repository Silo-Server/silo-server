package apiv2

import (
	"math"

	"github.com/Silo-Server/silo-server/internal/tv"
)

// Live access: who reaches which channels while the access mode is
// restricted, and why a profile does or does not.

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

// adminTVAccessPreconditions are a replacement's If-Match and If-None-Match.
type adminTVAccessPreconditions struct {
	IfMatch, IfNoneMatch string
}

// AdminTVAccessSubjectRef names a subject by its ids alone.
type AdminTVAccessSubjectRef struct {
	Kind      string `json:"kind" enum:"group,user,profile"`
	GroupID   *ID    `json:"group_id,omitempty"`
	UserID    *ID    `json:"user_id,omitempty"`
	ProfileID *ID    `json:"profile_id,omitempty"`
}

const (
	adminTVProfileNoun      = "Profile"
	adminTVAccessGroupNoun  = "Access group"
	adminTVAccessUserNoun   = "Account"
	adminTVAccessTargetNoun = "Source or collection"
)

// Both user_profiles and tv_access_allowances store user_id as an integer.
func adminTVAccessUserID(id ID, location string) (int, *Problem) {
	n, problem := id.positive(location)
	if n > math.MaxInt32 {
		return 0, validationProblem(location, codeOutOfRange, "account identifier exceeds the supported range")
	}
	return n, problem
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
