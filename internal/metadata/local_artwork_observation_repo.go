package metadata

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/Silo-Server/silo-server/internal/database"
	"github.com/Silo-Server/silo-server/internal/pathscope"
)

// artworkRollbackTimeout bounds closing an observation write's transaction.
const artworkRollbackTimeout = 5 * time.Second

// rollbackArtworkTx rolls tx back even after the write's context ended, but
// within its own deadline: a stalled connection must not hold the caller.
func rollbackArtworkTx(ctx context.Context, tx pgx.Tx) {
	rollbackCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), artworkRollbackTimeout)
	defer cancel()
	_ = tx.Rollback(rollbackCtx)
}

// localArtworkObservation is one library's stored view of one target: per slot,
// the candidates the library offered when a write last read it cleanly (a slot
// the library read and found empty is Known with no candidate; a slot it never
// read cleanly is absent).
type localArtworkObservation struct {
	FolderID int
	Slots    LocalArtworkView
}

// artworkCommit is what a write stores once everything it decided has been
// written: the scoped library's cleanly read slots merged into its row, the
// rows of libraries that no longer hold the target removed, and, when at most
// one library holds it, every row of the target removed.
type artworkCommit struct {
	ContentID  string
	TargetType string
	// ItemID is the item the target belongs to: itself, or a child's series.
	ItemID string
	// Folder and Slots are the scoped library's row. Slots without a clean
	// read are left out, so the row keeps what it stored for them.
	Folder int
	Slots  LocalArtworkView
	// Members are the libraries holding the target; other libraries' rows go.
	Members []int
	// DeleteAll removes every row of the target and stores nothing.
	DeleteAll bool
}

// ItemArtworkState returns the libraries holding an item and whether any
// observation of it is stored, in one query. A write that finds one library
// and no observation skips the selector.
func (r *LocalSidecarRepository) ItemArtworkState(ctx context.Context, contentID string) ([]int, bool, error) {
	var members []int32
	var hasRows bool
	err := r.pool.QueryRow(ctx, `
		SELECT COALESCE((SELECT array_agg(media_folder_id ORDER BY media_folder_id) FROM media_item_libraries WHERE content_id = $1), '{}'::int[]),
		       EXISTS (SELECT 1 FROM local_artwork_observations WHERE content_id = $1 AND target_type = 'item')`,
		contentID).Scan(&members, &hasRows)
	if err != nil {
		return nil, false, fmt.Errorf("loading artwork libraries of %s: %w", contentID, err)
	}
	folders := make([]int, len(members))
	for i, id := range members {
		folders[i] = int(id)
	}
	return folders, hasRows, nil
}

// ArtworkObservations returns every library's stored observation of a target,
// in library order.
func (r *LocalSidecarRepository) ArtworkObservations(ctx context.Context, targetType, contentID string) ([]localArtworkObservation, error) {
	rows, err := r.pool.Query(ctx, `
		SELECT media_folder_id, candidates FROM local_artwork_observations
		WHERE content_id = $1 AND target_type = $2 ORDER BY media_folder_id`, contentID, targetType)
	if err != nil {
		return nil, fmt.Errorf("loading artwork observations of %s: %w", contentID, err)
	}
	defer rows.Close()
	var out []localArtworkObservation
	for rows.Next() {
		var folderID int
		var raw []byte
		if err := rows.Scan(&folderID, &raw); err != nil {
			return nil, fmt.Errorf("scanning artwork observation of %s: %w", contentID, err)
		}
		slots, err := decodeObservedSlots(raw)
		if err != nil {
			return nil, fmt.Errorf("decoding artwork observation of %s in library %d: %w", contentID, folderID, err)
		}
		out = append(out, localArtworkObservation{FolderID: folderID, Slots: slots})
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("loading artwork observations of %s: %w", contentID, err)
	}
	return out, nil
}

// CommitArtworkObservations stores what a write decided, in one transaction. A
// slot the commit holds replaces the stored one; a slot it leaves out keeps its
// stored value. A target whose item was deleted meanwhile stores nothing.
func (r *LocalSidecarRepository) CommitArtworkObservations(ctx context.Context, commit artworkCommit) error {
	return r.CommitArtworkObservationBatch(ctx, []artworkCommit{commit})
}

