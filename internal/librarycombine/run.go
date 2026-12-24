package librarycombine

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"math/rand/v2"
	"slices"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"

	"github.com/Silo-Server/silo-server/internal/bookworks"
	"github.com/Silo-Server/silo-server/internal/catalog"
	"github.com/Silo-Server/silo-server/internal/scanqueue"
	"github.com/Silo-Server/silo-server/internal/userstore"
)

const (
	// rowBatch is how many rows of one table move in one statement.
	rowBatch = 1000
	// fileBatch bounds the files that move in one transaction. An audiobook can
	// have hundreds, and moves whole.
	fileBatch = 300
	// lockWait bounds how long a batch waits for another writer, and with it
	// how long others wait for the batch.
	lockWait = 250 * time.Millisecond
	attempts = 40
	// syncEvery is how many batches of books share a sync of the search index.
	syncEvery = 5
)

// combine is a row of library_combines.
type combine struct {
	id             int64
	target, source int
	plan           Plan
	accessDone     bool
	finished       bool
}

func planOf(c *combine) *Plan {
	if c == nil {
		return nil
	}
	return &c.plan
}

const combineColumns = `id, target_library_id, source_library_id, plan, revision, access_done, finished_at IS NOT NULL`

func scanCombine(row pgx.Row) (*combine, error) {
	var c combine
	if err := row.Scan(&c.id, &c.target, &c.source, &c.plan, &c.plan.Revision, &c.accessDone, &c.finished); err != nil {
		return nil, err
	}
	c.plan.Interrupted = !c.finished
	return &c, nil
}

// activeJobSQL is true for a library_combines row c that a job works on.
const activeJobSQL = `EXISTS (SELECT 1 FROM admin_jobs j WHERE j.job_type = '` + JobType + `' AND j.status IN ('queued', 'running')
	AND j.request_payload->>'combine_id' = c.id::text)`

// interrupted returns the combine of the two libraries that began and has no
// job any more, or nil. It returns a *Refusal while a job works on it.
func (s *Service) interrupted(ctx context.Context, q querier, target, source int) (*combine, error) {
	c, err := scanCombine(q.QueryRow(ctx, `SELECT `+combineColumns+` FROM library_combines c
		WHERE finished_at IS NULL AND target_library_id = $1 AND source_library_id = $2 FOR UPDATE`, target, source))
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("reading an earlier combine: %w", err)
	}
	var active bool
	if err := q.QueryRow(ctx, `SELECT `+activeJobSQL+` FROM library_combines c WHERE id = $1`, c.id).Scan(&active); err != nil {
		return nil, fmt.Errorf("reading the job of an earlier combine: %w", err)
	}
	if active {
		return nil, &Refusal{Reason: RefusedCombining}
	}
	return c, nil
}

// Unfinished is a combine that a job works on, or that stopped.
type Unfinished struct {
	Target, Source int
	Interrupted    bool
}

func (s *Service) Unfinished(ctx context.Context) ([]Unfinished, error) {
	rows, err := s.pool.Query(ctx, `
		SELECT c.target_library_id, c.source_library_id, NOT `+activeJobSQL+` FROM library_combines c WHERE c.finished_at IS NULL ORDER BY c.id`)
	if err != nil {
		return nil, fmt.Errorf("reading unfinished combines: %w", err)
	}
	unfinished, err := pgx.CollectRows(rows, pgx.RowToStructByPos[Unfinished])
	if err != nil {
		return nil, fmt.Errorf("reading unfinished combines: %w", err)
	}
	return unfinished, nil
}

