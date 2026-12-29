package sourcestore

import (
	"context"
	"fmt"
	"strconv"

	"github.com/jackc/pgx/v5"

	"github.com/Silo-Server/silo-server/internal/livetv"
	"github.com/Silo-Server/silo-server/internal/tv"
)

// A source in list order (livetv.NumberModeListOrder) numbers its channels
// itself. The numbers it gave are the whole numbers of its channels whose
// number an administrator did not set (number_overridden); the whole
// numbers set by hand are passed over. The numbers are worked out here, from
// the source's channels read under its lock: a refresh holds the source
// exclusively and gives them as it plans its writes, so a new channel is
// inserted with its number; a renumber reads and locks every channel of
// the source in id order, as every writer of several channels takes them,
// and writes in one set-based UPDATE. An administrator's edit of a number
// takes the source shared first (tv.Repository.HoldSourcesOfNumberEdits), so
// no number set by hand appears while numbers are given. Numbering inside
// one statement pairs two derived row sets by position, which the planner,
// with no statistics for either, can make a nested loop over both: minutes
// at 20,000 channels.

// wholeNumber reads a number that is a whole number: digits alone, as many
// as a channel number may hold (tv.MaxChannelNumberLen), so every whole
// number a channel can have is read and none is passed over.
func wholeNumber(number string) (int64, bool) {
	if number == "" || len(number) > tv.MaxChannelNumberLen {
		return 0, false
	}
	for _, r := range number {
		if r < '0' || r > '9' {
			return 0, false
		}
	}
	n, err := strconv.ParseInt(number, 10, 64)
	return n, err == nil
}

// listNumbers hands out the numbers a source in list order gives, from next
// on, passing over taken (the whole numbers set by hand), up to
// livetv.MaxListNumber.
type listNumbers struct {
	next  int64
	taken map[int64]bool
}

// take is the next number free, or "" past livetv.MaxListNumber: the
// channel stays without one.
func (l *listNumbers) take() string {
	for l.taken[l.next] {
		l.next++
	}
	if l.next > livetv.MaxListNumber {
		return ""
	}
	l.next++
	return strconv.FormatInt(l.next-1, 10)
}

// numberedChannel is what numbering reads of one channel.
type numberedChannel struct {
	number     string
	overridden bool
}

// numbersOf is where a source in list order goes on from: the whole numbers
// set by hand, and the number after the highest it gave (start at the
// least).
func numbersOf(channels []numberedChannel, start int) *listNumbers {
	l := &listNumbers{next: int64(start), taken: map[int64]bool{}}
	for _, c := range channels {
		n, whole := wholeNumber(c.number)
		switch {
		case !whole:
		case c.overridden:
			l.taken[n] = true
		default:
			l.next = max(l.next, n+1)
		}
	}
	return l
}

// renumberInListOrder numbers every channel of the source an administrator
// did not number, in the order the channels were added (by id), from
// start, as turning the mode on or changing the start does. A start from
// which the numbers would pass livetv.MaxListNumber is refused. It answers
// the channels turned on whose number changed, at most tv.MaxCueIDs+1 of
// them: past MaxCueIDs the source is told whole.
func (s *Store) renumberInListOrder(ctx context.Context, tx pgx.Tx, sourceID string, start int) ([]string, error) {
	rows, err := tx.Query(ctx, `SELECT id, number, number_overridden FROM tv_channels WHERE source_id = $1 ORDER BY id FOR NO KEY UPDATE`,
		sourceID)
	if err != nil {
		return nil, dbError(err)
	}
	type row struct {
		ID         string
		Number     string
		Overridden bool
	}
	all, err := pgx.CollectRows(rows, pgx.RowToStructByPos[row])
	if err != nil {
		return nil, dbError(err)
	}
	l := &listNumbers{next: int64(start), taken: map[int64]bool{}}
	var ids []string
	for _, c := range all {
		if !c.Overridden {
			ids = append(ids, c.ID)
		} else if n, whole := wholeNumber(c.Number); whole {
			l.taken[n] = true
		}
	}
	numbers := make([]string, len(ids))
	for i := range ids {
		if numbers[i] = l.take(); numbers[i] == "" {
			return nil, fieldError(fieldNumberStart, fmt.Sprintf("numbers the source's %d channels past %d; choose a lower first number", len(ids), livetv.MaxListNumber))
		}
	}
	return s.writeNumbers(ctx, tx, ids, numbers)
}

// writeNumbers gives each of ids the number at its place in numbers, in one
// statement, writing only a number that changes, and answers the channels
// turned on that it wrote, at most tv.MaxCueIDs+1 of them.
func (s *Store) writeNumbers(ctx context.Context, tx pgx.Tx, ids, numbers []string) ([]string, error) {
	if len(ids) == 0 {
		return nil, nil
	}
	rows, err := tx.Query(ctx, `
		WITH written AS (
			UPDATE tv_channels c SET number = m.number, revision = c.revision + 1, updated_at = $3
			FROM unnest($1::text[], $2::text[]) AS m (id, number)
			WHERE c.id = m.id AND c.number IS DISTINCT FROM m.number
			RETURNING c.id, c.enabled)
		SELECT id FROM written WHERE enabled LIMIT $4`, ids, numbers, s.now(), tv.MaxCueIDs+1)
	if err != nil {
		return nil, dbError(err)
	}
	on, err := pgx.CollectRows(rows, pgx.RowTo[string])
	return on, dbError(err)
}
