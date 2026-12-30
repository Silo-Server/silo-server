package tv

import (
	"cmp"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
)

// On Now rows on Home are rows of what live TV has on
// now, kept apart from the page's sections: the administrator's, which every
// profile is shown, and the ones a profile adds. Each stands right after one
// of the profile's Home sections, or at the top, and reads its channels from
// a source.

// The sources an On Now row reads its channels from.
const (
	HomeRowFavorites  = "favorites"
	HomeRowCollection = "collection"
	HomeRowGroup      = "group"
)

// ErrLiveTVNotAllowed is a write of On Now rows by a profile that may not
// watch live TV: it has none to write.
var ErrLiveTVNotAllowed = errors.New("tv: live TV is not available to this profile")

// holdsNUL is the refusal of text Postgres cannot store.
const holdsNUL = "holds a NUL character"

// Bounds on an On Now row.
const (
	// MaxHomeRowItems is the most channels a row shows: one block of the On
	// Now read.
	MaxHomeRowItems = 50
	// DefaultHomeRowItems is a row's channel count when none is given.
	DefaultHomeRowItems = 20
	// MaxHomeRowTitle is the longest title a row takes.
	MaxHomeRowTitle = 200
	// MaxHomeRowGroup is the longest group name a row takes: a group's name
	// as a viewer is shown it (MaxGroupRunes).
	MaxHomeRowGroup = MaxGroupRunes
	// MaxHomeRowCollectionID is the longest collection id a row names, in
	// bytes, as the TV routes take one.
	MaxHomeRowCollectionID = 64
	// MaxHomeRowSection is the longest section id a row stands after.
	MaxHomeRowSection = 128
	// MaxHomeRows bounds the rows of one list: the administrator's, or one
	// profile's own.
	MaxHomeRows = 50
)

// HomeRowSource is where an On Now row's channels come from: the profile's
// favorites, one TV collection, or one group as viewers see it.
type HomeRowSource struct {
	Source       string
	CollectionID string
	Group        string
}

// Check refuses a source that is not one of the three, or that names more or
// less than its kind needs, as a *FieldError under field.
func (s HomeRowSource) Check(field string) error {
	collection, group := strings.TrimSpace(s.CollectionID) != "", strings.TrimSpace(s.Group) != ""
	switch {
	case strings.ContainsRune(s.CollectionID, 0):
		return &FieldError{Field: field + ".collection_id", Detail: holdsNUL}
	case strings.ContainsRune(s.Group, 0):
		return &FieldError{Field: field + ".group", Detail: holdsNUL}
	case len(s.CollectionID) > MaxHomeRowCollectionID:
		return &FieldError{Field: field + ".collection_id", Detail: fmt.Sprintf("is at most %d bytes", MaxHomeRowCollectionID)}
	case s.Source != HomeRowFavorites && s.Source != HomeRowCollection && s.Source != HomeRowGroup:
		return &FieldError{Field: field + ".source", Detail: "must be favorites, collection or group"}
	case collection != (s.Source == HomeRowCollection):
		return &FieldError{Field: field + ".collection_id", Detail: "is set exactly for the collection source"}
	case group != (s.Source == HomeRowGroup):
		return &FieldError{Field: field + ".group", Detail: "is set exactly for the group source"}
	case utf8.RuneCountInString(s.Group) > MaxHomeRowGroup:
		return &FieldError{Field: field + ".group", Detail: fmt.Sprintf("is at most %d characters", MaxHomeRowGroup)}
	}
	return nil
}

// Trimmed is the source as the store keeps it.
func (s HomeRowSource) Trimmed() HomeRowSource {
	return HomeRowSource{Source: s.Source, CollectionID: strings.TrimSpace(s.CollectionID), Group: strings.TrimSpace(s.Group)}
}

// HomeRow is one On Now row.
type HomeRow struct {
	ID string
	// UserID and ProfileID own a profile's row; both are empty for the
	// administrator's.
	UserID    int
	ProfileID string
	Title     string
	Source    HomeRowSource
	ItemLimit int
	// After is the section the row stands right after; nil puts it at the top.
	After *string
	// SortOrder places it among the rows after the same section.
	SortOrder int
	// Enabled says the administrator's row reaches profiles, and a profile's
	// own row that the profile has not hidden is on its Home.
	Enabled   bool
	CreatedAt time.Time
	UpdatedAt time.Time
}

