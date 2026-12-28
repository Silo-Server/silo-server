package library

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"slices"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	pluginv1 "github.com/Silo-Server/silo-plugin-sdk/pkg/pluginproto/silo/plugin/v1"

	"github.com/Silo-Server/silo-server/internal/catalog"
	"github.com/Silo-Server/silo-server/internal/requestsystem"
	"github.com/Silo-Server/silo-server/internal/requestsystem/events"
)

const (
	// Grace is how long a copy has to be gone before the plugin hears of it.
	//
	// Download services can upgrade by deleting the old file and then moving the
	// new one in. In between lie the copy, minutes for a large file and longer
	// over a slow mount, then the webhook or folder event, the scan, and the
	// match of the new file. An hour covers that; it is also how long a
	// webhook scan waits for a deleted folder to go. A nightly scan sees both
	// changes at once. The scanner's own 24-hour removal grace is about
	// keeping a title's history, and would leave a deleted title "available"
	// for a day.
	//
	// A loss told too early is not final: the plugin hears again when the
	// file is back.
	Grace = time.Hour

	// SweepInterval is how often each server calls Sweep, and so how long an
	// addition goes unnoticed at most.
	SweepInterval = time.Minute

	// Servers sweeping on their own clocks share one sweep per interval.
	sweepSpacing = SweepInterval * 3 / 4
	// After this long without a sweep nobody was looking, and what is missed
	// is timed afresh.
	sweepGap = 10 * SweepInterval
	// sweepTurn is renewed with every page, so it covers one page and not the
	// sweep.
	sweepTurn = 5 * time.Minute
	sweepPage = 500
)

// Watcher compares every title with stored requests that are not over with
// what the plugin was last told, and records an event for what changed.
type Watcher struct {
	pool *pgxpool.Pool
}

// NewWatcher creates the watcher.
func NewWatcher(pool *pgxpool.Pool) *Watcher { return &Watcher{pool: pool} }

// title is a requested title and what the plugin knows of it.
type title struct {
	id        string // request_system_library.title
	request   *pluginv1.RequestTitle
	delivered bool // a request for it was fulfilled

	revision     int64 // 0 before the first comparison
	items        []string
	episodeStamp *int64 // nil until the first check of a present series
	knowledge    knowledge
}

// Sweep compares every requested title once and reports how many changes it
// recorded. One server sweeps at a time; a call that finds a sweep running,
// or one just done, does nothing.
//
// Each page is saved in one transaction with its events, and only over what
// the sweep read. A server that lost its turn in the middle, or that dies,
// can therefore neither tell the plugin twice nor lose a change.
func (w *Watcher) Sweep(ctx context.Context, owner requestsystem.Owner) (int, error) {
	claim := uuid.NewString()
	var since time.Time
	err := w.pool.QueryRow(ctx, `
		INSERT INTO request_system_turns AS t (plugin_id, capability_id, sweep_claim, sweep_until, watching_since)
		VALUES ($1, $2, $3, now() + make_interval(secs => $4), now())
		ON CONFLICT (plugin_id, capability_id) DO UPDATE
		SET sweep_claim = EXCLUDED.sweep_claim, sweep_until = EXCLUDED.sweep_until,
			watching_since = CASE WHEN t.swept_at > now() - make_interval(secs => $6) THEN t.watching_since ELSE now() END
		WHERE (t.sweep_until IS NULL OR t.sweep_until <= now())
		  AND (t.swept_at IS NULL OR t.swept_at <= now() - make_interval(secs => $5))
		RETURNING watching_since`,
		owner.PluginID, owner.CapabilityID, claim, sweepTurn.Seconds(), sweepSpacing.Seconds(), sweepGap.Seconds()).Scan(&since)
	if errors.Is(err, pgx.ErrNoRows) {
		return 0, nil
	}
	if err != nil {
		return 0, fmt.Errorf("claiming the library sweep: %w", err)
	}
	changed, err := w.sweep(ctx, owner, claim, since)
	// A sweep that failed is tried again on the next tick; the time of the
	// last one that worked stands.
	if _, endErr := w.pool.Exec(context.WithoutCancel(ctx), `
		UPDATE request_system_turns SET sweep_claim = NULL, sweep_until = NULL, swept_at = CASE WHEN $4 THEN now() ELSE swept_at END
		WHERE plugin_id = $1 AND capability_id = $2 AND sweep_claim = $3`,
		owner.PluginID, owner.CapabilityID, claim, err == nil); endErr != nil {
		err = errors.Join(err, fmt.Errorf("ending the library sweep: %w", endErr))
	}
	return changed, err
}