// CommitArtworkObservationBatch stores the commits of one write, a series'
// seasons and episodes, in one transaction: either every child's observation
// advances or none does.
func (r *LocalSidecarRepository) CommitArtworkObservationBatch(ctx context.Context, commits []artworkCommit) error {
	if len(commits) == 0 {
		return nil
	}
	tx, err := r.pool.Begin(ctx)
	if err != nil {
		return fmt.Errorf("storing artwork observations: %w", err)
	}
	defer rollbackArtworkTx(ctx, tx)
	for _, commit := range commits {
		if err := storeArtworkObservation(ctx, tx, commit); err != nil {
			return err
		}
	}
	return tx.Commit(ctx)
}

func storeArtworkObservation(ctx context.Context, tx pgx.Tx, commit artworkCommit) error {
	if commit.DeleteAll {
		if _, err := tx.Exec(ctx, `DELETE FROM local_artwork_observations WHERE content_id = $1 AND target_type = $2`,
			commit.ContentID, commit.TargetType); err != nil {
			return fmt.Errorf("deleting artwork observations of %s: %w", commit.ContentID, err)
		}
		return nil
	}
	members := make([]int32, len(commit.Members))
	for i, id := range commit.Members {
		members[i] = int32(id) //nolint:gosec // media_folders.id is an integer column
	}
	if _, err := tx.Exec(ctx, `
		DELETE FROM local_artwork_observations
		WHERE content_id = $1 AND target_type = $2 AND NOT (media_folder_id = ANY($3::int[]))`,
		commit.ContentID, commit.TargetType, members); err != nil {
		return fmt.Errorf("deleting departed artwork observations of %s: %w", commit.ContentID, err)
	}
	encoded, err := encodeObservedSlots(commit.Slots)
	if err != nil {
		return err
	}
	if string(encoded) == "{}" {
		return nil
	}
	if _, err := tx.Exec(ctx, `
		INSERT INTO local_artwork_observations (content_id, target_type, item_id, media_folder_id, candidates)
		SELECT $1, $2, mi.content_id, $4, $5::jsonb FROM media_items mi WHERE mi.content_id = $3
		ON CONFLICT (content_id, target_type, media_folder_id) DO UPDATE SET
			item_id = EXCLUDED.item_id,
			candidates = local_artwork_observations.candidates || EXCLUDED.candidates`,
		commit.ContentID, commit.TargetType, commit.ItemID, int32(commit.Folder), string(encoded)); err != nil { //nolint:gosec // media_folders.id is an integer column
		return fmt.Errorf("storing artwork observation of %s: %w", commit.ContentID, err)
	}
	return nil
}

// artworkMemberFolders selects the libraries holding a target of each type,
// given the SQL that names the target's content ID: an item's, an episode's,
// and a season's, which are the libraries holding any of its episodes.
var artworkMemberFolders = map[string]string{
	RefreshTargetItem:    `SELECT m.media_folder_id FROM media_item_libraries m WHERE m.content_id = %[1]s`,
	RefreshTargetEpisode: `SELECT el.media_folder_id FROM episode_libraries el WHERE el.episode_id = %[1]s`,
	RefreshTargetSeason: `SELECT el.media_folder_id FROM episodes e
		JOIN episode_libraries el ON el.episode_id = e.content_id WHERE e.season_id = %[1]s`,
}

