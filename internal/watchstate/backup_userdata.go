package watchstate

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"sort"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgtype"

	"github.com/Silo-Server/silo-server/internal/backup/userdata"
	"github.com/Silo-Server/silo-server/internal/userstore"
)

// BackupData is a profile's watch history, resume progress, and history
// hides as backups and profile exports carry them (userdata.WatchHistory).
//
// Merge rules: a progress row is taken when this server has none for the
// item or the backup's is newer; a play is added unless the profile already
// has a play of the item at the same second, where a partial play does not
// stand in for a completed one; a history hide keeps the later cut-off.
// Nothing is deleted.
type BackupData struct{}

func (BackupData) ID() string { return userdata.WatchHistory }

func (BackupData) Tables() []string {
	return []string{"user_watch_history", "user_watch_progress", "user_history_hidden_items"}
}

type watchHistoryDocument struct {
	Progress []watchProgressEntry `json:"progress"`
	History  []watchPlayEntry     `json:"history"`
	Hidden   []watchHiddenEntry   `json:"hidden"`
}

type watchProgressEntry struct {
	Item             string     `json:"item"`
	Position         float64    `json:"position_seconds"`
	Duration         float64    `json:"duration_seconds"`
	Completed        bool       `json:"completed"`
	UpdatedAt        time.Time  `json:"updated_at"`
	EventAt          *time.Time `json:"event_at"`
	HideFromContinue bool       `json:"hide_from_continue"`
	// LastFileID is a file id of the source server; it is restored only
	// there.
	LastFileID     *int    `json:"last_file_id"`
	LastResolution *string `json:"last_resolution"`
	LastHDR        *bool   `json:"last_hdr"`
	LastCodecVideo *string `json:"last_codec_video"`
	LastEditionKey *string `json:"last_edition_key"`
	// LastFilePosition is the point inside LastFileID for a multipart item
	// (see userstore.WatchProgress). It is restored only with that file.
	LastFilePosition *float64 `json:"last_file_position_seconds,omitempty"`
}

type watchPlayEntry struct {
	Item      string                  `json:"item"`
	WatchedAt time.Time               `json:"watched_at"`
	Duration  *float64                `json:"duration_seconds"`
	Completed bool                    `json:"completed"`
	Source    string                  `json:"source"`
	Identity  userstore.WatchIdentity `json:"identity"`
}

// watchHiddenEntry is one history hide. Its cutoffs are timestamps as
// Postgres stores them, which includes -infinity and infinity: a mark
// unwatched stores removed_before -infinity ("nothing removed from the
// listing"). JSON spells those "-infinity" and "infinity". An export always
// writes removed_before; a legacy NULL, which means "the same as
// hidden_before", is written as that value. null on import means the same.
type watchHiddenEntry struct {
	Item          string             `json:"item"`
	HiddenBefore  pgtype.Timestamptz `json:"hidden_before"`
	UpdatedAt     time.Time          `json:"updated_at"`
	RemovedBefore pgtype.Timestamptz `json:"removed_before"`
}

// removedBefore is the hide's removed_before, reading null as the
// hidden_before it stands for.
func (e watchHiddenEntry) removedBefore() pgtype.Timestamptz {
	if !e.RemovedBefore.Valid {
		return e.HiddenBefore
	}
	return e.RemovedBefore
}

// watchHistoryWriter writes a watchHistoryDocument one entry at a time, byte
// for byte as json.Marshal writes the whole. Years of imported plays decode
// to several times their JSON, so writing one never holds them as entries.
type watchHistoryWriter struct {
	buf      bytes.Buffer
	enc      *json.Encoder
	maxBytes int
	count    int
	// lists is how many lists were begun, and entries how many entries the
	// current one has.
	lists, entries int
}

func newWatchHistoryWriter(maxBytes int) *watchHistoryWriter {
	w := &watchHistoryWriter{maxBytes: maxBytes}
	w.enc = json.NewEncoder(&w.buf)
	return w
}

// list begins the document's next list; every list of the document is
// begun, in its fields' order.
func (w *watchHistoryWriter) list(name string) {
	if w.lists == 0 {
		w.buf.WriteByte('{')
	} else {
		w.buf.WriteString("],")
	}
	w.buf.WriteString(`"` + name + `":[`)
	w.lists++
	w.entries = 0
}

// add writes an entry to the current list, refusing one that takes the
// document over its limit.
func (w *watchHistoryWriter) add(entry any) error {
	if w.entries > 0 {
		w.buf.WriteByte(',')
	}
	if err := w.enc.Encode(entry); err != nil {
		return err
	}
	w.buf.Truncate(w.buf.Len() - 1) // Encode ends each value with a newline
	w.entries++
	w.count++
	if w.maxBytes > 0 && w.buf.Len() > w.maxBytes {
		return userdata.ErrTooLarge
	}
	return nil
}

