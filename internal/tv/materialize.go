package tv

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"slices"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"

	"github.com/Silo-Server/silo-server/internal/catalog"
)

// programWriteBatch is how many slots one INSERT or UPDATE writes.
const programWriteBatch = 1000

// materializeAttempts bounds retries when the library or the program on
// air changes during a build.
const materializeAttempts = 3

// errFilesChanged means a file the schedule had picked was deleted or marked
// missing before its slots were written.
var errFilesChanged = errors.New("tv: a scheduled file left the library while its schedule was built")

// errSlotStarted means publication would replace a program which a viewer
// could already have tuned while this transaction was writing.
var errSlotStarted = errors.New("tv: a program started during the schedule update")

// CandidateSource is what a schedule is laid out from (CatalogCandidates).
type CandidateSource interface {
	// Candidates lists the files a selector matches. A file that is marked
	// missing or has no duration is never a candidate. truncated reports
	// that the selector matches more files than are returned.
	//
	// It reads through db alone. A schedule run gives it its transaction, so
	// that it holds one connection: a run that held its transaction's and
	// then waited on the pool for a second would never get one from a pool
	// of one connection (database.max_connections accepts 1), and would hold
	// the first for good.
	Candidates(ctx context.Context, db catalog.RowQuerier, query CandidateQuery) (candidates []Candidate, truncated bool, err error)
	// CountTitles counts the movies and series a content selects without
	// reading their files.
	CountTitles(ctx context.Context, content Content) (movies, series int, err error)
}

// Materializer writes scheduled channels' timelines into tv_epg_programs.
type Materializer struct {
	repo       *Repository
	candidates CandidateSource
	logger     *slog.Logger
}

func NewMaterializer(repo *Repository, candidates CandidateSource, logger *slog.Logger) *Materializer {
	if logger == nil {
		logger = slog.Default()
	}
	return &Materializer{repo: repo, candidates: candidates, logger: logger}
}

// CountTitles answers how many movies and series content selects, without
// reading their files: a title with no file to play is counted.
func (m *Materializer) CountTitles(ctx context.Context, content Content) (movies, series int, err error) {
	return m.candidates.CountTitles(ctx, content)
}

// MaterializeResult says what a run wrote.
type MaterializeResult struct {
	// Inserted and Deleted count slots written and removed, and Relabeled
	// slots whose title or other labels were updated in place.
	Inserted  int
	Deleted   int
	Relabeled int
	// Candidates is how many files the channel's selector matched. None
	// means the channel has nothing to schedule.
	Candidates int
	// Truncated reports a selector that matches more files than a channel
	// schedules from; the rest were left out.
	Truncated bool
	// Capped reports a timeline that stops at the slot limit, before the
	// window's end.
	Capped bool
	// Replaced is the program a ReplaceOnAir run took off the air, as it was
	// before, and OnAirKept reports one it left on: the rule matches nothing
	// to put in its place, or what was asked for no longer stands
	// (OnAirReplacement).
	Replaced   *Program
	ReplacedAt time.Time
	OnAirKept  bool

	changed bool
}

// Changed reports whether the run changed what a viewer of the channel's
// guide sees: a slot was removed, moved, replaced or relabeled, or slots were
// added where the channel had nothing to show from now on. A run that only
// extends the far end of the timeline as the window moves did not.
func (r MaterializeResult) Changed() bool { return r.changed }

// Materialize brings one channel's stored timeline in line with its rule for
// the window around now (see Rebuild). Slots that started stay; later slots
// are replaced from the first one whose time or file differs, and a slot
// that keeps both but whose labels differ is relabeled, so a run that finds
// nothing changed writes only the slots the moving window newly reaches, and
// a slot's id is stable while its place is.
//
// The slot on air is dropped, and its time refilled, when its file has been
// deleted or marked missing: such a file cannot be played. A file the rule
// merely no longer selects plays out.
//
// A run does not shorten the timeline: one whose window ends before the
// stored timeline does (its clock is behind the run that wrote it) builds
// through the stored end, so it rewrites what differs and deletes nothing
// else. The one exception is a run that stops at the slot limit and differs
// from what is stored: it writes its own slots up to the limit and removes
// the later ones, which the next run with a current clock puts back.
//
// now is the caller's clock when it called. The build accounts for time
// spent waiting and reading the catalog. If an affected slot starts while
// writing, the transaction rolls back and a new attempt keeps that slot.
//
// The whole run, the rule and catalog reads included, holds a lock on the
// channel's schedule, so concurrent runs for one channel, on any server,
// apply one after the other and the last to write has read last. A run that
// loses a scheduled file to the scanner mid-way starts over; after
// materializeAttempts it answers ErrScheduleInterrupted. It answers
// ErrNotFound for a channel without a rule.
func (m *Materializer) Materialize(ctx context.Context, channelID string, now time.Time) (MaterializeResult, error) {
	return m.ReplaceOnAir(ctx, channelID, OnAirReplacement{}, now)
}

