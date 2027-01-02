package sourcestore

import (
	"context"
	"errors"
	"maps"
	"slices"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/Silo-Server/silo-server/internal/idgen"
	"github.com/Silo-Server/silo-server/internal/livetv"
	"github.com/Silo-Server/silo-server/internal/livetv/internal/channelrow"
	"github.com/Silo-Server/silo-server/internal/secret"
)

// importedChannel is what a refresh compares of a stored channel.
type importedChannel struct {
	id                                  string
	key                                 string
	name, number                        string
	present, enabled                    bool
	nameOverridden, numberOverridden    bool
	sourceName, sourceNumber, group     string
	keyMethod, guideID                  string
	videoCodec, audioCodec, unsupported string
	// unsupportedAt is when a mark was made at open; nil for none and for
	// the source's own verdict. locator and logo are the stored addresses'
	// ciphertexts, read to tell whether an entry changed.
	unsupportedAt *time.Time
	locator, logo string
	// locatorGeneration is the config generation the address was stored
	// under; a mark made at open belongs to it.
	locatorGeneration int64
}

// lineupChunk is how many rows one statement of a refresh writes. A
// refresh of tens of thousands of channels is a few dozen statements, each
// of a size PostgreSQL plans and runs at once.
const lineupChunk = 2000

// removeChunk is how many channels one transaction of a removal deletes
// (removeUnlisted): each takes its programs, places in collections and
// favorites with it.
const removeChunk = 500

// ApplyLineup makes a source's channels what lineup lists, in one
// transaction under a lock on the source row: a new key is a new channel,
// turned off until an administrator turns it on, or on where the source's new
// channels setting says so (livetv.NewChannels); a
// known key keeps its id, its switch and its state, and is updated in
// place; a channel no longer listed is marked absent, and keeps its switch
// for when it comes back. A refresh writes a channel's name and
// number only where an administrator has set none. Each listed channel's
// stream and logo addresses are stored encrypted under the source's config
// generation, and written again only when one of them or the generation
// changed.
//
// The override flags are the channel edit's to write (tv.Repository
// UpdateChannel); a refresh reads them as stored and never writes them. A
// refresh reads its channels, then locks, in id order, the rows it will
// write (a changed, returning or absent channel, or one whose address
// moved) and reads those again before it decides their writes, so an
// administrator's edit in progress is waited for and never written over. A
// row it does not write it does not lock: a source of tens of thousands of
// channels, few of them changed, holds few rows. The locks are FOR NO KEY
// UPDATE for normal refreshes, so adding a favorite or collection place
// does not have to wait. A refresh that corrects legacy locator keys
// takes FOR UPDATE in the same order before changing any key.
//
// The rows are written a chunk at a time (lineupChunk), from arrays, so a
// refresh costs a few statements per thousand channels. An unchanged channel
// is not written: any write to tv_channels has every viewer's lineup read
// again. It was last seen when its source's last refresh was applied, which
// is written to it when it goes absent (channelrow.Columns).
func (s *Store) ApplyLineup(ctx context.Context, sourceID string, generation int64, lineup livetv.Lineup) (livetv.RefreshResult, error) {
	result, _, err := s.ApplyLineupReturning(ctx, sourceID, generation, lineup, false)
	return result, err
}

// Applied is what ApplyLineupReturning says beyond the refresh's result.
type Applied struct {
	// Returned counts the channels the refresh brought back from absent:
	// with the added ones, what a guide may now have programs for.
	Returned int
	// SourceOff says the source is turned off: in no lineup, so the refresh
	// told no one and asks the guide for nothing.
	SourceOff bool
}