// Begin records, in the transaction that creates its job, that the two
// libraries are being combined as in the plan of that revision. From then on
// nothing else scans, edits or deletes them. It returns the ID for Run. For a
// combine that stopped, that is the one it had.
func (s *Service) Begin(ctx context.Context, tx pgx.Tx, plan *Plan, userID int) (int64, error) {
	target, source := plan.Target.ID, plan.Source.ID
	if err := scanqueue.HoldClaimsTx(ctx, tx); err != nil {
		return 0, err
	}
	for _, id := range []int{min(target, source), max(target, source)} {
		if _, err := catalog.LockFolderForUpdateTx(ctx, tx, id, nil); err != nil {
			return 0, err
		}
	}
	if begun, err := s.interrupted(ctx, tx, target, source); err != nil || begun != nil {
		if err == nil {
			return begun.id, nil
		}
		return 0, err
	}
	if err := checkIdle(ctx, tx, target, source); err != nil {
		return 0, err
	}
	var id int64
	if err := tx.QueryRow(ctx, `
		INSERT INTO library_combines (target_library_id, source_library_id, revision, plan, created_by)
		VALUES ($1, $2, $3, $4, (SELECT id FROM users WHERE id = $5)) RETURNING id`, target, source, plan.Revision, plan, userID).Scan(&id); err != nil {
		return 0, fmt.Errorf("recording the combine: %w", err)
	}
	return id, nil
}

// Result says what a run did.
type Result struct {
	Target int `json:"library_id"`
	Source int `json:"source_library_id"`
	// Moved counts the audiobooks and ebooks that this run moved.
	Moved int `json:"moved_items"`
}

// Progress tells how far a run is. Message names the step.
type Progress func(done, total int, message string)

// run is one attempt to finish a combine.
type run struct {
	*Service
	*combine
	m      mapping
	report Progress
	search bookworks.SearchPacer
	result Result
	total  int
}

// Run finishes the combine. Every step looks at what is left to do, so that a
// run goes on where another stopped. The caller sees to it that only one runs.
func (s *Service) Run(ctx context.Context, id int64, report Progress) (*Result, error) {
	c, err := scanCombine(s.pool.QueryRow(ctx, `SELECT `+combineColumns+` FROM library_combines c WHERE id = $1`, id))
	if err != nil {
		return nil, fmt.Errorf("reading combine %d: %w", id, err)
	}
	r := &run{Service: s, combine: c, report: report, search: bookworks.SearchPacer{Books: s.books, Index: s.Search},
		m:      mapping{source: c.source, target: c.target, targetName: c.plan.Target.Name},
		result: Result{Target: c.target, Source: c.source}}
	if c.finished {
		return &r.result, nil
	}
	for _, step := range []func(context.Context) error{r.restrictAccess, r.showFormats, r.moveAnnounced, r.moveBooks, r.moveTheRest, r.settleProfiles, r.finish} {
		if err := step(ctx); err != nil {
			return nil, err
		}
	}
	catalog.NoteFoldersChanged()
	// A book whose format is shown again may take its text from another edition.
	if err := s.books.RefreshPending(ctx); err != nil {
		slog.WarnContext(ctx, "refreshing books after combining libraries failed", "component", "librarycombine", "library_id", c.target, "error", err)
	}
	if err := r.search.Finish(ctx); err != nil {
		slog.WarnContext(ctx, "updating the search index after combining libraries failed", "component", "librarycombine", "library_id", c.target, "error", err)
	}
	return &r.result, nil
}

// retrying runs fn, and starts over while another writer holds one of its rows.
func retrying(ctx context.Context, fn func() error) error {
	for attempt := 1; ; attempt++ {
		err := fn()
		pgErr, _ := errors.AsType[*pgconn.PgError](err)
		if err == nil || attempt == attempts || !errors.Is(err, errChosenMeanwhile) &&
			(pgErr == nil || !slices.Contains([]string{"55P03", "40P01", "40001"}, pgErr.Code)) {
			return err
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(100*time.Millisecond + rand.N(400*time.Millisecond)): //nolint:gosec // G404: retry jitter needs no secrecy
		}
	}
}

// tx runs fn in a transaction that waits only briefly for other writers.
func (r *run) tx(ctx context.Context, fn func(pgx.Tx) error) error {
	return retrying(ctx, func() error {
		return pgx.BeginFunc(ctx, r.pool, func(tx pgx.Tx) error {
			if _, err := tx.Exec(ctx, fmt.Sprintf(`SET LOCAL lock_timeout = %d`, lockWait.Milliseconds())); err != nil {
				return fmt.Errorf("limiting lock waits: %w", err)
			}
			return fn(tx)
		})
	})
}

