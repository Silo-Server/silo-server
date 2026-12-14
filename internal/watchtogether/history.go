package watchtogether

import (
	"context"
	"crypto/sha256"
	"errors"
	"slices"
	"sort"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/Silo-Server/silo-server/internal/catalog"
)

// Scan the full retained set. Completed seasons without a successor are
// filtered before ResolvePicker applies its limit to visible cards.
const sharedHistoryLimit = 200

// Room snapshots contain the current roster. Shared history keeps each
// viewer's private copy of a bookmark and a stable digest for matching the
// group, with no past participant IDs or display names in the picker.
func historyGroup(members []MemberSummary) []byte {
	keys := make([]string, 0, len(members))
	for _, m := range members {
		keys = append(keys, memberKey(m))
	}
	sort.Strings(keys)
	digest := sha256.Sum256([]byte(strings.Join(keys, "\x00")))
	return digest[:]
}

func historyParticipants(state roomRuntime) []MemberSummary {
	var viewers []MemberSummary
	for _, member := range state.Members {
		if member.Connected && member.SessionID != "" && member.PlayedInRoom && !member.IgnoreWait {
			viewers = append(viewers, MemberSummary{UserID: member.UserID, ProfileID: member.ProfileID})
		}
	}
	sort.Slice(viewers, func(i, j int) bool {
		if viewers[i].UserID != viewers[j].UserID {
			return viewers[i].UserID < viewers[j].UserID
		}
		return viewers[i].ProfileID < viewers[j].ProfileID
	})
	return viewers
}

// checkpointHistory shares the transaction that commits the room change.
// When the roster changes, close the outgoing interval before another group
// starts. A solo viewer, spectator, canceled preload or failed start does not
// create joint history. The room's own Stop bookmark is independent.
func (s *Service) checkpointHistory(ctx context.Context, before Room, prior roomRuntime, after Room, current roomRuntime) error {
	op := operationFrom(ctx)
	if op == nil || s.historyScopes == nil || before.Phase != RoomPhasePlaying || before.SelectedFileID == nil ||
		before.SelectedContentID == nil || prior.UpNext != nil || prior.SelectionRevision != before.SelectionRevision {
		return nil
	}
	now := s.now().UTC()
	leaving := before.SelectionRevision != after.SelectionRevision || after.Phase != RoomPhasePlaying
	viewers := historyParticipants(prior)
	next := historyParticipants(current)
	rosterChanged := !sameViewers(viewers, next)
	if !leaving && len(viewers) < 2 && len(next) >= 2 {
		viewers = next
	}
	if len(viewers) < 2 {
		return nil
	}
	// Routine player reports arrive frequently. Only a real state change,
	// roster change or a completed interval needs an immediate write.
	force := leaving || rosterChanged || before.Generation != after.Generation
	s.mu.Lock()
	live := s.rooms[before.ID]
	recent := live != nil && now.Sub(live.lastHistoryAt) < 15*time.Second
	s.mu.Unlock()
	if !force && (recent || before.IsPaused) {
		return nil
	}
	position := expectedPosition(before, now)
	if !leaving && !rosterChanged {
		position = expectedPosition(after, now)
	}
	if !validPosition(position) {
		return nil
	}
	users := make([]int, 0, len(viewers))
	profiles := make([]string, 0, len(viewers))
	for _, viewer := range viewers {
		users = append(users, viewer.UserID)
		profiles = append(profiles, viewer.ProfileID)
	}
	// Use the group timeline even on rewind; GREATEST(position) would erase
	// deliberate rewinds. A replay of the same checkpoint keeps Hide intact.
	_, err := op.tx.Exec(ctx, `
		INSERT INTO watch_together_history AS h
		  (user_id,profile_id,unit_id,group_key,content_id,file_id,duration_seconds,position_seconds,completed,updated_at)
		SELECT m.uid, m.profile, COALESCE(e.series_id,$3),$4,$3,f.id,COALESCE(f.duration,0),$6,$7,$8
		FROM unnest($1::int[],$2::text[]) m(uid,profile)
		JOIN media_files f ON f.id=$5
		LEFT JOIN episodes e ON e.content_id=$3
		ORDER BY m.uid,m.profile
		ON CONFLICT (user_id,profile_id,unit_id,group_key) DO UPDATE
		SET content_id=EXCLUDED.content_id,file_id=EXCLUDED.file_id,duration_seconds=EXCLUDED.duration_seconds,
		    position_seconds=EXCLUDED.position_seconds,completed=EXCLUDED.completed,updated_at=EXCLUDED.updated_at,hidden=false
		WHERE h.updated_at<=EXCLUDED.updated_at AND
		      (h.content_id,h.file_id,h.position_seconds,h.completed)
		         IS DISTINCT FROM (EXCLUDED.content_id,EXCLUDED.file_id,EXCLUDED.position_seconds,EXCLUDED.completed)`,
		users, profiles, *before.SelectedContentID, historyGroup(viewers), *before.SelectedFileID, position, op.itemFinished, now)
	if err != nil {
		return err
	}
	if leaving || rosterChanged {
		// Cap each profile independently, including different rosters and
		// hidden picks. A series only needs its most recent joint episode.
		if _, err = op.tx.Exec(ctx, `
			DELETE FROM watch_together_history WHERE ctid IN (
			  SELECT stale.ctid FROM unnest($1::int[],$2::text[]) m(uid,profile)
			  CROSS JOIN LATERAL (
			    SELECT ctid FROM watch_together_history h
			    WHERE h.user_id=m.uid AND h.profile_id=m.profile
			    ORDER BY h.updated_at DESC,h.unit_id,h.group_key OFFSET $3
			  ) stale
			)`, users, profiles, sharedHistoryLimit); err != nil {
			return err
		}
	}
	if live != nil {
		afterRoomCommit(ctx, func() {
			s.mu.Lock()
			live.lastHistoryAt = now
			s.mu.Unlock()
		})
	}
	return nil
}

