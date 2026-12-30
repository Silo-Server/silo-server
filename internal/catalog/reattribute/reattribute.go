// Package reattribute moves per-user state (watch progress, history,
// downloads, favorites, ...) between content ids when an item is split or
// merged. It is the shared engine behind the admin split/merge endpoints and
// the metadata merge path, so both directions apply identical rules:
//
//   - Rows carrying a media_file_id are moved exactly: the file's plays belong
//     to whichever item the file now belongs to.
//   - user_watch_history has no file reference; rows are classified per
//     (user, profile) against the per-session admin_playback_history log —
//     moved when every recorded session for the source item is on moved files,
//     kept when none are, ambiguous otherwise (including when no session
//     evidence exists). HistoryMode controls what happens to ambiguous rows.
//   - Item-level intent rows (favorites, watchlist, ratings, collections,
//     dismissals) carry no signal about which title the user meant; they stay
//     on the source item unless the whole item is moving (merge) or the
//     operator chose HistoryModeMoveAll.
//
// All statements run on the caller's transaction: callers preview a split by
// running Run and rolling back.
package reattribute

import (
	"context"
	"fmt"
	"slices"
	"strings"

	"github.com/jackc/pgx/v5"

	"github.com/Silo-Server/silo-server/internal/catalog"
)

// HistoryMode selects how user_watch_history rows without decisive per-file
// evidence are handled during a file-subset move.
type HistoryMode string

const (
	// HistoryModeEvidence moves rows whose session evidence is unanimous for
	// the moved files and leaves ambiguous rows on the source item.
	HistoryModeEvidence HistoryMode = "evidence"
	// HistoryModeKeep leaves every history row on the source item (exact
	// per-file tables still move).
	HistoryModeKeep HistoryMode = "keep"
	// HistoryModeMoveAll moves every history row and the item-level intent
	// rows — for the "this item was always the other title" case.
	HistoryModeMoveAll HistoryMode = "move_all"
)

// ValidHistoryMode reports whether mode is a recognized HistoryMode.
func ValidHistoryMode(mode HistoryMode) bool {
	switch mode {
	case HistoryModeEvidence, HistoryModeKeep, HistoryModeMoveAll:
		return true
	}
	return false
}

// IDPair maps a source content id to its destination.
type IDPair struct {
	From string
	To   string
}

// Options describes one reattribution run.
type Options struct {
	// FromContentID / ToContentID are the item-level ids (movie or series).
	FromContentID string
	ToContentID   string
	// MovedFileIDs are the media_files ids moving From→To. Ignored when
	// WholeItem is set.
	MovedFileIDs []int
	// WholeItem moves all state regardless of files (the merge case).
	WholeItem bool
	// Mode controls history/intent handling in file-subset mode.
	Mode HistoryMode
	// EpisodePairs maps old→new episode content ids for series splits and
	// merges. Episode-level state always moves wholesale per pair: an episode
	// either moved or it did not.
	EpisodePairs []IDPair
}

// Report tallies what moved. Counts are rows updated per table family.
type Report struct {
	PlaybackSessionLog int `json:"playback_session_log"`
	Downloads          int `json:"downloads"`
	ProgressMoved      int `json:"progress_moved"`
	ProgressConflicts  int `json:"progress_conflicts"`
	HistoryMoved       int `json:"history_moved"`
	HistoryStayed      int `json:"history_stayed"`
	HistoryAmbiguous   int `json:"history_ambiguous"`
	IntentMoved        int `json:"intent_moved"`
	EpisodePairsMoved  int `json:"episode_pairs_moved"`

	// AmbiguousHistory samples ambiguous rows (capped) so a dry-run UI can
	// show the operator what the evidence could not decide.
	AmbiguousHistory []AmbiguousHistoryRow `json:"ambiguous_history,omitempty"`
}

// MovedUserState reports whether the run moved any watch progress, history
// or item-level intent (favorites, watchlist, ratings, ...), the state a
// profile's recommendations are built from. A nil report moved nothing.
func (r *Report) MovedUserState() bool {
	return r != nil && r.ProgressMoved+r.ProgressConflicts+r.HistoryMoved+r.IntentMoved > 0
}

// AmbiguousHistoryRow identifies one history row left behind for lack of
// decisive evidence.
type AmbiguousHistoryRow struct {
	UserID    int    `json:"user_id"`
	ProfileID string `json:"profile_id"`
	WatchedAt string `json:"watched_at"`
}

const ambiguousHistorySampleCap = 100