func (w *watchHistoryWriter) finish() json.RawMessage {
	w.buf.WriteString("]}")
	return w.buf.Bytes()
}

func (BackupData) Export(ctx context.Context, tx pgx.Tx, owner userdata.Owner, keep userdata.Keep) (userdata.Export, error) {
	doc := newWatchHistoryWriter(keep.MaxBytes)
	items := map[string]bool{}
	doc.list("progress")
	rows, err := tx.Query(ctx, `
		SELECT media_item_id, position_seconds, duration_seconds, completed, updated_at, event_at, hide_from_continue,
			last_file_id, last_resolution, last_hdr, last_codec_video, last_edition_key, last_file_position_seconds
		FROM user_watch_progress WHERE user_id = $1 AND profile_id = $2 ORDER BY media_item_id`, owner.UserID, owner.ProfileID)
	if err != nil {
		return userdata.Export{}, fmt.Errorf("reading watch progress: %w", err)
	}
	for rows.Next() {
		var e watchProgressEntry
		if err := rows.Scan(&e.Item, &e.Position, &e.Duration, &e.Completed, &e.UpdatedAt, &e.EventAt, &e.HideFromContinue,
			&e.LastFileID, &e.LastResolution, &e.LastHDR, &e.LastCodecVideo, &e.LastEditionKey, &e.LastFilePosition); err != nil {
			rows.Close()
			return userdata.Export{}, err
		}
		if !keep.Has(e.Item) {
			continue
		}
		if err := doc.add(e); err != nil {
			rows.Close()
			return userdata.Export{}, err
		}
		items[e.Item] = true
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return userdata.Export{}, err
	}
	doc.list("history")
	rows, err = tx.Query(ctx, `
		SELECT media_item_id, watched_at, duration_seconds, completed, source, watch_identity::text
		FROM user_watch_history WHERE user_id = $1 AND profile_id = $2 ORDER BY watched_at, id`, owner.UserID, owner.ProfileID)
	if err != nil {
		return userdata.Export{}, fmt.Errorf("reading watch history: %w", err)
	}
	for rows.Next() {
		var e watchPlayEntry
		var identity string
		if err := rows.Scan(&e.Item, &e.WatchedAt, &e.Duration, &e.Completed, &e.Source, &identity); err != nil {
			rows.Close()
			return userdata.Export{}, err
		}
		// A stored identity that no longer decodes is left out rather than
		// failing the backup: it is an archive hint, not the play itself.
		_ = json.Unmarshal([]byte(identity), &e.Identity)
		// A source the reader would refuse travels as an import, so one
		// play can never make the whole document unreadable.
		if !validWatchSource(e.Source) {
			e.Source = string(userstore.WatchHistorySourceImport)
		}
		if !keep.Has(e.Item) {
			continue
		}
		if err := doc.add(e); err != nil {
			rows.Close()
			return userdata.Export{}, err
		}
		items[e.Item] = true
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return userdata.Export{}, err
	}
	doc.list("hidden")
	rows, err = tx.Query(ctx, `
		SELECT media_item_id, hidden_before, updated_at, COALESCE(removed_before, hidden_before)
		FROM user_history_hidden_items WHERE user_id = $1 AND profile_id = $2 ORDER BY media_item_id`, owner.UserID, owner.ProfileID)
	if err != nil {
		return userdata.Export{}, fmt.Errorf("reading history hides: %w", err)
	}
	defer rows.Close()
	for rows.Next() {
		var e watchHiddenEntry
		if err := rows.Scan(&e.Item, &e.HiddenBefore, &e.UpdatedAt, &e.RemovedBefore); err != nil {
			return userdata.Export{}, err
		}
		if !keep.Has(e.Item) {
			continue
		}
		if err := doc.add(e); err != nil {
			return userdata.Export{}, err
		}
		items[e.Item] = true
	}
	if err := rows.Err(); err != nil {
		return userdata.Export{}, err
	}
	out := userdata.Export{Data: doc.finish(), Count: doc.count, Items: make([]string, 0, len(items))}
	for id := range items {
		out.Items = append(out.Items, id)
	}
	return out, nil
}

var watchSources = map[string]bool{
	string(userstore.WatchHistorySourceLegacy): true, string(userstore.WatchHistorySourceManual): true,
	string(userstore.WatchHistorySourcePlayback): true, string(userstore.WatchHistorySourceImport): true,
	string(userstore.WatchHistorySourceJellycompat): true, string(userstore.WatchHistorySourceTrakt): true,
	string(userstore.WatchHistorySourceSimkl): true, string(userstore.WatchHistorySourceMDBList): true,
}

