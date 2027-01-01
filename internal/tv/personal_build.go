package tv

import (
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"slices"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/Silo-Server/silo-server/internal/access"
	"github.com/Silo-Server/silo-server/internal/userstore"
)

// Run is independent of server schedules. Each node does at most one private
// build at once. Notifications reduce latency, while the database remains
// authoritative after a missed notification, restart or lost worker.
func (s *PersonalService) Run(ctx context.Context) {
	poll := time.NewTicker(5 * time.Second)
	defer poll.Stop()
	for ctx.Err() == nil {
		job, err := s.claimPersonal(ctx)
		if err == nil {
			s.runPersonal(ctx, job)
			continue
		}
		if !errors.Is(err, ErrNotFound) && ctx.Err() == nil {
			slog.WarnContext(ctx, "reading pending TV channel schedules failed", "component", "tv", "error", err)
		}
		select {
		case <-ctx.Done():
			return
		case <-s.wake:
		case <-poll.C:
		}
	}
}

type personalBuild struct {
	userID        int
	profileID, id string
	revision      int64
	lease         time.Time
}

// A new or edited channel has no schedule yet, so it goes ahead of routine
// refreshes, but not of one overdue for longer than a whole refresh period:
// channels whose owners lost access have none either, and come back every
// minute. The next eligible time doubles as the lease. An edit resets it. The exact
// value and the revision must still match before any worker can publish.
func (s *PersonalService) claimPersonal(ctx context.Context) (personalBuild, error) {
	var job personalBuild
	err := s.repo.db.QueryRow(ctx, `
		UPDATE tv_personal_channels SET refresh_at=clock_timestamp()+interval '90 seconds'
		WHERE id=(
			SELECT c.id FROM tv_personal_channels c
			JOIN users u ON u.id=c.user_id AND u.enabled
			JOIN user_profiles p ON p.user_id=c.user_id AND p.id=c.profile_id AND NOT p.is_child
			WHERE c.refresh_at<=now()
			  AND EXISTS (SELECT FROM server_settings WHERE key='tv.enabled' AND value='true')
			  AND EXISTS (SELECT FROM server_settings WHERE key='tv.personal_channels_enabled' AND value='true')
			ORDER BY c.refresh_at-CASE WHEN c.built_at IS NULL THEN interval '15 minutes' ELSE interval '0' END,c.id
			LIMIT 1 FOR UPDATE OF c SKIP LOCKED
		) RETURNING user_id,profile_id,id,revision,refresh_at`).Scan(&job.userID, &job.profileID, &job.id, &job.revision, &job.lease)
	if err != nil {
		return job, storeError(err)
	}
	return job, nil
}

const personalClaim = `user_id=$1 AND profile_id=$2 AND id=$3 AND revision=$4 AND refresh_at=$5 AND refresh_at>clock_timestamp()`

func (s *PersonalService) runPersonal(ctx context.Context, job personalBuild) {
	buildCtx, cancel := context.WithTimeout(ctx, time.Minute)
	err := s.buildPersonal(buildCtx, job)
	cancel()
	if ctx.Err() != nil || err == nil || errors.Is(err, ErrStaleRevision) {
		return
	}
	// Policy suspension keeps the definition and the star. For transient
	// faults retry twice promptly, then expose the failure until a later
	// periodic pass succeeds or the owner edits the channel.
	suspended := errors.Is(err, ErrPersonalForbidden)
	var state string
	updateErr := s.repo.db.QueryRow(ctx, `
		UPDATE tv_personal_channels SET
			failures=CASE WHEN $6 THEN 0 ELSE least(failures+1,3) END,
			refresh_at=now()+CASE WHEN $6 THEN interval '1 minute' WHEN failures>=2 THEN interval '15 minutes' ELSE interval '5 seconds' END,
			build_state=CASE WHEN $6 THEN 'pending' WHEN failures>=2 THEN 'failed' ELSE build_state END,
			built_revision=CASE WHEN $6 THEN 0 ELSE built_revision END
		WHERE `+personalClaim+` RETURNING build_state`,
		job.userID, job.profileID, job.id, job.revision, job.lease, suspended).Scan(&state)
	if errors.Is(updateErr, pgx.ErrNoRows) {
		return
	}
	if updateErr != nil {
		slog.WarnContext(ctx, "rescheduling a personal TV channel failed", "component", "tv", "error", updateErr)
	} else if state == "failed" {
		slog.WarnContext(ctx, "building a personal TV channel failed", "component", "tv", "error", err)
		s.events.PersonalChanged(ctx, job.userID, job.profileID, job.id)
	}
}