func (w *Watcher) sweep(ctx context.Context, owner requestsystem.Owner, claim string, since time.Time) (int, error) {
	if _, err := w.pool.Exec(ctx, `
		DELETE FROM request_system_library l
		WHERE l.plugin_id = $1 AND l.capability_id = $2 AND NOT EXISTS (
			SELECT 1 FROM request_system_records r
			WHERE r.plugin_id = $1 AND r.capability_id = $2 AND r.phase <> 'ended'
			  AND md5(array_to_string(r.title_keys, E'\n')) = l.title)`, owner.PluginID, owner.CapabilityID); err != nil {
		return 0, fmt.Errorf("forgetting titles nobody requests: %w", err)
	}
	titles, err := w.titles(ctx, owner)
	if err != nil {
		return 0, err
	}
	changed := 0
	for page := range slices.Chunk(titles, sweepPage) {
		var now time.Time
		err := w.pool.QueryRow(ctx, `
			UPDATE request_system_turns SET sweep_until = now() + make_interval(secs => $4)
			WHERE plugin_id = $1 AND capability_id = $2 AND sweep_claim = $3
			RETURNING now()`, owner.PluginID, owner.CapabilityID, claim, sweepTurn.Seconds()).Scan(&now)
		if errors.Is(err, pgx.ErrNoRows) {
			return changed, nil // too slow, and another server took over
		}
		if err != nil {
			return changed, fmt.Errorf("extending the library sweep: %w", err)
		}
		n, err := w.page(ctx, owner, claim, page, now, since)
		changed += n
		if err != nil {
			return changed, err
		}
	}
	return changed, nil
}

// titles returns every title with a request that is not over, of the types the
// library has.
func (w *Watcher) titles(ctx context.Context, owner requestsystem.Owner) ([]*title, error) {
	rows, err := w.pool.Query(ctx, `
		SELECT md5(array_to_string(title_keys, E'\n')), title_keys, bool_or(phase = 'done'), max(name), max(year)
		FROM request_system_records
		WHERE plugin_id = $1 AND capability_id = $2 AND phase <> 'ended'
		GROUP BY title_keys ORDER BY 1`, owner.PluginID, owner.CapabilityID)
	if err != nil {
		return nil, fmt.Errorf("listing requested titles: %w", err)
	}
	titles, err := pgx.CollectRows(rows, func(row pgx.CollectableRow) (*title, error) {
		t := &title{request: &pluginv1.RequestTitle{ExternalIds: map[string]string{}}}
		var keys []string
		if err := row.Scan(&t.id, &keys, &t.delivered, &t.request.Name, &t.request.Year); err != nil {
			return nil, err
		}
		for _, key := range keys { // "<media type>:<provider>:<id>"
			mediaType, rest, _ := strings.Cut(key, ":")
			provider, id, _ := strings.Cut(rest, ":")
			t.request.MediaType, t.request.ExternalIds[provider] = mediaType, id
		}
		return t, nil
	})
	if err != nil {
		return nil, fmt.Errorf("listing requested titles: %w", err)
	}
	return slices.DeleteFunc(titles, func(t *title) bool { return !Tracked(t.request.GetMediaType()) }), nil
}

// page compares a page of titles and saves what changed.
func (w *Watcher) page(ctx context.Context, owner requestsystem.Owner, claim string, titles []*title, now, since time.Time) (int, error) {
	changed, tell, err := w.compare(ctx, owner, titles, now, since)
	if err != nil {
		return 0, err
	}
	return w.save(ctx, owner, claim, changed, tell)
}