// validWatchSource admits the fixed sources and a watch-sync plugin's,
// plugin:<installation id>:<capability id>.
func validWatchSource(source string) bool {
	if watchSources[source] {
		return true
	}
	_, _, ok := userstore.ParsePluginWatchSource(source)
	return ok
}

// importedSource is the source a play keeps here. A plugin's installation
// id is this server's own on the server that wrote the play; elsewhere it
// is mapped to the installation here that is the same plugin with the
// capability, or the play becomes an import, never pointing at another
// installation or none. The source is not part of a play's identity (item,
// second, and whether it completed), so a re-run finds the play whatever its
// source became.
func importedSource(target userdata.Target, source string) string {
	installation, capability, ok := userstore.ParsePluginWatchSource(source)
	if !ok || target.SameServer {
		return source
	}
	if local, mapped := target.MapPluginInstallation(installation, capability); mapped {
		return string(userstore.PluginWatchSource(local, capability))
	}
	return string(userstore.WatchHistorySourceImport)
}

func decodeWatchHistory(data json.RawMessage) (watchHistoryDocument, userdata.Summary, error) {
	var doc watchHistoryDocument
	if err := userdata.DecodeStrict(data, &doc); err != nil {
		return doc, userdata.Summary{}, err
	}
	n := len(doc.Progress) + len(doc.History) + len(doc.Hidden)
	if err := userdata.CheckEntries("watch history", n); err != nil {
		return doc, userdata.Summary{}, err
	}
	sum := userdata.Summary{Count: n}
	add := func(id string) error {
		if !userdata.ValidContentID(id) {
			return fmt.Errorf("watch history names an invalid item %q", id)
		}
		sum.Items = append(sum.Items, id)
		return nil
	}
	// Progress has one row per item; plays may repeat an item and a time.
	progress := userdata.Distinct{}
	for _, e := range doc.Progress {
		if err := add(e.Item); err != nil {
			return doc, sum, err
		}
		if err := progress.Add("watch progress", e.Item); err != nil {
			return doc, sum, err
		}
		if e.Position < 0 || e.Duration < 0 || e.UpdatedAt.IsZero() {
			return doc, sum, fmt.Errorf("progress of %q is not valid", e.Item)
		}
	}
	// A play at the same second of the same item is the same play (the
	// witness index keys plays this way): repeats collapse here, before
	// anything plans or writes them. A partial and a completed play in one
	// second are two plays, as live history records them (playKey).
	plays := map[string]bool{}
	history := doc.History[:0]
	for _, e := range doc.History {
		if e.WatchedAt.IsZero() || !validWatchSource(e.Source) || (e.Duration != nil && *e.Duration < 0) {
			return doc, sum, fmt.Errorf("a play of %q is not valid", e.Item)
		}
		key := playKey(e.Item, e.WatchedAt.UTC().Truncate(time.Second), e.Completed)
		if plays[key] {
			sum.Count--
			continue
		}
		plays[key] = true
		if err := add(e.Item); err != nil {
			return doc, sum, err
		}
		history = append(history, e)
	}
	doc.History = history
	hidden := userdata.Distinct{}
	for _, e := range doc.Hidden {
		if err := errors.Join(add(e.Item), hidden.Add("history hides", e.Item)); err != nil {
			return doc, sum, err
		}
		if !e.HiddenBefore.Valid {
			return doc, sum, fmt.Errorf("the history hide of %q is not valid", e.Item)
		}
	}
	return doc, sum, nil
}

// playKey names a play for de-duplication: its item, its whole second, and
// whether it completed. A partial stop and a mark played in the same second
// are both kept, so the completion survives whichever the backup lists first.
func playKey(item string, second time.Time, completed bool) string {
	return fmt.Sprintf("%s\x00%s\x00%t", item, second.Format(time.RFC3339), completed)
}

func (BackupData) Validate(data json.RawMessage) (userdata.Summary, error) {
	_, sum, err := decodeWatchHistory(data)
	return sum, err
}

// Prepare takes every profile's history lock, by profile id.
func (BackupData) Prepare(ctx context.Context, tx pgx.Tx, docs []userdata.Prepared) error {
	owners := make([]userdata.Owner, 0, len(docs))
	for _, d := range docs {
		owners = append(owners, d.Owner)
	}
	sort.Slice(owners, func(i, j int) bool {
		if owners[i].UserID != owners[j].UserID {
			return owners[i].UserID < owners[j].UserID
		}
		return owners[i].ProfileID < owners[j].ProfileID
	})
	for _, o := range owners {
		if err := userstore.LockImportedHistory(ctx, tx, o.UserID, o.ProfileID); err != nil {
			return err
		}
	}
	return nil
}