func (s *PersonalService) personalOwner(ctx context.Context, job personalBuild) (access.Scope, error) {
	if s.resolve == nil {
		return access.Scope{}, ErrPersonalForbidden
	}
	scope, err := s.resolve(ctx, job.userID, job.profileID)
	if err != nil {
		return access.Scope{}, err
	}
	if scope.UserID != job.userID || scope.ProfileID != job.profileID {
		return access.Scope{}, ErrPersonalForbidden
	}
	return scope, nil
}

// Read collection revisions around the whole build, including layout. The
// user store can live outside PostgreSQL and its pager may take the only
// pool connection. Never enter the channel transaction with a pager open.
func (s *PersonalService) personalVersions(ctx context.Context, scope access.Scope, src ContentSources) ([]int64, error) {
	var versions []int64
	if ids := src.LibraryCollectionIDs; len(ids) > 0 {
		rows, err := queryAll(ctx, s.repo.db, pgx.RowTo[int64], `
			SELECT COALESCE(r.revision,0) FROM unnest($1::text[]) WITH ORDINALITY AS c(id,n)
			LEFT JOIN library_collection_revisions r ON r.collection_id=c.id ORDER BY c.n`, ids)
		if err != nil {
			return nil, err
		}
		versions = rows
	}
	if len(src.PersonalCollectionIDs) == 0 {
		return versions, nil
	}
	if s.stores == nil {
		return nil, userstore.ErrCollectionPagingUnsupported
	}
	store, err := s.stores.ForUser(ctx, scope.UserID)
	if err != nil {
		return nil, err
	}
	pager, ok := store.(userstore.CollectionItemsPager)
	if !ok {
		return nil, userstore.ErrCollectionPagingUnsupported
	}
	for _, id := range src.PersonalCollectionIDs {
		version, err := pager.CollectionRevision(ctx, id)
		if err != nil && !errors.Is(err, userstore.ErrCollectionNotFound) {
			return nil, err
		}
		versions = append(versions, version)
	}
	return versions, nil
}

// A build may have waited for the channel lock after checking the pager.
// On the same connection that publishes the slots, check and hold the
// revision rows that all PostgreSQL membership writers advance. A different
// store (including SQLite) can only be checked before opening this transaction.
func (s *PersonalService) lockPersonalSources(ctx context.Context, tx *Repository, scope access.Scope, src ContentSources, expected []int64) error {
	library := src.LibraryCollectionIDs
	var owned []string
	pool, ok := s.repo.db.(*pgxpool.Pool)
	if shared, known := s.stores.(interface{ StoresAccountsIn(*pgxpool.Pool) bool }); ok && known && shared.StoresAccountsIn(pool) {
		owned = src.PersonalCollectionIDs
	}
	if len(library)+len(owned) == 0 {
		return nil
	}
	locked, err := queryOne(ctx, tx.db, pgx.RowTo[[]int64], `
		WITH library AS (
			SELECT collection_id,revision FROM library_collection_revisions
			WHERE collection_id=ANY($1) ORDER BY collection_id FOR SHARE
		), owned AS (
			SELECT v.collection_id,v.revision FROM user_collection_revisions v
			JOIN user_personal_collections c ON c.user_id=v.user_id AND c.id=v.collection_id
			WHERE v.user_id=$2 AND v.collection_id=ANY($3) ORDER BY v.collection_id FOR SHARE OF v
		)
		SELECT ARRAY(SELECT COALESCE(r.revision,0) FROM unnest($1::text[]) WITH ORDINALITY AS c(id,n)
			LEFT JOIN library r ON r.collection_id=c.id ORDER BY c.n)
		|| ARRAY(SELECT COALESCE(r.revision,0) FROM unnest($3::text[]) WITH ORDINALITY AS c(id,n)
			LEFT JOIN owned r ON r.collection_id=c.id ORDER BY c.n)`, library, scope.UserID, owned)
	if err != nil {
		return err
	}
	if !slices.Equal(locked, expected[:len(library)+len(owned)]) {
		return userstore.ErrCollectionChanged
	}
	return nil
}