// Run applies the reattribution on the caller's transaction.
func Run(ctx context.Context, tx pgx.Tx, opts Options) (*Report, error) {
	if opts.FromContentID == "" || opts.ToContentID == "" || opts.FromContentID == opts.ToContentID {
		return nil, fmt.Errorf("reattribute: from/to content ids required and must differ")
	}
	if opts.Mode == "" {
		opts.Mode = HistoryModeEvidence
	}
	if !ValidHistoryMode(opts.Mode) {
		return nil, fmt.Errorf("reattribute: invalid history mode %q", opts.Mode)
	}

	// Lock the series and episode sessions together when the move will
	// update them in separate batches. A split that moves personal history
	// also needs these locks before classification, while the evidence still
	// points to the source. A removal locks sessions before personal history.
	if len(opts.EpisodePairs) > 0 || (!opts.WholeItem && opts.Mode != HistoryModeKeep) {
		wholeIDs := make([]string, 0, len(opts.EpisodePairs)+1)
		for _, pair := range opts.EpisodePairs {
			wholeIDs = append(wholeIDs, pair.From)
		}
		// Move-all can also mark removed sessions on files left behind.
		if opts.WholeItem || opts.Mode == HistoryModeMoveAll {
			wholeIDs = append(wholeIDs, opts.FromContentID)
		}
		if _, err := tx.Exec(ctx, `
			SELECT 1 FROM admin_playback_history
			WHERE media_item_id = ANY($1::text[])
			   OR (media_item_id = $2 AND media_file_id = ANY($3::bigint[]))
			ORDER BY session_id FOR NO KEY UPDATE
		`, wholeIDs, opts.FromContentID, opts.MovedFileIDs); err != nil {
			return nil, fmt.Errorf("reattribute: locking playback history: %w", err)
		}
	}

	report := &Report{}

	if opts.WholeItem {
		// Lock the source's seasons before reading which ones collections
		// hold: a member being added is then seen, and a later add waits and
		// finds no season once the caller deletes the source. Take them before
		// the first collection write, whose trigger locks the collection's
		// revision: an add locks its season first and that revision second.
		if _, err := tx.Exec(ctx, `SELECT 1 FROM seasons WHERE series_id = $1 ORDER BY content_id FOR UPDATE`, opts.FromContentID); err != nil {
			return nil, fmt.Errorf("reattribute: locking seasons: %w", err)
		}
		if err := movePairs(ctx, tx, []IDPair{{From: opts.FromContentID, To: opts.ToContentID}}, report); err != nil {
			return nil, err
		}
		moved, err := moveCollectionSeasons(ctx, tx, opts.FromContentID, opts.ToContentID)
		if err != nil {
			return nil, err
		}
		report.IntentMoved += moved
	} else {
		if err := moveFileSubset(ctx, tx, opts, report); err != nil {
			return nil, err
		}
	}

	if len(opts.EpisodePairs) > 0 {
		episodeReport := &Report{}
		if err := movePairs(ctx, tx, opts.EpisodePairs, episodeReport); err != nil {
			return nil, err
		}
		report.PlaybackSessionLog += episodeReport.PlaybackSessionLog
		report.Downloads += episodeReport.Downloads
		report.ProgressMoved += episodeReport.ProgressMoved
		report.ProgressConflicts += episodeReport.ProgressConflicts
		report.HistoryMoved += episodeReport.HistoryMoved
		report.IntentMoved += episodeReport.IntentMoved
		report.EpisodePairsMoved = len(opts.EpisodePairs)
	}

	return report, nil
}

// A whole-series rebind can delete the source series and its seasons.
// Move selected seasons to existing counterparts before the cascade. A
// file split or an individual episode move leaves the season in place.
func moveCollectionSeasons(ctx context.Context, tx pgx.Tx, from, to string) (int, error) {
	var fromIDs, toIDs []string
	err := tx.QueryRow(ctx, `SELECT array_agg(src.content_id ORDER BY src.season_number),
			array_agg(dest.content_id ORDER BY src.season_number)
		FROM seasons src
		JOIN seasons dest ON dest.series_id = $2 AND dest.season_number = src.season_number
		WHERE src.series_id = $1 AND EXISTS (
			SELECT 1 FROM library_collection_items i WHERE i.season_id = src.content_id
		)`, from, to).Scan(&fromIDs, &toIDs)
	if err != nil {
		return 0, fmt.Errorf("reattribute: matching collection seasons: %w", err)
	}
	if len(fromIDs) == 0 {
		return 0, nil
	}
	return moveIntentPairs(ctx, tx, collectionItemsTable, "season_id", []string{colCollectionID}, fromIDs, toIDs)
}

// MoveLateCollectionEpisodes moves the episode members that reached a
// collection after Run moved the others. A caller that deletes the source
// series calls it right before that: locking the episodes waits for a member
// being added, which is then seen, and a later add waits and finds no episode.
// The delete takes the same locks, so taking them this late holds up episode
// writers no longer than it does.
func MoveLateCollectionEpisodes(ctx context.Context, tx pgx.Tx, seriesID string, pairs []IDPair) error {
	if _, err := tx.Exec(ctx, `SELECT 1 FROM episodes WHERE series_id = $1 ORDER BY content_id FOR UPDATE`, seriesID); err != nil {
		return fmt.Errorf("reattribute: locking episodes: %w", err)
	}
	fromIDs, toIDs := make([]string, len(pairs)), make([]string, len(pairs))
	for i, pair := range pairs {
		fromIDs[i], toIDs[i] = pair.From, pair.To
	}
	_, err := moveIntentPairs(ctx, tx, collectionItemsTable, colEpisodeID, []string{colCollectionID}, fromIDs, toIDs)
	return err
}

// pairsCTE is the shared FROM clause exposing (from_id, to_id) rows.
const pairsCTE = `(SELECT unnest($1::text[]) AS from_id, unnest($2::text[]) AS to_id) p`

// MovePlaybackHistory retains a removal on its individual sessions, without
// hiding unrelated plays at the destination. Read the source cutoff in the
// same statement that changes the item ID: a late stop may have committed
// after the split classified the profile's history. Lock sessions in the same
// order as a History removal. A nil file list moves all.
func MovePlaybackHistory(ctx context.Context, tx pgx.Tx, fromIDs, toIDs []string, fileIDs []int) (int, error) {
	tag, err := tx.Exec(ctx, `
		WITH moving AS (
			SELECT h.session_id, p.to_id
			FROM admin_playback_history h JOIN `+pairsCTE+` ON h.media_item_id = p.from_id
			WHERE $3::bigint[] IS NULL OR h.media_file_id = ANY($3)
			ORDER BY h.session_id FOR NO KEY UPDATE OF h
		)
		UPDATE admin_playback_history h
		SET media_item_id = m.to_id, history_removed = h.history_removed OR EXISTS (
		    SELECT 1 FROM user_history_hidden_items c
		    WHERE c.user_id = h.user_id AND c.profile_id = h.profile_id
		      AND c.media_item_id = h.media_item_id
		      AND h.started_at <= COALESCE(c.removed_before, c.hidden_before)
		)
		FROM moving m WHERE h.session_id = m.session_id
	`, fromIDs, toIDs, fileIDs)
	if err != nil {
		return 0, fmt.Errorf("reattribute: moving playback history: %w", err)
	}
	return int(tag.RowsAffected()), nil
}