// HomeRowChoice is a profile's choice about one of the administrator's rows.
type HomeRowChoice struct {
	RowID  string
	Hidden bool
	// Placed says the profile put the row after After (nil: at the top);
	// otherwise it stands where the administrator put it.
	Placed    bool
	After     *string
	SortOrder int
}

// checkHomeRow refuses a row whose fields are out of bounds, under field.
func checkHomeRow(field string, r HomeRow) error {
	if err := r.Source.Check(field); err != nil {
		return err
	}
	if utf8.RuneCountInString(r.Title) > MaxHomeRowTitle {
		return &FieldError{Field: field + ".title", Detail: fmt.Sprintf("is at most %d characters", MaxHomeRowTitle)}
	}
	if strings.ContainsRune(r.Title, 0) {
		return &FieldError{Field: field + ".title", Detail: holdsNUL}
	}
	if r.ItemLimit < 1 || r.ItemLimit > MaxHomeRowItems {
		return &FieldError{Field: field + ".item_limit", Detail: fmt.Sprintf("is from 1 to %d", MaxHomeRowItems)}
	}
	return checkAfter(field, r.After)
}

// checkDistinctIDs refuses a list that names one row's id twice: the second
// would overwrite the first.
func checkDistinctIDs(field string, rows []HomeRow) error {
	seen := map[string]bool{}
	for i, row := range rows {
		if row.ID == "" {
			continue
		}
		if seen[row.ID] {
			return &FieldError{Field: fmt.Sprintf("%s[%d].id", field, i), Detail: "names a row listed before"}
		}
		seen[row.ID] = true
	}
	return nil
}

func checkAfter(field string, after *string) error {
	if after != nil && (*after == "" || len(*after) > MaxHomeRowSection || strings.ContainsRune(*after, 0)) {
		return &FieldError{Field: field + ".after", Detail: fmt.Sprintf("names a section id of 1 to %d bytes, or is null for the top", MaxHomeRowSection)}
	}
	return nil
}

const homeRowColumns = `id, COALESCE(user_id, 0), COALESCE(profile_id, ''), title, source, collection_id, group_name,
	item_limit, after_section, sort_order, enabled, created_at, updated_at`

func scanHomeRow(row pgx.CollectableRow) (HomeRow, error) {
	var r HomeRow
	err := row.Scan(&r.ID, &r.UserID, &r.ProfileID, &r.Title, &r.Source.Source, &r.Source.CollectionID, &r.Source.Group,
		&r.ItemLimit, &r.After, &r.SortOrder, &r.Enabled, &r.CreatedAt, &r.UpdatedAt)
	return r, err
}

func scanHomeRowChoice(row pgx.CollectableRow) (HomeRowChoice, error) {
	var c HomeRowChoice
	err := row.Scan(&c.RowID, &c.Hidden, &c.Placed, &c.After, &c.SortOrder)
	return c, err
}

// AdminHomeRows lists the administrator's rows, disabled ones included, by
// sort order.
func (r *Repository) AdminHomeRows(ctx context.Context) ([]HomeRow, error) {
	return queryAll(ctx, r.db, scanHomeRow, `SELECT `+homeRowColumns+` FROM tv_home_rows
		WHERE profile_id IS NULL ORDER BY sort_order, id`)
}

// ProfileHomeRows lists a profile's own rows and its choices about the
// administrator's.
func (r *Repository) ProfileHomeRows(ctx context.Context, userID int, profileID string) ([]HomeRow, []HomeRowChoice, error) {
	own, err := queryAll(ctx, r.db, scanHomeRow, `SELECT `+homeRowColumns+` FROM tv_home_rows
		WHERE user_id = $1 AND profile_id = $2 ORDER BY sort_order, id`, userID, profileID)
	if err != nil {
		return nil, nil, err
	}
	choices, err := queryAll(ctx, r.db, scanHomeRowChoice, `SELECT row_id, hidden, placed, after_section, sort_order
		FROM tv_home_row_choices WHERE user_id = $1 AND profile_id = $2 ORDER BY row_id`, userID, profileID)
	return own, choices, err
}

