package tv

import (
	"cmp"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"maps"
	"slices"
	"strconv"
	"strings"

	"github.com/jackc/pgx/v5"
)

// Numbering many channels at once: an administrator puts channels of any
// source at a number, or before or after another channel, and the channels
// there make room.
//
// A channel takes the whole number its number starts with, so 5.1 and 5.2 are
// at 5 and move together. Room is made upwards, one number after another, and
// ends at the first number free, so a block of numbers further on stays as it
// is. Channels moved within a run of numbers close the gap they leave
// instead, when that takes nothing but their own numbers: moving 101 behind
// 105 brings 102 to 105 down by one, and the run is as long as it was. A
// channel that is turned off keeps its number and is passed over.

const (
	// MaxNumberedChannels is how many channels one request places.
	MaxNumberedChannels = 10_000
	// MaxPlacedNumber is the largest number a channel is given.
	MaxPlacedNumber = 99_999_999
	// tvNumberingLock is the advisory lock one numbering holds while it is
	// worked out and written.
	tvNumberingLock int64 = 0x7476_6e75_6d62_6572 // "tvnumber"
)

// ErrNumbersChanged refuses a numbering whose channels are no longer
// numbered as the caller was shown.
var ErrNumbersChanged = errors.New("tv: channel numbers changed since they were shown")

// NumberPlacement is where channels go: exactly one member is set.
type NumberPlacement struct {
	// Number is the number the first takes; the rest follow it.
	Number int64
	// Before and After name the channel they go before, or after.
	Before, After string
	// Source gives each channel back the number its source gives it.
	Source bool
}

// NumberChange is one channel's number before and after.
type NumberChange struct {
	ID, Name, Before, After string
	// Moved is a channel that was asked for; any other made room.
	Moved bool
	// Followed and Follows say whether a refresh of the channel's source
	// writes its number, before and after. A scheduled channel has none.
	Followed, Follows bool
}

// NumberPlan is what a numbering changes, in the order of the new numbers.
type NumberPlan struct {
	Changes []NumberChange
	// Revision identifies the changes: a caller sends it back to have what
	// it was shown written and nothing else.
	Revision string
}

func planOf(changes []NumberChange) NumberPlan {
	h := sha256.New()
	for _, c := range changes {
		_, _ = fmt.Fprintf(h, "%q %q %q %t\n", c.ID, c.Before, c.After, c.Follows) // a hash's Write never fails
	}
	return NumberPlan{Changes: changes, Revision: hex.EncodeToString(h.Sum(nil)[:16])}
}

// numberedRow is what numbering reads of a channel.
type numberedRow struct {
	ID, Name, Number     string
	Enabled, Scheduled   bool
	SourceNumber         string
	Overridden           bool
	NumberMode           string
	whole                int64
	placed, participates bool
}

// numberModeIgnore is livetv.NumberModeIgnore, as numberModeListOrder is.
const numberModeIgnore = "ignore"

// change is c given number, or nothing when it has it already. Whether its
// source goes on writing it is UpdateChannel's rule.
func (c *numberedRow) change(number string) (NumberChange, bool) {
	follows := !c.Scheduled && number == c.SourceNumber
	if !c.Scheduled && (c.NumberMode == numberModeListOrder || c.NumberMode == numberModeIgnore) {
		// Any number is one set by hand: the source gives none of its own.
		follows = number == ""
	}
	return NumberChange{ID: c.ID, Name: c.Name, Before: c.Number, After: number, Moved: c.placed,
		Followed: !c.Scheduled && !c.Overridden, Follows: follows}, number != c.Number
}

// fromSource is c with the number its source gives it. A source that numbers
// its channels itself gives one at its next refresh, and one whose numbers
// are ignored gives none.
func (c *numberedRow) fromSource() (NumberChange, bool) {
	number := c.SourceNumber
	if c.NumberMode == numberModeListOrder || c.NumberMode == numberModeIgnore {
		number = ""
	}
	out, _ := c.change(number)
	out.Follows = true
	return out, !c.Scheduled && (number != c.Number || c.Overridden)
}

const (
	fieldChannelIDs = "channel_ids"
	fieldPlacement  = "place"
)