// Recheck policy and collection membership more frequently than the full catalog.
// The checkpoint belongs to this definition and its successful build.
// An unplayable on-air slot, a policy change, and an expired schedule all
// require the full build even when the collection is unchanged.
func (s *PersonalService) keepPersonalSchedule(ctx context.Context, job personalBuild, v viewer, policy string, versions []int64) (bool, error) {
	files, args := playableFileSQL(v.filter, "mf.id=p.file_id", []any{
		job.userID, job.profileID, job.id, job.revision, job.lease, policy, append([]int64{}, versions...),
	})
	tag, err := s.repo.db.Exec(ctx, `
		UPDATE tv_personal_channels SET refresh_at=now()+interval '1 minute'
		WHERE `+personalClaim+` AND built_revision=revision AND built_policy=$6 AND failures=0
			AND built_at>now()-interval '15 minutes'
			AND COALESCE(progress->'source_revisions','[]'::jsonb)=to_jsonb($7::bigint[])
			AND (build_state='needs_attention' OR (build_state='ready' AND EXISTS (
				SELECT FROM tv_personal_programs p WHERE channel_id=$3 AND start_at<=now() AND end_at>now()
					AND EXISTS (`+files+`)
			)))`, args...)
	if err != nil {
		return false, storeError(err)
	}
	return tag.RowsAffected() > 0, nil
}

func (s *PersonalService) buildPersonal(ctx context.Context, job personalBuild) error {
	channel, err := queryOne(ctx, s.repo.db, scanPersonalChannel, `
		SELECT `+personalColumns+` FROM tv_personal_channels WHERE `+personalClaim,
		job.userID, job.profileID, job.id, job.revision, job.lease)
	if errors.Is(err, ErrNotFound) {
		return ErrStaleRevision
	}
	if err != nil {
		return err
	}
	scope, err := s.personalOwner(ctx, job)
	if err != nil {
		return err
	}
	v, err := s.repo.personalViewer(ctx, scope)
	if err != nil {
		return err
	}
	parsed, err := ParseRuleContent(channel.Rule.Selector)
	if err != nil {
		return err
	}
	content := parsed.Content
	before, err := s.personalVersions(ctx, scope, content.Sources)
	if err != nil {
		return err
	}
	policy := personalPolicy(scope)
	if channel.Rule.BuiltAt != nil {
		if kept, err := s.keepPersonalSchedule(ctx, job, v, policy, before); err != nil || kept {
			return err
		}
	}
	files, err := s.storedCandidates(ctx, scope, content, channel.Rule.Ordering)
	if errors.Is(err, ErrNotFound) || errors.Is(err, ErrInvalidInput) {
		// Nothing the rule names is left. Never fall back to a broader selection.
		files = nil
	} else if err != nil {
		return err
	}
	state := "ready"
	if len(files) == 0 {
		state = "needs_attention"
	}
	now, err := queryOne(ctx, s.repo.db, pgx.RowTo[time.Time], `SELECT date_trunc('second',clock_timestamp())`)
	if err != nil {
		return err
	}
	plan, err := s.repo.personalSchedule(ctx, v, channel.Rule, content, files, job.revision, now, personalSlots)
	if err != nil {
		return err
	}
	if state == "ready" && (len(plan.next) == 0 || !plan.next[0].Slot().OnAir(now)) {
		return ErrScheduleInterrupted
	}
	if err := s.checkPersonalPolicy(ctx, scope); err != nil {
		return err
	}
	after, err := s.personalVersions(ctx, scope, content.Sources)
	if err != nil {
		return err
	}
	if !slices.Equal(before, after) {
		return userstore.ErrCollectionChanged
	}

	changed := false
	err = s.repo.inTx(ctx, func(tx *Repository) error {
		_, err := queryOne(ctx, tx.db, pgx.RowTo[string], `SELECT id FROM tv_personal_channels WHERE `+personalClaim+` FOR UPDATE`,
			job.userID, job.profileID, job.id, job.revision, job.lease)
		if errors.Is(err, ErrNotFound) {
			return ErrStaleRevision
		}
		if err != nil {
			return err
		}
		if err := s.lockPersonalSources(ctx, tx, scope, content.Sources, after); err != nil {
			return err
		}
		owner, err := tx.personalViewer(ctx, scope)
		if err != nil {
			return err
		}
		changed, err = tx.writePersonalSchedule(ctx, owner, channel.ID, plan.next, now)
		if err != nil {
			return err
		}
		progress, err := json.Marshal(struct {
			Progress
			SourceRevisions []int64 `json:"source_revisions,omitempty"`
		}{plan.progress, after})
		if err != nil {
			return err
		}
		return exec(ctx, tx.db, `UPDATE tv_personal_channels SET progress=$4,build_state=$5,
			built_revision=revision,built_policy=$6,built_at=now(),failures=0,
			schedule_revision=schedule_revision+CASE WHEN $7::bool THEN 1 ELSE 0 END,
			refresh_at=now()+interval '1 minute'
			WHERE user_id=$1 AND profile_id=$2 AND id=$3`, job.userID, job.profileID, job.id, progress, state, policy, changed)
	})
	if err == nil && (changed || state != channel.BuildState) {
		s.events.PersonalChanged(ctx, job.userID, job.profileID, job.id)
	}
	return err
}