// ApplyLineupReturning is ApplyLineup, answering also what Applied says. A
// forced refresh (an administrator's, for this read only) is applied past
// the shrink gate.
func (s *Store) ApplyLineupReturning(ctx context.Context, sourceID string, generation int64, lineup livetv.Lineup,
	force bool) (livetv.RefreshResult, Applied, error) {
	result := livetv.RefreshResult{Rejected: lineup.Rejected}
	returned := 0
	var changed []string
	sourceOff := false
	// held is the refresh the gate held: its state is committed, nothing
	// else.
	var held *livetv.HeldError
	// counted is set when the refresh moved its source's removal clock on
	// from a successful refresh before it: only then does it remove.
	var counted *removalMark
	err := s.inTx(ctx, func(tx pgx.Tx) (func(), error) {
		locked, err := lockForLineup(ctx, tx, sourceID, generation)
		if err != nil {
			return nil, err
		}
		mode, start, gate := locked.mode, locked.start, locked.gate
		sourceOff = !locked.enabled
		existing, err := loadImported(ctx, tx, `c.source_id = $1`, sourceID)
		if err != nil {
			return nil, err
		}
		// The shrink gate and the writes must agree on which channels
		// returned. No keys are written until the gate accepts the list.
		if err := s.resolveLegacyKeys(existing, &lineup); err != nil {
			return nil, err
		}
		now := s.now()
		var judged bool
		if held, judged, err = s.holdLineup(ctx, tx, sourceID, generation, existing, lineup, gate, force, now); held != nil || err != nil {
			return nil, err
		}
		running := locked.enabled && locked.clockRunning && judged
		clock, err := moveRemovalClock(ctx, tx, sourceID, running)
		if err != nil {
			return nil, err
		}
		if running {
			counted = &removalMark{generation: generation, days: locked.removeAfterDays, clock: clock.clock, at: *clock.at,
				refreshes: clock.refreshes}
		}
		if err := s.lockWritten(ctx, tx, existing, lineup, mode, generation, now); err != nil {
			return nil, err
		}
		w := lineupWrites{sourceID: sourceID, generation: generation, now: now, absentClock: clock.clock,
			absentFrom: clock.absentFrom(running)}
		numbers := listNumbersOf(mode, existing, start)
		listed := make(map[string]bool, len(lineup.Channels))
		for _, ch := range lineup.Channels {
			if ch.Key == "" || listed[ch.Key] {
				continue
			}
			listed[ch.Key] = true
			old := existing[ch.Key]
			if old.id != "" && !old.present {
				returned++
			}
			listNumber := ""
			if numbers != nil && (old.id == "" || (!old.numberOverridden && old.number == "")) {
				listNumber = numbers.take()
			}
			on := old.id == "" && locked.turnsOn(ch.Group)
			id, write, err := s.planChannel(&w, mode, generation, old, ch, listNumber, on)
			if err != nil {
				return nil, err
			}
			switch write {
			case channelAdded:
				// A new channel turned off is one no viewer sees change.
				result.Added++
				if on {
					changed = append(changed, id)
				}
			case channelUpdated:
				result.Updated++
				if old.enabled {
					changed = append(changed, id)
				}
			default:
				result.Unchanged++
			}
			if write == channelAdded || s.locatorChanged(old, ch, generation) {
				if err := w.locator(s, id, ch); err != nil {
					return nil, err
				}
			}
			if w.full() {
				if err := w.flush(ctx, tx); err != nil {
					return nil, err
				}
			}
		}
		absent, turnedOff := w.markAbsent(existing, listed)
		result.Absent, changed = absent, append(changed, turnedOff...)
		if err := w.flush(ctx, tx); err != nil {
			return nil, err
		}
		return nil, recordApplied(ctx, tx, sourceID, generation, lineup, now)
	})
	if err == nil && held != nil {
		err = held
	}
	if err != nil {
		return livetv.RefreshResult{}, Applied{}, err
	}
	if sourceOff {
		// In no lineup: nothing to tell, fill or ask the guide for, until
		// the source is turned on, which tells its channels whole. Its
		// removal clock is stopped: it removes nothing.
		return result, Applied{Returned: returned, SourceOff: true}, nil
	}
	// Only a channel that is turned on is in anyone's lineup, so only such
	// a channel's change is told. The caller asks the guide for those added
	// or brought back, once.
	// Viewers hear of the refresh before its removal runs.
	s.told(ctx, sourceID, changed)
	if counted != nil {
		result.Removed = s.removeUnlistedAfter(ctx, sourceID, *counted)
	}
	return result, Applied{Returned: returned}, nil
}

// listNumbersOf is the numbers a refresh gives in list order: a listed
// channel with no number takes the next one free after the highest the
// source gave, as the refresh reads it. Nil in another number mode. It is
// read under the source's lock, which an edit of a number waits for, so
// none is set by hand meanwhile.
func listNumbersOf(mode livetv.NumberMode, existing map[string]importedChannel, start int) *listNumbers {
	if mode != livetv.NumberModeListOrder {
		return nil
	}
	read := make([]numberedChannel, 0, len(existing))
	for _, c := range existing {
		read = append(read, numberedChannel{number: c.number, overridden: c.numberOverridden})
	}
	return numbersOf(read, start)
}

// markAbsent marks absent the present channels the refresh does not list,
// and answers how many, and the ones among them that were on: the ones a
// viewer sees go.
func (w *lineupWrites) markAbsent(existing map[string]importedChannel, listed map[string]bool) (int, []string) {
	absent := 0
	var on []string
	for key, c := range existing {
		if !listed[key] && c.present {
			w.absent = append(w.absent, c.id)
			absent++
			if c.enabled {
				on = append(on, c.id)
			}
		}
	}
	return absent, on
}

// lineupSource is what a refresh reads of its source under the lock: its
// numbering, its new channels setting, what the shrink gate needs, and its
// removal window and whether its removal clock runs.
type lineupSource struct {
	enabled     bool
	mode        livetv.NumberMode
	start       int
	newChannels livetv.NewChannels
	followed    []string
	gate        holdState
	// removeAfterDays is livetv.Source.RemoveUnlistedAfterDays.
	removeAfterDays int
	// clockRunning says the last refresh succeeded while the source was
	// on: the clock runs from it (removal_clock_at is set).
	clockRunning bool
}

// turnsOn reports whether a new channel of group is added turned on.
func (l lineupSource) turnsOn(group string) bool {
	switch l.newChannels {
	case livetv.NewChannelsOn:
		return true
	case livetv.NewChannelsGroups:
		_, found := slices.BinarySearch(l.followed, group)
		return found
	}
	return false
}

// lockForLineup locks a source for a refresh of generation, and reads what
// lineupSource says. A source that is gone, or scheduled, is
// livetv.ErrNotFound; one whose config is no longer generation,
// livetv.ErrStale.
func lockForLineup(ctx context.Context, tx pgx.Tx, sourceID string, generation int64) (lineupSource, error) {
	var l lineupSource
	var current int64
	err := tx.QueryRow(ctx, `SELECT enabled, number_mode, number_start, new_channels, followed_groups, config_generation, status, held_since,
			last_refresh_at, changes_heavily, listed_generation, remove_unlisted_after_days, removal_clock_at IS NOT NULL
		FROM tv_sources WHERE id = $1 AND kind <> 'scheduled' FOR NO KEY UPDATE`,
		sourceID).Scan(&l.enabled, &l.mode, &l.start, &l.newChannels, &l.followed, &current, &l.gate.status, &l.gate.since, &l.gate.last,
		&l.gate.changesHeavily, &l.gate.listedGeneration, &l.removeAfterDays, &l.clockRunning)
	switch {
	case errors.Is(err, pgx.ErrNoRows):
		return lineupSource{}, livetv.ErrNotFound
	case err != nil:
		return lineupSource{}, dbError(err)
	case current != generation:
		return lineupSource{}, livetv.ErrStale
	}
	// Stored in byte order (followedGroups); sorted again so a row written
	// otherwise still searches right.
	slices.Sort(l.followed)
	return l, nil
}