// restrictAccess applies the stricter reading before any book moves: who may see
// only one of the libraries sees neither. It runs once, so that what an
// administrator decides from then on stays.
func (r *run) restrictAccess(ctx context.Context) error {
	if r.accessDone {
		return nil
	}
	r.report(0, 0, "Updating who can see the libraries")
	const without = `library_ids = array_remove(array_remove(library_ids, $1::int), $2::int), updated_at = now()`
	if err := r.tx(ctx, func(tx pgx.Tx) error {
		if _, err := tx.Exec(ctx, `
			WITH groups AS (UPDATE access_groups SET `+without+` WHERE `+oneOfSQL("library_ids")+` RETURNING id),
			invited AS (UPDATE invitations SET `+without+` WHERE `+oneOfSQL("library_ids")+` AND `+openInvitationSQL+`)
			UPDATE users SET `+without+`, access_policy_revision = access_policy_revision + 1
			WHERE `+oneOfSQL("library_ids")+` OR library_ids IS NULL AND access_group_id IN (SELECT id FROM groups)`, r.source, r.target); err != nil {
			return fmt.Errorf("updating access lists: %w", err)
		}
		return nil
	}); err != nil {
		return err
	}
	if err := r.eachUser(ctx, r.m, func(ctx context.Context, _ int, store userstore.UserStore) error {
		return retrying(ctx, func() error {
			_, err := r.m.restrict(ctx, store, true)
			return err
		})
	}); err != nil {
		return err
	}
	if _, err := r.pool.Exec(ctx, `UPDATE library_combines SET access_done = true WHERE id = $1`, r.id); err != nil {
		return fmt.Errorf("recording the access step: %w", err)
	}
	return nil
}

// showFormats gives the target the formats of both, with the metadata providers
// of the source for those that it did not show, and shows the books of these
// formats that the target already holds.
func (r *run) showFormats(ctx context.Context) error {
	if err := r.tx(ctx, func(tx pgx.Tx) error {
		if _, err := catalog.LockFolderForUpdateTx(ctx, tx, r.target, nil); err != nil {
			return err
		}
		tag, err := tx.Exec(ctx, `UPDATE media_folders SET book_formats = $2 WHERE id = $1 AND book_formats <> $2`, r.target, r.plan.BookFormats)
		if err != nil {
			return fmt.Errorf("setting the book formats: %w", err)
		}
		if tag.RowsAffected() == 0 {
			return nil
		}
		added := slices.DeleteFunc(slices.Clone(r.plan.BookFormats), r.plan.Target.shows)
		if _, err := tx.Exec(ctx, `DELETE FROM library_provider_chains WHERE media_folder_id = $1 AND content_level = ANY($2)`, r.target, added); err != nil {
			return fmt.Errorf("replacing metadata providers: %w", err)
		}
		if _, err := tx.Exec(ctx, `
			INSERT INTO library_provider_chains (media_folder_id, plugin_installation_id, capability_id, capability_type, content_level, priority, enabled)
			SELECT $1, plugin_installation_id, capability_id, capability_type, content_level, priority, enabled
			FROM library_provider_chains WHERE media_folder_id = $2 AND content_level = ANY($3)`, r.target, r.source, added); err != nil {
			return fmt.Errorf("taking over metadata providers: %w", err)
		}
		return nil
	}); err != nil {
		return err
	}
	for {
		var ids []string
		if err := r.tx(ctx, func(tx pgx.Tx) (err error) {
			ids, err = collect(ctx, tx, `
				SELECT h.content_id FROM book_format_hidden_items h JOIN media_items mi ON mi.content_id = h.content_id
				WHERE h.media_folder_id = $1 AND mi.type = ANY($2) LIMIT $3`, r.target, r.plan.BookFormats, r.batch)
			if err != nil || len(ids) == 0 {
				return err
			}
			if err := lockBooks(ctx, tx, ids); err != nil {
				return err
			}
			return r.showHidden(ctx, tx, r.target, ids)
		}); err != nil {
			return err
		}
		if len(ids) == 0 {
			return nil
		}
		r.search.Sync(ctx, ids)
	}
}