// intentTables are the item-level rows with no per-file dimension. Each entry
// names the content-id column being remapped and the non-id PK columns used to
// detect collisions at the destination (destination wins; the duplicate source
// row is dropped). The series_id-keyed preference tables ride along so a
// series merge/split carries audio/subtitle/quality preferences with it
// (mirrors the provider-merge remap in internal/metadata/provider_id_integrity.go).
const (
	collectionItemsTable = "library_collection_items"
	colCollectionID      = "collection_id"
	colMediaItemID       = "media_item_id"
	colSeriesID          = "series_id"
	colEpisodeID         = "episode_id"
	colUserID            = "user_id"
	colProfileID         = "profile_id"
)

var intentTables = []struct {
	table    string
	idColumn string
	keyCols  []string
}{
	{"user_favorites", colMediaItemID, []string{colUserID, colProfileID}},
	{"user_watchlist", colMediaItemID, []string{colUserID, colProfileID}},
	{"user_ratings", colMediaItemID, []string{colUserID, colProfileID}},
	{"user_not_interested", colMediaItemID, []string{colUserID, colProfileID}},
	{"profile_title_allowances", "content_id", []string{colUserID, colProfileID}},
	{"user_personal_collection_items", colMediaItemID, []string{colUserID, colCollectionID, "sub_item_id"}},
	{collectionItemsTable, colMediaItemID, []string{colCollectionID}},
	// An MDBList collection can hold episodes, so an episode merge moves
	// them too.
	{collectionItemsTable, colEpisodeID, []string{colCollectionID}},
	{"custom_overlay_items", "content_id", []string{"overlay_id"}},
	{"user_home_item_dismissals", colMediaItemID, []string{colUserID, colProfileID, "surface"}},
	{historyCutoffTable, colMediaItemID, []string{colUserID, colProfileID}},
	{"user_audio_preferences", colSeriesID, []string{colUserID, colProfileID}},
	{"user_subtitle_preferences", colSeriesID, []string{colUserID, colProfileID}},
	{"user_series_playback_preferences", colSeriesID, []string{colUserID, colProfileID}},
	{"profile_series_notification_mutes", colSeriesID, []string{colUserID, colProfileID}},
}

// itemStateColumns are the columns outside intentTables through which
// movePairs moves a title's user state.
var itemStateColumns = [][2]string{
	{"admin_playback_history", colMediaItemID},
	{"user_downloads", colMediaItemID},
	{"downloads", "content_id"},
	{"downloads", colEpisodeID},
	{"user_watch_history", colMediaItemID},
	{"user_watch_progress", colMediaItemID},
	{"watch_provider_rating_items", colMediaItemID},
}

// HasUserStateSQL is an SQL condition that holds when user state MovePairs
// would move references the content id idExpr gives (a column or parameter of
// the caller's query). A caller deleting a title row checks it first: none of
// those references is a foreign key, so the state would be left pointing at
// nothing.
func HasUserStateSQL(idExpr string) string {
	refs := slices.Clone(itemStateColumns)
	for _, intent := range intentTables {
		// A library collection's members are foreign keys that cascade, so
		// they hold no row in place. A synced list adds them again at its
		// next sync; a manual collection loses them for good.
		if intent.idColumn != colSeriesID && intent.table != collectionItemsTable {
			refs = append(refs, [2]string{intent.table, intent.idColumn})
		}
	}
	conditions := make([]string, len(refs))
	for i, ref := range refs {
		conditions[i] = fmt.Sprintf("EXISTS (SELECT 1 FROM %s WHERE %s = %s)", ref[0], ref[1], idExpr)
	}
	return "(" + strings.Join(conditions, " OR ") + ")"
}

// MovePairs moves all episode-level user state for each pair on the caller's
// transaction, for episodes merged within one series (an episode order
// change finding two rows for one episode). Run covers moves between items.
// The caller then deletes the From episodes, so they are locked first: a member
// being added to a collection is seen, and a later add waits and finds none.
func MovePairs(ctx context.Context, tx pgx.Tx, pairs []IDPair) (*Report, error) {
	report := &Report{}
	if len(pairs) == 0 {
		return report, nil
	}
	from := make([]string, len(pairs))
	for i, pair := range pairs {
		from[i] = pair.From
	}
	if _, err := tx.Exec(ctx, `SELECT 1 FROM episodes WHERE content_id = ANY($1::text[]) ORDER BY content_id FOR UPDATE`, from); err != nil {
		return nil, fmt.Errorf("reattribute: locking episodes: %w", err)
	}
	if err := movePairs(ctx, tx, pairs, report); err != nil {
		return nil, err
	}
	report.EpisodePairsMoved = len(pairs)
	return report, nil
}

