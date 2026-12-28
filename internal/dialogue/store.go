package dialogue

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/Silo-Server/silo-server/internal/mediaartifact"
)

const (
	// buildTimeout bounds one build: keptsub's whole-read timeout (3 minutes)
	// plus FFmpeg's conversion, or reading a film's picture subtitles, about
	// a minute of CPU time on a modern core.
	buildTimeout = 6 * time.Minute
	// claimLease outlasts buildTimeout, so a live build never loses its lease.
	claimLease = buildTimeout + time.Minute
	// payloadBatch is how many files' payloads Payloads holds at once.
	payloadBatch = 50
	// lastErrorBytes caps the failure text a row keeps.
	lastErrorBytes = 500
)

// errStop ends Payloads early without an error.
var errStop = errors.New("stop")

// State is a row's place in the build life cycle.
type State string

const (
	StateBuilding State = "building"
	StateComplete State = "complete"
	StateFailed   State = "failed"
)

// Key names one transcript.
type Key struct {
	MediaFileID int
	Language    string
}

// Identity is the media file as it was when its source was read.
type Identity struct {
	FileHash        string
	FileSize        int64
	DurationSeconds int
}

// SourceRef is one subtitle source and the fields that change when its text
// does. Kind is one of the Kind constants; each kind fills only
// its own fields. Times are Unix nanoseconds so the stored form does not
// depend on a location.
type SourceRef struct {
	Kind string `json:"kind"`
	// Embedded and picture: the track and the media file's modification time.
	StreamIndex      int    `json:"stream_index,omitempty"`
	ContainerTrackID string `json:"container_track_id,omitempty"`
	Codec            string `json:"codec,omitempty"`
	FileModifiedAt   int64  `json:"file_modified_at,omitempty"`
	// Sidecar: the file, plus the timing row that corrects it (TimingID, TimingRev).
	Path        string `json:"path,omitempty"`
	Size        int64  `json:"size,omitempty"`
	ModifiedAt  int64  `json:"modified_at,omitempty"`
	TimingID    int64  `json:"timing_id,omitempty"`
	TimingRev   int64  `json:"timing_rev,omitempty"`
	ContentHash string `json:"content_sha256,omitempty"`
	// Downloaded: the row and its revision (ContentHash is shared with Sidecar).
	DownloadID int   `json:"download_id,omitempty"`
	Revision   int64 `json:"revision,omitempty"`
}

// Source is the descriptor of what a transcript was read from: the source
// chosen, and the higher-ranked ones that failed before it.
type Source struct {
	Chosen  *SourceRef  `json:"chosen"`
	Skipped []SourceRef `json:"skipped,omitempty"`
}

// Row is one transcript's state without its payload.
type Row struct {
	State          State
	Identity       Identity
	Source         Source
	RetryAfter     *time.Time
	ClaimExpiresAt *time.Time

	// Version is the PayloadVersion of the server that claimed the row.
	Version int
	// UpdatedAt is when the row was last written. Every write moves it, so it
	// tells Claim which row the caller saw.
	UpdatedAt time.Time
}

// Store reads and writes dialogue_transcripts. Every comparison against a
// lease or a backoff uses Postgres's clock, never a node's. A Store claims and
// reads rows at one payload version and never takes a row of a newer one.
type Store struct {
	pool    *pgxpool.Pool
	version int
}

// NewStore returns a Store backed by pool that writes and reads
// PayloadVersion.
func NewStore(pool *pgxpool.Pool) *Store {
	return &Store{pool: pool, version: PayloadVersion}
}

// Status returns the rows of fileIDs in language, without payloads, and the
// database's now() read by the same statement. Files with no row are absent.
func (s *Store) Status(ctx context.Context, fileIDs []int, language string) (map[int]Row, time.Time, error) {
	// The left join keeps one row, with NULL columns, when nothing matches,
	// so now() always comes back.
	rows, err := s.pool.Query(ctx, `
		SELECT now(), t.media_file_id, t.status, t.payload_version, t.file_hash, t.file_size, t.duration_seconds,
		       t.source, t.retry_after, t.claim_expires_at, t.updated_at
		FROM (SELECT 1) AS one
		LEFT JOIN dialogue_transcripts t
		       ON t.media_file_id = ANY($1::bigint[]) AND t.language = $2`, fileIDs, language)
	if err != nil {
		return nil, time.Time{}, fmt.Errorf("read dialogue transcript status: %w", err)
	}
	defer rows.Close()
	out := make(map[int]Row, len(fileIDs))
	var now time.Time
	for rows.Next() {
		var (
			id         *int
			state      *string
			version    *int
			hash       *string
			size       *int64
			duration   *int
			source     []byte
			retryAfter *time.Time
			claimUntil *time.Time
			updatedAt  *time.Time
		)
		if err := rows.Scan(&now, &id, &state, &version, &hash, &size, &duration, &source, &retryAfter, &claimUntil, &updatedAt); err != nil {
			return nil, time.Time{}, fmt.Errorf("scan dialogue transcript status: %w", err)
		}
		if id == nil {
			continue
		}
		src, err := unmarshalSource(source)
		if err != nil {
			return nil, time.Time{}, fmt.Errorf("dialogue transcript status of file %d: %w", *id, err)
		}
		out[*id] = Row{
			State:          State(*state),
			Version:        *version,
			Identity:       Identity{FileHash: *hash, FileSize: *size, DurationSeconds: *duration},
			Source:         src,
			RetryAfter:     retryAfter,
			ClaimExpiresAt: claimUntil,
			UpdatedAt:      *updatedAt,
		}
	}
	if err := rows.Err(); err != nil {
		return nil, time.Time{}, fmt.Errorf("read dialogue transcript status: %w", err)
	}
	return out, now, nil
}