// planNumbers works out what placing the channels ids, in that order,
// changes.
func planNumbers(rows []numberedRow, ids []string, place NumberPlacement) (NumberPlan, error) {
	byID := make(map[string]*numberedRow, len(rows))
	for i := range rows {
		rows[i].whole, rows[i].participates = 0, false
		if whole, ok := wholeNumber(rows[i].Number); ok {
			rows[i].whole, rows[i].participates = whole, rows[i].Enabled
		}
		byID[rows[i].ID] = &rows[i]
	}
	moved := make([]*numberedRow, len(ids))
	for i, id := range ids {
		c := byID[id]
		if c == nil {
			return NumberPlan{}, fmt.Errorf("%w: channel %q", ErrNotFound, id)
		}
		if c.placed {
			return NumberPlan{}, &FieldError{Field: fieldChannelIDs, Detail: "names a channel twice"}
		}
		c.placed, moved[i] = true, c
	}
	var changes []NumberChange
	keep := func(change NumberChange, changed bool) {
		if changed {
			changes = append(changes, change)
		}
	}
	if place.Source {
		for _, c := range moved {
			keep(c.fromSource())
		}
		return planOf(changes), nil
	}
	start, shifts, err := makeRoom(rows, byID, moved, place)
	if err != nil {
		return NumberPlan{}, err
	}
	for i, c := range moved {
		keep(c.change(strconv.FormatInt(start+int64(i), 10)))
	}
	for i := range rows {
		c := &rows[i]
		to, ok := shifts[c.whole]
		if !ok || c.placed || !c.participates {
			continue
		}
		number := strings.TrimSpace(c.Number)
		number = strconv.FormatInt(to, 10) + strings.TrimLeft(number, "0123456789")
		if to > MaxPlacedNumber || len(number) > MaxChannelNumberLen {
			return NumberPlan{}, &FieldError{Field: fieldPlacement, Detail: "leaves no number for the channels that make room"}
		}
		keep(c.change(number))
	}
	slices.SortStableFunc(changes, func(a, b NumberChange) int {
		x, _ := wholeNumber(a.After)
		y, _ := wholeNumber(b.After)
		return cmp.Or(cmp.Compare(x, y), cmp.Compare(a.After, b.After), cmp.Compare(a.ID, b.ID))
	})
	return planOf(changes), nil
}

// makeRoom is the number the first of moved takes, and where the channels at
// each whole number in the way go.
func makeRoom(rows []numberedRow, byID map[string]*numberedRow, moved []*numberedRow, place NumberPlacement) (start int64, shifts map[int64]int64, err error) {
	count := int64(len(moved))
	start = place.Number
	// last is the number the run would end the moved channels at, were the
	// gap they leave closed; 0 for a placement at a number.
	var last int64
	if anchorID := cmp.Or(place.Before, place.After); anchorID != "" {
		anchor := byID[anchorID]
		switch {
		case anchor == nil:
			return 0, nil, fmt.Errorf("%w: channel %q", ErrNotFound, anchorID)
		case anchor.placed:
			return 0, nil, &FieldError{Field: fieldPlacement, Detail: "names a channel that is being moved"}
		case anchor.whole < 1:
			return 0, nil, &FieldError{Field: fieldPlacement, Detail: "names a channel that has no number"}
		}
		start, last = anchor.whole, anchor.whole-1
		if place.After != "" {
			start, last = anchor.whole+1, anchor.whole
		}
	}
	if start < 1 || start+count-1 > MaxPlacedNumber {
		return 0, nil, &FieldError{Field: fieldPlacement, Detail: fmt.Sprintf("numbers go from 1 to %d", MaxPlacedNumber)}
	}
	taken := map[int64]struct{}{}
	for i := range rows {
		if rows[i].participates && !rows[i].placed {
			taken[rows[i].whole] = struct{}{}
		}
	}
	if last > 0 {
		if closed, ok := closeGap(taken, moved, last); ok {
			return last - count + 1, closed, nil
		}
	}
	shifts = map[int64]int64{}
	free := start + count
	for _, n := range slices.Sorted(maps.Keys(taken)) {
		if n < start {
			continue
		}
		if n >= free {
			break
		}
		shifts[n] = free
		free++
	}
	return start, shifts, nil
}

// closeGap brings the channels up to last down, so that moved end there, when
// the numbers that frees are all ones moved had.
func closeGap(taken map[int64]struct{}, moved []*numberedRow, last int64) (map[int64]int64, bool) {
	left := map[int64]struct{}{}
	for _, c := range moved {
		if c.whole > 0 {
			left[c.whole] = struct{}{}
		}
	}
	shifts := map[int64]int64{}
	low := last - int64(len(moved)) + 1
	for n := last; n >= low; n-- {
		if n < 1 {
			return nil, false
		}
		if _, ok := taken[n]; ok {
			low--
			shifts[n] = low
			continue
		}
		if _, ok := left[n]; !ok {
			return nil, false
		}
	}
	return shifts, true
}