func collect(ctx context.Context, q querier, query string, args ...any) ([]string, error) {
	rows, err := q.Query(ctx, query, args...)
	if err != nil {
		return nil, fmt.Errorf("reading what to move: %w", err)
	}
	ids, err := pgx.CollectRows(rows, pgx.RowTo[string])
	if err != nil {
		return nil, fmt.Errorf("reading what to move: %w", err)
	}
	return ids, nil
}

// lockBooks locks editions and their books in the order that everyone else
// does. It also holds back an administrator's change that checks which
// libraries an item is in.
func lockBooks(ctx context.Context, tx pgx.Tx, ids []string) error {
	if _, err := tx.Exec(ctx, `
		SELECT 1 FROM media_items WHERE content_id = ANY($1::text[] || ARRAY(
			SELECT be.work_content_id::text FROM book_editions be WHERE be.edition_content_id = ANY($1::text[])))
		ORDER BY content_id FOR NO KEY UPDATE`, ids); err != nil {
		return fmt.Errorf("locking books: %w", err)
	}
	return nil
}

// showHidden turns the hidden memberships of a library into memberships of the
// target. A trigger hides those whose format the target does not show. Then it
// records that the books are not new in the target.
func (r *run) showHidden(ctx context.Context, tx pgx.Tx, from int, ids []string) error {
	if from != r.target {
		if _, err := tx.Exec(ctx, `
			UPDATE book_format_hidden_items kept SET first_seen_at = LEAST(kept.first_seen_at, gone.first_seen_at)
			FROM book_format_hidden_items gone
			WHERE gone.media_folder_id = $1 AND gone.content_id = ANY($3::text[])
			  AND kept.media_folder_id = $2 AND kept.content_id = gone.content_id`, from, r.target, ids); err != nil {
			return fmt.Errorf("moving hidden books: %w", err)
		}
	}
	if _, err := tx.Exec(ctx, `
		WITH gone AS (DELETE FROM book_format_hidden_items WHERE media_folder_id = $1 AND content_id = ANY($3::text[]) RETURNING content_id, first_seen_at)
		INSERT INTO media_item_libraries (content_id, media_folder_id, first_seen_at) SELECT content_id, $2, first_seen_at FROM gone
		ON CONFLICT (content_id, media_folder_id) DO UPDATE SET first_seen_at = LEAST(media_item_libraries.first_seen_at, EXCLUDED.first_seen_at)`,
		from, r.target, ids); err != nil {
		return fmt.Errorf("moving hidden books: %w", err)
	}
	return r.noteAnnounced(ctx, tx, ids)
}

// noteAnnounced records that the books are not new in the target, so that the
// next scan does not announce them.
func (r *run) noteAnnounced(ctx context.Context, tx pgx.Tx, ids []string) error {
	if _, err := tx.Exec(ctx, `
		INSERT INTO item_availability (library_id, item_id, kind, available_at)
		SELECT mil.media_folder_id, mil.content_id, mi.type, mil.first_seen_at
		FROM media_item_libraries mil JOIN media_items mi ON mi.content_id = mil.content_id
		WHERE mil.media_folder_id = $1 AND mil.content_id = ANY($2::text[]) AND mi.type IN ('audiobook', 'ebook')
		ON CONFLICT DO NOTHING`, r.target, ids); err != nil {
		return fmt.Errorf("noting books as announced: %w", err)
	}
	return nil
}

func (r *run) moveAnnounced(ctx context.Context) error {
	i := slices.IndexFunc(references, func(ref reference) bool { return ref.table == "item_availability" })
	return r.moveTable(ctx, references[i])
}

func (r *run) moveTable(ctx context.Context, ref reference) error {
	for {
		var n int64
		if err := r.tx(ctx, func(tx pgx.Tx) (err error) {
			n, err = ref.moveRows(ctx, tx, r.source, r.target, rowBatch, nil)
			return err
		}); err != nil || n < rowBatch {
			return err
		}
	}
}

