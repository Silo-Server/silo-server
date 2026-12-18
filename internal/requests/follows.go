package requests

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"slices"
	"strconv"
	"strings"

	"github.com/jackc/pgx/v5"

	"github.com/Silo-Server/silo-server/internal/catalog"
)

// Following a title: a profile that finds a title someone else has already
// requested can ask to be notified when it becomes available, instead of
// requesting it again. A follow belongs to the request that was open when it
// was made, since a series can have completed requests still waiting for the
// library beside a newer open request for other seasons; each request's
// notification goes to its own follows, and a profile can follow each of them.
// A follow survives failure. Only a request for the same version and season
// scope can take over the follow.
// It is cleared once the fulfilled notification has gone out, and when its
// request is declined or withdrawn: the title is then no longer on its way,
// and the follower can request it themselves. The requester is always
// notified and never needs a follow.

// Follower is a profile waiting to hear that a requested title is available.
type Follower struct {
	UserID    int
	ProfileID string
}

// FollowTarget identifies a provider title. A season card also names the
// local series whose match must still point to this title at the write.
type FollowTarget struct {
	MediaType       MediaType
	TMDBID          int
	CatalogSeriesID string
	Season          int    // A catalog card names one season. Zero leaves a title follow unscoped.
	requestID       string // Pin a follow to the selection already checked by the service.
}

// A title-only follow can name at most one open selection. Completed
// selections may still be tracking optional orders.
func followableSelection(active []*Request) (request *Request, ambiguous bool) {
	var req *Request
	for _, selection := range active {
		if selection.Status == StatusCompleted {
			continue
		}
		if req != nil {
			return nil, true
		}
		req = selection
	}
	return req, false
}

// Follow records that the viewer's profile wants to hear when the title
// becomes available. The title must have an open request. Following a title
// the viewer requested is a no-op.
func (s *Service) Follow(ctx context.Context, viewer Viewer, target FollowTarget) (RequestState, error) {
	if err := validateViewer(viewer); err != nil {
		return RequestState{}, err
	}
	if strings.TrimSpace(viewer.ProfileID) == "" {
		return RequestState{}, ErrForbidden
	}
	if err := s.ensureRequestsEnabled(ctx); err != nil {
		return RequestState{}, err
	}
	if err := s.ensureViewerRequestsAllowed(ctx, viewer); err != nil {
		return RequestState{}, err
	}
	if blocked, err := s.userLimitBlocked(ctx, viewer.UserID); err != nil {
		return RequestState{}, err
	} else if blocked {
		return RequestState{}, ErrUserBlocked
	}
	mediaType, err := normalizeMediaType(target.MediaType)
	if err != nil {
		return RequestState{}, err
	}
	target.MediaType = mediaType
	tmdbID := target.TMDBID
	if tmdbID <= 0 {
		return RequestState{}, fmt.Errorf("%w: tmdb id is required", ErrInvalidInput)
	}
	// Following reaches the same titles requesting does, so the profile's
	// rating ceiling applies to it too.
	if err := s.ensureCreateAllowedByCeiling(ctx, viewer, CreateRequestInput{MediaType: mediaType, TMDBID: tmdbID}); err != nil {
		return RequestState{}, err
	}
	// An open request is what makes a title followable: a series partly in
	// the library can have one for its missing seasons.
	active, err := s.activeSelections(ctx, mediaType, tmdbID)
	if err != nil {
		return RequestState{}, err
	}
	req, ambiguous := followableSelection(active)
	if ambiguous {
		return RequestState{}, ErrInvalidState
	}
	if req == nil {
		return RequestState{}, ErrNotRequested
	}
	if target.Season != 0 && len(req.Seasons) > 0 && !slices.Contains(req.Seasons, target.Season) {
		return RequestState{}, ErrInvalidState
	}
	if !req.requestedBy(viewer) {
		// If another selection replaces this one after the read, never
		// transfer the viewer's intent to whichever one is now open.
		target.requestID = req.ID
		if err := s.store.FollowTitle(ctx, target, viewer); err != nil {
			return RequestState{}, err
		}
	}
	state := activeRequestState(viewer, req)
	state.Following = true
	return state, nil
}

// Unfollow removes the viewer's follow. It succeeds whether or not the profile
// followed the title, and whatever state the title's request is in.
func (s *Service) Unfollow(ctx context.Context, viewer Viewer, target FollowTarget) error {
	if err := validateViewer(viewer); err != nil {
		return err
	}
	if strings.TrimSpace(viewer.ProfileID) == "" {
		return ErrForbidden
	}
	mediaType, err := normalizeMediaType(target.MediaType)
	if err != nil {
		return err
	}
	target.MediaType = mediaType
	tmdbID := target.TMDBID
	if tmdbID <= 0 {
		return fmt.Errorf("%w: tmdb id is required", ErrInvalidInput)
	}
	return s.store.UnfollowTitle(ctx, target, viewer)
}

