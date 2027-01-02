package tv

import (
	"context"
	"strconv"

	"github.com/jackc/pgx/v5"
)

// AccessSubjectKind is what live access is set for.
type AccessSubjectKind string

const (
	AccessSubjectGroup   AccessSubjectKind = "group"
	AccessSubjectUser    AccessSubjectKind = "user"
	AccessSubjectProfile AccessSubjectKind = "profile"
)

// AccessSubject names an access group (GroupID), an account (UserID) or one
// profile of an account (UserID and ProfileID).
type AccessSubject struct {
	Kind      AccessSubjectKind
	GroupID   int64
	UserID    int
	ProfileID string
}

func (s AccessSubject) args() []any {
	switch s.Kind {
	case AccessSubjectGroup:
		return []any{s.GroupID, 0, ""}
	case AccessSubjectUser:
		return []any{int64(0), s.UserID, ""}
	}
	return []any{int64(0), s.UserID, s.ProfileID}
}

// ID is the subject as one text: group/<id>, user/<id> or
// profile/<user id>/<profile id>.
func (s AccessSubject) ID() string {
	switch s.Kind {
	case AccessSubjectGroup:
		return "group/" + strconv.FormatInt(s.GroupID, 10)
	case AccessSubjectUser:
		return "user/" + strconv.Itoa(s.UserID)
	}
	return "profile/" + strconv.Itoa(s.UserID) + "/" + s.ProfileID
}

// AccessSubjectInfo is a subject with what names it: an access group's
// name, an account's name, or a profile's name and its account's.
type AccessSubjectInfo struct {
	AccessSubject
	Name     string
	UserName string
	Child    bool
}

// AccessTargetError says what is wrong with one target of a write.
type AccessTargetError struct {
	Index  int
	Detail string
}

func (e *AccessTargetError) Error() string {
	return "tv: target " + strconv.Itoa(e.Index) + " " + e.Detail
}

func (e *AccessTargetError) Is(target error) bool { return target == ErrInvalidInput }

// lockSubject returns ErrNotFound for a missing subject. Otherwise it locks
// the subject's row so two writes of one subject's access run one after the
// other. NO KEY UPDATE leaves the row free for rows that reference it.
func (r *Repository) lockSubject(ctx context.Context, subject AccessSubject) error {
	var query string
	var args []any
	switch subject.Kind {
	case AccessSubjectGroup:
		query, args = `SELECT 1 FROM access_groups WHERE id = $1`, []any{subject.GroupID}
	case AccessSubjectUser:
		query, args = `SELECT 1 FROM users WHERE id = $1`, []any{subject.UserID}
	case AccessSubjectProfile:
		query, args = `SELECT 1 FROM user_profiles WHERE user_id = $1 AND id = $2`, []any{subject.UserID, subject.ProfileID}
	default:
		return ErrNotFound
	}
	_, err := queryOne(ctx, r.db, pgx.RowTo[int], query+` FOR NO KEY UPDATE`, args...)
	return err
}

// AccountProfiles lists an account's profiles, for the cues that tell them
// their access changed.
func (r *Repository) AccountProfiles(ctx context.Context, userID int) ([]ProfileRef, error) {
	return queryAll(ctx, r.db, pgx.RowToStructByPos[ProfileRef], `
		SELECT user_id, id FROM user_profiles WHERE user_id = $1 ORDER BY id`, userID)
}