// compare returns the titles whose knowledge has to be saved, brought up to
// date, and those among them the plugin has to be told about.
func (w *Watcher) compare(ctx context.Context, owner requestsystem.Owner, titles []*title, now, since time.Time) (changed, tell []*title, err error) {
	// What the plugin knows is read before what is there: another server that
	// saves in between makes this page's save fail, not go back in time.
	if err := w.load(ctx, owner, titles); err != nil {
		return nil, nil, err
	}
	present, err := w.present(ctx, titles)
	if err != nil {
		return nil, nil, err
	}
	hidden, err := w.hidden(ctx, titles, present)
	if err != nil {
		return nil, nil, err
	}
	for i, t := range titles {
		next, news := t.knowledge.compare(t.revision == 0, now, since, present[i].copies, hidden[i].copies)
		// A corrected episode list can finish a request without a file
		// arriving. Recheck existing series once after an upgrade, too.
		if t.request.GetMediaType() == mediaSeries && len(present[i].copies) > 0 &&
			(t.episodeStamp == nil || *t.episodeStamp != present[i].episodeStamp) {
			t.episodeStamp = &present[i].episodeStamp
			news = true
		}
		items := present[i].items
		if len(items) == 0 || len(next.missed) > 0 {
			// Where to go on looking while a library is disabled.
			items = slices.Compact(slices.Sorted(slices.Values(slices.Concat(items, t.items))))
		}
		if !news && t.revision > 0 && next.equal(t.knowledge) && slices.Equal(items, t.items) {
			continue
		}
		t.knowledge, t.items = next, items
		changed = append(changed, t)
		if news {
			tell = append(tell, t)
		}
	}
	return changed, tell, nil
}

// load reads what the plugin knows of these titles.
//
// Of a title seen for the first time it knows nothing, so whatever is there
// is told once: a file may have arrived between the request and this sweep.
// If a request for it was fulfilled, something was there, and its absence has
// to be told too. That is what is left after a restore or a change of plugin.
// Not so for a book, which the plugin may have delivered without the library
// ever knowing it by its IDs: that is told gone only after it was seen.
func (w *Watcher) load(ctx context.Context, owner requestsystem.Owner, titles []*title) error {
	byID := make(map[string]*title, len(titles))
	for _, t := range titles {
		byID[t.id] = t
		t.knowledge.reported = copies{}
		if t.delivered && requestsystem.LooksUp(t.request.GetMediaType()) {
			t.knowledge.reported[something] = true
		}
	}
	rows, err := w.pool.Query(ctx, `
		SELECT title, revision, content_ids, reported, arrived, missed, episode_stamp FROM request_system_library
		WHERE plugin_id = $1 AND capability_id = $2 AND title = ANY($3)`,
		owner.PluginID, owner.CapabilityID, slices.Collect(maps.Keys(byID)))
	if err != nil {
		return fmt.Errorf("reading what a request plugin knows: %w", err)
	}
	type row struct {
		ID              string
		Revision        int64
		Items, Reported []string
		Arrived, Missed []byte
		EpisodeStamp    *int64
	}
	stored, err := pgx.CollectRows(rows, pgx.RowToStructByPos[row])
	if err != nil {
		return fmt.Errorf("reading what a request plugin knows: %w", err)
	}
	for _, r := range stored {
		t := byID[r.ID]
		t.revision, t.items, t.episodeStamp = r.Revision, r.Items, r.EpisodeStamp
		reported, err := parseCopies(r.Reported)
		if err != nil {
			return err
		}
		arrived, err := parseTimes(r.Arrived)
		if err != nil {
			return err
		}
		missed, err := parseTimes(r.Missed)
		if err != nil {
			return err
		}
		t.knowledge = knowledge{reported, arrived, missed}
	}
	return nil
}