// followedTitles reports which of the titles with an active request the viewer
// is waiting on, either as the requesting profile or as a follower.
func (s *Service) followedTitles(ctx context.Context, viewer Viewer, mediaType MediaType, active map[int]*Request) (map[int]bool, error) {
	out := map[int]bool{}
	others := map[string]int{}
	for tmdbID, req := range active {
		if req == nil {
			continue
		}
		if req.requestedBy(viewer) {
			out[tmdbID] = true
			continue
		}
		others[req.ID] = tmdbID
	}
	if len(others) == 0 || strings.TrimSpace(viewer.ProfileID) == "" {
		return out, nil
	}
	followed, err := s.store.FollowedRequests(ctx, slices.Collect(maps.Keys(others)), viewer)
	if err != nil {
		return nil, err
	}
	for id, ok := range followed {
		if ok {
			out[others[id]] = true
		}
	}
	return out, nil
}

// Discovery follows have no local mapping to check. For a card, hold the
// series match until the follow or unfollow commits.
func (r *Repository) writeFollow(ctx context.Context, target FollowTarget, write func(requestExecutor) error) error {
	if target.CatalogSeriesID == "" {
		return write(r.pool)
	}
	return pgx.BeginFunc(ctx, r.pool, func(tx pgx.Tx) error {
		var raw string
		err := tx.QueryRow(ctx, `SELECT COALESCE(tmdb_id, '') FROM media_items
			WHERE content_id = $1 AND type = 'series' FOR SHARE`, target.CatalogSeriesID).Scan(&raw)
		if err != nil && !errors.Is(err, pgx.ErrNoRows) {
			return err
		}
		id, err := strconv.Atoi(catalog.NormalizeTMDBID(raw))
		if err != nil || target.MediaType != MediaTypeSeries || id != target.TMDBID {
			return &InvalidStateError{Detail: "The series match has changed. Refresh the season and try again."}
		}
		return write(tx)
	})
}

func (r *Repository) FollowSelection(ctx context.Context, id string, viewer Viewer) error {
	if id == "" {
		return ErrNotRequested
	}
	return r.FollowTitle(ctx, FollowTarget{requestID: id}, viewer)
}

// FollowTitle inserts the follow only while the title has an open request, in
// the same statement, so a follow cannot land just after the request
// completed and never be told. It answers ErrNotRequested when there is none.
//
// The follow records the open request it read. FOR SHARE holds that request
// until the follow commits. Every transition
// that closes a request (decline, cancel, completion) updates its row, and
// that row lock conflicts with FOR SHARE, so the close cannot commit, and its
// follow cleanup cannot run, between the read and the insert. A follow that
// waited on a close re-checks the updated row, finds it closed, and inserts
// nothing.
func (r *Repository) FollowTitle(ctx context.Context, target FollowTarget, viewer Viewer) error {
	if strings.TrimSpace(viewer.ProfileID) == "" {
		return ErrForbidden
	}
	return r.writeFollow(ctx, target, func(db requestExecutor) error {
		var open, matching int
		if err := db.QueryRow(ctx, `
		WITH open_request AS (
			SELECT id, media_type, tmdb_id, requested_by_user_id, requested_by_profile_id,
				($6::int = 0 OR cardinality(seasons) = 0 OR $6 = ANY(seasons)) AS covered
			FROM media_requests
			WHERE (($5 = '' AND media_type = $1 AND provider = 'tmdb' AND tmdb_id = $2)
				OR id = NULLIF($5, ''))
			  AND outcome = 'active' AND status <> 'completed'
			ORDER BY created_at, id LIMIT 2
			FOR SHARE
		), inserted AS (
			INSERT INTO media_request_follows (media_type, tmdb_id, user_id, profile_id, request_id)
			SELECT media_type, tmdb_id, $3, $4, id FROM open_request
			WHERE covered AND (SELECT count(*) FROM open_request) = 1
			  AND (requested_by_user_id, requested_by_profile_id) <> ($3, $4)
			ON CONFLICT (user_id, profile_id, request_id) DO NOTHING
		)
		SELECT count(*), count(*) FILTER (WHERE covered) FROM open_request
	`, target.MediaType, target.TMDBID, viewer.UserID, viewer.ProfileID, target.requestID, target.Season).Scan(&open, &matching); err != nil {
			return fmt.Errorf("follow title: %w", err)
		}
		if open > 1 || open != matching {
			return ErrInvalidState
		}
		if open == 0 {
			return ErrNotRequested
		}
		return nil
	})
}