// OnAirReplacement names what an administrator chose to replace: one program,
// for one write of the channel's rule. A program that ended since, or a rule
// another administrator wrote since, is not what they were asked about, and
// nothing is cut for it. Its zero value replaces nothing.
type OnAirReplacement struct {
	ProgramID    string
	RuleRevision int64
}

// ReplaceOnAir is Materialize, but the slot on air ends now and the rule's
// next file starts in its place, when it is the one replacement names. All of
// it is one transaction: a run that fails leaves the slot on air as it was,
// and so does a rule that matches no file. It does not end the plays of the
// replaced slot.
func (m *Materializer) ReplaceOnAir(ctx context.Context, channelID string, replacement OnAirReplacement, now time.Time) (MaterializeResult, error) {
	called := time.Now()
	return m.materialize(ctx, channelID, replacement, func() time.Time { return now.Add(time.Since(called)) })
}

func (m *Materializer) materialize(ctx context.Context, channelID string, replacement OnAirReplacement, clock func() time.Time) (MaterializeResult, error) {
	for attempt := 1; ; attempt++ {
		result, err := m.materializeOnce(ctx, channelID, replacement, clock)
		if !retryable(err) {
			return result, err
		}
		if attempt == materializeAttempts {
			return MaterializeResult{}, fmt.Errorf("%w: channel %s: %w", ErrScheduleInterrupted, channelID, err)
		}
	}
}

// A second attempt can avoid a file that left the library, a slot that
// started during publication or a deadlock with a scanner deleting files.
func retryable(err error) bool {
	var pgErr *pgconn.PgError
	return errors.Is(err, errSlotStarted) || errors.Is(err, errFilesChanged) || errors.As(err, &pgErr) && pgErr.Code == "40P01" // deadlock_detected
}

func (m *Materializer) materializeOnce(ctx context.Context, channelID string, replacement OnAirReplacement, clock func() time.Time) (MaterializeResult, error) {
	var result MaterializeResult
	err := m.repo.inTx(ctx, func(tx *Repository) error {
		if err := tx.lockSchedule(ctx, channelID); err != nil {
			return err
		}
		rule, err := tx.GetRule(ctx, channelID)
		if err != nil {
			return err
		}
		content, err := ParseRuleContent(rule.Selector)
		if err != nil {
			return err
		}
		query := CandidateQuery{Rule: content, ListOrder: rule.Ordering == RuleOrderingCollection}
		var (
			candidates []Candidate
			truncated  bool
		)
		if !content.IsEmpty() {
			if candidates, truncated, err = m.candidates.Candidates(ctx, tx.db, query); err != nil {
				return fmt.Errorf("tv: list schedule candidates: %w", err)
			}
		}
		now := clock()
		var copied int
		if rule.ContinueFromChannelID != "" && rule.BuiltAt == nil {
			copied, err = tx.copyScheduleHistory(ctx, rule, now)
			if err != nil {
				return err
			}
		}
		written, firstChange, err := tx.writeSchedule(ctx, rule, content.Content, candidates, now, replacement)
		if err != nil {
			return err
		}
		result = written
		result.Candidates, result.Truncated = len(candidates), truncated
		result.Inserted += copied
		result.changed = result.changed || copied > 0
		// Recorded for the rule the build read: one replaced meanwhile keeps
		// no facts of its predecessor's build. The time is the database's,
		// at the start of this transaction and so before the build read
		// anything: what was stored after it by any server, by the same
		// clock, is something this build may not have seen
		// (RebuildAfterCollectionSync).
		if err := exec(ctx, tx.db, `
			UPDATE tv_virtual_rules SET built_at = now(), built_candidates = $3, continue_from_channel_id = NULL
			WHERE channel_id = $1 AND revision = $2`, channelID, rule.Revision, len(candidates)); err != nil {
			return err
		}
		if !firstChange.IsZero() && !clock().Before(firstChange) {
			return errSlotStarted
		}
		return nil
	})
	if err != nil {
		return MaterializeResult{}, err
	}
	if result.Truncated {
		m.logger.WarnContext(ctx, "a channel's selector matches more files than a schedule uses; the rest are left out",
			"component", "tv", "channel_id", channelID, "limit", maxCandidates)
	}
	if result.Capped {
		m.logger.InfoContext(ctx, "a channel's files are so short that its schedule stops at the slot limit, before the window's end",
			"component", "tv", "channel_id", channelID, "limit", maxWindowSlots)
	}
	return result, nil
}