func (BackupData) Import(ctx context.Context, tx pgx.Tx, target userdata.Target, data json.RawMessage) (userdata.Result, error) {
	doc, _, err := decodeWatchHistory(data)
	if err != nil {
		return userdata.Result{}, err
	}
	var res userdata.Result
	// Plays and hides change under the lock every history writer of the
	// profile takes, so the play de-duplication and the cutoff merge below
	// cannot interleave with a mark watched or unwatched.
	if err := userstore.LockImportedHistory(ctx, tx, target.UserID, target.ProfileID); err != nil {
		return res, err
	}
	if err := importHidden(ctx, tx, target, doc.Hidden, &res); err != nil {
		return res, err
	}
	if err := importProgress(ctx, tx, target, doc.Progress, &res); err != nil {
		return res, err
	}
	if err := importPlays(ctx, tx, target, doc.History, &res); err != nil {
		return res, err
	}
	return res, nil
}

// importBatch is how many rows one import statement writes: each is one
// set-based statement over arrays, so an import of the most a document
// holds is a few hundred statements, not one per entry.
const importBatch = 5000

// maxImportedPlays bounds the plays one import adds to a profile's history:
// the newest are kept. Years of daily viewing are a few tens of thousands.
const maxImportedPlays = 100_000

func importProgress(ctx context.Context, tx pgx.Tx, target userdata.Target, entries []watchProgressEntry, res *userdata.Result) error {
	// The newest entry per local item: two source items can match one here.
	newest := map[string]watchProgressEntry{}
	var order []string
	for _, e := range entries {
		local, ok, err := target.Items.Resolve(ctx, e.Item)
		if err != nil {
			return err
		}
		if !ok {
			res.LeftOut++
			continue
		}
		if !target.SameServer {
			e.LastFileID, e.LastFilePosition = nil, nil
		}
		prev, seen := newest[local]
		if !seen {
			order = append(order, local)
		}
		if !seen || e.UpdatedAt.After(prev.UpdatedAt) {
			newest[local] = e
		}
	}
	for start := 0; start < len(order); start += importBatch {
		chunk := order[start:min(start+importBatch, len(order))]
		n := len(chunk)
		var (
			positions, durations = make([]float64, n), make([]float64, n)
			completed, hide      = make([]bool, n), make([]bool, n)
			updated              = make([]time.Time, n)
			events               = make([]*time.Time, n)
			files                = make([]*int, n)
			filePositions        = make([]*float64, n)
			resolutions, codecs  = make([]*string, n), make([]*string, n)
			editions             = make([]*string, n)
			hdr                  = make([]*bool, n)
		)
		for i, local := range chunk {
			e := newest[local]
			positions[i], durations[i], completed[i], hide[i] = e.Position, e.Duration, e.Completed, e.HideFromContinue
			updated[i], events[i], files[i] = e.UpdatedAt, e.EventAt, e.LastFileID
			filePositions[i] = e.LastFilePosition
			resolutions[i], codecs[i], editions[i], hdr[i] = e.LastResolution, e.LastCodecVideo, e.LastEditionKey, e.LastHDR
		}
		// One statement decides newer-wins against each row as committed. A
		// playback save committed before the history lock is newer and is
		// kept, and one sent later waits for the lock. A writer that skips the
		// lock, such as a played webhook, can still create a row meanwhile: it
		// is merged instead of failing.
		rows, err := tx.Query(ctx, `
			INSERT INTO user_watch_progress (user_id, profile_id, media_item_id, position_seconds, duration_seconds, completed, updated_at,
				event_at, hide_from_continue, last_file_id, last_resolution, last_hdr, last_codec_video, last_edition_key, last_file_position_seconds)
			SELECT $1, $2, u.* FROM unnest($3::text[], $4::float8[], $5::float8[], $6::bool[], $7::timestamptz[], $8::timestamptz[],
				$9::bool[], $10::int[], $11::text[], $12::bool[], $13::text[], $14::text[], $15::float8[]) AS u
			ON CONFLICT (user_id, profile_id, media_item_id) DO UPDATE SET position_seconds = EXCLUDED.position_seconds,
				duration_seconds = EXCLUDED.duration_seconds, completed = EXCLUDED.completed, updated_at = EXCLUDED.updated_at,
				event_at = EXCLUDED.event_at, hide_from_continue = EXCLUDED.hide_from_continue, last_file_id = EXCLUDED.last_file_id,
				last_resolution = EXCLUDED.last_resolution, last_hdr = EXCLUDED.last_hdr, last_codec_video = EXCLUDED.last_codec_video,
				last_edition_key = EXCLUDED.last_edition_key, last_file_position_seconds = EXCLUDED.last_file_position_seconds
			WHERE user_watch_progress.updated_at < EXCLUDED.updated_at
			RETURNING (xmax = 0)`,
			target.UserID, target.ProfileID, chunk, positions, durations, completed, updated, events, hide, files, resolutions, hdr, codecs, editions, filePositions)
		if err != nil {
			return fmt.Errorf("restoring progress: %w", err)
		}
		written, err := pgx.CollectRows(rows, pgx.RowTo[bool])
		if err != nil {
			return fmt.Errorf("restoring progress: %w", err)
		}
		for _, inserted := range written {
			if inserted {
				res.Added++
			} else {
				res.Updated++
			}
		}
		res.Unchanged += n - len(written)
	}
	return nil
}