// forgetTitleFollows removes the follows of a request that was just declined
// or withdrawn.
func forgetTitleFollows(ctx context.Context, exec requestExecutor, closed *Request) error {
	if _, err := exec.Exec(ctx, `DELETE FROM media_request_follows WHERE request_id = $1`, closed.ID); err != nil {
		return fmt.Errorf("forget title follows: %w", err)
	}
	return nil
}

// adoptTitleFollows gives a new request the follows of the title's failed
// requests, so a follow survives its request failing. The caller creates the
// request in the same transaction, before deleting any failed request it
// replaces.
//
// The follows move in place: an UnfollowTitle that waited on a moved row
// re-checks the moved row, still on the title and the profile, and deletes it,
// where a delete and re-insert would leave it a row it cannot see.
func adoptTitleFollows(ctx context.Context, exec requestExecutor, req *Request, failed []string) error {
	if len(failed) == 0 {
		return nil
	}
	ids := append(slices.Clone(failed), req.ID)
	// A profile that followed two failed requests keeps its earliest follow.
	if _, err := exec.Exec(ctx, `
		DELETE FROM media_request_follows f
		USING media_request_follows keep
		WHERE f.request_id = ANY($1) AND keep.request_id = ANY($1)
		  AND keep.user_id = f.user_id AND keep.profile_id = f.profile_id
		  AND (keep.created_at, keep.request_id) < (f.created_at, f.request_id)
	`, ids); err != nil {
		return fmt.Errorf("adopt title follows: %w", err)
	}
	if _, err := exec.Exec(ctx, `
		UPDATE media_request_follows SET request_id = $2
		WHERE request_id = ANY($1)
	`, failed, req.ID); err != nil {
		return fmt.Errorf("adopt title follows: %w", err)
	}
	return nil
}

// A title-only client cannot name one of multiple followed selections.
func (r *Repository) UnfollowTitle(ctx context.Context, target FollowTarget, viewer Viewer) error {
	if strings.TrimSpace(viewer.ProfileID) == "" {
		return ErrForbidden
	}
	return r.writeFollow(ctx, target, func(db requestExecutor) error {
		var count, removed int
		if err := db.QueryRow(ctx, `
		WITH followed AS (
			SELECT request_id FROM media_request_follows
			WHERE media_type = $1 AND tmdb_id = $2 AND user_id = $3 AND profile_id = $4
			LIMIT 2 FOR UPDATE
		), removed AS (
			DELETE FROM media_request_follows
			WHERE user_id = $3 AND profile_id = $4 AND request_id IN (SELECT request_id FROM followed)
			  AND (SELECT count(*) FROM followed) = 1
			  AND ($5::int = 0 OR EXISTS (
			      SELECT 1 FROM media_requests WHERE id = media_request_follows.request_id
			        AND (cardinality(seasons) = 0 OR $5 = ANY(seasons))
			  ))
			RETURNING request_id
		)
		SELECT count(*), (SELECT count(*) FROM removed) FROM followed
	`, target.MediaType, target.TMDBID, viewer.UserID, viewer.ProfileID, target.Season).Scan(&count, &removed); err != nil {
			return fmt.Errorf("unfollow title: %w", err)
		}
		if count != removed {
			return ErrInvalidState
		}
		return nil
	})
}

func (r *Repository) UnfollowSelection(ctx context.Context, id string, viewer Viewer) error {
	if strings.TrimSpace(viewer.ProfileID) == "" {
		return ErrForbidden
	}
	if _, err := r.pool.Exec(ctx, `
		DELETE FROM media_request_follows
		WHERE request_id = $1 AND user_id = $2 AND profile_id = $3
	`, id, viewer.UserID, viewer.ProfileID); err != nil {
		return fmt.Errorf("unfollow title: %w", err)
	}
	return nil
}

// FollowedRequests reports which of the requests the profile follows.
func (r *Repository) FollowedRequests(ctx context.Context, requestIDs []string, viewer Viewer) (map[string]bool, error) {
	out := map[string]bool{}
	if len(requestIDs) == 0 {
		return out, nil
	}
	rows, err := r.pool.Query(ctx, `
		SELECT request_id FROM media_request_follows
		WHERE request_id = ANY($1) AND user_id = $2 AND profile_id = $3
	`, requestIDs, viewer.UserID, viewer.ProfileID)
	if err != nil {
		return nil, fmt.Errorf("list followed requests: %w", err)
	}
	defer rows.Close()
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			return nil, err
		}
		out[id] = true
	}
	return out, rows.Err()
}