// movePairs moves ALL state rows for each (from,to) pair: the whole-item path
// used for merges and for per-episode moves during series splits.
func movePairs(ctx context.Context, tx pgx.Tx, pairs []IDPair, report *Report) (err error) {
	fromIDs := make([]string, 0, len(pairs))
	toIDs := make([]string, 0, len(pairs))
	for _, pair := range pairs {
		if pair.From == "" || pair.To == "" || pair.From == pair.To {
			return fmt.Errorf("reattribute: invalid id pair %q -> %q", pair.From, pair.To)
		}
		fromIDs = append(fromIDs, pair.From)
		toIDs = append(toIDs, pair.To)
	}

	sessions, err := MovePlaybackHistory(ctx, tx, fromIDs, toIDs, nil)
	if err != nil {
		return err
	}
	report.PlaybackSessionLog += sessions

	if _, err := tx.Exec(ctx, `
		UPDATE playback_start_refusals r SET media_item_id = p.to_id
		FROM `+pairsCTE+` WHERE r.media_item_id = p.from_id
	`, fromIDs, toIDs); err != nil {
		return fmt.Errorf("reattribute: playback_start_refusals pairs: %w", err)
	}

	tag, err := tx.Exec(ctx, `
		UPDATE user_downloads t SET media_item_id = p.to_id
		FROM `+pairsCTE+` WHERE t.media_item_id = p.from_id
	`, fromIDs, toIDs)
	if err != nil {
		return fmt.Errorf("reattribute: user_downloads pairs: %w", err)
	}
	report.Downloads += int(tag.RowsAffected())

	downloads, err := MoveDownloadTitles(ctx, tx, fromIDs, toIDs)
	if err != nil {
		return err
	}
	report.Downloads += downloads
	if _, err := tx.Exec(ctx, `
		UPDATE downloads t SET episode_id = p.to_id, updated_at = NOW()
		FROM `+pairsCTE+` WHERE t.episode_id = p.from_id
	`, fromIDs, toIDs); err != nil {
		return fmt.Errorf("reattribute: downloads episode pairs: %w", err)
	}

	// series_id is denormalized onto dismissals (not part of their PK), so a
	// plain sweep keeps continue-watching/next-up dismissals series-scoped.
	if _, err := tx.Exec(ctx, `
		UPDATE user_home_item_dismissals t SET series_id = p.to_id
		FROM `+pairsCTE+` WHERE t.series_id = p.from_id
	`, fromIDs, toIDs); err != nil {
		return fmt.Errorf("reattribute: dismissal series pairs: %w", err)
	}

	tag, err = tx.Exec(ctx, `
		UPDATE user_watch_history t SET media_item_id = p.to_id
		FROM `+pairsCTE+` WHERE t.media_item_id = p.from_id
	`, fromIDs, toIDs)
	if err != nil {
		return fmt.Errorf("reattribute: user_watch_history pairs: %w", err)
	}
	report.HistoryMoved += int(tag.RowsAffected())

	moved, conflicts, err := moveProgressPairs(ctx, tx, fromIDs, toIDs)
	if err != nil {
		return err
	}
	report.ProgressMoved += moved
	report.ProgressConflicts += conflicts

	for _, intent := range intentTables {
		movedRows, err := moveIntentPairs(ctx, tx, intent.table, intent.idColumn, intent.keyCols, fromIDs, toIDs)
		if err != nil {
			return err
		}
		report.IntentMoved += movedRows
	}
	droppedMoved, err := moveDroppedSeriesPairs(ctx, tx, fromIDs, toIDs)
	if err != nil {
		return err
	}
	report.IntentMoved += droppedMoved
	if err := moveRatingSyncPairs(ctx, tx, fromIDs, toIDs); err != nil {
		return err
	}
	return moveDroppedSyncPairs(ctx, tx, fromIDs, toIDs)
}

// MoveDownloadTitles moves downloads to the destination title. A device keeps
// one entry per title: a finished copy wins, then a usable one, then the
// destination's.
//
// A revoked entry never takes part. The app removes that copy only once it
// sees the entry's ID as revoked, and an administrator did not revoke the
// other copy. A revoked entry in the way therefore moves to its own ID as
// content ID, which no title has. Its old content ID could be taken again: a
// later rename onto it (see silo_rename_content_ids) deletes a colliding row.
// Registry reads and confirmations need only the device and download IDs.
func MoveDownloadTitles(ctx context.Context, tx pgx.Tx, fromIDs, toIDs []string) (int, error) {
	// Lock both rows before choosing so a concurrent status change or
	// revocation cannot change the winner before the move.
	if _, err := tx.Exec(ctx, `
		WITH conflicts AS (
			SELECT src.status = 'revoked' OR dest.status = 'revoked' AS revoked, CASE
				WHEN src.status = 'revoked' THEN src.id
				WHEN dest.status = 'revoked' THEN dest.id
				WHEN src.status = 'completed' AND dest.status <> 'completed' THEN dest.id
				WHEN src.status NOT IN ('failed', 'cancelled') AND dest.status IN ('failed', 'cancelled') THEN dest.id
				ELSE src.id
			END AS yields_id
			FROM downloads src
			JOIN `+pairsCTE+` ON src.content_id = p.from_id
			JOIN downloads dest ON dest.content_id = p.to_id
			  AND dest.device_id = src.device_id
			  AND dest.user_id = src.user_id AND dest.profile_id = src.profile_id
			  AND COALESCE(dest.episode_id, '') = COALESCE(src.episode_id, '')
			WHERE src.device_id IS NOT NULL
			ORDER BY src.id FOR UPDATE OF src, dest
		), removed AS (
			DELETE FROM downloads d USING conflicts c WHERE d.id = c.yields_id AND NOT c.revoked
		)
		UPDATE downloads d SET content_id = d.id, updated_at = NOW()
		FROM conflicts c WHERE d.id = c.yields_id AND c.revoked
	`, fromIDs, toIDs); err != nil {
		return 0, fmt.Errorf("reattribute: deduplicate managed downloads: %w", err)
	}
	tag, err := tx.Exec(ctx, `
		UPDATE downloads t SET content_id = p.to_id, updated_at = NOW()
		FROM `+pairsCTE+` WHERE t.content_id = p.from_id
	`, fromIDs, toIDs)
	if err != nil {
		return 0, fmt.Errorf("reattribute: downloads content pairs: %w", err)
	}
	return int(tag.RowsAffected()), nil
}