// copyScheduleHistory gives a new channel the same continuation point as
// the original. A retained slot can play a file no longer selected, so the
// generator may have to look back through the whole retained window. Each
// slot gets a fresh random ID. Later builds use the copy's own history.
func (r *Repository) copyScheduleHistory(ctx context.Context, rule Rule, now time.Time) (int, error) {
	tag, err := r.db.Exec(ctx, `
		INSERT INTO tv_epg_programs (id, channel_id, start_at, end_at, title, subtitle,
			season_number, episode_number, categories, rating, origin, file_id, turn_round, turn_place)
		SELECT gen_random_uuid()::text, $1, p.start_at, p.end_at, p.title, p.subtitle,
			p.season_number, p.episode_number, p.categories, p.rating, p.origin, p.file_id, p.turn_round, p.turn_place
		FROM tv_virtual_rules source
		JOIN tv_epg_programs p ON p.channel_id = source.channel_id
		WHERE source.channel_id = $2 AND source.selector = $3 AND source.ordering = $4
			AND source.seed = $5 AND source.anchor_at = $6
			AND p.origin = 'scheduled' AND p.start_at <= $7 AND p.end_at > $8`,
		rule.ChannelID, rule.ContinueFromChannelID, selectorJSON(rule.Selector), rule.Ordering,
		rule.Seed, rule.AnchorAt, now, WindowAt(now).Start)
	if err != nil {
		return 0, storeError(err)
	}
	if tag.RowsAffected() > 0 {
		// Its shows go on from where the original's are.
		if err := exec(ctx, r.db, `
			UPDATE tv_virtual_rules copy SET progress = source.progress
			FROM tv_virtual_rules source WHERE copy.channel_id = $1 AND source.channel_id = $2`,
			rule.ChannelID, rule.ContinueFromChannelID); err != nil {
			return 0, err
		}
	}
	return int(tag.RowsAffected()), nil
}