// The host can offer a bookmark for an explicitly chosen item. Its position
// is valid only on the same source timeline that was originally watched.
// Rank the group before testing the episode, just like the picker. Changing
// the episode must not silently switch to another group's resume point.
func (s *Service) savedBookmark(ctx context.Context, room Room, members []MemberSummary) (int, float64, error) {
	repo, ok := s.repo.(*Repository)
	if !ok || s.historyScopes == nil || room.SelectedContentID == nil {
		return 0, 0, nil
	}
	var fileID int
	var position float64
	err := repo.queryRow(ctx, `
		SELECT h.file_id,h.position_seconds FROM (
			SELECT content_id,file_id,position_seconds,duration_seconds,completed FROM watch_together_history
			WHERE user_id=$1 AND profile_id=$2 AND NOT hidden
			  AND unit_id=COALESCE((SELECT series_id FROM episodes WHERE content_id=$3),$3)
			ORDER BY (group_key=$5) DESC,updated_at DESC LIMIT 1
		) h
		JOIN media_files f ON f.id=h.file_id AND f.missing_since IS NULL AND f.duration=h.duration_seconds
		WHERE h.content_id=$3 AND ($4::int IS NULL OR h.file_id=$4) AND NOT h.completed
		  AND (f.content_id=h.content_id OR f.episode_id=h.content_id)
		  AND h.position_seconds>0 AND h.position_seconds<h.duration_seconds`,
		room.HostUserID, room.HostProfileID, *room.SelectedContentID, room.SelectedFileID, historyGroup(members)).Scan(&fileID, &position)
	if errors.Is(err, pgx.ErrNoRows) {
		return 0, 0, nil
	}
	return fileID, position, err
}

func (s *Service) sharedResume(ctx context.Context, room Room, members []MemberSummary) (float64, error) {
	_, position, err := s.savedBookmark(ctx, room, members)
	return position, err
}

type resumeSource struct {
	members []MemberSummary
	fileID  int
}