// moveDroppedSeriesPairs moves profile drops to the destination series. When
// the profile dropped both, the later drop wins: the earlier one may already
// have ended through watching, and keeping it would bring the merged series
// back.
func moveDroppedSeriesPairs(ctx context.Context, tx pgx.Tx, fromIDs, toIDs []string) (int, error) {
	if _, err := tx.Exec(ctx, `
		UPDATE user_dropped_series dest SET dropped_at = src.dropped_at
		FROM `+pairsCTE+`, user_dropped_series src
		WHERE src.series_id = p.from_id AND dest.series_id = p.to_id
		  AND dest.user_id = src.user_id AND dest.profile_id = src.profile_id
		  AND src.dropped_at > dest.dropped_at
	`, fromIDs, toIDs); err != nil {
		return 0, fmt.Errorf("reattribute: user_dropped_series merge: %w", err)
	}
	if _, err := tx.Exec(ctx, `
		DELETE FROM user_dropped_series src
		USING `+pairsCTE+`, user_dropped_series dest
		WHERE src.series_id = p.from_id AND dest.series_id = p.to_id
		  AND dest.user_id = src.user_id AND dest.profile_id = src.profile_id
	`, fromIDs, toIDs); err != nil {
		return 0, fmt.Errorf("reattribute: user_dropped_series dedupe: %w", err)
	}
	tag, err := tx.Exec(ctx, `
		UPDATE user_dropped_series t SET series_id = p.to_id
		FROM `+pairsCTE+` WHERE t.series_id = p.from_id
	`, fromIDs, toIDs)
	if err != nil {
		return 0, fmt.Errorf("reattribute: user_dropped_series move: %w", err)
	}
	return int(tag.RowsAffected()), nil
}

// moveDroppedSyncPairs moves watch-provider agreed drops along with the
// user_dropped_series rows they describe, on the same terms as
// moveRatingSyncPairs: the destination wins, and a moved row is unconfirmed so
// the move never reads as a provider undrop.
func moveDroppedSyncPairs(ctx context.Context, tx pgx.Tx, fromIDs, toIDs []string) error {
	if _, err := tx.Exec(ctx, `
		DELETE FROM watch_provider_dropped_items src
		USING `+pairsCTE+`, watch_provider_dropped_items dest
		WHERE src.series_id = p.from_id
		  AND dest.series_id = p.to_id
		  AND dest.connection_id = src.connection_id
	`, fromIDs, toIDs); err != nil {
		return fmt.Errorf("reattribute: watch_provider_dropped_items dedupe: %w", err)
	}
	if _, err := tx.Exec(ctx, `
		UPDATE watch_provider_dropped_items t
		SET series_id = p.to_id, remote_seen = false, provider_item_key = '', updated_at = now()
		FROM `+pairsCTE+` WHERE t.series_id = p.from_id
	`, fromIDs, toIDs); err != nil {
		return fmt.Errorf("reattribute: watch_provider_dropped_items move: %w", err)
	}
	return nil
}

// moveRatingSyncPairs moves watch-provider agreed ratings along with the
// user_ratings rows they describe; the destination's row wins a collision. A
// moved row is unconfirmed and forgets its provider key: when the destination
// is the same title the next sync reads the rating again and confirms it, and
// when it is a different title the rating is sent for that title. Either way
// the move never reads as a provider removal. The rows are not counted in
// IntentMoved, which reports user data.
func moveRatingSyncPairs(ctx context.Context, tx pgx.Tx, fromIDs, toIDs []string) error {
	if _, err := tx.Exec(ctx, `
		DELETE FROM watch_provider_rating_items src
		USING `+pairsCTE+`, watch_provider_rating_items dest
		WHERE src.media_item_id = p.from_id
		  AND dest.media_item_id = p.to_id
		  AND dest.connection_id = src.connection_id
	`, fromIDs, toIDs); err != nil {
		return fmt.Errorf("reattribute: watch_provider_rating_items dedupe: %w", err)
	}
	if _, err := tx.Exec(ctx, `
		UPDATE watch_provider_rating_items t
		SET media_item_id = p.to_id, remote_seen = false, provider_item_key = '', updated_at = now()
		FROM `+pairsCTE+` WHERE t.media_item_id = p.from_id
	`, fromIDs, toIDs); err != nil {
		return fmt.Errorf("reattribute: watch_provider_rating_items move: %w", err)
	}
	return nil
}

// moveProgressPairs moves user_watch_progress rows. PK is
// (user_id, profile_id, media_item_id); when both sides have a row for the
// same user+profile the row with the newer updated_at survives.
func moveProgressPairs(ctx context.Context, tx pgx.Tx, fromIDs, toIDs []string) (moved, conflicts int, err error) {
	if err := lockProgress(ctx, tx, fromIDs, toIDs, nil); err != nil {
		return 0, 0, err
	}
	// Source rows that lose to a same-or-newer destination row.
	tag, err := tx.Exec(ctx, `
		DELETE FROM user_watch_progress src
		USING `+pairsCTE+`, user_watch_progress dest
		WHERE src.media_item_id = p.from_id
		  AND dest.media_item_id = p.to_id
		  AND dest.user_id = src.user_id
		  AND dest.profile_id = src.profile_id
		  AND dest.updated_at >= src.updated_at
	`, fromIDs, toIDs)
	if err != nil {
		return 0, 0, fmt.Errorf("reattribute: progress source-loses dedupe: %w", err)
	}
	conflicts += int(tag.RowsAffected())

	// Destination rows that lose to a still-present newer source row.
	tag, err = tx.Exec(ctx, `
		DELETE FROM user_watch_progress dest
		USING `+pairsCTE+`, user_watch_progress src
		WHERE dest.media_item_id = p.to_id
		  AND src.media_item_id = p.from_id
		  AND src.user_id = dest.user_id
		  AND src.profile_id = dest.profile_id
		  AND src.updated_at > dest.updated_at
	`, fromIDs, toIDs)
	if err != nil {
		return 0, 0, fmt.Errorf("reattribute: progress dest-loses dedupe: %w", err)
	}
	conflicts += int(tag.RowsAffected())

	tag, err = tx.Exec(ctx, `
		UPDATE user_watch_progress t SET media_item_id = p.to_id
		FROM `+pairsCTE+` WHERE t.media_item_id = p.from_id
	`, fromIDs, toIDs)
	if err != nil {
		return 0, 0, fmt.Errorf("reattribute: progress move: %w", err)
	}
	return int(tag.RowsAffected()), conflicts, nil
}