func (r *run) moveBooks(ctx context.Context) error {
	// The editions of a book come one after another, so that a book moves whole.
	rows, err := r.pool.Query(ctx, `
		SELECT held.content_id, (SELECT count(*) FROM media_files mf WHERE mf.content_id = held.content_id AND mf.media_folder_id = $1)
		FROM `+catalog.LibraryMembershipsWithHidden+` held
		JOIN media_items mi ON mi.content_id = held.content_id AND mi.type <> 'book'
		LEFT JOIN book_editions be ON be.edition_content_id = held.content_id
		WHERE held.media_folder_id = $1 ORDER BY COALESCE(be.work_content_id, held.content_id), held.content_id`, r.source)
	if err != nil {
		return fmt.Errorf("reading the books to move: %w", err)
	}
	type edition struct {
		ID    string
		Files int
	}
	editions, err := pgx.CollectRows(rows, pgx.RowToStructByPos[edition])
	if err != nil {
		return fmt.Errorf("reading the books to move: %w", err)
	}
	r.total = len(editions)
	var batch, unsynced []string
	files := 0
	for i, e := range editions {
		batch, files = append(batch, e.ID), files+e.Files
		last := i == len(editions)-1
		if !last && len(batch) < r.batch && files+editions[i+1].Files <= fileBatch {
			continue
		}
		r.report(i+1-len(batch), r.total, "Moving books")
		if err := r.tx(ctx, func(tx pgx.Tx) error { return r.moveBatch(ctx, tx, batch) }); err != nil {
			return err
		}
		r.result.Moved += len(batch)
		if unsynced = append(unsynced, batch...); len(unsynced) >= syncEvery*r.batch || last {
			r.search.Sync(ctx, unsynced)
			unsynced = nil
		}
		batch, files = nil, 0
	}
	return ctx.Err()
}

// moveBatch moves audiobooks and ebooks with their files. Triggers move their
// books along.
func (r *run) moveBatch(ctx context.Context, tx pgx.Tx, ids []string) error {
	if err := lockBooks(ctx, tx, ids); err != nil {
		return err
	}
	if _, err := r.moveFiles(ctx, tx, ids); err != nil {
		return err
	}
	for _, ref := range references {
		if ref.how == withBooks && ref.key != nil {
			if _, err := ref.moveRows(ctx, tx, r.source, r.target, 100*r.batch, ids); err != nil {
				return err
			}
		}
	}
	// A book in both libraries keeps the earlier added date.
	if _, err := tx.Exec(ctx, `
		WITH gone AS (
			DELETE FROM media_item_libraries s WHERE s.media_folder_id = $1 AND s.content_id = ANY($3::text[])
			AND EXISTS (SELECT 1 FROM media_item_libraries t WHERE t.media_folder_id = $2 AND t.content_id = s.content_id)
			RETURNING content_id, first_seen_at)
		UPDATE media_item_libraries t SET first_seen_at = LEAST(t.first_seen_at, gone.first_seen_at)
		FROM gone WHERE t.media_folder_id = $2 AND t.content_id = gone.content_id`, r.source, r.target, ids); err != nil {
		return fmt.Errorf("moving books that are in both libraries: %w", err)
	}
	if _, err := tx.Exec(ctx, `UPDATE media_item_libraries SET media_folder_id = $2 WHERE media_folder_id = $1 AND content_id = ANY($3::text[])`,
		r.source, r.target, ids); err != nil {
		return fmt.Errorf("moving books: %w", err)
	}
	return r.showHidden(ctx, tx, r.source, ids)
}