// PlanNumbers works out what placing the channels ids there changes, and
// writes nothing.
func (r *Repository) PlanNumbers(ctx context.Context, ids []string, place NumberPlacement) (NumberPlan, error) {
	set := 0
	for _, is := range []bool{place.Number != 0, place.Before != "", place.After != "", place.Source} {
		if is {
			set++
		}
	}
	switch {
	case set != 1:
		return NumberPlan{}, &FieldError{Field: fieldPlacement, Detail: "is exactly one of number, before, after and source"}
	case len(ids) == 0 || len(ids) > MaxNumberedChannels:
		return NumberPlan{}, &FieldError{Field: fieldChannelIDs, Detail: fmt.Sprintf("from 1 to %d channels", MaxNumberedChannels)}
	}
	rows, err := queryAll(ctx, r.db, func(row pgx.CollectableRow) (numberedRow, error) {
		var c numberedRow
		err := row.Scan(&c.ID, &c.Name, &c.Number, &c.Enabled, &c.Scheduled, &c.SourceNumber, &c.Overridden, &c.NumberMode)
		return c, err
	}, `SELECT c.id, c.name, c.number, c.enabled, c.source_id = $1, c.source_number, c.number_overridden, COALESCE(s.number_mode, '')
		FROM tv_channels c LEFT JOIN tv_sources s ON s.id = c.source_id ORDER BY c.id`, ScheduledSourceID)
	if err != nil {
		return NumberPlan{}, err
	}
	return planNumbers(rows, ids, place)
}

// HoldSourcesOfNumbers takes the sources of the channels changes numbers, as
// WriteNumbers does before it writes: what they give stays as it is until the
// transaction ends.
func (r *Repository) HoldSourcesOfNumbers(ctx context.Context, changes []NumberChange) error {
	ids, after := make([]string, len(changes)), make([]string, len(changes))
	for i, c := range changes {
		ids[i], after[i] = c.ID, c.After
	}
	return r.HoldSourcesOfNumberEdits(ctx, ids, after)
}

// RestorableNumbers is changes with each channel's name and whether it
// follows its source now, for numbers written as they were. A number an
// administrator could not write is taken only when it is the one the
// channel's source gives it.
func (r *Repository) RestorableNumbers(ctx context.Context, changes []NumberChange) ([]NumberChange, error) {
	type stored struct {
		ID, Name, SourceNumber string
		Follows                bool
	}
	ids := make([]string, len(changes))
	for i, c := range changes {
		ids[i] = c.ID
	}
	rows, err := queryAll(ctx, r.db, pgx.RowToStructByPos[stored], `
		SELECT id, name, source_number, source_id <> $2 AND NOT number_overridden FROM tv_channels WHERE id = ANY($1)`, ids, ScheduledSourceID)
	if err != nil {
		return nil, err
	}
	byID := make(map[string]stored, len(rows))
	for _, row := range rows {
		byID[row.ID] = row
	}
	out := slices.Clone(changes)
	for i := range out {
		row, ok := byID[out[i].ID]
		if !ok {
			return nil, ErrNumbersChanged
		}
		if err := ValidateChannelNumber(out[i].After); err != nil && out[i].After != row.SourceNumber {
			return nil, &FieldError{Field: "restore", Detail: err.Error()}
		}
		out[i].Name, out[i].Followed = row.Name, row.Follows
	}
	return out, nil
}

// HoldNumbering takes the lock one numbering holds until its transaction
// ends, so that two are worked out one after the other.
func (r *Repository) HoldNumbering(ctx context.Context) error {
	return exec(ctx, r.db, `SELECT pg_advisory_xact_lock($1)`, tvNumberingLock)
}

// WriteNumbers writes changes, all or none: ErrNumbersChanged when a channel
// is gone or no longer has the number it is changed from. The caller is in a
// transaction. The sources of the channels are taken before them
// (HoldSourcesOfNumberEdits), and the channels in id order.
func (r *Repository) WriteNumbers(ctx context.Context, changes []NumberChange) error {
	ids, before, after, set := make([]string, len(changes)), make([]string, len(changes)), make([]string, len(changes)), make([]bool, len(changes))
	for i, c := range changes {
		ids[i], before[i], after[i], set[i] = c.ID, c.Before, c.After, !c.Follows
	}
	if err := r.HoldSourcesOfNumberEdits(ctx, ids, after); err != nil {
		return err
	}
	if err := exec(ctx, r.db, `SELECT 1 FROM tv_channels WHERE id = ANY($1) ORDER BY id FOR NO KEY UPDATE`, ids); err != nil {
		return err
	}
	written, err := r.db.Exec(ctx, `
		UPDATE tv_channels c SET number = m.after, revision = c.revision + 1, updated_at = now(),
			number_overridden = c.source_id <> '`+ScheduledSourceID+`' AND m.set_by_hand
		FROM unnest($1::text[], $2::text[], $3::text[], $4::boolean[]) AS m (id, before, after, set_by_hand)
		WHERE c.id = m.id AND c.number = m.before`, ids, before, after, set)
	if err != nil {
		return storeError(err)
	}
	if int(written.RowsAffected()) != len(changes) {
		return ErrNumbersChanged
	}
	return nil
}