// lockProgress locks the source rows a move takes, those last played from
// fileIDs unless it is nil, and the row of the same profile on each one's
// destination, so a save to one of them is either seen by the move or waits
// for it. A row a player first saves on the destination during the move can't
// be locked: the move never replaces it when it is newer, and fails if it
// can't keep both. Keep UNION: with UNION ALL, Postgres runs the key query again
// for every row saved while the lock waits.
func lockProgress(ctx context.Context, tx pgx.Tx, fromIDs, toIDs []string, fileIDs []int) error {
	if _, err := tx.Exec(ctx, `
		WITH src AS (
			SELECT t.user_id, t.profile_id, p.from_id, p.to_id
			FROM user_watch_progress t JOIN `+pairsCTE+` ON t.media_item_id = p.from_id
			WHERE $3::bigint[] IS NULL OR t.last_file_id = ANY($3)
		)
		SELECT 1 FROM (
			SELECT user_id, profile_id, from_id AS id FROM src UNION SELECT user_id, profile_id, to_id FROM src
		) k JOIN user_watch_progress t
			ON t.user_id = k.user_id AND t.profile_id = k.profile_id AND t.media_item_id = k.id
		ORDER BY t.user_id, t.profile_id, t.media_item_id FOR UPDATE OF t`, fromIDs, toIDs, fileIDs); err != nil {
		return fmt.Errorf("reattribute: lock progress: %w", err)
	}
	return nil
}

// moveIntentPairs moves one intent table for the pairs; on a destination
// collision the destination row wins and the source duplicate is dropped.
func moveIntentPairs(ctx context.Context, tx pgx.Tx, table, idColumn string, keyCols []string, fromIDs, toIDs []string) (int, error) {
	merged := 0
	set := idColumn + " = p.to_id"
	if table == historyCutoffTable {
		var err error
		if merged, err = MergeHistoryCutoffPairs(ctx, tx, fromIDs, toIDs); err != nil {
			return 0, err
		}
		// With no destination cutoff, carry only the watched-state cutoff.
		// Removed sessions already have their own flag. The source's listing
		// cutoff would also hide unrelated plays at the destination.
		set += ", removed_before = '-infinity'"
	}
	if table == collectionItemsTable {
		if err := catalog.AllowCollectionMemberDeletes(ctx, tx); err != nil {
			return 0, err
		}
	}
	join := ""
	for _, col := range keyCols {
		join += fmt.Sprintf(" AND dest.%s = src.%s", col, col)
	}
	// A collection's episode member references a real episode, so a pair
	// onto an ID the target series has not created yet leaves the member
	// where it is: it goes with the source episode. A synced list adds the
	// target's episode at a sync once it exists; a manual collection loses
	// the member for good.
	existingTarget := ""
	if table == collectionItemsTable && idColumn == colEpisodeID {
		existingTarget = "\n\t\t  AND EXISTS (SELECT 1 FROM episodes e WHERE e.content_id = p.to_id)"
	}
	if _, err := tx.Exec(ctx, `
		DELETE FROM `+table+` src
		USING `+pairsCTE+`, `+table+` dest
		WHERE src.`+idColumn+` = p.from_id
		  AND dest.`+idColumn+` = p.to_id`+join+`
	`, fromIDs, toIDs); err != nil {
		return 0, fmt.Errorf("reattribute: %s dedupe: %w", table, err)
	}
	tag, err := tx.Exec(ctx, `
		UPDATE `+table+` t SET `+set+`
		FROM `+pairsCTE+` WHERE t.`+idColumn+` = p.from_id`+existingTarget+`
	`, fromIDs, toIDs)
	if err != nil {
		return 0, fmt.Errorf("reattribute: %s move: %w", table, err)
	}
	return merged + int(tag.RowsAffected()), nil
}

const historyCutoffTable = "user_history_hidden_items"

// MergeHistoryCutoffPairs raises a destination's watched-state cutoff to its
// source's before the source row is dropped. History moves with its item, and
// a mark unwatched keeps plays in history, so a destination that kept only its
// own older cutoff would count the source's unmarked plays as watched. The
// listing cutoff stays the destination's: a history removal already deleted
// the source's plays behind it. It reports how many destination rows it
// raised, since a raised cutoff changes what the profile has watched.
func MergeHistoryCutoffPairs(ctx context.Context, tx pgx.Tx, fromIDs, toIDs []string) (int, error) {
	tag, err := tx.Exec(ctx, `
		UPDATE user_history_hidden_items dest
		SET hidden_before = GREATEST(dest.hidden_before, src.hidden_before),
		    removed_before = COALESCE(dest.removed_before, dest.hidden_before),
		    updated_at = GREATEST(dest.updated_at, src.updated_at)
		FROM `+pairsCTE+`, user_history_hidden_items src
		WHERE src.media_item_id = p.from_id
		  AND dest.media_item_id = p.to_id
		  AND dest.user_id = src.user_id
		  AND dest.profile_id = src.profile_id
		  AND src.hidden_before > dest.hidden_before
	`, fromIDs, toIDs)
	if err != nil {
		return 0, fmt.Errorf("reattribute: history cutoff merge: %w", err)
	}
	return int(tag.RowsAffected()), nil
}