// The host's default file can differ from the one a party watched. Resolve
// the saved file against everyone's current access outside the room lock.
// The writer checks the roster and bookmark again before changing the pin.
func (s *Service) resumeSourceForStage(ctx context.Context, roomID string, host int, profile string, input SelectItemInput) (*resumeSource, error) {
	resolver, ok := s.selectionResolver.(*CatalogSelectionResolver)
	if !ok || s.historyScopes == nil {
		return nil, nil
	}
	members, err := s.ConnectedMembers(ctx, roomID, host, profile)
	if err != nil {
		return nil, err
	}
	room := Room{HostUserID: host, HostProfileID: profile, SelectedContentID: &input.ContentID, SelectedFileID: input.FileID}
	id, _, err := s.savedBookmark(ctx, room, members)
	if err != nil || id == 0 {
		return nil, err
	}
	input.FileID = &id
	lookup, cancel := context.WithTimeout(ctx, itemEndLookupTimeout)
	defer cancel()
	for _, viewer := range roomViewers(room, members) {
		detail, err := s.viewerDetail(lookup, resolver, viewer, input)
		if err != nil || detail == nil || detail.ContentID != input.ContentID || !slices.ContainsFunc(detail.Versions, func(v catalog.FileVersion) bool { return v.FileID == id && !v.Unreadable }) {
			return nil, nil
		}
	}
	return &resumeSource{members: members, fileID: id}, nil
}

// HideTogether changes only this viewer's copies. A card naming next week's
// episode still hides the series whose previous episode was completed.
func (s *Service) HideTogether(ctx context.Context, user int, profile, contentID string, hidden bool) error {
	repo, ok := s.repo.(*Repository)
	if !ok || user <= 0 || profile == "" || strings.TrimSpace(contentID) == "" {
		return ErrInvalidSelection
	}
	return repo.execHistory(ctx, `
		UPDATE watch_together_history SET hidden=$4
		WHERE user_id=$1 AND profile_id=$2
		  AND unit_id=COALESCE((SELECT series_id FROM episodes WHERE content_id=$3),$3)
		  AND hidden<>$4`, user, profile, contentID, hidden)
}

// HistoryPick names a movie or episode. A completed episode's successor
// starts at zero and has no resume bar.
type HistoryPick struct {
	ContentID string
	Position  float64
	Duration  float64
}

