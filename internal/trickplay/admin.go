package trickplay

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/Silo-Server/silo-server/internal/catalog"
)

// ErrNotOptedIn reports that none of an item's files belongs to a library
// with seek previews turned on.
var ErrNotOptedIn = errors.New("seek previews are off for this item's library")

// ErrItemNotFound reports an item without media files.
var ErrItemNotFound = errors.New("item has no media files")

// Admin answers administrators: an item's preview state, regeneration, and
// per-library progress.
type Admin struct {
	pool  *pgxpool.Pool
	repo  *Repository
	store interface{ Identity() string }
	// kick wakes this server's workers after a regeneration.
	kick func()
}

// NewAdmin returns the administrator view of the previews published into
// store. kick, which may be nil, wakes the workers.
func NewAdmin(pool *pgxpool.Pool, store interface{ Identity() string }, kick func()) *Admin {
	if pool == nil || store == nil {
		return nil
	}
	return &Admin{pool: pool, repo: NewRepository(pool), store: store, kick: kick}
}

// stateMissing reports a file the scanner has taken out of the library. It
// is a status, never a queue row's state: the row keeps its state and sheets
// in case the file returns before the scanner deletes it.
const stateMissing = "missing"

// FileStatus is one media file's previews.
type FileStatus struct {
	FileID int
	// State is missing when the scanner has taken the file out of the
	// library, whatever the library's settings; otherwise off when the file's
	// library does not generate previews, or pending, running, ready, or
	// unusable.
	State string
	// Servable reports sheets players are served now; a regeneration keeps
	// serving the previous sheets until it publishes.
	Servable       bool
	Failures       int
	LastError      string
	GeneratedAt    *time.Time
	ThumbnailCount int
	Width          int
	IntervalMS     int
	SheetBytes     int64
	// Source is where the published sheets came from (SourceGenerated,
	// SourceTrickplay, SourceBIF), or empty when none are published.
	Source string
	// SidecarStatus is why the file has no sidecar previews (SidecarAwaiting,
	// SidecarStale, SidecarInvalid), or empty.
	SidecarStatus string
}

// itemFilesSQL names an item's media files: a movie's or an episode's own
// files, a multi-episode file spanning an episode, or every episode file of
// a series. Missing files stay listed, so their status says why they have no
// previews.
var itemFilesSQL = `
	SELECT id FROM public.media_files WHERE content_id = $1 OR episode_id = $1
	UNION
	` + catalog.SpanningFilesSQL("$1")

