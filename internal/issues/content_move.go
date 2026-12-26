package issues

import (
	"context"
	"errors"
	"fmt"
	"slices"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"

	"github.com/Silo-Server/silo-server/internal/catalog/reattribute"
	"github.com/Silo-Server/silo-server/internal/contentid"
	"github.com/Silo-Server/silo-server/internal/idgen"
)

// Issues follow their title when its content ID changes. media_issues has no
// foreign key to the catalog, so every transaction that replaces a content ID
// calls one of these, or the reporters are left with a receipt for a title
// that is still in the library (docs/architecture/media-issues.md, "When a
// title's content ID changes").

// mergedIssueNote is the note on an issue closed because its reports joined
// another one. Only administrators see it: the closed issue has no reporter.
const mergedIssueNote = "Its reports joined another open issue for the same problem when Silo matched both to the same title."

// mergedTrackersReason is why a merged issue was detached, for administrators.
const mergedTrackersReason = "This issue joined one that was waiting for a different tracker, so it stays in Silo."

// MoveContentIDs moves issues along when content IDs are replaced: a rename, a
// merge, or one episode folded into another. pairs holds the titles, seasons
// and episodes with a known new ID. Any other season or episode issue of a
// moved series follows it by its number, so call this after the catalog rows
// themselves have moved, in the same transaction.
func MoveContentIDs(ctx context.Context, tx pgx.Tx, pairs []reattribute.IDPair) error {
	return moveContentIDs(ctx, tx, pairs, false)
}

// RenameContentIDs is MoveContentIDs for a title that keeps its row under a new
// ID. The row has its old title until the caller writes the new one.
func RenameContentIDs(ctx context.Context, tx pgx.Tx, pairs []reattribute.IDPair) error {
	return moveContentIDs(ctx, tx, pairs, true)
}

func moveContentIDs(ctx context.Context, tx pgx.Tx, pairs []reattribute.IDPair, renamed bool) error {
	moved := make(map[string]string, len(pairs))
	touched := make([]string, 0, 2*len(pairs))
	for _, pair := range pairs {
		moved[pair.From] = pair.To
		touched = append(touched, pair.From, pair.To)
	}
	return retarget(ctx, tx, touched, renamed, func(it movingIssue) (string, string, error) {
		series := it.seriesID
		if to, ok := moved[series]; ok {
			series = to
		}
		if to, ok := moved[it.contentID]; ok {
			var err error
			if it.kind == KindEpisode {
				// The issue may still name a series that merged away before
				// issues followed their title.
				err = tx.QueryRow(ctx, `SELECT COALESCE((SELECT series_id FROM episodes WHERE content_id = $1), $2)`, to, series).Scan(&series)
			}
			return to, series, err
		}
		if series == it.seriesID {
			return it.contentID, series, nil
		}
		contentID, err := childUnder(ctx, tx, it, series)
		return contentID, series, err
	})
}

// MoveSplitFiles moves issues along when files are split from the item from
// onto the item to: those that name a moved file, and those on an episode no
// file of the source serves any more. episodes pairs each source episode a
// moved file serves with the target's where that is known, and emptied is the
// ones among them left without a file. An issue on all versions of a movie, on a season or on
// a series doesn't say which title it meant, so it stays, as a favorite does.
func MoveSplitFiles(ctx context.Context, tx pgx.Tx, from, to string, fileIDs []int, episodes, emptied []reattribute.IDPair) error {
	episodeTo := make(map[string]string, len(episodes))
	for _, pair := range episodes {
		episodeTo[pair.From] = pair.To
	}
	return retarget(ctx, tx, []string{from, to}, false, func(it movingIssue) (string, string, error) {
		fileMoved := slices.Contains(fileIDs, it.fileID)
		switch {
		case it.kind == KindMovie && it.contentID == from && fileMoved:
			return to, "", nil
		case it.kind == KindEpisode && it.seriesID == from:
			target, ok := episodeTo[it.contentID]
			if ok && (fileMoved || slices.Contains(emptied, reattribute.IDPair{From: it.contentID, To: target})) {
				return target, to, nil
			}
		}
		return it.contentID, it.seriesID, nil
	})
}

// movingIssue is what moving an issue to another content ID needs to know.
type movingIssue struct {
	id, kind, contentID, seriesID string
	season, episode               int
	fileID                        int // 0: all versions
	category                      string
	trackerState, connectionID    string
	// inTracker is whether an outside tracker may hold a copy, which is what
	// keeps an issue with no reports (media_issue_reports_drop_orphan_issue).
	inTracker bool
	// renamed is whether the catalog may still have the old title on the
	// issue's new target (RenameContentIDs).
	renamed bool
}