// importedPlay is a play resolved to an item here.
type importedPlay struct {
	item string
	at   time.Time
	e    watchPlayEntry
}

// completedFirst orders a completed play before a partial one.
func completedFirst(a, b importedPlay) int {
	switch {
	case a.e.Completed == b.e.Completed:
		return 0
	case a.e.Completed:
		return -1
	}
	return 1
}

// newestPlays keeps the newest maxImportedPlays plays and counts the rest
// as left out. Newest first; within a second a completed play outranks a
// partial one, so the cap never keeps a partial play over its completion.
// It counts plays the insert then skips as already present, so Import and
// Pending both apply it before comparing with the profile's history.
func newestPlays(plays []importedPlay, res *userdata.Result) []importedPlay {
	if len(plays) <= maxImportedPlays {
		return plays
	}
	slices.SortStableFunc(plays, func(a, b importedPlay) int {
		if c := b.at.Compare(a.at); c != 0 {
			return c
		}
		return completedFirst(a, b)
	})
	res.LeftOut += len(plays) - maxImportedPlays
	res.Notes = append(res.Notes, fmt.Sprintf("Only the newest %d plays were restored; %d older ones were left out.", maxImportedPlays, len(plays)-maxImportedPlays))
	return plays[:maxImportedPlays]
}

// samePlaySQL tests whether the profile ($1, $2) already has the play of
// item at the second of at, completed or not. A row in the same second is
// the same play, except a partial row for a completion, and except a row
// the item's history hide covers when the play is after the hide's cutoff:
// that play shows and the row doesn't, as live history writes rule
// (pgstore AddHistoryIfMissing, #5567). A hidden row still stands in for a
// hidden play, so restoring a hidden play again adds nothing. The cutoff is
// the later of the profile's and backupCutoff, the backup's own hide that
// Import merges before its plays; Import passes NULL, having merged it.
// Import's insert and Pending's comparison share it, so the preview counts
// what the restore does.
func samePlaySQL(item, at, completed, backupCutoff string) string {
	// Read only for a row the index already matched.
	cutoff := fmt.Sprintf(`COALESCE(GREATEST((
				SELECT hhi.hidden_before FROM user_history_hidden_items hhi
				WHERE hhi.user_id = $1 AND hhi.profile_id = $2 AND hhi.media_item_id = %[1]s), %[2]s), '-infinity')`, item, backupCutoff)
	return fmt.Sprintf(`EXISTS (
			SELECT 1 FROM user_watch_history h
			WHERE h.user_id = $1 AND h.profile_id = $2 AND h.media_item_id = %[1]s
			  AND date_trunc('second', h.watched_at AT TIME ZONE 'UTC') = date_trunc('second', %[2]s AT TIME ZONE 'UTC')
			  -- A partial row in the second does not stand in for a completion.
			  AND (h.completed OR NOT %[3]s)
			  AND NOT (h.watched_at <= %[4]s AND %[2]s > %[4]s))`, item, at, completed, cutoff)
}