// moveFileSubset is the split path: only the state attributable to
// MovedFileIDs follows the files to the destination item.
func moveFileSubset(ctx context.Context, tx pgx.Tx, opts Options, report *Report) error {
	if len(opts.MovedFileIDs) == 0 {
		return fmt.Errorf("reattribute: file-subset move requires moved file ids")
	}

	// Classify while the session log still points at the source item.
	if err := moveHistorySubset(ctx, tx, opts, report); err != nil {
		return err
	}

	fromIDs := []string{opts.FromContentID}
	sessions, err := MovePlaybackHistory(ctx, tx, fromIDs, []string{opts.ToContentID}, opts.MovedFileIDs)
	if err != nil {
		return err
	}
	report.PlaybackSessionLog = sessions

	if _, err := tx.Exec(ctx, `
		UPDATE playback_start_refusals SET media_item_id = $3
		WHERE media_item_id = $1 AND media_file_id = ANY($2::bigint[])
	`, opts.FromContentID, opts.MovedFileIDs, opts.ToContentID); err != nil {
		return fmt.Errorf("reattribute: playback_start_refusals subset: %w", err)
	}

	// Downloads: exact (history rows and managed offline downloads).
	tag, err := tx.Exec(ctx, `
		UPDATE user_downloads
		SET media_item_id = $3
		WHERE media_item_id = $1 AND media_file_id = ANY($2::bigint[])
	`, opts.FromContentID, opts.MovedFileIDs, opts.ToContentID)
	if err != nil {
		return fmt.Errorf("reattribute: user_downloads subset: %w", err)
	}
	report.Downloads = int(tag.RowsAffected())

	// Managed offline downloads: soft content_id, remapped per file. The
	// episode_id column re-derives via EpisodePairs in Run for series splits.
	tag, err = tx.Exec(ctx, `
		UPDATE downloads
		SET content_id = $3, updated_at = NOW()
		WHERE content_id = $1 AND media_file_id = ANY($2::bigint[])
	`, opts.FromContentID, opts.MovedFileIDs, opts.ToContentID)
	if err != nil {
		return fmt.Errorf("reattribute: downloads subset: %w", err)
	}
	report.Downloads += int(tag.RowsAffected())

	// Progress: rows whose resume point sits on a moved file follow it.
	moved, conflicts, err := moveProgressSubset(ctx, tx, opts)
	if err != nil {
		return err
	}
	report.ProgressMoved = moved
	report.ProgressConflicts = conflicts

	// Intent rows only move when the operator asserts the whole identity was
	// wrong; evidence about individual files cannot attribute intent.
	if opts.Mode == HistoryModeMoveAll {
		// The cutoff follows the user's intent, including on a partial
		// split. Retain it on removed sessions left at the original ID.
		if _, err := tx.Exec(ctx, `
			UPDATE admin_playback_history h SET history_removed = true
			FROM user_history_hidden_items c
			WHERE h.media_item_id = $1 AND NOT h.history_removed
			  AND c.user_id = h.user_id AND c.profile_id = h.profile_id
			  AND c.media_item_id = h.media_item_id
			  AND h.started_at <= COALESCE(c.removed_before, c.hidden_before)
		`, opts.FromContentID); err != nil {
			return fmt.Errorf("preserving removals on remaining files: %w", err)
		}
		for _, intent := range intentTables {
			movedRows, err := moveIntentPairs(ctx, tx, intent.table, intent.idColumn, intent.keyCols,
				[]string{opts.FromContentID}, []string{opts.ToContentID})
			if err != nil {
				return err
			}
			report.IntentMoved += movedRows
		}
		if err := moveRatingSyncPairs(ctx, tx, []string{opts.FromContentID}, []string{opts.ToContentID}); err != nil {
			return err
		}
	}
	return nil
}

func moveProgressSubset(ctx context.Context, tx pgx.Tx, opts Options) (moved, conflicts int, err error) {
	if err := lockProgress(ctx, tx, []string{opts.FromContentID}, []string{opts.ToContentID}, opts.MovedFileIDs); err != nil {
		return 0, 0, err
	}
	tag, err := tx.Exec(ctx, `
		DELETE FROM user_watch_progress src
		USING user_watch_progress dest
		WHERE src.media_item_id = $1
		  AND src.last_file_id = ANY($2::bigint[])
		  AND dest.media_item_id = $3
		  AND dest.user_id = src.user_id
		  AND dest.profile_id = src.profile_id
		  AND dest.updated_at >= src.updated_at
	`, opts.FromContentID, opts.MovedFileIDs, opts.ToContentID)
	if err != nil {
		return 0, 0, fmt.Errorf("reattribute: progress subset source-loses dedupe: %w", err)
	}
	conflicts += int(tag.RowsAffected())

	tag, err = tx.Exec(ctx, `
		DELETE FROM user_watch_progress dest
		USING user_watch_progress src
		WHERE dest.media_item_id = $3
		  AND src.media_item_id = $1
		  AND src.last_file_id = ANY($2::bigint[])
		  AND src.user_id = dest.user_id
		  AND src.profile_id = dest.profile_id
		  AND src.updated_at > dest.updated_at
	`, opts.FromContentID, opts.MovedFileIDs, opts.ToContentID)
	if err != nil {
		return 0, 0, fmt.Errorf("reattribute: progress subset dest-loses dedupe: %w", err)
	}
	conflicts += int(tag.RowsAffected())

	tag, err = tx.Exec(ctx, `
		UPDATE user_watch_progress
		SET media_item_id = $3
		WHERE media_item_id = $1 AND last_file_id = ANY($2::bigint[])
	`, opts.FromContentID, opts.MovedFileIDs, opts.ToContentID)
	if err != nil {
		return 0, 0, fmt.Errorf("reattribute: progress subset move: %w", err)
	}
	return int(tag.RowsAffected()), conflicts, nil
}