// MarkArtworkObserved settles targets of one type for a library that read
// them and offers them nothing the selector can use, as when its files name
// another title. Where two or more libraries hold a target it stores a row
// with no slot for the library, when the library has none, so the reconcile
// stops picking the target for a missing row. A departed library's row stays
// there: another holder's scan reconciles the art it may still show, and
// removes the row then. Where at most one library holds a target, no library
// can reconcile it, so every row of the target goes, as a write of a title
// one library holds leaves none.
func (r *LocalSidecarRepository) MarkArtworkObserved(ctx context.Context, folderID int, itemID, targetType string, contentIDs []string) error {
	members, ok := artworkMemberFolders[targetType]
	if !ok {
		return fmt.Errorf("recording artwork observations: unknown target type %q", targetType)
	}
	if len(contentIDs) == 0 {
		return nil
	}
	tx, err := r.pool.Begin(ctx)
	if err != nil {
		return fmt.Errorf("recording that library %d read the %ss of %s: %w", folderID, targetType, itemID, err)
	}
	defer rollbackArtworkTx(ctx, tx)
	if _, err := tx.Exec(ctx, fmt.Sprintf(`
		DELETE FROM local_artwork_observations o
		WHERE o.content_id = ANY($1::text[]) AND o.target_type = $2
		  AND (SELECT count(DISTINCT h.media_folder_id) FROM (`+members+`) h) <= 1`, "o.content_id"),
		contentIDs, targetType); err != nil {
		return fmt.Errorf("deleting artwork observations of the %ss of %s: %w", targetType, itemID, err)
	}
	if _, err := tx.Exec(ctx, fmt.Sprintf(`
		INSERT INTO local_artwork_observations (content_id, target_type, item_id, media_folder_id, candidates)
		SELECT t.content_id, $2, mi.content_id, $4, '{}'::jsonb
		FROM unnest($1::text[]) AS t(content_id) JOIN media_items mi ON mi.content_id = $3
		WHERE (SELECT count(DISTINCT h.media_folder_id) FROM (`+members+`) h) > 1
		ON CONFLICT (content_id, target_type, media_folder_id) DO NOTHING`, "t.content_id"),
		contentIDs, targetType, itemID, int32(folderID)); err != nil { //nolint:gosec // media_folders.id is an integer column
		return fmt.Errorf("recording that library %d read the %ss of %s: %w", folderID, targetType, itemID, err)
	}
	if err := tx.Commit(ctx); err != nil {
		return fmt.Errorf("recording that library %d read the %ss of %s: %w", folderID, targetType, itemID, err)
	}
	return nil
}

// childArtworkKey names one season or episode of a series.
type childArtworkKey struct {
	targetType string // RefreshTargetSeason or RefreshTargetEpisode
	contentID  string
}

// ChildArtworkState returns the seasons and episodes of a series that a write
// has to select art for: those held by two or more libraries, and those with an
// observation stored, each with the libraries holding it. A season's libraries
// are the libraries holding any of its episodes. A series whose children are
// all held by one library, with no observation, returns nothing.
func (r *LocalSidecarRepository) ChildArtworkState(ctx context.Context, seriesID string) (map[childArtworkKey][]int, error) {
	rows, err := r.pool.Query(ctx, `
		SELECT 'episode'::text, e.content_id,
		       COALESCE(array_agg(el.media_folder_id) FILTER (WHERE el.media_folder_id IS NOT NULL), '{}'::int[])
		FROM episodes e
		LEFT JOIN episode_libraries el ON el.episode_id = e.content_id
		WHERE e.series_id = $1
		GROUP BY e.content_id
		HAVING count(el.media_folder_id) > 1
		    OR EXISTS (SELECT 1 FROM local_artwork_observations o WHERE o.content_id = e.content_id AND o.target_type = 'episode')
		UNION ALL
		SELECT 'season'::text, s.content_id,
		       COALESCE(array_agg(DISTINCT el.media_folder_id) FILTER (WHERE el.media_folder_id IS NOT NULL), '{}'::int[])
		FROM seasons s
		LEFT JOIN episodes e ON e.season_id = s.content_id
		LEFT JOIN episode_libraries el ON el.episode_id = e.content_id
		WHERE s.series_id = $1
		GROUP BY s.content_id
		HAVING count(DISTINCT el.media_folder_id) > 1
		    OR EXISTS (SELECT 1 FROM local_artwork_observations o WHERE o.content_id = s.content_id AND o.target_type = 'season')`,
		seriesID)
	if err != nil {
		return nil, fmt.Errorf("loading artwork libraries of the children of %s: %w", seriesID, err)
	}
	defer rows.Close()
	state := make(map[childArtworkKey][]int)
	for rows.Next() {
		var targetType, contentID string
		var folders []int32
		if err := rows.Scan(&targetType, &contentID, &folders); err != nil {
			return nil, fmt.Errorf("scanning artwork libraries of the children of %s: %w", seriesID, err)
		}
		members := make([]int, len(folders))
		for i, id := range folders {
			members[i] = int(id)
		}
		slices.Sort(members)
		state[childArtworkKey{targetType: targetType, contentID: contentID}] = members
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("loading artwork libraries of the children of %s: %w", seriesID, err)
	}
	return state, nil
}

