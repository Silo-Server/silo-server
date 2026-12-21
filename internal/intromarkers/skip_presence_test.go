package intromarkers

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
)

// presenceRows answers the presence query with the next answer and counts
// how often it was asked.
type presenceRows struct {
	answers []presenceAnswer
	asked   int
}

type presenceAnswer struct {
	intro, recap bool
	err          error
}

type presenceRow struct{ answer presenceAnswer }

func (r presenceRow) Scan(dest ...any) error {
	if r.answer.err != nil {
		return r.answer.err
	}
	*dest[0].(*bool), *dest[1].(*bool) = r.answer.intro, r.answer.recap
	return nil
}

func (q *presenceRows) QueryRow(context.Context, string, ...any) pgx.Row {
	answer := q.answers[min(q.asked, len(q.answers)-1)]
	q.asked++
	return presenceRow{answer}
}

// One answer serves every introduction for skipPresenceTTL, so a server
// without markers doesn't read media_files on every request. A failed read
// isn't kept: the next request asks again.
func TestSkipMarkerPresenceSharesOneAnswer(t *testing.T) {
	rows := &presenceRows{answers: []presenceAnswer{
		{err: errors.New("connection reset")},
		{intro: true},
		{intro: true, recap: true},
	}}
	now := time.Unix(1_800_000_000, 0)
	presence := NewSkipMarkerPresence(rows)
	presence.now = func() time.Time { return now }
	if _, _, err := presence.SkipMarkersPresent(t.Context()); err == nil {
		t.Fatal("a failed read answered without an error")
	}
	for range 3 {
		intro, recap, err := presence.SkipMarkersPresent(t.Context())
		if err != nil || !intro || recap {
			t.Fatalf("SkipMarkersPresent = %t, %t, %v; want intros and no recaps", intro, recap, err)
		}
	}
	if rows.asked != 2 {
		t.Errorf("queried %d times, want 2 (the failure, then one shared answer)", rows.asked)
	}
	now = now.Add(skipPresenceTTL)
	if intro, recap, _ := presence.SkipMarkersPresent(t.Context()); !intro || !recap || rows.asked != 3 {
		t.Errorf("after the TTL: %t, %t after %d queries; want a fresh answer with both", intro, recap, rows.asked)
	}
}

// The query finds a file's intro and recap bounds.
func TestSkipMarkerPresenceFindsMarkersPostgres(t *testing.T) {
	pool := movieTestPool(t)
	f := seedMovieFixture(t, pool)
	// The fixture's files have no intro or recap; give one both bounds of each.
	if _, err := pool.Exec(t.Context(), `UPDATE media_files SET intro_start = 10, intro_end = 70, recap_start = 0, recap_end = 9 WHERE id = $1`, f.files["newer"]); err != nil {
		t.Fatal(err)
	}
	intro, recap, err := NewSkipMarkerPresence(pool).SkipMarkersPresent(t.Context())
	if err != nil || !intro || !recap {
		t.Fatalf("SkipMarkersPresent = %t, %t, %v; want both", intro, recap, err)
	}
}