// present returns each title's items, copies and episode gaps in enabled libraries.
func (w *Watcher) present(ctx context.Context, titles []*title) ([]*holding, error) {
	requests := make([]*pluginv1.RequestTitle, len(titles))
	for i, t := range titles {
		requests[i] = t.request
	}
	holdings, err := resolve(ctx, w.pool, requests, true)
	if err != nil {
		return nil, err
	}
	return holdings, w.inspect(ctx, holdings, true)
}

// hidden returns, for titles that miss a copy, those in disabled libraries,
// among the items the title was last found as.
func (w *Watcher) hidden(ctx context.Context, titles []*title, present []*holding) ([]*holding, error) {
	if err := w.locate(ctx, titles, present); err != nil {
		return nil, err
	}
	holdings := make([]*holding, len(titles))
	for i, t := range titles {
		holdings[i] = &holding{mediaType: t.request.GetMediaType(), copies: copies{}}
		for c := range t.knowledge.reported {
			if !present[i].copies[c] {
				holdings[i].items = t.items
				break
			}
		}
	}
	if err := w.inspect(ctx, holdings, false); err != nil {
		return nil, err
	}
	for i, t := range titles {
		// Whatever is there may be what was delivered.
		if t.knowledge.reported[something] && len(holdings[i].copies) > 0 {
			holdings[i].copies[something] = true
		}
	}
	return holdings, nil
}

// locate finds the items of titles that were delivered before anyone looked
// and are not in an enabled library. Without a former look, only the title's
// own IDs lead to them.
func (w *Watcher) locate(ctx context.Context, titles []*title, present []*holding) error {
	var lost []*title
	var requests []*pluginv1.RequestTitle
	for i, t := range titles {
		if t.knowledge.reported[something] && len(present[i].copies) == 0 {
			lost, requests = append(lost, t), append(requests, t.request)
		}
	}
	if len(lost) == 0 {
		return nil
	}
	holdings, err := resolve(ctx, w.pool, requests, false)
	if err != nil {
		return err
	}
	for i, t := range lost {
		t.items = slices.Compact(slices.Sorted(slices.Values(slices.Concat(t.items, holdings[i].items))))
	}
	return nil
}

// Recheck a series when the catalog corrects a listing or an air date,
// including a premiere with no new file. The order-independent checksum
// covers every matching catalog item without loading episode rows into Go.
func (w *Watcher) episodeStamps(ctx context.Context, series []string, owners map[string][]*holding) error {
	if len(series) == 0 {
		return nil
	}
	rows, err := w.pool.Query(ctx, `
		WITH gaps AS (`+catalog.EpisodeMetadataIncompleteSQL+`)
		SELECT content_id, hashtextextended(content_id, 0) FROM gaps
		UNION ALL
		SELECT series_id, bit_xor(hashtextextended(
		  (series_id, season_number, episode_number, air_date, air_date <= current_date)::text, 0))
		FROM episodes WHERE series_id = ANY($1) AND NOT unlisted
		GROUP BY series_id`, series)
	if err != nil {
		return fmt.Errorf("checking requested episode lists: %w", err)
	}
	defer rows.Close()
	for rows.Next() {
		var item string
		var stamp int64
		if err := rows.Scan(&item, &stamp); err != nil {
			return err
		}
		for _, h := range owners[item] {
			h.episodeStamp ^= stamp
		}
	}
	return rows.Err()
}

func (w *Watcher) inspect(ctx context.Context, holdings []*holding, enabled bool) error {
	owners, series := ownersOf(holdings), itemsOf(holdings, mediaSeries)
	libraries := disabledLibraries
	if enabled {
		libraries = enabledLibraries
		if err := w.episodeStamps(ctx, series, owners); err != nil {
			return err
		}
	}
	found, err := files(ctx, w.pool, itemsOf(holdings, ""), series, libraries, catalog.AccessFilter{})
	if err != nil {
		return err
	}
	for _, file := range found {
		for _, h := range owners[file.item] {
			h.copies[file.copyOf()] = true
		}
	}
	return nil
}