// homeRowsLock serializes the writers of the On Now rows: one class, keyed
// by the account (0 for the administrator's rows).
const homeRowsLockClass int32 = 0x484f4d45 // "HOME"

// ReplaceAdminHomeRows replaces the administrator's rows with rows, in one
// transaction under the rows' lock, if they are still as read (revision, as
// HomeRowsRevision gives it): a row with a known id keeps it, one without an
// id gets one. A row it drops takes every profile's choice about it with it.
// A row out of bounds is a *FieldError naming it; a revision that moved is
// ErrStaleRevision.
func (r *Repository) ReplaceAdminHomeRows(ctx context.Context, revision string, rows []HomeRow) error {
	if len(rows) > MaxHomeRows {
		return &FieldError{Field: "items", Detail: fmt.Sprintf("holds at most %d rows", MaxHomeRows)}
	}
	if err := checkDistinctIDs("items", rows); err != nil {
		return err
	}
	for i, row := range rows {
		row.ProfileID = ""
		if err := checkHomeRow(fmt.Sprintf("items[%d]", i), row); err != nil {
			return err
		}
	}
	return r.inTx(ctx, func(tx *Repository) error {
		// Rewrite Home's section counter, its value unchanged: every change of
		// Home sections locks it, so one that began before this save fails with
		// 40001 and starts over on the rows saved here, the first ones included.
		// It comes before the rows' lock, as in those changes.
		if _, err := tx.db.Exec(ctx, `INSERT INTO page_section_scope_revisions (scope, library_id) VALUES ('home', 0)
			ON CONFLICT (scope, library_id) DO UPDATE SET revision = page_section_scope_revisions.revision`); err != nil {
			return err
		}
		if _, err := tx.db.Exec(ctx, `SELECT pg_advisory_xact_lock($1, 0)`, homeRowsLockClass); err != nil {
			return err
		}
		current, err := tx.AdminHomeRows(ctx)
		if err != nil {
			return err
		}
		if revision != HomeRowsRevision(current) {
			return ErrStaleRevision
		}
		known := map[string]bool{}
		for _, row := range current {
			known[row.ID] = true
		}
		kept := []string{} // never nil: = ANY(NULL) matches nothing
		for i, row := range rows {
			if row.ID == "" || !known[row.ID] {
				row.ID = uuid.NewString()
			}
			kept = append(kept, row.ID)
			if _, err := tx.db.Exec(ctx, `
				INSERT INTO tv_home_rows (id, title, source, collection_id, group_name, item_limit, after_section, sort_order, enabled)
				VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9)
				ON CONFLICT (id) DO UPDATE SET title = excluded.title, source = excluded.source,
					collection_id = excluded.collection_id, group_name = excluded.group_name, item_limit = excluded.item_limit,
					after_section = excluded.after_section, sort_order = excluded.sort_order, enabled = excluded.enabled,
					updated_at = now()`,
				row.ID, row.Title, row.Source.Source, strings.TrimSpace(row.Source.CollectionID), strings.TrimSpace(row.Source.Group),
				row.ItemLimit, row.After, i, row.Enabled); err != nil {
				return err
			}
		}
		_, err = tx.db.Exec(ctx, `DELETE FROM tv_home_rows WHERE profile_id IS NULL AND NOT (id = ANY($1))`, kept)
		return err
	})
}