// writeSchedule makes the stored timeline match the rule at now and
// returns the first future start whose existing slot it changes. The slot
// on air ends at now when it is the one replacement names.
func (r *Repository) writeSchedule(ctx context.Context, rule Rule, content Content, candidates []Candidate, now time.Time, replacement OnAirReplacement) (result MaterializeResult, firstChange time.Time, err error) {
	byFile := make(map[int]*Candidate, len(candidates))
	for i := range candidates {
		byFile[candidates[i].FileID] = &candidates[i]
	}
	window := WindowAt(now)
	stored, err := r.listScheduledPrograms(ctx, rule.ChannelID, window.Start)
	if err != nil {
		return result, firstChange, err
	}
	shownFromNow := false
	if n := len(stored); n > 0 {
		shownFromNow = stored[n-1].EndAt.After(now)
		if stored[n-1].EndAt.After(window.End) {
			window.End = stored[n-1].EndAt
		}
	}
	if replacement.ProgramID != "" {
		stands := replacement.RuleRevision == rule.Revision && len(candidates) > 0
		if stands {
			if stands, err = r.stillOnAir(ctx, replacement.ProgramID); err != nil {
				return result, firstChange, err
			}
		}
		if !stands {
			replacement.ProgramID = "" // no slot has it: the one on air is kept
		}
		endSlotOnAir(stored, replacement.ProgramID, now, &result)
	}
	slots, err := r.playableSlots(ctx, stored, byFile, now)
	if err != nil {
		return result, firstChange, err
	}
	timeline, capped, err := r.layOut(ctx, rule, content, candidates, slots, now, window)
	if err != nil {
		return result, firstChange, err
	}

	// Stored slots stay while they are the timeline's, in time and file. Of
	// those, the ones that have not started take their file's current labels;
	// a slot that started keeps the labels it aired with.
	var relabel []Program
	same := 0
	for ; same < len(stored) && same < len(timeline) && sameSlot(stored[same].Slot(), timeline[same]); same++ {
		if c := byFile[timeline[same].FileID]; c != nil && timeline[same].StartAt.After(now) && !sameLabels(stored[same], c) {
			relabel = append(relabel, scheduledProgram(stored[same], timeline[same], c))
		}
	}
	remove, add := stored[same:], timeline[same:]
	if capped && len(add) == 0 {
		// The run stopped at the slot limit where a run with a later clock
		// went on. What that run wrote beyond stays.
		remove = nil
	}

	firstChange = firstChangedStart(now, relabel, remove)

	// Every slot added was generated from a candidate. Their files are locked
	// before any slot row, the order the scanner's deletes take them in.
	if err := r.lockPresentFiles(ctx, add); err != nil {
		return result, firstChange, err
	}
	if result.Replaced != nil {
		tag, err := r.db.Exec(ctx, `UPDATE tv_epg_programs SET end_at = $2 WHERE id = $1 AND end_at > clock_timestamp()`,
			result.Replaced.ID, result.ReplacedAt)
		if err != nil {
			return result, firstChange, storeError(err)
		}
		if tag.RowsAffected() == 0 {
			return result, firstChange, errSlotStarted // it ended meanwhile: the next attempt keeps what follows it
		}
	}
	if len(remove) > 0 {
		if result.Deleted, err = r.deleteScheduledProgramsFrom(ctx, rule.ChannelID, remove[0].StartAt); err != nil {
			return result, firstChange, err
		}
	}
	for batch := range slices.Chunk(relabel, programWriteBatch) {
		if err := r.relabelScheduledPrograms(ctx, batch); err != nil {
			return result, firstChange, err
		}
	}
	for batch := range slices.Chunk(add, programWriteBatch) {
		programs := make([]Program, 0, len(batch))
		for _, slot := range batch {
			programs = append(programs, scheduledProgram(Program{ChannelID: rule.ChannelID}, slot, byFile[slot.FileID]))
		}
		if err := r.insertScheduledPrograms(ctx, programs); err != nil {
			return result, firstChange, err
		}
	}
	result.Inserted, result.Relabeled = len(add), len(relabel)
	result.changed = result.Replaced != nil || result.Deleted > 0 || result.Relabeled > 0 || result.Inserted > 0 && !shownFromNow
	result.Capped = capped
	return result, firstChange, nil
}

// endSlotOnAir ends the slot on air at now in stored when it is programID,
// and names it in result as it was. It ends on a whole second, as every slot
// does, and has aired for one at least. Another slot stays on.
func endSlotOnAir(stored []Program, programID string, now time.Time, result *MaterializeResult) {
	i := slices.IndexFunc(stored, func(p Program) bool { return p.Slot().OnAir(now) })
	if i < 0 {
		return
	}
	if stored[i].ID != programID {
		result.OnAirKept = true
		return
	}
	replaced := stored[i]
	result.Replaced, result.ReplacedAt = &replaced, now.UTC().Truncate(time.Second)
	if first := replaced.StartAt.Add(time.Second); result.ReplacedAt.Before(first) {
		result.ReplacedAt = first
	}
	stored[i].EndAt = result.ReplacedAt
}

// stillOnAir reports whether a program's channel is on and the program has
// not ended by the database's clock, which every server shares: one whose own
// clock is behind must not cut a program others have moved on from. The
// channel then stays on until the transaction ends.
func (r *Repository) stillOnAir(ctx context.Context, programID string) (bool, error) {
	_, err := queryOne(ctx, r.db, pgx.RowTo[string], `SELECT c.id FROM tv_channels c
		JOIN tv_epg_programs p ON p.channel_id = c.id
		WHERE p.id = $1 AND c.enabled AND p.end_at > clock_timestamp() FOR SHARE OF c`, programID)
	if errors.Is(err, ErrNotFound) {
		return false, nil
	}
	return err == nil, err
}