// ChildArtworkObservations returns every library's stored observation of each
// season and episode of a series.
func (r *LocalSidecarRepository) ChildArtworkObservations(ctx context.Context, seriesID string) (map[childArtworkKey]map[int]LocalArtworkView, error) {
	rows, err := r.pool.Query(ctx, `
		SELECT target_type, content_id, media_folder_id, candidates FROM local_artwork_observations
		WHERE item_id = $1 AND target_type IN ('season', 'episode')`, seriesID)
	if err != nil {
		return nil, fmt.Errorf("loading artwork observations of the children of %s: %w", seriesID, err)
	}
	defer rows.Close()
	out := make(map[childArtworkKey]map[int]LocalArtworkView)
	for rows.Next() {
		var targetType, contentID string
		var folderID int
		var raw []byte
		if err := rows.Scan(&targetType, &contentID, &folderID, &raw); err != nil {
			return nil, fmt.Errorf("scanning artwork observation of a child of %s: %w", seriesID, err)
		}
		slots, err := decodeObservedSlots(raw)
		if err != nil {
			return nil, fmt.Errorf("decoding artwork observation of %s in library %d: %w", contentID, folderID, err)
		}
		key := childArtworkKey{targetType: targetType, contentID: contentID}
		if out[key] == nil {
			out[key] = make(map[int]LocalArtworkView)
		}
		out[key][folderID] = slots
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("loading artwork observations of the children of %s: %w", seriesID, err)
	}
	return out, nil
}

// reconcileQuery asks for the targets of one type that a scan of a library
// should reconcile.
type reconcileQuery struct {
	FolderID   int
	ScopePath  string
	TargetType string
	// ItemTypes are the item types the library takes local metadata for; only
	// an item query reads them.
	ItemTypes []string
	// Seed orders the targets by md5(content ID + Seed), so a different seed
	// rotates which targets a limited batch holds.
	Seed  string
	Limit int
}

// reconcileTarget is a season, episode or item to reconcile.
type reconcileTarget struct {
	ContentID string
	// ItemID is the item the target belongs to: itself, or a season's or
	// episode's series.
	ItemID string
}

// ReconcileMayFindTargets reports whether ReconcileTargets can find anything
// for the scanned titles: a title the library holds has a stored observation (its own, or a
// departed library's, or one of its seasons' or episodes'), or another library
// holds a title it holds. A shared season or episode needs no check of its
// own, since both libraries then hold its series. If the scanned titles share
// no libraries and have no observations, skip the three target queries.
func (r *LocalSidecarRepository) ReconcileMayFindTargets(ctx context.Context, folderID int, contentIDs []string) (bool, error) {
	var may bool
	args := database.PlanPerRunArgs(r.pool, []any{folderID, contentIDs})
	err := r.pool.QueryRow(ctx, `
		SELECT EXISTS (SELECT 1 FROM media_item_libraries a
		        JOIN local_artwork_observations o ON o.item_id = a.content_id
		        WHERE a.media_folder_id = $1 AND a.content_id = ANY($2::text[]))
		    OR EXISTS (SELECT 1 FROM media_item_libraries a
		        JOIN media_item_libraries b ON b.content_id = a.content_id AND b.media_folder_id <> a.media_folder_id
		        WHERE a.media_folder_id = $1 AND a.content_id = ANY($2::text[]))`, args...).Scan(&may)
	if err != nil {
		return false, fmt.Errorf("checking for artwork to reconcile in library %d: %w", folderID, err)
	}
	return may, nil
}