// recordApplied records an applied refresh of generation on its source:
// status ok, its hold cleared, the generation its channels were read under,
// and a tuner's capacity and device id as the lineup read them. A device id
// another source has is livetv.ErrDeviceInUse.
func recordApplied(ctx context.Context, tx pgx.Tx, sourceID string, generation int64, lineup livetv.Lineup, now time.Time) error {
	capacity := min(max(lineup.Capacity, 0), maxStoredStreamLimit)
	_, err := tx.Exec(ctx, `UPDATE tv_sources SET status = 'ok', status_code = '', last_refresh_at = $2,
			last_success_at = $2, failing_since = NULL, consecutive_failures = 0,
			held_listed = 0, held_absent = 0, held_new = 0, held_since = NULL, listed_generation = $5,
			stream_limit = CASE WHEN kind = 'tuner' AND $3 > 0 THEN $3 ELSE stream_limit END,
			device_id = CASE WHEN kind = 'tuner' AND $4 <> '' THEN $4 ELSE device_id END
		WHERE id = $1`, sourceID, now, capacity, lineup.DeviceID, generation)
	if err != nil {
		if isUniqueViolation(err, tvSourcesDeviceIndex) {
			return livetv.ErrDeviceInUse
		}
		return dbError(err)
	}
	return nil
}

// loadImported reads the channels where says, with their stored addresses,
// by key. where is a condition on c (tv_channels) with $1; lock is appended
// to the query.
func loadImported(ctx context.Context, tx pgx.Tx, where string, arg any, lock ...string) (map[string]importedChannel, error) {
	rows, err := tx.Query(ctx, `
		SELECT c.id, c.source_channel_id, c.name, c.number, c.present, c.enabled, c.name_overridden, c.number_overridden, c.source_name,
			c.source_number, c.source_group, c.key_method, c.guide_id, c.video_codec, c.audio_codec, c.unsupported_reason,
			c.unsupported_at, COALESCE(l.locator_ciphertext, ''), COALESCE(l.logo_ciphertext, ''), COALESCE(l.config_generation, -1)
		FROM tv_channels c LEFT JOIN tv_channel_locators l ON l.channel_id = c.id
		WHERE `+where+` ORDER BY c.id `+strings.Join(lock, " "), arg)
	if err != nil {
		return nil, dbError(err)
	}
	list, err := pgx.CollectRows(rows, func(row pgx.CollectableRow) (importedChannel, error) {
		var c importedChannel
		err := row.Scan(&c.id, &c.key, &c.name, &c.number, &c.present, &c.enabled, &c.nameOverridden, &c.numberOverridden,
			&c.sourceName, &c.sourceNumber, &c.group, &c.keyMethod, &c.guideID, &c.videoCodec, &c.audioCodec, &c.unsupported, &c.unsupportedAt,
			&c.locator, &c.logo, &c.locatorGeneration)
		return c, err
	})
	if err != nil {
		return nil, dbError(err)
	}
	out := make(map[string]importedChannel, len(list))
	for _, c := range list {
		out[c.key] = c
	}
	return out, nil
}

type keyResolution int

const (
	// keyStay means a stored row's encrypted locator confirms it still belongs
	// at its stored key.
	keyStay keyResolution = iota
	// keyMoveCurrent means a stored row at its own current base key confirmed
	// via its stored locator that it belongs at its host-qualified key.
	keyMoveCurrent
	// keyMoveLegacy means a stored row at an older query-only key confirmed
	// via its stored locator that it belongs at its base or host-qualified key.
	keyMoveLegacy
	// keyUnverified means a stored row has no readable locator proving its key.
	keyUnverified
)

func hasLocatorRow(existing map[string]importedChannel, key string) bool {
	c, ok := existing[key]
	return ok && c.keyMethod == string(livetv.KeyLocator)
}