// moveFiles moves the files of the books, or without any up to rowBatch of the
// files that are left, and reports how many. A missing file can hold the added
// date of a book that left its library, for its return. A trigger drops that
// date from a file that changes its library, so it is written again.
func (r *run) moveFiles(ctx context.Context, tx pgx.Tx, books []string) (int, error) {
	//nolint:rowserrcheck // pgx.ForEachRow returns rows.Err
	rows, err := tx.Query(ctx, `
		SELECT id, held_item_first_seen_at FROM media_files
		WHERE media_folder_id = $1 AND ($2::text[] IS NULL OR content_id = ANY($2::text[]))
		LIMIT CASE WHEN $2::text[] IS NULL THEN $3::int END`, r.source, books, rowBatch)
	if err != nil {
		return 0, fmt.Errorf("reading files: %w", err)
	}
	var files, holding []int64
	var dates []time.Time
	var id int64
	var held *time.Time
	if _, err := pgx.ForEachRow(rows, []any{&id, &held}, func() error {
		files = append(files, id)
		if held != nil {
			holding, dates = append(holding, id), append(dates, *held)
		}
		return nil
	}); err != nil {
		return 0, fmt.Errorf("reading files: %w", err)
	}
	if _, err := tx.Exec(ctx, `UPDATE media_files SET media_folder_id = $1 WHERE id = ANY($2::bigint[])`, r.target, files); err != nil {
		return 0, fmt.Errorf("moving files: %w", err)
	}
	if len(holding) > 0 {
		if _, err := tx.Exec(ctx, `
			UPDATE media_files f SET held_item_first_seen_at = held.at
			FROM unnest($1::bigint[], $2::timestamptz[]) AS held(id, at) WHERE f.id = held.id`, holding, dates); err != nil {
			return 0, fmt.Errorf("keeping added dates: %w", err)
		}
	}
	return len(files), nil
}

// moveTheRest moves files without a book, and what scans remember.
func (r *run) moveTheRest(ctx context.Context) error {
	r.report(r.total, r.total, "Moving what scans remember")
	for n := rowBatch; n == rowBatch; {
		if err := r.tx(ctx, func(tx pgx.Tx) (err error) {
			n, err = r.moveFiles(ctx, tx, nil)
			return err
		}); err != nil {
			return err
		}
	}
	for _, ref := range references {
		if ref.how == moved || ref.how == withBooks && ref.key != nil {
			if err := r.moveTable(ctx, ref); err != nil {
				return err
			}
		}
	}
	// Files name the scan that found them. The active scans wait in finish.
	for n := int64(rowBatch); n == rowBatch; {
		tag, err := r.pool.Exec(ctx, `
			UPDATE scan_runs SET media_folder_id = $2 WHERE id = ANY(ARRAY(
				SELECT id FROM scan_runs WHERE media_folder_id = $1 AND status NOT IN ('accepted', 'running') LIMIT $3))`, r.source, r.target, rowBatch)
		if err != nil {
			return fmt.Errorf("moving scan runs: %w", err)
		}
		n = tag.RowsAffected()
	}
	// The target may never have announced the books of a format that came from
	// the source. It goes on from there, unless it has one that no scan has seen.
	// Then its next scan starts silently, as in a new library. item_availability
	// compares text in another order than media_items does.
	if _, err := r.pool.Exec(ctx, `
		INSERT INTO notification_content_seed_state (library_id, kind, seeded_at)
		SELECT $2, kind, seeded_at FROM notification_content_seed_state WHERE library_id = $1 AND kind NOT IN (
			SELECT mi.type FROM media_item_libraries mil JOIN media_items mi ON mi.content_id = mil.content_id
			LEFT JOIN item_availability a ON a.library_id = mil.media_folder_id AND a.item_id = mil.content_id COLLATE "default" AND a.kind = mi.type
			WHERE mil.media_folder_id = $2 AND mi.type IN ('audiobook', 'ebook') AND a.item_id IS NULL)
		ON CONFLICT DO NOTHING`, r.source, r.target); err != nil {
		return fmt.Errorf("moving announcements: %w", err)
	}
	return nil
}

func (r *run) settleProfiles(ctx context.Context) error {
	r.report(r.total, r.total, "Updating profile settings")
	collections, err := r.m.planCollections(ctx, r.pool)
	if err != nil {
		return err
	}
	r.m.collections = collections.twins
	rows, err := r.m.planRows(ctx, r.pool)
	if err != nil {
		return err
	}
	r.m.sections = rows.twins
	return r.eachUser(ctx, r.m, func(ctx context.Context, _ int, store userstore.UserStore) error {
		return retrying(ctx, func() error {
			_, err := r.m.settle(ctx, store, true)
			return err
		})
	})
}