// ListRequestFollowers lists the follows a request's notification goes to.
func (r *Repository) ListRequestFollowers(ctx context.Context, req Request) ([]Follower, error) {
	rows, err := r.pool.Query(ctx, `
		SELECT user_id, profile_id FROM media_request_follows
		WHERE request_id = $1
		ORDER BY created_at, user_id, profile_id
	`, req.ID)
	if err != nil {
		return nil, fmt.Errorf("list request followers: %w", err)
	}
	defer rows.Close()
	var out []Follower
	for rows.Next() {
		var f Follower
		if err := rows.Scan(&f.UserID, &f.ProfileID); err != nil {
			return nil, err
		}
		out = append(out, f)
	}
	return out, rows.Err()
}

// AwaitingFulfillment reports which of the profiles a request of the title
// has not told yet but still will: they requested or follow an active request
// whose fulfilled notification has not gone out and that the notify pass has
// not given up on (ListFulfilledUnnotified's 30-day horizon), or a recently
// failed request the library can still complete (ListLibraryWaitCandidates).
// tmdbIDs are
// every TMDB ID the title has held. The watchlist arrival notice leaves these
// profiles to the request. It reads on tx, the notification fanout's
// transaction.
func (r *Repository) AwaitingFulfillment(ctx context.Context, tx pgx.Tx, mediaType MediaType, tmdbIDs []int, profiles []Follower) (map[Follower]bool, error) {
	out := map[Follower]bool{}
	if len(tmdbIDs) == 0 || len(profiles) == 0 {
		return out, nil
	}
	userIDs := make([]int, len(profiles))
	profileIDs := make([]string, len(profiles))
	for i, f := range profiles {
		userIDs[i], profileIDs[i] = f.UserID, f.ProfileID
	}
	rows, err := tx.Query(ctx, `
		SELECT p.user_id, p.profile_id
		FROM unnest($3::int[], $4::text[]) AS p(user_id, profile_id)
		WHERE EXISTS (
			SELECT 1 FROM media_requests
			WHERE media_requests.media_type = $1 AND media_requests.provider = 'tmdb'
			  AND media_requests.tmdb_id = ANY($2)
			  AND ((media_requests.outcome = 'active'
			        AND media_requests.fulfilled_notified_at IS NULL
			        AND (media_requests.status <> 'completed'
			             OR media_requests.completed_at > now() - interval '30 days'))
			       OR (media_requests.outcome = 'failed'
			           AND media_requests.updated_at > now() - interval '30 days'
			           AND `+deliveredNothing+`))
			  AND ((media_requests.requested_by_user_id = p.user_id
			        AND media_requests.requested_by_profile_id = p.profile_id)
			       OR EXISTS (
			           SELECT 1 FROM media_request_follows f
			           WHERE f.request_id = media_requests.id
			             AND f.user_id = p.user_id AND f.profile_id = p.profile_id)))
	`, mediaType, tmdbIDs, userIDs, profileIDs)
	if err != nil {
		return nil, fmt.Errorf("list profiles awaiting fulfillment: %w", err)
	}
	defer rows.Close()
	for rows.Next() {
		var f Follower
		if err := rows.Scan(&f.UserID, &f.ProfileID); err != nil {
			return nil, fmt.Errorf("scan profile awaiting fulfillment: %w", err)
		}
		out[f] = true
	}
	return out, rows.Err()
}

// ClearRequestFollowers removes the listed follows once the request's
// notification has gone out. A profile that unfollowed and followed again
// since, for a newer request, keeps its new follow.
func (r *Repository) ClearRequestFollowers(ctx context.Context, req Request, followers []Follower) error {
	if len(followers) == 0 {
		return nil
	}
	userIDs := make([]int, 0, len(followers))
	profileIDs := make([]string, 0, len(followers))
	for _, f := range followers {
		userIDs = append(userIDs, f.UserID)
		profileIDs = append(profileIDs, f.ProfileID)
	}
	if _, err := r.pool.Exec(ctx, `
		DELETE FROM media_request_follows
		WHERE request_id = $1
		  AND (user_id, profile_id) IN (SELECT * FROM unnest($2::int[], $3::text[]))
	`, req.ID, userIDs, profileIDs); err != nil {
		return fmt.Errorf("clear request followers: %w", err)
	}
	return nil
}