// ProgramOnAir is the scheduled slot a channel has on air at now, or
// ErrNotFound.
func (r *Repository) ProgramOnAir(ctx context.Context, channelID string, now time.Time) (Program, error) {
	slots, err := r.listSlotsAround(ctx, []string{channelID}, now, 0)
	if err != nil {
		return Program{}, err
	}
	if len(slots) == 0 || slots[0].Origin != ProgramOriginScheduled || !slots[0].Slot().OnAir(now) {
		return Program{}, ErrNotFound
	}
	return slots[0], nil
}

// playableSlots is the slots of stored programs, without one on air whose
// file has been deleted or marked missing. It names the slots' files in the
// candidates that are other versions of them (Candidate.Aired).
func (r *Repository) playableSlots(ctx context.Context, stored []Program, byFile map[int]*Candidate, now time.Time) ([]Slot, error) {
	slots := make([]Slot, 0, len(stored))
	for _, program := range stored {
		slot := program.Slot()
		if slot.OnAir(now) && byFile[slot.FileID] == nil {
			present, err := r.filePresent(ctx, slot.FileID)
			if err != nil {
				return nil, err
			}
			if !present {
				continue
			}
		}
		slots = append(slots, slot)
	}
	return slots, r.matchAired(ctx, slots, byFile, now)
}

// matchAired adds the files of started slots that are no candidates to the
// candidates of the same movie or episode. A rule that changes which version it
// schedules would lose its place without it.
func (r *Repository) matchAired(ctx context.Context, slots []Slot, byFile map[int]*Candidate, now time.Time) error {
	var gone []int
	for _, slot := range slots {
		if !slot.StartAt.After(now) && byFile[slot.FileID] == nil {
			gone = append(gone, slot.FileID)
		}
	}
	if len(gone) == 0 || len(byFile) == 0 {
		return nil
	}
	type program struct {
		item            string
		season, episode int
	}
	rows, err := r.db.Query(ctx, `
		SELECT mf.id, COALESCE(e.series_id, mf.content_id, ''), COALESCE(e.season_number, 0), COALESCE(e.episode_number, 0)
		FROM media_files mf LEFT JOIN episodes e ON e.content_id = mf.episode_id
		WHERE mf.id = ANY($1)`, gone)
	if err != nil {
		return storeError(err)
	}
	defer rows.Close()
	aired := map[program][]int{}
	for rows.Next() {
		var (
			id int
			p  program
		)
		if err := rows.Scan(&id, &p.item, &p.season, &p.episode); err != nil {
			return storeError(err)
		}
		aired[p] = append(aired[p], id)
	}
	if err := rows.Err(); err != nil {
		return storeError(err)
	}
	for _, c := range byFile {
		p := program{item: c.ItemID}
		if c.SeasonNumber != nil {
			p.season = *c.SeasonNumber
		}
		if c.EpisodeNumber != nil {
			p.episode = *c.EpisodeNumber
		}
		c.Aired = aired[p]
	}
	return nil
}

// rotationProgress is how far a channel's shows have come, as last stored.
func (r *Repository) rotationProgress(ctx context.Context, channelID string) (Progress, error) {
	var stored []byte
	if err := r.db.QueryRow(ctx, `SELECT progress FROM tv_virtual_rules WHERE channel_id = $1`, channelID).Scan(&stored); err != nil {
		return Progress{}, storeError(err)
	}
	return parseProgress(stored), nil
}

// layOut is the timeline rule gives, and for a rule with a rotation stores
// how far its shows have come.
func (r *Repository) layOut(ctx context.Context, rule Rule, content Content, candidates []Candidate, slots []Slot, now time.Time, window Window) ([]Slot, bool, error) {
	if !rotates(rule, content) {
		timeline, capped := Rebuild(rule, candidates, slots, now, window)
		return timeline, capped, nil
	}
	progress, err := r.rotationProgress(ctx, rule.ChannelID)
	if err != nil {
		return nil, false, err
	}
	timeline, reached, capped := RebuildRotation(rule, *content.Rotation, candidates, slots, progress, now, window)
	// The movies' place also moves without a new slot, when the last one is
	// drawn anew (redrawMovie): the next build goes on from this timeline.
	if !reached.Through.Equal(progress.Through) || reached.Movies != progress.Movies {
		raw, err := json.Marshal(reached)
		if err != nil {
			return nil, false, err
		}
		if err := exec(ctx, r.db, `UPDATE tv_virtual_rules SET progress = $2 WHERE channel_id = $1`, rule.ChannelID, raw); err != nil {
			return nil, false, err
		}
	}
	return timeline, capped, nil
}