// resolveLegacyKeys reconciles stored locator keys before the shrink gate and
// writes run:
//
//  1. Persisted host-qualified keys encode their unqualified base key (and any
//     superseded legacy query-only key), so collision history survives even a
//     full backup restore without stored locators. A channel matching an
//     existing host-qualified key, or whose base key has persisted collision
//     history in this source, uses its host-qualified key so removing and
//     returning peers or introducing a new single host never reassigns rows.
//  2. Confirmed current base rows move onto their host-qualified keys before
//     any stale legacy query-only row is reconciled, so document order never
//     awards a stale legacy duplicate over a confirmed current base row.
//  3. Stored base rows claimed directly by a single-host entry are checked
//     against existing host-qualified rows so a duplicate base row inserted by
//     an older server beside an existing host-qualified row is retired instead
//     of being inherited by another host.
//  4. When a key is superseded by a channel in this lineup or by persisted
//     collision/folder history and the stored row cannot be proven onto an
//     unoccupied destination — because its locator is missing after a restore,
//     unreadable, or its destination is already occupied — that row's key is
//     retired to an unmatchable key so neither this nor a later refresh can
//     reuse its ID, enabled state, or overrides. If another station in the same
//     lineup claims an occupied legacy query-only key as its own key, the
//     refresh fails with ErrUnsupportedSource instead of reassigning the row.
//
// Never guess from a name, a guide ID or the first station listed. A missing
// address (restore) proves nothing and an existing key wins. Keep c.key as
// read until lockWritten has reread the row under its lock.
func (s *Store) resolveLegacyKeys(existing map[string]importedChannel, lineup *livetv.Lineup) error {
	// Step 0: Recover persisted collision history from existing host-qualified
	// locator keys without requiring stored locators.
	persistedBaseCollision := map[string]bool{}
	persistedLegacySuperseded := map[string]bool{}
	for key, c := range existing {
		if c.keyMethod != string(livetv.KeyLocator) {
			continue
		}
		if baseKey, legacyKey, ok := livetv.ParseHostLocatorKey(key); ok {
			persistedBaseCollision[baseKey] = true
			if legacyKey != "" {
				persistedLegacySuperseded[legacyKey] = true
			}
		}
	}

	cloned := false
	for i := range lineup.Channels {
		ch := lineup.Channels[i]
		if ch.KeyMethod != livetv.KeyLocator || ch.HostKey == "" || ch.Key == ch.HostKey {
			continue
		}
		if hasLocatorRow(existing, ch.HostKey) || persistedBaseCollision[ch.Key] {
			if !cloned {
				lineup.Channels = slices.Clone(lineup.Channels)
				cloned = true
			}
			lineup.Channels[i].BaseKey = ch.Key
			lineup.Channels[i].Key = ch.HostKey
		}
	}

	disambiguated := map[string]bool{}
	claimedAsCurrent := map[string]bool{}
	superseded := map[string]bool{}
	seenCheck := map[string]bool{}
	var checkKeys []string
	currentLocator := map[string]livetv.Secret{}
	addCheck := func(k string) {
		if k != "" && !seenCheck[k] {
			seenCheck[k] = true
			checkKeys = append(checkKeys, k)
		}
	}
	for _, ch := range lineup.Channels {
		if ch.Key != "" {
			claimedAsCurrent[ch.Key] = true
		}
		if ch.BaseKey != "" {
			disambiguated[ch.BaseKey] = true
			superseded[ch.BaseKey] = true
			addCheck(ch.BaseKey)
		}
		if ch.LegacyKey != "" {
			if ch.LegacyKey != ch.Key || persistedLegacySuperseded[ch.LegacyKey] {
				superseded[ch.LegacyKey] = true
			}
			addCheck(ch.LegacyKey)
		}
		if ch.KeyMethod == livetv.KeyLocator && ch.Key != "" && ch.BaseKey == "" {
			// Check persisted legacy supersession against ch.Key too (for
			// example, a percent-encoded filename whose stream ID equals a
			// superseded query-only legacy key while LegacyKey is empty).
			if persistedLegacySuperseded[ch.Key] {
				superseded[ch.Key] = true
				addCheck(ch.Key)
			} else if ch.HostKey != "" && hasLocatorRow(existing, ch.Key) {
				// Inspect an existing base-key row when a single-host entry
				// claims it, so a duplicate base row inserted by an older
				// server beside an existing host-qualified row cannot be
				// inherited by another host.
				currentLocator[ch.Key] = ch.Locator
				addCheck(ch.Key)
			}
		}
	}

	// Reconcile any stored base or legacy row coexisting with a persisted
	// host-qualified sibling while that sibling is still in tv_channels,
	// before an unrelated refresh can expire the sibling and erase the
	// collision history.
	for _, baseKey := range slices.Sorted(maps.Keys(persistedBaseCollision)) {
		if hasLocatorRow(existing, baseKey) {
			superseded[baseKey] = true
			addCheck(baseKey)
		}
	}
	for _, legacyKey := range slices.Sorted(maps.Keys(persistedLegacySuperseded)) {
		if hasLocatorRow(existing, legacyKey) {
			superseded[legacyKey] = true
			addCheck(legacyKey)
		}
	}

	type pendingResolution struct {
		oldKey string
		old    importedChannel
		dest   string
		res    keyResolution
	}
	var currentMoves, otherResolutions []pendingResolution
	for _, oldKey := range checkKeys {
		old, ok := existing[oldKey]
		if !ok || old.keyMethod != string(livetv.KeyLocator) {
			continue
		}
		// Fast path: an unchanged locator on a non-disambiguated, non-superseded
		// base key already had Step 1 verify ch.HostKey is absent from existing.
		if !superseded[oldKey] && !disambiguated[oldKey] && old.locator != "" {
			if loc, ok := currentLocator[oldKey]; ok {
				if addr, err := s.cipher.Decrypt(old.locator, locatorAAD(old.id)); err == nil && addr == loc.Reveal() {
					continue
				}
			}
		}
		dest, res := s.resolveStoredKey(old, existing, disambiguated, persistedBaseCollision)
		switch res {
		case keyStay:
		case keyMoveCurrent:
			currentMoves = append(currentMoves, pendingResolution{oldKey: oldKey, old: old, dest: dest, res: res})
		default:
			otherResolutions = append(otherResolutions, pendingResolution{oldKey: oldKey, old: old, dest: dest, res: res})
		}
	}

	retire := func(old importedChannel) {
		retired := livetv.BoundKey("retired:" + old.id)
		delete(existing, old.key)
		existing[retired] = old
	}

	// Pass A: Move confirmed current base rows onto their host-qualified keys
	// first, independent of document order, so a current base row always wins
	// over a stale legacy query-only duplicate for the same station.
	for _, p := range currentMoves {
		if _, occupied := existing[p.dest]; occupied {
			retire(p.old)
			continue
		}
		delete(existing, p.oldKey)
		existing[p.dest] = p.old
	}

	// Build the legacy-sibling index lazily at most once per refresh so
	// restoring many rows with missing locators stays O(N) instead of O(N^2).
	var storedLegacySiblings map[string]bool
	hasStoredLegacySibling := func(legacyKey string) bool {
		if storedLegacySiblings == nil {
			storedLegacySiblings = make(map[string]bool)
			for _, c := range existing {
				if c.keyMethod != string(livetv.KeyLocator) || c.locator == "" {
					continue
				}
				addr, err := s.cipher.Decrypt(c.locator, locatorAAD(c.id))
				if err != nil {
					continue
				}
				base, legacy, _ := livetv.LocatorIdentities(livetv.NewSecret(addr))
				if legacy != "" && base != "" && base != legacy {
					storedLegacySiblings[legacy] = true
				}
			}
		}
		return storedLegacySiblings[legacyKey]
	}

	// Pass B: Reconcile legacy query-only rows and unverified superseded rows.
	for _, p := range otherResolutions {
		switch p.res {
		case keyUnverified:
			if superseded[p.oldKey] || hasStoredLegacySibling(p.oldKey) {
				retire(p.old)
			}
		case keyMoveLegacy:
			if _, occupied := existing[p.dest]; occupied {
				// An older server may have inserted an old legacy key again
				// beside its replacement. If another station in this lineup
				// claims oldKey as its own key, refuse the refresh rather than
				// reassigning; otherwise retire oldKey so a later refresh
				// cannot reuse it.
				if claimedAsCurrent[p.oldKey] {
					return livetv.ErrUnsupportedSource
				}
				retire(p.old)
				continue
			}
			delete(existing, p.oldKey)
			existing[p.dest] = p.old
		}
	}
	return nil
}