// Payloads calls each, in the order of fileIDs, for the files whose row is
// complete at the store's version, with the identity and source stored beside
// the payload. It loads 50 files per query and returns nil when each returns
// errStop. It ends with the context's error when the context ends first.
func (s *Store) Payloads(ctx context.Context, fileIDs []int, language string,
	each func(fileID int, ident Identity, src Source, payload []byte) error,
) error {
	type stored struct {
		ident   Identity
		src     Source
		payload []byte
	}
	for start := 0; start < len(fileIDs); start += payloadBatch {
		batch := fileIDs[start:min(start+payloadBatch, len(fileIDs))]
		rows, err := s.pool.Query(ctx, `
			SELECT media_file_id, file_hash, file_size, duration_seconds, source, payload
			FROM dialogue_transcripts
			WHERE media_file_id = ANY($1::bigint[]) AND language = $2 AND status = 'complete'
			  AND payload_version = $3`, batch, language, s.version)
		if err != nil {
			return fmt.Errorf("read dialogue transcript payloads: %w", err)
		}
		found := make(map[int]stored, len(batch))
		for rows.Next() {
			var (
				id     int
				st     stored
				source []byte
			)
			if err := rows.Scan(&id, &st.ident.FileHash, &st.ident.FileSize, &st.ident.DurationSeconds, &source, &st.payload); err != nil {
				rows.Close()
				return fmt.Errorf("scan dialogue transcript payload: %w", err)
			}
			if st.src, err = unmarshalSource(source); err != nil {
				rows.Close()
				return fmt.Errorf("dialogue transcript payload of file %d: %w", id, err)
			}
			found[id] = st
		}
		rows.Close()
		if err := rows.Err(); err != nil {
			return fmt.Errorf("read dialogue transcript payloads: %w", err)
		}
		for _, id := range batch {
			if err := ctx.Err(); err != nil {
				return err
			}
			st, ok := found[id]
			if !ok {
				continue
			}
			if err := each(id, st.ident, st.src, st.payload); err != nil {
				if errors.Is(err, errStop) {
					return nil
				}
				return err
			}
		}
	}
	return nil
}

// Claim takes the build of key for node and reports whether it won. One
// statement decides: it writes only when the stored row is no newer than the
// store's version and is missing in the build sense (no row; identity or
// source differ from the caller's; failed with retry_after reached or at an
// older version; building with its lease expired; complete at an older
// version). A current complete row, a live lease, a failed row in backoff and
// any row of a newer version refuse it. The lease runs claimLease from the
// database's now(), and the row takes the store's version. The row's failure
// count stays.
//
// seen is the UpdatedAt of the row the caller chose src by, zero when it saw no
// row. A row whose identity or source differ is taken only when it is still
// that one: another build may have replaced it since with a transcript this
// server cannot read again.
func (s *Store) Claim(ctx context.Context, key Key, node string, ident Identity, src Source, seen time.Time) (bool, error) {
	source := marshalSource(src)
	var won int
	err := s.pool.QueryRow(ctx, `
		INSERT INTO dialogue_transcripts AS t
		       (media_file_id, language, status, payload_version, file_hash, file_size, duration_seconds, source,
		        claimed_by, claim_expires_at, updated_at)
		VALUES ($1, $2, 'building', $3, $4, $5, $6, $7::jsonb, $8, now() + make_interval(secs => $9::float8), now())
		ON CONFLICT (media_file_id, language) DO UPDATE SET
		       status = 'building',
		       payload_version = EXCLUDED.payload_version,
		       file_hash = EXCLUDED.file_hash,
		       file_size = EXCLUDED.file_size,
		       duration_seconds = EXCLUDED.duration_seconds,
		       source = EXCLUDED.source,
		       cue_count = NULL,
		       payload = NULL,
		       retry_after = NULL,
		       claimed_by = EXCLUDED.claimed_by,
		       claim_expires_at = EXCLUDED.claim_expires_at,
		       updated_at = now()
		WHERE t.payload_version <= EXCLUDED.payload_version
		  AND ((t.updated_at = $10
		        AND (t.file_hash IS DISTINCT FROM EXCLUDED.file_hash
		          OR t.file_size IS DISTINCT FROM EXCLUDED.file_size
		          OR t.duration_seconds IS DISTINCT FROM EXCLUDED.duration_seconds
		          OR t.source IS DISTINCT FROM EXCLUDED.source))
		    OR (t.status = 'failed' AND (t.retry_after <= now() OR t.payload_version < EXCLUDED.payload_version))
		    OR (t.status = 'building' AND t.claim_expires_at <= now())
		    OR (t.status = 'complete' AND t.payload_version < EXCLUDED.payload_version))
		RETURNING 1`,
		key.MediaFileID, key.Language, s.version, ident.FileHash, ident.FileSize, ident.DurationSeconds, source,
		node, claimLease.Seconds(), seen).Scan(&won)
	if errors.Is(err, pgx.ErrNoRows) {
		return false, nil
	}
	if err != nil {
		return false, fmt.Errorf("claim dialogue transcript of file %d: %w", key.MediaFileID, err)
	}
	return true, nil
}