// rotates reports a rule laid out by RebuildRotation.
func rotates(rule Rule, content Content) bool {
	return content.Rotation != nil && (rule.Ordering == RuleOrderingShuffle || rule.Ordering == RuleOrderingShuffleShows)
}

// firstChangedStart is the deadline for publishing this build. Relabels
// always precede the replaced suffix. A missing file may be dropped on
// air, but its successor still has to be protected.
func firstChangedStart(now time.Time, relabel, remove []Program) time.Time {
	if len(relabel) > 0 {
		return relabel[0].StartAt
	}
	for _, p := range remove {
		if p.StartAt.After(now) {
			return p.StartAt
		}
	}
	return time.Time{}
}

// MaterializeAllWhile materializes every enabled scheduled channel that has
// a rule, one transaction per channel and each for the window around the time
// its turn comes, then deletes the scheduled slots of any channel that ended
// before the window. One channel's failure is logged and does not stop the
// others; the error returned joins them. changed lists the channels whose
// guide changed (see MaterializeResult.Changed).
//
// It goes on for as long as enabled, when not nil, keeps answering true: it
// is asked before each channel, and a run that finds TV channels turned off
// stops there with ErrTVDisabled, leaving the remaining channels as they were.
func (m *Materializer) MaterializeAllWhile(ctx context.Context, enabled func(context.Context) (bool, error)) (changed []string, err error) {
	channels, err := m.repo.ListChannels(ctx, ChannelFilter{SourceID: ScheduledSourceID, All: true, EnabledOnly: true})
	if err != nil {
		return nil, err
	}
	channelIDs := make([]string, len(channels))
	for i := range channels {
		channelIDs[i] = channels[i].ID
	}
	changed, finished, err := m.materializeEach(ctx, channelIDs, enabled)
	if !finished {
		return changed, err
	}
	return changed, errors.Join(err, m.repo.pruneScheduledPrograms(ctx, WindowAt(time.Now()).Start))
}

// materializeEach materializes channelIDs, one transaction per channel and
// each for the window around the time its turn comes, for as long as enabled,
// when not nil, answers true; finished says that each had its turn. A
// channel's failure is logged and does not stop the others; the error
// returned joins them, each with its channel.
func (m *Materializer) materializeEach(ctx context.Context, channelIDs []string, enabled func(context.Context) (bool, error)) (changed []string, finished bool, err error) {
	var failures []error
	for _, channelID := range channelIDs {
		if err := ctx.Err(); err != nil {
			return changed, false, errors.Join(append(failures, err)...)
		}
		if enabled != nil {
			if on, err := enabled(ctx); err != nil || !on {
				return changed, false, errors.Join(append(failures, cmp.Or(err, ErrTVDisabled))...)
			}
		}
		result, err := m.Materialize(ctx, channelID, time.Now())
		switch {
		case errors.Is(err, ErrNotFound):
			// No rule yet, or the channel was deleted meanwhile.
		case err != nil:
			m.logger.WarnContext(ctx, "building a channel's schedule failed", "component", "tv",
				"channel_id", channelID, "error", err)
			failures = append(failures, fmt.Errorf("channel %s: %w", channelID, err))
		case result.Changed():
			changed = append(changed, channelID)
			m.logger.DebugContext(ctx, "channel schedule rebuilt", "component", "tv", "channel_id", channelID,
				"inserted", result.Inserted, "deleted", result.Deleted, "relabeled", result.Relabeled)
		}
	}
	return changed, true, errors.Join(failures...)
}

func sameSlot(a, b Slot) bool {
	return a.StartAt.Equal(b.StartAt) && a.EndAt.Equal(b.EndAt) && a.FileID == b.FileID && a.Turn == b.Turn
}