func importPlays(ctx context.Context, tx pgx.Tx, target userdata.Target, entries []watchPlayEntry, res *userdata.Result) error {
	seen := map[string]bool{}
	var plays []importedPlay
	for _, e := range entries {
		local, ok, err := target.Items.Resolve(ctx, e.Item)
		if err != nil {
			return err
		}
		if !ok {
			res.LeftOut++
			continue
		}
		// A play at the same second of the same item is the same play: the
		// witness index keys plays this way. A partial and a completed play
		// in one second are two plays (playKey).
		watchedAt := e.WatchedAt.UTC().Truncate(time.Second)
		key := playKey(local, watchedAt, e.Completed)
		if seen[key] {
			res.Unchanged++
			continue
		}
		seen[key] = true
		plays = append(plays, importedPlay{item: local, at: watchedAt, e: e})
	}
	plays = newestPlays(plays, res)
	// Partial plays go in first: a partial play is skipped when its second
	// already has any play, so a completed play inserted by an earlier batch
	// would otherwise drop its partial pair at a batch boundary.
	slices.SortStableFunc(plays, func(a, b importedPlay) int { return -completedFirst(a, b) })
	for start := 0; start < len(plays); start += importBatch {
		chunk := plays[start:min(start+importBatch, len(plays))]
		n := len(chunk)
		ids, items, sources, identities := make([]string, n), make([]string, n), make([]string, n), make([]string, n)
		watched, completed := make([]time.Time, n), make([]bool, n)
		durations := make([]*float64, n)
		for i, p := range chunk {
			identity, _ := json.Marshal(p.e.Identity) // a struct of strings and ints
			ids[i], items[i], sources[i], identities[i] = uuid.NewString(), p.item, importedSource(target, p.e.Source), string(identity)
			watched[i], completed[i], durations[i] = p.e.WatchedAt, p.e.Completed, p.e.Duration
		}
		tag, err := tx.Exec(ctx, `
			INSERT INTO user_watch_history (id, user_id, profile_id, media_item_id, watched_at, duration_seconds, completed, source, watch_identity)
			SELECT u.id, $1, $2, u.item, u.watched_at, u.duration, u.completed, u.source, u.identity::jsonb
			FROM unnest($3::text[], $4::text[], $5::timestamptz[], $6::float8[], $7::bool[], $8::text[], $9::text[])
				AS u(id, item, watched_at, duration, completed, source, identity)
			WHERE NOT `+samePlaySQL("u.item", "u.watched_at", "u.completed", "NULL::timestamptz"),
			target.UserID, target.ProfileID, ids, items, watched, durations, completed, sources, identities)
		if err != nil {
			return fmt.Errorf("restoring plays: %w", err)
		}
		res.Added += int(tag.RowsAffected())
		res.Unchanged += n - int(tag.RowsAffected())
	}
	return nil
}

// importHidden merges each history hide's two cutoffs independently, as a
// mark watched or unwatched raises them: the later hidden_before wins, and
// the later removed_before wins, reading a legacy NULL as the
// hidden_before it stands for. A hide changes when either cutoff advances.
// One local item takes the backup's last hide for it.
func importHidden(ctx context.Context, tx pgx.Tx, target userdata.Target, entries []watchHiddenEntry, res *userdata.Result) error {
	byItem := map[string]watchHiddenEntry{}
	var order []string
	for _, e := range entries {
		local, ok, err := target.Items.Resolve(ctx, e.Item)
		if err != nil {
			return err
		}
		if !ok {
			res.LeftOut++
			continue
		}
		if e.UpdatedAt.IsZero() {
			e.UpdatedAt = target.Now
		}
		prev, seen := byItem[local]
		if !seen {
			order = append(order, local)
			byItem[local] = e
			continue
		}
		// Two backup items that match one here merge as two hides would.
		res.Unchanged++
		prev.HiddenBefore = laterCutoff(prev.HiddenBefore, e.HiddenBefore)
		prev.RemovedBefore = laterCutoff(prev.removedBefore(), e.removedBefore())
		if e.UpdatedAt.After(prev.UpdatedAt) {
			prev.UpdatedAt = e.UpdatedAt
		}
		byItem[local] = prev
	}
	for start := 0; start < len(order); start += importBatch {
		chunk := order[start:min(start+importBatch, len(order))]
		n := len(chunk)
		hidden, removed := make([]pgtype.Timestamptz, n), make([]pgtype.Timestamptz, n)
		updated := make([]time.Time, n)
		for i, local := range chunk {
			e := byItem[local]
			hidden[i], removed[i], updated[i] = e.HiddenBefore, e.removedBefore(), e.UpdatedAt
		}
		rows, err := tx.Query(ctx, `
			INSERT INTO user_history_hidden_items (user_id, profile_id, media_item_id, hidden_before, removed_before, updated_at)
			SELECT $1, $2, u.* FROM unnest($3::text[], $4::timestamptz[], $5::timestamptz[], $6::timestamptz[]) AS u
			ON CONFLICT (user_id, profile_id, media_item_id) DO UPDATE SET
				hidden_before = GREATEST(user_history_hidden_items.hidden_before, EXCLUDED.hidden_before),
				removed_before = GREATEST(COALESCE(user_history_hidden_items.removed_before, user_history_hidden_items.hidden_before),
					EXCLUDED.removed_before),
				updated_at = GREATEST(user_history_hidden_items.updated_at, EXCLUDED.updated_at)
			WHERE user_history_hidden_items.hidden_before < EXCLUDED.hidden_before
			   OR COALESCE(user_history_hidden_items.removed_before, user_history_hidden_items.hidden_before) < EXCLUDED.removed_before
			RETURNING (xmax = 0)`,
			target.UserID, target.ProfileID, chunk, hidden, removed, updated)
		if err != nil {
			return fmt.Errorf("restoring history hides: %w", err)
		}
		written, err := pgx.CollectRows(rows, pgx.RowTo[bool])
		if err != nil {
			return fmt.Errorf("restoring history hides: %w", err)
		}
		for _, inserted := range written {
			if inserted {
				res.Added++
			} else {
				res.Updated++
			}
		}
		res.Unchanged += n - len(written)
	}
	return nil
}