const movingIssueSQL = `SELECT id, target_kind, target_content_id, COALESCE(series_content_id, ''), COALESCE(season_number, 0),
	COALESCE(episode_number, 0), COALESCE(media_file_id, 0), category, tracker_state,
	COALESCE(tracker_connection_id, ''),
	external_id <> '' OR tracker_create_attempted
	FROM media_issues `

func scanMovingIssue(row pgx.CollectableRow) (movingIssue, error) {
	var it movingIssue
	return it, row.Scan(&it.id, &it.kind, &it.contentID, &it.seriesID, &it.season, &it.episode, &it.fileID,
		&it.category, &it.trackerState, &it.connectionID, &it.inTracker)
}

// The order in which issues survive a merge. A filed issue sends no report
// again, so any report may join it. One still to file sends the words and name
// of its oldest report, so it never takes in reports from an issue that stays
// in Silo: that issue outranks it. One whose create is unanswered comes last:
// dismissed, it keeps its tracker until that create is settled, and a closed
// issue is never filed.
const (
	rankAttempted = iota
	rankToFile
	rankInSilo
	rankFiled
)

func (it movingIssue) mergeRank() int {
	switch {
	case it.trackerState == TrackerSent:
		return rankFiled
	case it.trackerState == TrackerNone || it.trackerState == TrackerDetached:
		return rankInSilo
	case it.inTracker:
		return rankAttempted
	default:
		return rankToFile
	}
}

// retarget gives every issue on the touched content IDs, or on a season or
// episode of them, the target and series that target answers. The issues are
// locked first, in id order.
func retarget(ctx context.Context, tx pgx.Tx, touched []string, renamed bool, target func(movingIssue) (contentID, seriesID string, err error)) error {
	rows, err := tx.Query(ctx, movingIssueSQL+`
		WHERE target_content_id = ANY($1::text[])
		   OR (series_content_id IS NOT NULL AND series_content_id = ANY($1::text[]))
		ORDER BY id FOR UPDATE`, touched)
	if err != nil {
		return fmt.Errorf("issues: lock issues of moved titles: %w", err)
	}
	all, err := pgx.CollectRows(rows, scanMovingIssue)
	if err != nil {
		return fmt.Errorf("issues: lock issues of moved titles: %w", err)
	}
	for _, it := range all {
		contentID, seriesID, err := target(it)
		if err != nil {
			return err
		}
		if contentID == it.contentID && seriesID == it.seriesID {
			continue
		}
		it.contentID, it.seriesID, it.renamed = contentID, seriesID, renamed
		if err := moveIssue(ctx, tx, it); err != nil {
			return err
		}
	}
	return nil
}

// moveIssue writes the issue's new target. When another open issue covers the
// same problem there, the two are merged, so that neither a report nor the
// title's move is lost to the one-open-issue rule. The database names that
// issue, so it may also be one filed since the issues were locked.
func moveIssue(ctx context.Context, tx pgx.Tx, it movingIssue) error {
	for {
		// In a savepoint, so a refused write doesn't end the caller's
		// transaction. An issue an earlier merge deleted matches no row.
		err := pgx.BeginFunc(ctx, tx, func(tx pgx.Tx) error {
			_, err := tx.Exec(ctx, `UPDATE media_issues SET target_content_id = $2, series_content_id = NULLIF($3, ''),
				revision = revision + 1, updated_at = now() WHERE id = $1`, it.id, it.contentID, it.seriesID)
			return err
		})
		var pgErr *pgconn.PgError
		if !errors.As(err, &pgErr) || pgErr.ConstraintName != "media_issues_open_key" {
			if err != nil {
				return fmt.Errorf("issues: move issue to its title's new id: %w", err)
			}
			return nil
		}
		rows, err := tx.Query(ctx, movingIssueSQL+`
			WHERE status = 'open' AND target_kind = $1 AND target_content_id = $2
			  AND COALESCE(media_file_id, 0) = $3 AND category = $4 FOR UPDATE`,
			it.kind, it.contentID, it.fileID, it.category)
		if err != nil {
			return fmt.Errorf("issues: find the issue to merge with: %w", err)
		}
		holder, err := pgx.CollectExactlyOneRow(rows, scanMovingIssue)
		if errors.Is(err, pgx.ErrNoRows) {
			continue // closed or withdrawn since
		}
		if err != nil {
			return fmt.Errorf("issues: find the issue to merge with: %w", err)
		}
		if err := mergeOpenIssues(ctx, tx, holder, it); err != nil {
			return err
		}
	}
}