// ReconcileTargets returns, at most Limit and in seed order, the targets of one
// type with a file of the library in scope, held by the library, for which
// either the library has no observation while two or more libraries hold the
// target, or the observation of a library that no longer holds it remains.
func (r *LocalSidecarRepository) ReconcileTargets(ctx context.Context, q reconcileQuery) ([]reconcileTarget, error) {
	// $1 is the library, $2 the seed and $3 the limit. An item query takes its
	// types as $4; the scope's clauses follow.
	args := []any{q.FolderID, q.Seed, q.Limit}
	if q.TargetType == RefreshTargetItem {
		args = append(args, q.ItemTypes)
	}
	clauses, scopeArgs := pathscope.RangeCoverageClauses("mf.file_path", []string{q.ScopePath}, len(args)+1)
	scope := strings.Join(clauses, " OR ")
	args = append(args, scopeArgs...)
	var query string
	switch q.TargetType {
	case RefreshTargetItem:
		query = `
			WITH scoped AS (
				SELECT DISTINCT mf.content_id FROM media_files mf
				WHERE mf.media_folder_id = $1 AND mf.content_id IS NOT NULL AND mf.missing_since IS NULL AND mf.extra_id IS NULL
				  AND (` + scope + `)
			)
			SELECT mi.content_id, mi.content_id FROM scoped
			JOIN media_items mi ON mi.content_id = scoped.content_id AND mi.status = 'matched' AND mi.type = ANY($4::text[])
			WHERE EXISTS (SELECT 1 FROM media_item_libraries m WHERE m.content_id = mi.content_id AND m.media_folder_id = $1)
			  AND (
			    ((SELECT count(*) FROM media_item_libraries m WHERE m.content_id = mi.content_id) > 1
			      AND NOT EXISTS (SELECT 1 FROM local_artwork_observations o
			        WHERE o.content_id = mi.content_id AND o.target_type = 'item' AND o.media_folder_id = $1))
			    OR EXISTS (SELECT 1 FROM local_artwork_observations o
			        WHERE o.content_id = mi.content_id AND o.target_type = 'item'
			          AND NOT EXISTS (SELECT 1 FROM media_item_libraries m
			            WHERE m.content_id = o.content_id AND m.media_folder_id = o.media_folder_id))
			  )
			ORDER BY md5(mi.content_id || $2) LIMIT $3`
	// The season and episode queries read their targets from members alone.
	// Joining it back to scoped lets a plan that expects one scoped row run the
	// aggregate once per scoped row, which grows with the square of the scope.
	// Nothing joins members after its filter either: PostgreSQL expects a few
	// rows there even when thousands pass, and can then compare each with every
	// title. So scoped checks that the series is matched.
	case RefreshTargetSeason:
		query = `
			WITH scoped AS (
				SELECT DISTINCT e.season_id AS content_id, e.series_id AS item_id
				FROM media_files mf JOIN episodes e ON e.content_id = mf.episode_id
				JOIN media_items mi ON mi.content_id = e.series_id AND mi.status = 'matched'
				WHERE mf.media_folder_id = $1 AND mf.missing_since IS NULL AND mf.extra_id IS NULL AND e.season_id IS NOT NULL
				  AND (` + scope + `)
			), members AS (
				SELECT scoped.content_id, scoped.item_id, array_agg(DISTINCT el.media_folder_id) AS folders FROM scoped
				JOIN episodes e ON e.season_id = scoped.content_id
				JOIN episode_libraries el ON el.episode_id = e.content_id
				GROUP BY scoped.content_id, scoped.item_id
			)
			SELECT members.content_id, members.item_id FROM members
			WHERE $1 = ANY(members.folders)
			  AND (
			    (cardinality(members.folders) > 1
			      AND NOT EXISTS (SELECT 1 FROM local_artwork_observations o
			        WHERE o.content_id = members.content_id AND o.target_type = 'season' AND o.media_folder_id = $1))
			    OR EXISTS (SELECT 1 FROM local_artwork_observations o
			        WHERE o.content_id = members.content_id AND o.target_type = 'season'
			          AND NOT (o.media_folder_id = ANY(members.folders)))
			  )
			ORDER BY md5(members.content_id || $2) LIMIT $3`
	case RefreshTargetEpisode:
		query = `
			WITH scoped AS (
				SELECT DISTINCT e.content_id, e.series_id AS item_id
				FROM media_files mf JOIN episodes e ON e.content_id = mf.episode_id
				JOIN media_items mi ON mi.content_id = e.series_id AND mi.status = 'matched'
				WHERE mf.media_folder_id = $1 AND mf.missing_since IS NULL AND mf.extra_id IS NULL
				  AND (` + scope + `)
			), members AS (
				SELECT scoped.content_id, scoped.item_id, array_agg(el.media_folder_id) AS folders FROM scoped
				JOIN episode_libraries el ON el.episode_id = scoped.content_id
				GROUP BY scoped.content_id, scoped.item_id
			)
			SELECT members.content_id, members.item_id FROM members
			WHERE $1 = ANY(members.folders)
			  AND (
			    (cardinality(members.folders) > 1
			      AND NOT EXISTS (SELECT 1 FROM local_artwork_observations o
			        WHERE o.content_id = members.content_id AND o.target_type = 'episode' AND o.media_folder_id = $1))
			    OR EXISTS (SELECT 1 FROM local_artwork_observations o
			        WHERE o.content_id = members.content_id AND o.target_type = 'episode'
			          AND NOT (o.media_folder_id = ANY(members.folders)))
			  )
			ORDER BY md5(members.content_id || $2) LIMIT $3`
	default:
		return nil, fmt.Errorf("reconciling artwork: unknown target type %q", q.TargetType)
	}
	// Planned for each run: the scope is one folder on one check and a whole
	// library on the next, and a prepared statement's generic plan, which
	// PostgreSQL takes after five runs, did not finish a whole-library season
	// or episode query on a 100,000-episode library within 180 s.
	rows, err := r.pool.Query(ctx, query, database.PlanPerRunArgs(r.pool, args)...)
	if err != nil {
		return nil, fmt.Errorf("listing %ss to reconcile in library %d: %w", q.TargetType, q.FolderID, err)
	}
	defer rows.Close()
	var out []reconcileTarget
	for rows.Next() {
		var target reconcileTarget
		if err := rows.Scan(&target.ContentID, &target.ItemID); err != nil {
			return nil, fmt.Errorf("scanning a %s to reconcile: %w", q.TargetType, err)
		}
		out = append(out, target)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("listing %ss to reconcile in library %d: %w", q.TargetType, q.FolderID, err)
	}
	return out, nil
}