func (a *Admin) itemFiles(ctx context.Context, itemID string) ([]int, error) {
	rows, err := a.pool.Query(ctx, itemFilesSQL, itemID)
	if err != nil {
		return nil, fmt.Errorf("list item files: %w", err)
	}
	defer rows.Close()
	var ids []int
	for rows.Next() {
		var id int
		if err := rows.Scan(&id); err != nil {
			return nil, err
		}
		ids = append(ids, id)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	if len(ids) == 0 {
		return nil, ErrItemNotFound
	}
	return ids, nil
}

// ItemStatus reports the previews of each of an item's files.
func (a *Admin) ItemStatus(ctx context.Context, itemID string) ([]FileStatus, error) {
	ids, err := a.itemFiles(ctx, itemID)
	if err != nil {
		return nil, err
	}
	servable, err := a.repo.Manifests(ctx, ids, a.store.Identity())
	if err != nil {
		return nil, err
	}
	rows, err := a.pool.Query(ctx, `
		SELECT mf.id, CASE
		       WHEN mf.missing_since IS NOT NULL THEN $3
		       WHEN NOT f.trickplay_enabled OR f.enabled IS FALSE
		         OR lower(btrim(f.type)) <> ALL($2::text[]) THEN 'off'
		       WHEN lower(btrim(f.type)) = ANY($2::text[])
		         AND mf.probe_updated_at IS NOT NULL AND mf.duration > 0
		         AND jsonb_typeof(mf.video_tracks) = 'array' AND jsonb_array_length(mf.video_tracks) > 0
		       THEN COALESCE(t.state, 'pending') ELSE 'unusable' END,
		       COALESCE(t.failure_count, 0), COALESCE(t.last_error, ''),
		       CASE WHEN t.revision IS NOT NULL THEN t.generated_at END,
		       COALESCE(CASE WHEN t.revision IS NOT NULL THEN t.thumbnail_count END, 0),
		       COALESCE(CASE WHEN t.revision IS NOT NULL THEN t.width END, 0),
		       COALESCE(CASE WHEN t.revision IS NOT NULL THEN t.interval_ms END, 0),
		       COALESCE(CASE WHEN t.revision IS NOT NULL THEN t.sheet_bytes END, 0),
		       CASE WHEN t.revision IS NOT NULL THEN COALESCE(t.published_recipe, '') END,
		       -- A library that generates again awaits no sidecar.
		       CASE WHEN f.trickplay_generate AND t.sidecar_status = 'awaiting_sidecar' THEN ''
		            ELSE COALESCE(t.sidecar_status, '') END
		FROM public.media_files mf
		JOIN public.media_folders f ON f.id = mf.media_folder_id
		LEFT JOIN public.media_file_trickplay t ON t.media_file_id = mf.id
		WHERE mf.id = ANY($1)
		ORDER BY mf.id`, ids, videoLibraryTypes, stateMissing)
	if err != nil {
		return nil, fmt.Errorf("read trickplay status: %w", err)
	}
	defer rows.Close()
	var out []FileStatus
	for rows.Next() {
		var s FileStatus
		var recipe *string
		if err := rows.Scan(&s.FileID, &s.State, &s.Failures, &s.LastError, &s.GeneratedAt, &s.ThumbnailCount,
			&s.Width, &s.IntervalMS, &s.SheetBytes, &recipe, &s.SidecarStatus); err != nil {
			return nil, err
		}
		if recipe != nil {
			s.Source = SourceOf(*recipe)
		}
		_, s.Servable = servable[s.FileID]
		out = append(out, s)
	}
	return out, rows.Err()
}

// Regenerate requeues an item's files ahead of the backlog and returns how
// many it requeued. A file whose previews are being made is left to finish.
func (a *Admin) Regenerate(ctx context.Context, itemID string) (int, error) {
	ids, err := a.itemFiles(ctx, itemID)
	if err != nil {
		return 0, err
	}
	// Eligibility follows the current library setting, including while a
	// reconcile has not yet added or removed queue rows.
	var enabled int
	if err := a.pool.QueryRow(ctx, `SELECT count(*) FROM public.media_files mf
		JOIN public.media_folders f ON f.id = mf.media_folder_id
		WHERE mf.id = ANY($1) AND f.trickplay_enabled AND f.enabled IS NOT FALSE
		  AND lower(btrim(f.type)) = ANY($2::text[])`, ids, videoLibraryTypes).Scan(&enabled); err != nil {
		return 0, fmt.Errorf("count enabled trickplay files: %w", err)
	}
	if enabled == 0 {
		return 0, ErrNotOptedIn
	}
	requeued, err := a.repo.Regenerate(ctx, ids)
	if err == nil && requeued > 0 && a.kick != nil {
		a.kick()
	}
	return requeued, err
}

// LibraryStatus is the previews of one library that generates them.
type LibraryStatus struct {
	LibraryID  int
	Name       string
	Pending    int
	Running    int
	Ready      int
	Unusable   int
	SheetBytes int64
	// Generate is the library's trickplay_generate; AwaitingSidecar counts
	// its pending files parked until a usable sidecar arrives.
	Generate        bool
	AwaitingSidecar int
}

// LibraryStatuses reports every library that generates previews, with its
// files' counts by state and the bytes its sheets take. Missing files are
// not counted: they left the library, and a replaced file's old row must not
// read as a failure (#5749). Their retained sheets still take storage until
// the scanner deletes them.
func (a *Admin) LibraryStatuses(ctx context.Context) ([]LibraryStatus, error) {
	rows, err := a.pool.Query(ctx, `
		WITH files AS (
			SELECT f.id AS library_id, f.name, f.trickplay_generate,
			       CASE WHEN t.revision IS NOT NULL THEN t.sheet_bytes END AS sheet_bytes,
			       t.available_at = 'infinity'::timestamptz AS parked,
			       CASE WHEN mf.missing_since IS NOT NULL THEN NULL
			            WHEN mf.probe_updated_at IS NOT NULL AND mf.duration > 0
			              AND jsonb_typeof(mf.video_tracks) = 'array' AND jsonb_array_length(mf.video_tracks) > 0
			            THEN COALESCE(t.state, 'pending')
			            WHEN t.media_file_id IS NOT NULL THEN 'unusable' END AS state
			FROM public.media_folders f
			LEFT JOIN public.media_files mf ON mf.media_folder_id = f.id
			LEFT JOIN public.media_file_trickplay t ON t.media_file_id = mf.id
			WHERE f.trickplay_enabled AND f.enabled IS NOT FALSE
			  AND lower(btrim(f.type)) = ANY($1::text[])
		)
		SELECT library_id, name, bool_and(trickplay_generate),
		       count(*) FILTER (WHERE state = 'pending'),
		       count(*) FILTER (WHERE state = 'running'),
		       count(*) FILTER (WHERE state = 'ready'),
		       count(*) FILTER (WHERE state = 'unusable'),
		       COALESCE(sum(sheet_bytes), 0)::bigint,
		       count(*) FILTER (WHERE state = 'pending' AND parked AND NOT trickplay_generate)
		FROM files
		GROUP BY library_id, name
		ORDER BY library_id`, videoLibraryTypes)
	if err != nil {
		return nil, fmt.Errorf("read trickplay library status: %w", err)
	}
	defer rows.Close()
	var out []LibraryStatus
	for rows.Next() {
		var s LibraryStatus
		if err := rows.Scan(&s.LibraryID, &s.Name, &s.Generate, &s.Pending, &s.Running, &s.Ready, &s.Unusable, &s.SheetBytes,
			&s.AwaitingSidecar); err != nil {
			return nil, err
		}
		out = append(out, s)
	}
	return out, rows.Err()
}