// mergeOpenIssues joins the open issue it with holder, which covers the same
// problem on its new target, as if every reporter had reported it on one: the
// reports and the timeline of one move to the other. The higher mergeRank
// survives, else holder, so that no report goes to a tracker it wasn't bound
// for. The other is deleted, unless a tracker may hold a copy of it: then it is
// dismissed, which closes a copy still mirrored. Both must be locked. Comments
// still queued for a deleted issue's tracker stay in Silo.
func mergeOpenIssues(ctx context.Context, tx pgx.Tx, holder, it movingIssue) error {
	keep, drop := holder, it
	if it.mergeRank() > holder.mergeRank() {
		keep, drop = it, holder
	}
	if err := titleJoinedIssue(ctx, tx, keep, holder, it); err != nil {
		return err
	}
	for _, move := range []string{
		`UPDATE media_issue_reports SET issue_id = $1 WHERE issue_id = $2`,
		`UPDATE media_issue_activity SET issue_id = $1 WHERE issue_id = $2`,
	} {
		if _, err := tx.Exec(ctx, move, keep.id, drop.id); err != nil {
			return fmt.Errorf("issues: merge issues of one title: %w", err)
		}
	}
	if drop.inTracker {
		note := mergedIssueNote
		store := &Store{newID: idgen.NextID}
		if _, err := store.setStatusTx(ctx, tx, statusChange{
			IssueID: drop.id, From: []string{StatusOpen}, To: StatusDismissed, Note: &note, Actor: AuthorSystem,
		}); err != nil {
			return fmt.Errorf("issues: close merged issue: %w", err)
		}
	} else if _, err := tx.Exec(ctx, `DELETE FROM media_issues WHERE id = $1`, drop.id); err != nil {
		return fmt.Errorf("issues: delete merged issue: %w", err)
	}
	// Both still to file, for different trackers: the reports stay in Silo.
	// Without its connection, no answer still on its way queues it again. When
	// both have an unanswered create, a copy this one left is forgotten.
	if keep.mergeRank() < rankInSilo && keep.connectionID != drop.connectionID {
		if _, err := tx.Exec(ctx, `UPDATE media_issues SET tracker_connection_id = NULL, tracker_state = 'detached',
			next_tracker_at = NULL, last_tracker_error = $2 WHERE id = $1`, keep.id, mergedTrackersReason); err != nil {
			return fmt.Errorf("issues: detach merged issue: %w", err)
		}
		if err := cancelQueuedComments(ctx, tx, `issue_id = $1`, keep.id); err != nil {
			return err
		}
	}
	// holder may still name a series that is gone.
	if _, err := tx.Exec(ctx, `UPDATE media_issues SET series_content_id = NULLIF($2, ''), revision = revision + 1, updated_at = now()
		WHERE id = $1`, keep.id, it.seriesID); err != nil {
		return fmt.Errorf("issues: update merged issue: %w", err)
	}
	return nil
}

// A rename commits before the catalog saves the new match. Only borrow a
// destination snapshot if it describes that match. A previous correction
// can leave a different title under the same ID, even on an issue whose last
// reporter withdrew. Leave that title blank until the identity write below.
func titleJoinedIssue(ctx context.Context, tx pgx.Tx, keep, holder, it movingIssue) error {
	if it.renamed {
		anchor := it.contentID
		if it.seriesID != "" {
			anchor = it.seriesID
		}
		if provider, id, ok := contentid.ProviderAnchor(anchor); ok {
			var matches bool
			if err := tx.QueryRow(ctx, `SELECT COALESCE(provider_ids ->> $2::text, '') = $3
				AND EXISTS (SELECT 1 FROM media_issue_reports WHERE issue_id = $1)
				FROM media_issues WHERE id = $1`,
				holder.id, provider, id).Scan(&matches); err != nil {
				return fmt.Errorf("issues: check previous match: %w", err)
			}
			if !matches {
				snap := Snapshot{ProviderIDs: map[string]string{provider: id}}
				setChildNumbers(&snap, it)
				return refreshSnapshot(ctx, tx, keep.id, snap, false)
			}
		}
		if _, err := tx.Exec(ctx, `UPDATE media_issues k SET season_number = h.season_number, episode_number = h.episode_number,
			numbering = h.numbering, title_snapshot = h.title_snapshot, year_snapshot = h.year_snapshot,
			episode_title_snapshot = h.episode_title_snapshot, episode_air_date = h.episode_air_date,
			provider_ids = h.provider_ids, episode_provider_ids = h.episode_provider_ids
			FROM media_issues h WHERE k.id = $1 AND h.id = $2 AND k.id <> h.id`, keep.id, holder.id); err != nil {
			return fmt.Errorf("issues: title merged issue: %w", err)
		}
		return nil
	}
	return refreshJoinedIssue(ctx, tx, keep.id, it)
}