func (s *Store) resolveStoredKey(old importedChannel, existing map[string]importedChannel, disambiguated, persistedBaseCollision map[string]bool) (string, keyResolution) {
	if old.locator == "" {
		return "", keyUnverified
	}
	address, err := s.cipher.Decrypt(old.locator, locatorAAD(old.id))
	if err != nil {
		return "", keyUnverified
	}
	base, legacy, host := livetv.LocatorIdentities(livetv.NewSecret(address))
	useHost := host != "" && (disambiguated[base] || persistedBaseCollision[base] || hasLocatorRow(existing, host))
	switch old.key {
	case base:
		if useHost {
			return host, keyMoveCurrent
		}
		return "", keyStay
	case legacy:
		if useHost {
			return host, keyMoveLegacy
		}
		if base != "" && base != old.key {
			return base, keyMoveLegacy
		}
		return "", keyStay
	default:
		return "", keyUnverified
	}
}

// lockWritten locks, in id order, the rows of existing that applying lineup
// would write, and reads them again into existing: what an edit committed
// since the first read is what the refresh then decides on. A row deleted
// meanwhile is gone from existing, and its key is a new channel again.
func (s *Store) lockWritten(ctx context.Context, tx pgx.Tx, existing map[string]importedChannel, lineup livetv.Lineup,
	mode livetv.NumberMode, generation int64, now time.Time) error {
	listed := make(map[string]bool, len(lineup.Channels))
	// keys are the keys of the rows to lock, by id.
	keys := map[string]string{}
	for _, ch := range lineup.Channels {
		if ch.Key == "" || listed[ch.Key] {
			continue
		}
		listed[ch.Key] = true
		old := existing[ch.Key]
		if old.id == "" {
			continue
		}
		// A channel a source in list order has yet to number is written too.
		unnumbered := mode == livetv.NumberModeListOrder && !old.numberOverridden && old.number == ""
		if _, changed := s.nextOf(old, ch, mode, generation, now, ""); changed || unnumbered || s.locatorChanged(old, ch, generation) {
			keys[old.id] = ch.Key
		}
	}
	lock := "FOR NO KEY UPDATE OF c"
	for key, c := range existing {
		if key != c.key {
			// Acquire the stronger lock in ID order. A later lock upgrade
			// could wait on concurrent favorite writes in another order.
			lock = "FOR UPDATE OF c"
			keys[c.id] = key
		} else if !listed[key] && c.present {
			keys[c.id] = key
		}
	}
	if len(keys) == 0 {
		return nil
	}
	locked, err := loadImported(ctx, tx, `c.id = ANY($1)`, slices.Collect(maps.Keys(keys)), lock)
	if err != nil {
		return err
	}
	for _, key := range keys {
		delete(existing, key)
	}
	var ids, replacements []string
	for _, c := range locked {
		key := keys[c.id]
		if c.key != key {
			ids = append(ids, c.id)
			replacements = append(replacements, key)
			c.key = key
		}
		existing[key] = c
	}
	if len(ids) > 0 {
		// Free any former key before inserting another station that may
		// legitimately have a query-only address.
		_, err = tx.Exec(ctx, `UPDATE tv_channels c SET source_channel_id = m.key
			FROM unnest($1::text[], $2::text[]) m(id, key) WHERE c.id = m.id`, ids, replacements)
	}
	return dbError(err)
}

type channelWrite int

const (
	channelUnchanged channelWrite = iota
	channelAdded
	channelUpdated
)