// sameLabels reports whether a stored slot carries its file's current labels.
func sameLabels(stored Program, c *Candidate) bool {
	return stored.Title == c.Title && stored.Subtitle == c.Subtitle && stored.Rating == c.Rating &&
		equalNumber(stored.SeasonNumber, c.SeasonNumber) && equalNumber(stored.EpisodeNumber, c.EpisodeNumber) &&
		slices.Equal(stored.Categories, c.Categories)
}

func equalNumber(a, b *int) bool {
	if a == nil || b == nil {
		return a == b
	}
	return *a == *b
}

// scheduledProgram is base, which names the row's id or its channel, as the
// row of a generated slot, labeled from its file's candidate.
func scheduledProgram(base Program, slot Slot, c *Candidate) Program {
	fileID := slot.FileID
	return Program{
		ID: base.ID, ChannelID: base.ChannelID, StartAt: slot.StartAt, EndAt: slot.EndAt,
		Title: c.Title, Subtitle: c.Subtitle, SeasonNumber: c.SeasonNumber, EpisodeNumber: c.EpisodeNumber,
		Categories: c.Categories, Rating: c.Rating, Origin: ProgramOriginScheduled, FileID: &fileID, Turn: slot.Turn,
	}
}

// lockSchedule serializes the schedule writes of one channel until the
// transaction ends.
func (r *Repository) lockSchedule(ctx context.Context, channelID string) error {
	return exec(ctx, r.db, `SELECT pg_advisory_xact_lock(hashtextextended('tv-schedule:' || $1, 0))`, channelID)
}

// listScheduledPrograms returns a channel's scheduled slots that end after
// from, in start order.
func (r *Repository) listScheduledPrograms(ctx context.Context, channelID string, from time.Time) ([]Program, error) {
	return queryAll(ctx, r.db, func(row pgx.CollectableRow) (Program, error) {
		var p Program
		err := row.Scan(&p.ID, &p.ChannelID, &p.StartAt, &p.EndAt, &p.Title, &p.Subtitle, &p.SeasonNumber, &p.EpisodeNumber,
			&p.Categories, &p.Rating, &p.Origin, &p.FileID, &p.Turn.Round, &p.Turn.Place)
		return p, err
	}, `
		SELECT id, channel_id, start_at, end_at, title, subtitle, season_number, episode_number, categories, rating,
			origin, file_id, turn_round, turn_place
		FROM tv_epg_programs
		WHERE channel_id = $1 AND origin = 'scheduled' AND end_at > $2
		ORDER BY start_at`, channelID, from)
}

// filePresent reports whether a media file exists and is not marked missing.
func (r *Repository) filePresent(ctx context.Context, fileID int) (bool, error) {
	var present bool
	err := r.db.QueryRow(ctx,
		`SELECT EXISTS (SELECT 1 FROM media_files WHERE id = $1 AND missing_since IS NULL)`, fileID).Scan(&present)
	if err != nil {
		return false, storeError(err)
	}
	return present, nil
}

// lockPresentFiles locks the media files slots play against deletion until
// the transaction ends, and answers errFilesChanged when one of them no
// longer exists or is marked missing.
func (r *Repository) lockPresentFiles(ctx context.Context, slots []Slot) error {
	if len(slots) == 0 {
		return nil
	}
	ids := make([]int64, 0, len(slots))
	for _, slot := range slots {
		ids = append(ids, int64(slot.FileID))
	}
	slices.Sort(ids)
	ids = slices.Compact(ids)
	var present int
	err := r.db.QueryRow(ctx, `
		SELECT count(*) FROM (
			SELECT 1 FROM media_files WHERE id = ANY($1) AND missing_since IS NULL ORDER BY id FOR KEY SHARE
		) locked`, ids).Scan(&present)
	if err != nil {
		return storeError(err)
	}
	if present != len(ids) {
		return errFilesChanged
	}
	return nil
}

// deleteScheduledProgramsFrom deletes a channel's scheduled slots that start
// at or after from.
func (r *Repository) deleteScheduledProgramsFrom(ctx context.Context, channelID string, from time.Time) (int, error) {
	tag, err := r.db.Exec(ctx,
		`DELETE FROM tv_epg_programs WHERE channel_id = $1 AND origin = 'scheduled' AND start_at >= $2`, channelID, from)
	if err != nil {
		return 0, storeError(err)
	}
	return int(tag.RowsAffected()), nil
}