func setChildNumbers(snap *Snapshot, it movingIssue) {
	if it.seriesID != "" {
		snap.SeriesContentID, snap.SeasonNumber = it.seriesID, &it.season
		if it.kind == KindEpisode {
			snap.EpisodeNumber = &it.episode
		}
	}
}

func refreshJoinedIssue(ctx context.Context, tx pgx.Tx, issueID string, it movingIssue) error {
	snap, err := resolveTarget(ctx, tx, Target{Kind: it.kind, ContentID: it.contentID})
	if it.seriesID != "" && (errors.Is(err, ErrNotFound) || (err == nil && snap.SeriesContentID != it.seriesID)) {
		// No scan has found the season or episode yet: its series is there.
		snap, err = resolveTarget(ctx, tx, Target{Kind: KindSeries, ContentID: it.seriesID})
		setChildNumbers(&snap, it)
	}
	if errors.Is(err, ErrNotFound) {
		return nil
	}
	if err != nil {
		return err
	}
	return refreshSnapshot(ctx, tx, issueID, snap, false)
}

// RefreshJoinedTitles reads the values the catalog saved, after field locks
// and conflict recovery. Keep a lone report as filed unless a rename left
// its title blank. Lock in the same order as retarget.
func RefreshJoinedTitles(ctx context.Context, tx pgx.Tx, contentID string) error {
	rows, err := tx.Query(ctx, movingIssueSQL+`
		WHERE (target_content_id = $1 OR series_content_id = $1)
		  AND (title_snapshot = '' OR (target_kind = 'episode' AND episode_title_snapshot = '' AND episode_provider_ids = '{}')
		       OR EXISTS (
			SELECT 1 FROM media_issue_reports r WHERE r.issue_id = media_issues.id OFFSET 1))
		ORDER BY id FOR UPDATE`, contentID)
	if err != nil {
		return fmt.Errorf("issues: lock joined issues: %w", err)
	}
	joined, err := pgx.CollectRows(rows, scanMovingIssue)
	if err != nil {
		return fmt.Errorf("issues: read joined issues: %w", err)
	}
	for _, it := range joined {
		if err := refreshJoinedIssue(ctx, tx, it.id, it); err != nil {
			return err
		}
	}
	return nil
}

// childUnder is the content ID of a season or episode issue whose series is
// now series, when its own ID was not replaced: the ID it has while that row
// still exists, else the season with the same number, or the ID composed from
// the episode's numbers.
func childUnder(ctx context.Context, tx pgx.Tx, it movingIssue, series string) (string, error) {
	contentID := it.contentID
	var err error
	switch it.kind {
	case KindSeason:
		// A season the series has no row for goes by the ID the catalog serves
		// it under as soon as it has an episode (catalog.ParseSyntheticSeasonID).
		err = tx.QueryRow(ctx, `SELECT COALESCE(
			(SELECT content_id FROM seasons WHERE content_id = $1),
			(SELECT content_id FROM seasons WHERE series_id = $2 AND season_number = $3 LIMIT 1), $4)`,
			it.contentID, series, it.season, fmt.Sprintf("%s-S%02d", series, it.season)).Scan(&contentID)
	case KindEpisode:
		// A child moved intact keeps its ID. Otherwise wait on the ID a
		// scan will assign, unless another episode already has it. In
		// that case neither that episode nor a rescan of the old show
		// may take this report, so give the receipt an unused ID.
		composed, _ := contentid.ForEpisode(series, it.season, it.episode)
		err = tx.QueryRow(ctx, `SELECT CASE
			WHEN EXISTS (SELECT 1 FROM episodes WHERE content_id = $1 AND series_id = $2) THEN $1::text
			WHEN NOT EXISTS (SELECT 1 FROM episodes WHERE content_id = $3) THEN $3::text
			ELSE '' END`, it.contentID, series, composed).Scan(&contentID)
		if err == nil && contentID == "" {
			contentID, err = idgen.NextID()
		}
	}
	if err != nil {
		return "", fmt.Errorf("issues: find the issue's %s under its new series: %w", it.kind, err)
	}
	return contentID, nil
}