// lineupWrites gathers a refresh's writes as columns, so that each chunk of
// them is one statement.
type lineupWrites struct {
	sourceID   string
	generation int64
	now        time.Time
	// absentClock is the source's removal clock at this refresh, which a
	// channel it marks absent records, with the counted refresh it is missed
	// from (removalClock.absentFrom).
	absentClock int64
	absentFrom  int64

	// New channels.
	addIDs, addKeys, addNumbers, addNames, addMethods, addSourceNames []string
	addSourceNumbers, addGroups, addGuideIDs                          []string
	addVideo, addAudio, addUnsupported                                []string
	addEnabled                                                        []bool
	// Changed channels.
	updIDs, updNames, updNumbers, updMethods, updSourceNames, updSourceNumbers []string
	updGroups, updGuideIDs, updVideo, updAudio, updUnsupported                 []string
	updUnsupportedAt                                                           []*time.Time
	// updRenamed are the changed channels with another name, as a guide's
	// match by name compares it.
	updRenamed []bool
	// Absent channels.
	absent []string
	// Addresses to store.
	locIDs, locators, logos []string
}

// planChannel queues the write of one listed channel and says what it is.
// A new channel is added turned on when on is set.
func (s *Store) planChannel(w *lineupWrites, mode livetv.NumberMode, generation int64, old importedChannel,
	ch livetv.LineupChannel, listNumber string, on bool) (string, channelWrite, error) {
	number := ch.Number
	switch mode {
	case livetv.NumberModeIgnore:
		number = ""
	case livetv.NumberModeListOrder:
		number = listNumber
	}
	if old.id == "" {
		id, err := idgen.NextID()
		if err != nil {
			return "", 0, dbError(err)
		}
		w.addIDs, w.addKeys, w.addNumbers, w.addNames = append(w.addIDs, id), append(w.addKeys, ch.Key), append(w.addNumbers, number), append(w.addNames, ch.Name)
		w.addMethods, w.addSourceNames, w.addSourceNumbers = append(w.addMethods, string(ch.KeyMethod)), append(w.addSourceNames, ch.Name), append(w.addSourceNumbers, ch.Number)
		w.addGroups, w.addGuideIDs = append(w.addGroups, ch.Group), append(w.addGuideIDs, ch.GuideID)
		w.addVideo, w.addAudio, w.addUnsupported = append(w.addVideo, ch.VideoCodec), append(w.addAudio, ch.AudioCodec), append(w.addUnsupported, ch.Unsupported)
		w.addEnabled = append(w.addEnabled, on)
		return id, channelAdded, nil
	}
	next, changed := s.nextOf(old, ch, mode, generation, w.now, listNumber)
	if !changed {
		return old.id, channelUnchanged, nil
	}
	w.updIDs, w.updNames, w.updNumbers, w.updMethods = append(w.updIDs, old.id), append(w.updNames, next.name), append(w.updNumbers, next.number), append(w.updMethods, next.keyMethod)
	w.updSourceNames, w.updSourceNumbers, w.updGroups = append(w.updSourceNames, next.sourceName), append(w.updSourceNumbers, next.sourceNumber), append(w.updGroups, next.group)
	w.updGuideIDs, w.updVideo, w.updAudio = append(w.updGuideIDs, next.guideID), append(w.updVideo, next.videoCodec), append(w.updAudio, next.audioCodec)
	w.updUnsupported, w.updUnsupportedAt = append(w.updUnsupported, next.unsupported), append(w.updUnsupportedAt, next.unsupportedAt)
	w.updRenamed = append(w.updRenamed, livetv.NormalizeGuideName(old.name) != livetv.NormalizeGuideName(next.name))
	return old.id, channelUpdated, nil
}

// nextOf is what a known channel becomes when the lineup lists ch, and
// whether that is a change.
// listNumber is the number a channel of a source in list order with no
// number takes.
func (s *Store) nextOf(old importedChannel, ch livetv.LineupChannel, mode livetv.NumberMode, generation int64, now time.Time,
	listNumber string) (importedChannel, bool) {
	number := ch.Number
	switch mode {
	case livetv.NumberModeIgnore:
		number = ""
	case livetv.NumberModeListOrder:
		// The number the source gave stays with its channel.
		number = old.number
		if number == "" {
			number = listNumber
		}
	}
	nameSet, numberSet := old.nameOverridden, old.numberOverridden
	next := old
	next.present = true
	next.sourceName, next.sourceNumber, next.group = ch.Name, ch.Number, ch.Group
	next.keyMethod, next.guideID = string(ch.KeyMethod), ch.GuideID
	// A mark made at open (livetv.Playability) is kept by a refresh that
	// finds the entry as it was. An entry that changed (another address,
	// other declared codecs) gets a fresh verdict, and the source's own
	// verdict replaces the one found at open and has no age.
	// A mark made under another config generation (the administrator
	// replaced the address or its headers) goes too: the new config gets
	// its own verdict.
	if old.unsupportedAt == nil || channelrow.Lapsed(old.unsupportedAt, now) || ch.Unsupported != "" || old.locatorGeneration != generation ||
		s.entryChanged(old, ch) {
		next.videoCodec, next.audioCodec, next.unsupported, next.unsupportedAt = ch.VideoCodec, ch.AudioCodec, ch.Unsupported, nil
	}
	if !nameSet {
		next.name = ch.Name
	}
	if !numberSet {
		next.number = number
	}
	return next, next != old
}

// locator queues the encrypted write of a channel's addresses.
func (w *lineupWrites) locator(s *Store, channelID string, ch livetv.LineupChannel) error {
	locator, err := s.cipher.Encrypt(ch.Locator.Reveal(), locatorAAD(channelID))
	if err != nil {
		return errors.New("sourcestore: an address cannot be encrypted")
	}
	logo := ""
	if !ch.Logo.IsZero() {
		if logo, err = s.cipher.Encrypt(ch.Logo.Reveal(), logoAAD(channelID)); err != nil {
			return errors.New("sourcestore: an address cannot be encrypted")
		}
	}
	w.locIDs, w.locators, w.logos = append(w.locIDs, channelID), append(w.locators, locator), append(w.logos, logo)
	return nil
}