// pruneScheduledPrograms deletes every channel's scheduled slots that ended
// at or before before.
func (r *Repository) pruneScheduledPrograms(ctx context.Context, before time.Time) error {
	return exec(ctx, r.db, `DELETE FROM tv_epg_programs WHERE end_at <= $1 AND origin = 'scheduled'`, before)
}

// relabelScheduledPrograms writes the labels of programs to the slots with
// their ids, in one statement.
func (r *Repository) relabelScheduledPrograms(ctx context.Context, programs []Program) error {
	n := len(programs)
	var (
		ids, titles, subtitles = make([]string, n), make([]string, n), make([]string, n)
		ratings, categories    = make([]string, n), make([]string, n)
		seasons, episodes      = make([]*int, n), make([]*int, n)
	)
	for i, p := range programs {
		ids[i], titles[i], subtitles[i], ratings[i], categories[i] = p.ID, p.Title, p.Subtitle, p.Rating, categoriesJSON(p.Categories)
		seasons[i], episodes[i] = p.SeasonNumber, p.EpisodeNumber
	}
	return exec(ctx, r.db, `
		UPDATE tv_epg_programs p
		SET title = t.title, subtitle = t.subtitle, season_number = t.season_number, episode_number = t.episode_number,
			categories = ARRAY(SELECT jsonb_array_elements_text(t.categories::jsonb)), rating = t.rating
		FROM unnest($1::text[], $2::text[], $3::text[], $4::int[], $5::int[], $6::text[], $7::text[])
			AS t(id, title, subtitle, season_number, episode_number, categories, rating)
		WHERE p.id = t.id`,
		ids, titles, subtitles, seasons, episodes, categories, ratings)
}

// categoriesJSON encodes a slot's categories for the statements that write
// many slots: unnest cannot carry an array per row.
func categoriesJSON(categories []string) string {
	encoded, _ := json.Marshal(textArray(categories)) // a []string always encodes
	return string(encoded)
}

// insertScheduledPrograms writes scheduled slots in one statement. Every
// program needs a FileID.
func (r *Repository) insertScheduledPrograms(ctx context.Context, programs []Program) error {
	n := len(programs)
	var (
		ids, channelIDs, titles, subtitles = make([]string, n), make([]string, n), make([]string, n), make([]string, n)
		ratings, categories                = make([]string, n), make([]string, n)
		starts, ends                       = make([]time.Time, n), make([]time.Time, n)
		seasons, episodes                  = make([]*int, n), make([]*int, n)
		fileIDs                            = make([]int64, n)
		rounds, places                     = make([]int64, n), make([]float64, n)
	)
	for i, p := range programs {
		if p.FileID == nil {
			return fmt.Errorf("%w: a scheduled slot needs a file", ErrInvalidInput)
		}
		ids[i], channelIDs[i], starts[i], ends[i] = newProgramID(), p.ChannelID, p.StartAt, p.EndAt
		titles[i], subtitles[i], ratings[i], categories[i] = p.Title, p.Subtitle, p.Rating, categoriesJSON(p.Categories)
		seasons[i], episodes[i], fileIDs[i] = p.SeasonNumber, p.EpisodeNumber, int64(*p.FileID)
		rounds[i], places[i] = p.Turn.Round, p.Turn.Place
	}
	return exec(ctx, r.db, `
		INSERT INTO tv_epg_programs (id, channel_id, start_at, end_at, title, subtitle, season_number,
			episode_number, categories, rating, origin, file_id, turn_round, turn_place)
		SELECT t.id, t.channel_id, t.start_at, t.end_at, t.title, t.subtitle, t.season_number,
			t.episode_number, ARRAY(SELECT jsonb_array_elements_text(t.categories::jsonb)), t.rating, 'scheduled', t.file_id, t.turn_round, t.turn_place
		FROM unnest($1::text[], $2::text[], $3::timestamptz[], $4::timestamptz[], $5::text[], $6::text[],
			$7::int[], $8::int[], $9::text[], $10::text[], $11::bigint[], $12::bigint[], $13::float8[])
			AS t(id, channel_id, start_at, end_at, title, subtitle, season_number, episode_number, categories, rating, file_id,
				turn_round, turn_place)`,
		ids, channelIDs, starts, ends, titles, subtitles, seasons, episodes, categories, ratings, fileIDs, rounds, places)
}