// MoveAdminHomeRows moves the administrator's rows off Home sections that the
// caller's transaction deletes. page is the Home sections as they stood, in
// order, without the ones left that are turned off (Home shows the rows after
// those at the top), and to names, for each deleted one, the section its rows go after
// (nil for the top). Moved rows come after the rows already there, in the
// order the page showed them. Every other row, and what profiles added or
// placed themselves, stays as it is.
//
// The caller's transaction is serializable and holds Home's section counter,
// which ReplaceAdminHomeRows rewrites: a save committed after its snapshot has
// failed it with 40001 by now, for the caller to retry. It takes the lock of
// ReplaceAdminHomeRows and then the rows, for a save by an older server, which
// leaves the counter alone. A save of rows read before the move is
// ErrStaleRevision.
func MoveAdminHomeRows(ctx context.Context, tx pgx.Tx, page []string, to map[string]*string) error {
	if len(to) == 0 {
		return nil
	}
	if _, err := tx.Exec(ctx, `SELECT pg_advisory_xact_lock($1, 0)`, homeRowsLockClass); err != nil {
		return fmt.Errorf("locking On Now rows: %w", err)
	}
	// NO KEY UPDATE: a profile saving a choice about a row does not wait.
	rows, err := queryAll(ctx, tx, scanHomeRow, `SELECT `+homeRowColumns+` FROM tv_home_rows
		WHERE profile_id IS NULL ORDER BY sort_order, id FOR NO KEY UPDATE`)
	if err != nil {
		return fmt.Errorf("reading On Now rows: %w", err)
	}
	// A row after no section of the page stands at the top.
	place := func(after *string) int {
		if after == nil {
			return -1
		}
		return slices.Index(page, *after)
	}
	slices.SortStableFunc(rows, func(a, b HomeRow) int { return cmp.Compare(place(a.After), place(b.After)) })
	last := map[string]int{} // the last sort order after each section; "" is the top
	for _, row := range rows {
		after, moved := row.After, false
		if place(after) < 0 {
			after = nil
		} else if target, gone := to[*after]; gone {
			after, moved = target, true
		}
		section := ""
		if after != nil {
			section = *after
		}
		order := row.SortOrder
		if prior, some := last[section]; some && moved {
			order = max(order, prior+1)
		}
		last[section] = order
		if !moved {
			continue
		}
		if _, err := tx.Exec(ctx, `UPDATE tv_home_rows SET after_section = $2, sort_order = $3, updated_at = now() WHERE id = $1`,
			row.ID, after, order); err != nil {
			return fmt.Errorf("moving On Now row: %w", err)
		}
	}
	return nil
}

// HomeRowsRevision is the revision of a list of rows as read: it moves with
// any change to a row or to the list.
func HomeRowsRevision(rows []HomeRow) string {
	var b strings.Builder
	for _, row := range rows {
		fmt.Fprintf(&b, "%s/%d;", row.ID, row.UpdatedAt.UnixMicro())
	}
	sum := sha256.Sum256([]byte(b.String()))
	return hex.EncodeToString(sum[:12])
}

// ProfileHomeRowsRevision is the revision of a profile's own rows and its
// choices: what a write is checked against (ReplaceProfileHomeRows).
func ProfileHomeRowsRevision(own []HomeRow, choices []HomeRowChoice) string {
	var b strings.Builder
	for _, row := range own {
		fmt.Fprintf(&b, "r%s/%d;", row.ID, row.UpdatedAt.UnixMicro())
	}
	for _, c := range choices {
		after := "<top>"
		if c.After != nil {
			after = *c.After
		}
		fmt.Fprintf(&b, "c%q/%t/%t/%q/%d;", c.RowID, c.Hidden, c.Placed, after, c.SortOrder)
	}
	sum := sha256.Sum256([]byte(b.String()))
	return hex.EncodeToString(sum[:12])
}