// full reports that a chunk of writes is gathered: the refresh sends it
// before it goes on, so it holds one chunk of writes at a time, not the
// whole difference.
func (w *lineupWrites) full() bool {
	return max(len(w.addIDs), len(w.updIDs), len(w.locIDs), len(w.absent)) >= lineupChunk
}

// chunks calls fn with each run of at most lineupChunk indexes of n.
func chunks(n int, fn func(from, to int)) {
	for from := 0; from < n; from += lineupChunk {
		fn(from, min(from+lineupChunk, n))
	}
}

// flush writes what was gathered and empties it: the channels, in the
// order inserts, updates, the absent, then the addresses, whose rows refer
// to the channels. The statements go out pipelined, a batch at a time.
func (w *lineupWrites) flush(ctx context.Context, tx pgx.Tx) error {
	batch := &pgx.Batch{}
	chunks(len(w.addIDs), func(a, b int) {
		batch.Queue(`
			INSERT INTO tv_channels (id, source_id, source_channel_id, number, name, enabled, present, key_method, source_name,
				source_number, source_group, guide_id, last_seen_at, video_codec, audio_codec, unsupported_reason, created_at, updated_at)
			SELECT m.id, $1, m.key, m.number, m.name, m.enabled, true, m.method, m.source_name, m.source_number, m.grp, m.guide_id, $2,
				m.video, m.audio, m.unsupported, $2, $2
			FROM unnest($3::text[], $4::text[], $5::text[], $6::text[], $7::text[], $8::text[], $9::text[], $10::text[], $11::text[],
				$12::text[], $13::text[], $14::text[], $15::boolean[])
				AS m (id, key, number, name, method, source_name, source_number, grp, guide_id, video, audio, unsupported, enabled)`,
			w.sourceID, w.now, w.addIDs[a:b], w.addKeys[a:b], w.addNumbers[a:b], w.addNames[a:b], w.addMethods[a:b], w.addSourceNames[a:b],
			w.addSourceNumbers[a:b], w.addGroups[a:b], w.addGuideIDs[a:b], w.addVideo[a:b], w.addAudio[a:b], w.addUnsupported[a:b],
			w.addEnabled[a:b])
	})
	chunks(len(w.updIDs), func(a, b int) {
		// A guide matched by a name the channel no longer has is another
		// station's: the match goes, before it can be kept for a guide
		// channel that is missing.
		batch.Queue(`
			UPDATE tv_channels c SET name = m.name, number = m.number, present = true, absent_clock = NULL, absent_from_refresh = NULL, key_method = m.method,
				source_name = m.source_name, source_number = m.source_number, source_group = m.grp, guide_id = m.guide_id,
				video_codec = m.video, audio_codec = m.audio, unsupported_reason = m.unsupported, unsupported_at = m.unsupported_at,
				last_seen_at = $1, revision = c.revision + 1, updated_at = $1,
				guide_source_id = CASE WHEN m.renamed AND c.guide_match = 'name' THEN NULL ELSE c.guide_source_id END,
				guide_channel_key = CASE WHEN m.renamed AND c.guide_match = 'name' THEN '' ELSE c.guide_channel_key END,
				guide_match = CASE WHEN m.renamed AND c.guide_match = 'name' THEN 'none' ELSE c.guide_match END
			FROM unnest($2::text[], $3::text[], $4::text[], $5::text[], $6::text[], $7::text[], $8::text[], $9::text[], $10::text[],
				$11::text[], $12::text[], $13::timestamptz[], $14::boolean[])
				AS m (id, name, number, method, source_name, source_number, grp, guide_id, video, audio, unsupported, unsupported_at, renamed)
			WHERE c.id = m.id`,
			w.now, w.updIDs[a:b], w.updNames[a:b], w.updNumbers[a:b], w.updMethods[a:b], w.updSourceNames[a:b], w.updSourceNumbers[a:b],
			w.updGroups[a:b], w.updGuideIDs[a:b], w.updVideo[a:b], w.updAudio[a:b], w.updUnsupported[a:b], w.updUnsupportedAt[a:b],
			w.updRenamed[a:b])
	})
	chunks(len(w.absent), func(a, b int) {
		// The removal window counts from the source's removal clock now
		// (Source.RemoveUnlistedAfterDays). The refresh applied before this
		// one was the last to list them.
		batch.Queue(`UPDATE tv_channels SET present = false, absent_clock = $3, absent_from_refresh = $4, revision = revision + 1, updated_at = $2,
				last_seen_at = COALESCE((SELECT last_success_at FROM tv_sources WHERE id = $5), last_seen_at)
			WHERE id = ANY($1)`, w.absent[a:b], w.now, w.absentClock, w.absentFrom, w.sourceID)
	})
	chunks(len(w.locIDs), func(a, b int) {
		// The timestamp is also the version an open carries. A clock
		// adjustment or a repeated timestamp must not reuse a version.
		batch.Queue(`
			INSERT INTO tv_channel_locators (channel_id, locator_ciphertext, logo_ciphertext, config_generation, updated_at)
			SELECT m.id, m.locator, m.logo, $1, $2 FROM unnest($3::text[], $4::text[], $5::text[]) AS m (id, locator, logo)
			ON CONFLICT (channel_id) DO UPDATE SET locator_ciphertext = EXCLUDED.locator_ciphertext,
				logo_ciphertext = EXCLUDED.logo_ciphertext, config_generation = EXCLUDED.config_generation,
				updated_at = GREATEST(EXCLUDED.updated_at, tv_channel_locators.updated_at + interval '1 microsecond')`,
			w.generation, w.now, w.locIDs[a:b], w.locators[a:b], w.logos[a:b])
	})
	// What was sent is let go.
	*w = lineupWrites{sourceID: w.sourceID, generation: w.generation, now: w.now, absentClock: w.absentClock, absentFrom: w.absentFrom}
	if batch.Len() == 0 {
		return nil
	}
	return dbError(tx.SendBatch(ctx, batch).Close())
}

