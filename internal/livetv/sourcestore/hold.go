package sourcestore

import (
	"context"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/Silo-Server/silo-server/internal/livetv"
)

// holdState is what a source's row says of the shrink gate
// (livetv.ShouldHoldLineup) when a refresh starts: its status, when its
// hold started and when it was last refreshed.
type holdState struct {
	status livetv.SourceStatus
	since  *time.Time
	last   *time.Time
	// changesHeavily is the source's word that a list shrinking is how it
	// is (livetv.Source.ChangesHeavily): only a rekeyed list is held.
	changesHeavily bool
	// listedGeneration is the config generation of the source's last
	// applied refresh (tv_sources.listed_generation), nil when not known.
	listedGeneration *int64
}

// readElsewhere reports whether c, a present channel, was read under
// another address than generation's: its stored address says so, or, with
// none stored, as after a backup restore, the source's last applied refresh
// does.
func readElsewhere(c importedChannel, gate holdState, generation int64) bool {
	if c.locatorGeneration >= 0 {
		return c.locatorGeneration != generation
	}
	return gate.listedGeneration != nil && *gate.listedGeneration != generation
}

// holdLineup holds a refresh that would mark most of the source's present
// channels absent: it records what the refresh read and answers the hold,
// and the caller applies nothing; the hold stops the source's removal
// clock. It answers nil, applying it, when the refresh is forced (an
// administrator's, for this read only), or when the source's address
// changed since its lineup was last applied (a present channel's address
// was read under an older config). judged says the gate weighed the
// refresh: neither of those. A refresh it did not judge removes nothing. A
// channel with no address stored, as after a backup restore, which brings
// back none, goes by the source's last applied refresh (readElsewhere):
// read under this address, it is judged by its key as any other, the
// restored lineup being the one the source last listed there.
func (s *Store) holdLineup(ctx context.Context, tx pgx.Tx, sourceID string, generation int64, existing map[string]importedChannel,
	lineup livetv.Lineup, gate holdState, force bool, now time.Time) (held *livetv.HeldError, judged bool, err error) {
	if force {
		return nil, false, nil
	}
	listed := make(map[string]bool, len(lineup.Channels))
	for _, ch := range lineup.Channels {
		if ch.Key != "" {
			listed[ch.Key] = true
		}
	}
	present, absent := 0, 0
	for key, c := range existing {
		if !c.present {
			continue
		}
		if readElsewhere(c, gate, generation) {
			// Read under another address: a different list is expected.
			return nil, false, nil
		}
		present++
		if !listed[key] {
			absent++
		}
	}
	if !livetv.ShouldHoldLineup(present, absent) {
		return nil, true, nil
	}
	// The listed channels that are not present: kept ones are the rest.
	added := len(listed) - (present - absent)
	code := livetv.HeldShrank
	if livetv.Rekeyed(present, absent, added) {
		code = livetv.HeldRekeyed
	}
	if gate.changesHeavily && absent < present {
		// The source changes heavily: shrinking is applied. A list of none
		// of its present channels is still held, however long: another
		// list, or another account.
		return nil, true, nil
	}
	since, report := livetv.HoldStart(gate.status, gate.since, gate.last, now)
	_, err = tx.Exec(ctx, `UPDATE tv_sources SET status = 'held', status_code = $2, last_refresh_at = $3, held_listed = $4,
			held_absent = $5, held_new = $6, held_since = $7, removal_clock_at = NULL,
			failing_since = NULL, consecutive_failures = 0,
			interrupted_refreshes = interrupted_refreshes + 1
		WHERE id = $1`, sourceID, code, now, len(listed), absent, added, since)
	if err != nil {
		return nil, true, dbError(err)
	}
	return &livetv.HeldError{Code: code, From: present, To: len(listed), Absent: absent, New: added, Since: since, Report: report}, true, nil
}