// SharedHistory reads a bounded page for the signed-in viewer only. A series
// with several group records prefers an exact roster, then the latest watch.
// A finale stays stored so a new episode can surface when it becomes available.
func (s *Service) SharedHistory(ctx context.Context, user int, profile string, members []MemberSummary, filter catalog.AccessFilter) ([]HistoryPick, error) {
	repo, ok := s.repo.(*Repository)
	if !ok || s.historyScopes == nil {
		return nil, nil
	}
	filterSQL, args := catalog.MediaFileAccessSQL("f", filter, []any{user, profile, historyGroup(members), sharedHistoryLimit})
	filterSQL = append(filterSQL, "f.missing_since IS NULL", "f.duration=h.duration_seconds", "h.position_seconds<h.duration_seconds",
		"(f.content_id=h.content_id OR f.episode_id=h.content_id)")
	rows, err := repo.pool.Query(ctx, `
		SELECT h.content_id,h.file_id,h.position_seconds,h.duration_seconds,h.completed
		FROM (
		  SELECT DISTINCT ON (unit_id) *
		  FROM watch_together_history
		  WHERE user_id=$1 AND profile_id=$2 AND NOT hidden
		  ORDER BY unit_id,(group_key=$3) DESC,updated_at DESC
		) h LEFT JOIN media_files f ON f.id=h.file_id
		WHERE (h.completed AND h.unit_id<>h.content_id) OR
		      (NOT h.completed AND `+strings.Join(filterSQL, " AND ")+`)
		ORDER BY (h.group_key=$3) DESC,h.updated_at DESC,h.content_id
		LIMIT $4`, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var picks []HistoryPick
	completed := map[string]int{}
	for rows.Next() {
		var item HistoryPick
		var file int
		var done bool
		if err := rows.Scan(&item.ContentID, &file, &item.Position, &item.Duration, &done); err != nil {
			return nil, err
		}
		if done {
			completed[item.ContentID] = file
		}
		picks = append(picks, item)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	next, err := catalog.NewEpisodeRepository(repo.pool).SuccessorsAfterFiles(ctx, completed, filter)
	if err != nil {
		return nil, err
	}
	out := picks[:0]
	for _, item := range picks {
		if _, done := completed[item.ContentID]; done {
			id := next[item.ContentID]
			if id == "" {
				continue
			}
			item = HistoryPick{ContentID: id}
		}
		out = append(out, item)
	}
	return out, nil
}

// PurgeProfile also serves installations whose profiles live outside Postgres.
func (r *Repository) PurgeProfile(ctx context.Context, userID int, profileID string) error {
	_, err := r.pool.Exec(ctx, `WITH preferences AS (
		DELETE FROM watch_party_host_options WHERE user_id=$1 AND profile_id=$2
	), removed AS (
		DELETE FROM watch_together_dismissals WHERE user_id=$1 AND profile_id=$2
	) DELETE FROM watch_together_history WHERE user_id=$1 AND profile_id=$2`, userID, profileID)
	return err
}

// RemoveHistoryItems respects a viewer clearing their personal watch history.
func (r *Repository) RemoveHistoryItems(ctx context.Context, userID int, profileID string, ids []string, at time.Time) error {
	_, err := r.pool.Exec(ctx, `WITH removed AS (
		DELETE FROM watch_together_dismissals WHERE user_id=$1 AND profile_id=$2
		AND content_id=ANY($3::text[]) AND hidden_at<=$4
	) DELETE FROM watch_together_history WHERE user_id=$1 AND profile_id=$2
		AND content_id=ANY($3::text[]) AND updated_at<=$4`, userID, profileID, ids, at)
	return err
}

// Socket actions already hold the room transaction. Avoid waiting for a
// second pool connection while holding the room lock.
func (r *Repository) execHistory(ctx context.Context, query string, args ...any) error {
	if op := operationFrom(ctx); op != nil {
		_, err := op.tx.Exec(ctx, query, args...)
		return err
	}
	_, err := r.pool.Exec(ctx, query, args...)
	return err
}

// HidePersonal is a separate dismissal surface from Home and shared picks.
func (s *Service) HidePersonal(ctx context.Context, user int, profile, contentID string, hidden bool) error {
	repo, ok := s.repo.(*Repository)
	if !ok || user <= 0 || profile == "" || strings.TrimSpace(contentID) == "" || len(contentID) > 512 {
		return ErrInvalidSelection
	}
	if !hidden {
		return repo.execHistory(ctx, `DELETE FROM watch_together_dismissals WHERE user_id=$1 AND profile_id=$2 AND content_id=$3`, user, profile, contentID)
	}
	return repo.execHistory(ctx, `
		WITH trim AS (
			DELETE FROM watch_together_dismissals WHERE ctid IN (
				SELECT ctid FROM watch_together_dismissals
				WHERE user_id=$1 AND profile_id=$2 AND content_id<>$3
				ORDER BY hidden_at DESC,content_id OFFSET 199
			)
		)
		INSERT INTO watch_together_dismissals(user_id,profile_id,content_id,hidden_at)
		VALUES ($1,$2,$3,$4)
		ON CONFLICT (user_id,profile_id,content_id) DO UPDATE SET hidden_at=EXCLUDED.hidden_at`, user, profile, contentID, s.now().UTC())
}

// HiddenPersonal reads progress in one batch via the profile's actual
// store, which can live outside Postgres. New progress restores the card.
func (s *Service) HiddenPersonal(ctx context.Context, user int, profile string, reader *MemberStateReader) ([]string, error) {
	repo, ok := s.repo.(*Repository)
	if !ok || s.historyScopes == nil {
		return nil, nil
	}
	rows, err := repo.pool.Query(ctx, `SELECT content_id,hidden_at FROM watch_together_dismissals
		WHERE user_id=$1 AND profile_id=$2 ORDER BY hidden_at DESC, content_id LIMIT 200`, user, profile)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var ids []string
	hiddenAt := map[string]time.Time{}
	for rows.Next() {
		var id string
		var at time.Time
		if err := rows.Scan(&id, &at); err != nil {
			return nil, err
		}
		ids = append(ids, id)
		hiddenAt[id] = at
	}
	if rows.Err() != nil || len(ids) == 0 {
		return nil, rows.Err()
	}
	store, err := reader.provider.ForUser(ctx, user)
	if err != nil || store == nil {
		return nil, err
	}
	progress, err := store.ListProgressByMediaItems(ctx, profile, ids)
	if err != nil {
		return nil, err
	}
	hidden := ids[:0]
	for _, id := range ids {
		p := progress[id]
		at := p.UpdatedAtTime
		if at.IsZero() {
			at, _ = time.Parse(time.RFC3339, p.UpdatedAt)
		}
		if !at.After(hiddenAt[id]) {
			hidden = append(hidden, id)
		}
	}
	return hidden, nil
}