// locatorChanged reports whether a known channel's stored addresses are
// not the entry's under generation: another stream or logo address, or
// another config generation, or none stored (a restore). A ciphertext that
// does not decrypt counts as changed, so the next write mends it.
func (s *Store) locatorChanged(old importedChannel, ch livetv.LineupChannel, generation int64) bool {
	if old.locator == "" || old.locatorGeneration != generation {
		return true
	}
	stored, err := s.cipher.Decrypt(old.locator, locatorAAD(old.id))
	if err != nil || stored != ch.Locator.Reveal() {
		return true
	}
	if old.logo == "" || ch.Logo.IsZero() {
		return (old.logo == "") != ch.Logo.IsZero()
	}
	logo, err := s.cipher.Decrypt(old.logo, logoAAD(old.id))
	return err != nil || logo != ch.Logo.Reveal()
}

// entryChanged reports whether a lineup entry differs from what the stored
// channel was marked under: another address, or declared codecs other than
// the ones the mark recorded. An address that cannot be read counts as
// changed, so a mark never outlives a key change.
func (s *Store) entryChanged(old importedChannel, ch livetv.LineupChannel) bool {
	if (ch.VideoCodec != "" && ch.VideoCodec != old.videoCodec) || (ch.AudioCodec != "" && ch.AudioCodec != old.audioCodec) {
		return true
	}
	if old.locator == "" {
		return true
	}
	stored, err := s.cipher.Decrypt(old.locator, locatorAAD(old.id))
	return err != nil || stored != ch.Locator.Reveal()
}

func locatorAAD(channelID string) string {
	return secret.RowAAD(locatorTable, locatorColumn, channelID)
}
func logoAAD(channelID string) string { return secret.RowAAD(locatorTable, logoColumn, channelID) }

// Locator decrypts a channel's stream address. A live channel with no
// address stored, the state after a restore, is ErrUpstreamUnavailable. A
// channel marked unplayable is answered all the same: a start reads the mark
// through livetv.Playability before it gets here, and a mark made at open
// lapses, after which the stream is opened again.
func (s *Store) Locator(ctx context.Context, channelID string) (livetv.Secret, int64, error) {
	address, generation, _, err := s.LocatorVersion(ctx, channelID)
	return address, generation, err
}

// DueSources lists the enabled sources with an address to refresh at now, by
// id, without counting a channel: with scheduled, those whose next refresh
// (livetv.NextRefresh) has come; and always those waiting for addresses
// (MissingLocators), whatever their interval, but one that fails only when
// its retry is due.
func (s *Store) DueSources(ctx context.Context, now time.Time, scheduled bool) ([]string, error) {
	waiting, err := s.MissingLocators(ctx)
	if err != nil {
		return nil, err
	}
	rows, err := s.db.Query(ctx, `
		SELECT id, status, last_refresh_at, consecutive_failures, refresh_interval_seconds FROM tv_sources
		WHERE kind <> 'scheduled' AND enabled AND config_ciphertext <> '' ORDER BY id`)
	if err != nil {
		return nil, dbError(err)
	}
	sources, err := pgx.CollectRows(rows, pgx.RowToStructByPos[livetv.RefreshState])
	if err != nil {
		return nil, dbError(err)
	}
	var due []string
	for _, source := range sources {
		at, ok := source.Next()
		ok = ok && scheduled
		if slices.Contains(waiting, source.ID) {
			at, ok = time.Time{}, true
			if source.Status == livetv.SourceFailed && source.LastRefreshAt != nil {
				wait := livetv.RefreshRetry(source.Failures)
				if source.IntervalSecs > 0 {
					wait = min(wait, time.Duration(source.IntervalSecs)*time.Second)
				}
				at = source.LastRefreshAt.Add(wait)
			}
		}
		if ok && !at.After(now) {
			due = append(due, source.ID)
		}
	}
	return due, nil
}

// MissingLocators lists the enabled sources with an address of their own
// and a present channel missing its address after a restore or an edit.
// Retry an interrupted edit, including an older installation that still
// reports success. A failed attempt follows the configured schedule.
func (s *Store) MissingLocators(ctx context.Context) ([]string, error) {
	rows, err := s.db.Query(ctx, `
		SELECT s.id FROM tv_sources s
		WHERE s.kind <> 'scheduled' AND s.enabled AND s.config_ciphertext <> ''
		  AND EXISTS (SELECT 1 FROM tv_channels c LEFT JOIN tv_channel_locators l ON l.channel_id = c.id
		              WHERE c.source_id = s.id AND c.present AND (l.channel_id IS NULL OR l.locator_ciphertext = ''
		                 OR (l.config_generation <> s.config_generation AND s.status IN ('ok', 'never_refreshed'))))
		ORDER BY s.id`)
	if err != nil {
		return nil, dbError(err)
	}
	out, err := pgx.CollectRows(rows, pgx.RowTo[string])
	return out, dbError(err)
}