// Complete stores a finished transcript and reports whether it wrote. It
// writes only when node holds the row's build (status building, claimed_by
// node); after a lease lost to another node it writes nothing. It stores the
// identity and source the caller captured before reading, so a payload is
// never filed under a descriptor it was not read for. The row keeps the
// version its claim stamped.
func (s *Store) Complete(ctx context.Context, key Key, node string, ident Identity, src Source, payload []byte, cueCount int) (bool, error) {
	source := marshalSource(src)
	tag, err := s.pool.Exec(ctx, `
		UPDATE dialogue_transcripts SET
		       status = 'complete',
		       file_hash = $4, file_size = $5, duration_seconds = $6, source = $7::jsonb,
		       cue_count = $8, payload = $9,
		       failure_count = 0, last_error = NULL, retry_after = NULL,
		       claimed_by = NULL, claim_expires_at = NULL, updated_at = now()
		WHERE media_file_id = $1 AND language = $2 AND status = 'building' AND claimed_by = $3`,
		key.MediaFileID, key.Language, node, ident.FileHash, ident.FileSize, ident.DurationSeconds, source,
		cueCount, payload)
	if err != nil {
		return false, fmt.Errorf("complete dialogue transcript of file %d: %w", key.MediaFileID, err)
	}
	return tag.RowsAffected() == 1, nil
}

// RecordFailure marks key failed and starts its backoff, only when node holds
// the row's build (status building, claimed_by node), as Complete does. Any
// other row (a current complete row, another node's live build, a row another
// build replaced after this one's lease ran out) is left alone, so a slow
// build cannot overwrite a newer outcome. The failure count continues from the
// row only when the caller's identity and source are the row's, else it
// starts at 1; retry_after is now() plus mediaartifact.RetryDelay of the
// count.
func (s *Store) RecordFailure(ctx context.Context, key Key, node string, ident Identity, src Source, cause error) error {
	source := marshalSource(src)
	lastError := strings.ToValidUTF8(truncateBytes(cause.Error(), lastErrorBytes), "")
	err := pgx.BeginFunc(ctx, s.pool, func(tx pgx.Tx) error {
		var (
			failures int
			same     bool
		)
		err := tx.QueryRow(ctx, `
			SELECT failure_count,
			       file_hash = $4 AND file_size = $5 AND duration_seconds = $6 AND source = $7::jsonb
			FROM dialogue_transcripts
			WHERE media_file_id = $1 AND language = $2 AND status = 'building' AND claimed_by = $3
			FOR UPDATE`,
			key.MediaFileID, key.Language, node, ident.FileHash, ident.FileSize, ident.DurationSeconds, source,
		).Scan(&failures, &same)
		if errors.Is(err, pgx.ErrNoRows) {
			return nil
		}
		if err != nil {
			return err
		}
		count := 1
		if same {
			count = failures + 1
		}
		_, err = tx.Exec(ctx, `
			UPDATE dialogue_transcripts SET
			       status = 'failed',
			       file_hash = $3, file_size = $4, duration_seconds = $5, source = $6::jsonb,
			       cue_count = NULL, payload = NULL,
			       failure_count = $7, last_error = $8,
			       retry_after = now() + make_interval(secs => $9::float8),
			       claimed_by = NULL, claim_expires_at = NULL, updated_at = now()
			WHERE media_file_id = $1 AND language = $2`,
			key.MediaFileID, key.Language, ident.FileHash, ident.FileSize, ident.DurationSeconds, source,
			count, lastError, mediaartifact.RetryDelay(count).Seconds())
		return err
	})
	if err != nil {
		return fmt.Errorf("record dialogue transcript failure of file %d: %w", key.MediaFileID, err)
	}
	return nil
}

// marshalSource encodes src; a Source holds only strings and numbers, so the
// encoding cannot fail.
func marshalSource(src Source) []byte {
	b, _ := json.Marshal(src)
	return b
}

func unmarshalSource(b []byte) (Source, error) {
	var src Source
	if err := json.Unmarshal(b, &src); err != nil {
		return Source{}, fmt.Errorf("decode dialogue source: %w", err)
	}
	return src, nil
}

// truncateBytes cuts s to at most n bytes; the caller drops a rune the cut
// split.
func truncateBytes(s string, n int) string {
	if len(s) <= n {
		return s
	}
	return s[:n]
}