// save stores the plugin's new knowledge of the changed titles and an event
// for each in tell, all or nothing. A title saved by another server since it
// was read is left as that server saved it, without an event. A sweep that lost
// its turn saves nothing: another server took over, or the plugin is no longer
// the active one and what it knew was forgotten.
func (w *Watcher) save(ctx context.Context, owner requestsystem.Owner, claim string, changed, tell []*title) (int, error) {
	if len(changed) == 0 {
		return 0, nil
	}
	type row struct {
		Title        string           `json:"title"`
		Revision     int64            `json:"revision"`
		Items        []string         `json:"items"`
		Reported     []string         `json:"reported"`
		Arrived      map[string]int64 `json:"arrived"`
		Missed       map[string]int64 `json:"missed"`
		EpisodeStamp *int64           `json:"episode_stamp"`
	}
	batch := make([]row, len(changed))
	for i, t := range changed {
		batch[i] = row{
			Title: t.id, Revision: t.revision + 1, Items: append([]string{}, t.items...),
			Reported: t.knowledge.reported.strings(), Arrived: times(t.knowledge.arrived),
			Missed: times(t.knowledge.missed), EpisodeStamp: t.episodeStamp,
		}
	}
	told := 0
	err := pgx.BeginFunc(ctx, w.pool, func(tx pgx.Tx) error {
		turn, err := tx.Exec(ctx, `
			SELECT FROM request_system_turns WHERE plugin_id = $1 AND capability_id = $2 AND sweep_claim = $3 FOR UPDATE`,
			owner.PluginID, owner.CapabilityID, claim)
		if err != nil || turn.RowsAffected() == 0 {
			return err
		}
		rows, err := tx.Query(ctx, `
			INSERT INTO request_system_library AS l (
				plugin_id, capability_id, title, revision, content_ids, reported, arrived, missed, episode_stamp)
			SELECT $1, $2, n.title, n.revision, n.items, n.reported, n.arrived, n.missed, n.episode_stamp
			FROM jsonb_to_recordset($3::jsonb) AS n(
				title text, revision bigint, items text[], reported text[], arrived jsonb, missed jsonb, episode_stamp bigint)
			ORDER BY n.title
			ON CONFLICT (plugin_id, capability_id, title) DO UPDATE
			SET revision = EXCLUDED.revision, content_ids = EXCLUDED.content_ids, reported = EXCLUDED.reported,
				arrived = EXCLUDED.arrived, missed = EXCLUDED.missed, episode_stamp = EXCLUDED.episode_stamp
			WHERE l.revision = EXCLUDED.revision - 1
			RETURNING l.title`, owner.PluginID, owner.CapabilityID, batch)
		if err != nil {
			return err
		}
		saved, err := pgx.CollectRows(rows, pgx.RowTo[string])
		if err != nil {
			return err
		}
		kept := make(map[string]bool, len(saved))
		for _, id := range saved {
			kept[id] = true
		}
		var subjects []string
		var requests []*pluginv1.RequestTitle
		for _, t := range tell {
			if kept[t.id] {
				subjects, requests = append(subjects, t.id), append(requests, t.request)
			}
		}
		told = len(subjects)
		if told == 0 {
			return nil
		}
		return events.LibraryChanged(ctx, tx, owner, subjects, requests)
	})
	if err != nil {
		return 0, fmt.Errorf("saving what a request plugin knows: %w", err)
	}
	return told, nil
}

func times(at map[copyOf]time.Time) map[string]int64 {
	out := make(map[string]int64, len(at))
	for c, t := range at {
		out[c.String()] = t.Unix()
	}
	return out
}

func parseTimes(raw []byte) (map[copyOf]time.Time, error) {
	var stored map[string]int64
	if err := json.Unmarshal(raw, &stored); err != nil {
		return nil, fmt.Errorf("stored times: %w", err)
	}
	out := make(map[copyOf]time.Time, len(stored))
	for s, at := range stored {
		c, err := parseCopy(s)
		if err != nil {
			return nil, err
		}
		out[c] = time.Unix(at, 0)
	}
	return out, nil
}