// moveHistorySubset classifies user_watch_history rows per (user, profile)
// against the admin_playback_history session log:
//
//	unanimous moved sessions → the profile's history rows move
//	unanimous stayed sessions → they stay
//	mixed or no evidence      → ambiguous (HistoryMode decides)
//
// Classification is per profile, not per row: individual history rows carry no
// file linkage, so a profile that played both halves of the split cannot have
// its rows divided truthfully — those stay behind (evidence mode) rather than
// being guessed.
func moveHistorySubset(ctx context.Context, tx pgx.Tx, opts Options, report *Report) error {
	if opts.Mode == HistoryModeMoveAll {
		tag, err := tx.Exec(ctx, `
			UPDATE user_watch_history SET media_item_id = $2 WHERE media_item_id = $1
		`, opts.FromContentID, opts.ToContentID)
		if err != nil {
			return fmt.Errorf("reattribute: history move_all: %w", err)
		}
		report.HistoryMoved = int(tag.RowsAffected())
		return nil
	}

	const evidenceCTE = `
		WITH evidence AS (
			SELECT user_id, profile_id,
			       bool_or(media_file_id = ANY($2::bigint[])) AS any_moved,
			       bool_or(NOT (media_file_id = ANY($2::bigint[]))) AS any_stayed
			FROM admin_playback_history
			WHERE media_item_id = $1
			GROUP BY user_id, profile_id
		)`

	if opts.Mode == HistoryModeEvidence {
		// The source item keeps its cutoffs for the profiles whose history
		// stays; a profile whose history moves takes its watched-state cutoff
		// along, as in MergeHistoryCutoffPairs.
		carried, err := tx.Exec(ctx, evidenceCTE+`
			INSERT INTO user_history_hidden_items (user_id, profile_id, media_item_id, hidden_before, removed_before, updated_at)
			SELECT hhi.user_id, hhi.profile_id, $3, hhi.hidden_before, '-infinity', hhi.updated_at
			FROM user_history_hidden_items hhi
			JOIN evidence e ON e.user_id = hhi.user_id AND e.profile_id = hhi.profile_id
			WHERE hhi.media_item_id = $1
			  AND e.any_moved AND NOT e.any_stayed
			ON CONFLICT (user_id, profile_id, media_item_id) DO UPDATE
			SET hidden_before = GREATEST(user_history_hidden_items.hidden_before, EXCLUDED.hidden_before),
			    removed_before = COALESCE(user_history_hidden_items.removed_before, user_history_hidden_items.hidden_before),
			    updated_at = GREATEST(user_history_hidden_items.updated_at, EXCLUDED.updated_at)
			WHERE EXCLUDED.hidden_before > user_history_hidden_items.hidden_before
		`, opts.FromContentID, opts.MovedFileIDs, opts.ToContentID)
		if err != nil {
			return fmt.Errorf("reattribute: history cutoff evidence copy: %w", err)
		}
		// A carried cutoff changes what the profile has watched even when no
		// play moves with it.
		report.IntentMoved += int(carried.RowsAffected())
		tag, err := tx.Exec(ctx, evidenceCTE+`
			UPDATE user_watch_history h
			SET media_item_id = $3
			FROM evidence e
			WHERE h.media_item_id = $1
			  AND h.user_id = e.user_id
			  AND h.profile_id = e.profile_id
			  AND e.any_moved AND NOT e.any_stayed
		`, opts.FromContentID, opts.MovedFileIDs, opts.ToContentID)
		if err != nil {
			return fmt.Errorf("reattribute: history evidence move: %w", err)
		}
		report.HistoryMoved = int(tag.RowsAffected())
	}

	// Tally what stayed and what was ambiguous (also reported in keep mode so
	// dry-runs show the evidence split the operator is overriding).
	rows, err := tx.Query(ctx, evidenceCTE+`
		SELECT h.user_id, h.profile_id, h.watched_at::text,
		       COALESCE(e.any_moved, false) AS any_moved,
		       COALESCE(e.any_stayed, false) AS any_stayed
		FROM user_watch_history h
		LEFT JOIN evidence e ON e.user_id = h.user_id AND e.profile_id = h.profile_id
		WHERE h.media_item_id = $1
	`, opts.FromContentID, opts.MovedFileIDs)
	if err != nil {
		return fmt.Errorf("reattribute: history classification tally: %w", err)
	}
	defer rows.Close()

	for rows.Next() {
		var row AmbiguousHistoryRow
		var anyMoved, anyStayed bool
		if err := rows.Scan(&row.UserID, &row.ProfileID, &row.WatchedAt, &anyMoved, &anyStayed); err != nil {
			return fmt.Errorf("reattribute: scanning history tally: %w", err)
		}
		switch {
		case anyStayed && !anyMoved:
			report.HistoryStayed++
		case anyMoved && !anyStayed:
			// Unanimous-moved rows were already moved in evidence mode; in
			// keep mode they are deliberate stay-behinds, count them stayed.
			if opts.Mode == HistoryModeKeep {
				report.HistoryStayed++
			}
		default:
			report.HistoryAmbiguous++
			if len(report.AmbiguousHistory) < ambiguousHistorySampleCap {
				report.AmbiguousHistory = append(report.AmbiguousHistory, row)
			}
		}
	}
	if err := rows.Err(); err != nil {
		return fmt.Errorf("reattribute: iterating history tally: %w", err)
	}
	return nil
}