// laterCutoff is the later of two cutoffs, with -infinity before and
// infinity after every time.
func laterCutoff(a, b pgtype.Timestamptz) pgtype.Timestamptz {
	rank := func(t pgtype.Timestamptz) int { return int(t.InfinityModifier) }
	switch {
	case !a.Valid:
		return b
	case !b.Valid:
		return a
	case rank(a) != rank(b):
		if rank(b) > rank(a) {
			return b
		}
		return a
	case b.Time.After(a.Time):
		return b
	}
	return a
}

// Pending counts what Import would do, by its rules, without writing: a
// progress row where there is none or the backup's is newer, one of the
// newest maxImportedPlays plays of an item at a second the profile has none
// (or only a partial one, for a completed play), a hide that would advance a
// cutoff. The three comparisons go to the server in one round trip, each
// one query over the whole document, and only the entries that would
// change are resolved.
func (b BackupData) Pending(ctx context.Context, tx pgx.Tx, target userdata.Target, data json.RawMessage) (userdata.Result, error) {
	compare, err := b.PreparePending(data)
	if err != nil {
		return userdata.Result{}, err
	}
	return compare(ctx, tx, target)
}

// PreparePending decodes a document for Pending; the large histories of a
// preview decode ahead of their comparison.
func (BackupData) PreparePending(data json.RawMessage) (userdata.PendingFunc, error) {
	doc, _, err := decodeWatchHistory(data)
	if err != nil {
		return nil, err
	}
	return func(ctx context.Context, tx pgx.Tx, target userdata.Target) (userdata.Result, error) {
		return pendingWatchHistory(ctx, tx, target, doc)
	}, nil
}

func pendingWatchHistory(ctx context.Context, tx pgx.Tx, target userdata.Target, doc watchHistoryDocument) (userdata.Result, error) {
	var res userdata.Result
	var batch pgx.Batch
	var parts []pendingPart
	plays, perr := pendingPlays(ctx, target, doc.History, doc.Hidden, &res)
	if perr != nil {
		return res, perr
	}
	for _, part := range []pendingPart{pendingProgress(target, doc.Progress, &res), plays, pendingHidden(target, doc.Hidden)} {
		if part.n > 0 {
			batch.Queue(part.sql, part.args...)
			parts = append(parts, part)
		}
	}
	if len(parts) == 0 {
		return res, nil
	}
	results := tx.SendBatch(ctx, &batch)
	defer func() { _ = results.Close() }()
	var changed [2][]string
	for _, part := range parts {
		rows, err := results.Query()
		added, updated, err := changedRows(rows, err)
		if err != nil {
			return res, fmt.Errorf("comparing %s: %w", part.what, err)
		}
		res.Unchanged += part.n - len(added) - len(updated)
		changed[0], changed[1] = append(changed[0], added...), append(changed[1], updated...)
	}
	if err := results.Close(); err != nil {
		return res, err
	}
	err := userdata.SettleChanged(ctx, target.Items, &res, changed[0], changed[1])
	return res, err
}

// pendingPart is one comparison query: it returns (item, added) for each
// of its n entries that would change.
type pendingPart struct {
	what string
	sql  string
	args []any
	n    int
}

// changedRows reads (item, added) rows.
func changedRows(rows pgx.Rows, err error) (added, updated []string, _ error) {
	if err != nil {
		return nil, nil, err
	}
	defer rows.Close()
	for rows.Next() {
		var item string
		var isNew bool
		if err := rows.Scan(&item, &isNew); err != nil {
			return nil, nil, err
		}
		if isNew {
			added = append(added, item)
		} else {
			updated = append(updated, item)
		}
	}
	return added, updated, rows.Err()
}