// encodeObservedSlots writes the slots a view read cleanly: JSON null for an
// empty one, the ordered list for the backdrop slot, and the single candidate
// for any other.
func encodeObservedSlots(view LocalArtworkView) ([]byte, error) {
	out := make(map[string]any, len(view))
	for slot, observed := range view {
		switch {
		case !observed.Known:
		case len(observed.Candidates) == 0:
			out[string(slot)] = nil
		case slot == ArtworkSlotBackdrop:
			out[string(slot)] = observed.Candidates
		default:
			out[string(slot)] = observed.Candidates[0]
		}
	}
	encoded, err := json.Marshal(out)
	if err != nil {
		return nil, fmt.Errorf("encoding artwork observation: %w", err)
	}
	return encoded, nil
}

// decodeObservedSlots reads what encodeObservedSlots wrote.
func decodeObservedSlots(raw []byte) (LocalArtworkView, error) {
	var slots map[string]json.RawMessage
	if err := json.Unmarshal(raw, &slots); err != nil {
		return nil, err
	}
	view := make(LocalArtworkView, len(slots))
	for name, value := range slots {
		value = bytes.TrimSpace(value)
		observed := LocalArtworkSlot{Known: true}
		switch {
		case len(value) == 0 || string(value) == "null":
		case value[0] == '[':
			if err := json.Unmarshal(value, &observed.Candidates); err != nil {
				return nil, fmt.Errorf("slot %s: %w", name, err)
			}
		default:
			var candidate LocalArtworkCandidate
			if err := json.Unmarshal(value, &candidate); err != nil {
				return nil, fmt.Errorf("slot %s: %w", name, err)
			}
			observed.Candidates = []LocalArtworkCandidate{candidate}
		}
		view[ArtworkSlot(name)] = observed
	}
	return view, nil
}