// ReplaceProfileHomeRows replaces a profile's own rows and its choices about
// the administrator's rows, in one transaction under the account's rows lock,
// if they are still at revision (ErrStaleRevision otherwise; "" replaces
// whatever is there). An own row with an id the profile already has keeps it;
// any other gets a new one. A choice names one of the administrator's rows; a
// choice about any other row is ErrNotFound. Out of bounds is a *FieldError.
func (r *Repository) ReplaceProfileHomeRows(ctx context.Context, userID int, profileID, revision string, own []HomeRow, choices []HomeRowChoice) error {
	if len(own) > MaxHomeRows {
		return &FieldError{Field: "items", Detail: fmt.Sprintf("holds at most %d of the profile's own rows", MaxHomeRows)}
	}
	if err := checkDistinctIDs("items", own); err != nil {
		return err
	}
	for i, row := range own {
		if err := checkHomeRow(fmt.Sprintf("items[%d]", i), row); err != nil {
			return err
		}
	}
	chosen := map[string]bool{}
	for i, choice := range choices {
		field := fmt.Sprintf("choices[%d]", i)
		if chosen[choice.RowID] {
			return &FieldError{Field: field + ".row", Detail: "names a row named before"}
		}
		chosen[choice.RowID] = true
		if err := checkAfter(field, choice.After); err != nil {
			return err
		}
	}
	return r.inTx(ctx, func(tx *Repository) error {
		if _, err := tx.db.Exec(ctx, `SELECT pg_advisory_xact_lock($1, $2)`, homeRowsLockClass, int32(userID)); err != nil { //nolint:gosec // account ids are far below 2^31
			return err
		}
		ownIDs := map[string]bool{}
		mine, chosen, err := tx.ProfileHomeRows(ctx, userID, profileID)
		if err != nil {
			return err
		}
		if revision != "" && revision != ProfileHomeRowsRevision(mine, chosen) {
			return ErrStaleRevision
		}
		for _, row := range mine {
			ownIDs[row.ID] = true
		}
		if _, err := tx.db.Exec(ctx, `DELETE FROM tv_home_row_choices WHERE user_id = $1 AND profile_id = $2`, userID, profileID); err != nil {
			return err
		}
		kept := []string{} // never nil: = ANY(NULL) matches nothing
		for _, row := range own {
			if row.ID == "" || !ownIDs[row.ID] {
				row.ID = uuid.NewString()
			}
			kept = append(kept, row.ID)
			if _, err := tx.db.Exec(ctx, `
				INSERT INTO tv_home_rows (id, user_id, profile_id, title, source, collection_id, group_name, item_limit, after_section, sort_order, enabled)
				VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10, $11)
				ON CONFLICT (id) DO UPDATE SET title = excluded.title, source = excluded.source,
					collection_id = excluded.collection_id, group_name = excluded.group_name, item_limit = excluded.item_limit,
					after_section = excluded.after_section, sort_order = excluded.sort_order, enabled = excluded.enabled, updated_at = now()`,
				row.ID, userID, profileID, row.Title, row.Source.Source, strings.TrimSpace(row.Source.CollectionID),
				strings.TrimSpace(row.Source.Group), row.ItemLimit, row.After, row.SortOrder, row.Enabled); err != nil {
				return err
			}
		}
		if _, err := tx.db.Exec(ctx, `DELETE FROM tv_home_rows WHERE user_id = $1 AND profile_id = $2 AND NOT (id = ANY($3))`,
			userID, profileID, kept); err != nil {
			return err
		}
		for _, choice := range choices {
			tag, err := tx.db.Exec(ctx, `
				INSERT INTO tv_home_row_choices (user_id, profile_id, row_id, hidden, placed, after_section, sort_order)
				SELECT $1, $2, id, $4, $5, $6, $7 FROM tv_home_rows WHERE id = $3 AND profile_id IS NULL`,
				userID, profileID, choice.RowID, choice.Hidden, choice.Placed, choice.After, choice.SortOrder)
			if err != nil {
				return err
			}
			if tag.RowsAffected() == 0 {
				return ErrNotFound
			}
		}
		return nil
	})
}

// HasHomeRows says whether a profile may have On Now rows at all, before
// what it is shown is asked: the administrator has an enabled one, or the
// profile has one of its own. False means none. Each branch is a probe of the
// (user_id, profile_id) index.
func (r *Repository) HasHomeRows(ctx context.Context, userID int, profileID string) (bool, error) {
	var has bool
	err := r.db.QueryRow(ctx, hasHomeRowsQuery, userID, profileID).Scan(&has)
	return has, err
}

const hasHomeRowsQuery = `SELECT EXISTS (SELECT 1 FROM tv_home_rows
	WHERE (user_id IS NULL AND profile_id IS NULL AND enabled) OR (user_id = $1 AND profile_id = $2 AND enabled))`