func pendingProgress(target userdata.Target, entries []watchProgressEntry, res *userdata.Result) pendingPart {
	newest := map[string]time.Time{}
	for _, e := range entries {
		if prev, seen := newest[e.Item]; !seen || e.UpdatedAt.After(prev) {
			newest[e.Item] = e.UpdatedAt
		}
	}
	res.Unchanged += len(entries) - len(newest)
	items, times := make([]string, 0, len(newest)), make([]time.Time, 0, len(newest))
	for item, at := range newest {
		items, times = append(items, item), append(times, at)
	}
	return pendingPart{what: "progress", n: len(items), args: []any{target.UserID, target.ProfileID, items, times}, sql: `
		SELECT x.item, p.media_item_id IS NULL
		FROM unnest($3::text[], $4::timestamptz[]) AS x(item, at)
		LEFT JOIN user_watch_progress p ON p.user_id = $1 AND p.profile_id = $2 AND p.media_item_id = x.item
		WHERE p.media_item_id IS NULL OR p.updated_at < x.at`}
}

func pendingPlays(ctx context.Context, target userdata.Target, entries []watchPlayEntry, hides []watchHiddenEntry, res *userdata.Result) (pendingPart, error) {
	// The backup's hide cutoff per item, which Import merges before its
	// plays. Like the rest of the comparison it goes by the backup's id: a
	// preview never matches an id to another item (pendingItems).
	backupCutoff := map[string]pgtype.Timestamptz{}
	for _, e := range hides {
		backupCutoff[e.Item] = laterCutoff(backupCutoff[e.Item], e.HiddenBefore)
	}
	seen := map[string]bool{}
	var plays []importedPlay
	for _, e := range entries {
		at := e.WatchedAt.UTC().Truncate(time.Second)
		key := playKey(e.Item, at, e.Completed)
		if seen[key] {
			res.Unchanged++
			continue
		}
		seen[key] = true
		plays = append(plays, importedPlay{item: e.Item, at: at, e: e})
	}
	if len(plays) > maxImportedPlays {
		// Import caps the plays of items it matched here, so over the cap
		// the preview matches them first too. Under it, only the plays that
		// would change are matched (SettleChanged).
		ids := make([]string, len(plays))
		for i, p := range plays {
			ids[i] = p.item
		}
		local, err := userdata.ResolveAll(ctx, target.Items, ids)
		if err != nil {
			return pendingPart{}, err
		}
		// Two backup items can match one item here. Import then keeps one
		// play per second of it, as playKey does, before the cap.
		seenLocal := map[string]bool{}
		plays = slices.DeleteFunc(plays, func(p importedPlay) bool {
			to, ok := local[p.item]
			if !ok {
				res.LeftOut++
				return true
			}
			key := playKey(to, p.at, p.e.Completed)
			if seenLocal[key] {
				res.Unchanged++
				return true
			}
			seenLocal[key] = true
			return false
		})
	}
	// Import's cap, before the comparison as there (#5566).
	plays = newestPlays(plays, res)
	items, times, completed := make([]string, len(plays)), make([]time.Time, len(plays)), make([]bool, len(plays))
	cutoffs := make([]pgtype.Timestamptz, len(plays))
	for i, p := range plays {
		// The play's own time: the hide test compares it with the cutoff.
		items[i], times[i], completed[i], cutoffs[i] = p.item, p.e.WatchedAt, p.e.Completed, backupCutoff[p.item]
	}
	// The same test Import's insert makes, on the witness index.
	return pendingPart{what: "plays", n: len(items), args: []any{target.UserID, target.ProfileID, items, times, completed, cutoffs}, sql: `
		SELECT x.item, true FROM unnest($3::text[], $4::timestamptz[], $5::bool[], $6::timestamptz[]) AS x(item, at, completed, hidden)
		WHERE NOT ` + samePlaySQL("x.item", "x.at", "x.completed", "x.hidden")}, nil
}

func pendingHidden(target userdata.Target, entries []watchHiddenEntry) pendingPart {
	items := make([]string, 0, len(entries))
	hidden, removed := make([]pgtype.Timestamptz, 0, len(entries)), make([]pgtype.Timestamptz, 0, len(entries))
	for _, e := range entries {
		items, hidden, removed = append(items, e.Item), append(hidden, e.HiddenBefore), append(removed, e.removedBefore())
	}
	return pendingPart{what: "history hides", n: len(items), args: []any{target.UserID, target.ProfileID, items, hidden, removed}, sql: `
		SELECT x.item, h.media_item_id IS NULL
		FROM unnest($3::text[], $4::timestamptz[], $5::timestamptz[]) AS x(item, hidden, removed)
		LEFT JOIN user_history_hidden_items h ON h.user_id = $1 AND h.profile_id = $2 AND h.media_item_id = x.item
		WHERE h.media_item_id IS NULL OR h.hidden_before < x.hidden OR COALESCE(h.removed_before, h.hidden_before) < x.removed`}
}
