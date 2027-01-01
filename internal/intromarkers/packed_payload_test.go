package intromarkers

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"errors"
	"math/rand/v2"
	"path/filepath"
	"strconv"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"

	"github.com/Silo-Server/silo-server/internal/mediaartifact"
	"github.com/Silo-Server/silo-server/internal/mediasample"
)

// samplePoints returns points that change a few bits at a time, as
// Chromaprint's do.
func samplePoints(n int) []uint32 {
	random := rand.New(rand.NewPCG(1, 2))
	points := make([]uint32, n)
	point := random.Uint32()
	for i := range points {
		point ^= random.Uint32() & random.Uint32() & random.Uint32()
		points[i] = point
	}
	return points
}

func sampleTailPayload(t *testing.T) []byte {
	t.Helper()
	random := rand.New(rand.NewPCG(3, 4))
	tail := creditsTail{Silences: []mediasample.Interval{{Start: 101, End: 102.5}, {Start: 380}}}
	for i := range 120 {
		tail.Frames = append(tail.Frames, mediasample.FrameStats{
			Seconds: 100 + 2.5*float64(i), PBlack: []uint8{90, uint8(92 + random.IntN(3)), 97},
			YMin: 16, YLow: 17, YHigh: float32(60 + random.IntN(8)), YMax: 235, SatMax: 12, YAvg: 30.25, SatAvg: 4.5,
		})
	}
	payload, err := encodeCreditsTail(tail, 100, 3)
	if err != nil {
		t.Fatal(err)
	}
	return payload
}

func TestPackedPayloadsUnpackToTheOriginal(t *testing.T) {
	silences := []mediasample.Interval{{Start: 0, End: 1.25}, {Start: 80.5, End: 81}, {Start: 80.75, End: 80.75}}
	noise := make([]byte, 4096)
	random := rand.New(rand.NewPCG(5, 6))
	for i := range noise {
		noise[i] = byte(random.Uint32())
	}
	backwards := encodeFingerprintSilences(samplePoints(500), nil, 0)
	binary.LittleEndian.PutUint32(backwards[4:], 1)
	backwards = binary.LittleEndian.AppendUint32(backwards, 1<<32-1)
	backwards = binary.LittleEndian.AppendUint32(backwards, 7)
	for name, tc := range map[string]struct {
		format  string
		payload []byte
		packed  bool
	}{
		"points":                    {ChromaprintFormat, mediasample.EncodeRawFingerprint(samplePoints(3600)), true},
		"silent audio":              {ChromaprintFormat, make([]byte, 4*3600), true},
		"points and silences":       {chromaprintSilenceFormat, encodeFingerprintSilences(samplePoints(3600), silences, 0), true},
		"silence that ends earlier": {chromaprintSilenceFormat, backwards, true},
		"credits tail":              {creditsTailFormat, sampleTailPayload(t), true},
		"no points":                 {ChromaprintFormat, nil, false},
		"no smaller packed":         {ChromaprintFormat, noise, false},
		"partial point":             {ChromaprintFormat, make([]byte, 4001), false},
		"counts that do not match":  {chromaprintSilenceFormat, make([]byte, 4001), false},
		"tail of another shape":     {creditsTailFormat, append(sampleTailPayload(t), 0), false},
		"another kind's format":     {"speech-levels:v1", make([]byte, 4000), false},
	} {
		t.Run(name, func(t *testing.T) {
			original := mediaartifact.Artifact{PayloadFormat: tc.format, Payload: tc.payload}
			stored := packArtifact(original)
			if packed := stored.PayloadFormat != tc.format; packed != tc.packed || packed && len(stored.Payload) >= len(tc.payload) {
				t.Fatalf("stored %d bytes as %q for %d bytes, want packed %v", len(stored.Payload), stored.PayloadFormat, len(tc.payload), tc.packed)
			}
			if got := unpackArtifact(stored); got.PayloadFormat != tc.format || !bytes.Equal(got.Payload, tc.payload) {
				t.Fatalf("read back %d bytes as %q, want the original %d as %q", len(got.Payload), got.PayloadFormat, len(tc.payload), tc.format)
			}
		})
	}
}

// TestPackedEncodingIsUnchanged pins the bytes packing writes. Stored rows
// hold them, so an encoding change needs a new packedSuffix, not new hashes.
func TestPackedEncodingIsUnchanged(t *testing.T) {
	for _, tc := range []struct {
		format, want string
		payload      []byte
	}{
		{ChromaprintFormat, "3613997838d415c0", mediasample.EncodeRawFingerprint(samplePoints(3600))},
		{chromaprintSilenceFormat, "e76323b3775c858e", encodeFingerprintSilences(samplePoints(3600), []mediasample.Interval{{Start: 3, End: 4.5}}, 0)},
	} {
		_, packed, _ := packPayload(tc.format, tc.payload)
		sum := sha256.Sum256(packed)
		if got := hex.EncodeToString(sum[:8]); got != tc.want {
			t.Errorf("%s packs to %s, want %s", tc.format, got, tc.want)
		}
	}
}

// A file can have several analysis rows. Stopping in the middle
// of its keys must neither strand the rest nor repack another consumer's data.
func TestPackExistingMarkerAnalysisPostgres(t *testing.T) {
	ctx := t.Context()
	pool := movieTestPool(t)
	id := seedSilenceBackfillFixture(t, pool)[0]
	tx, err := pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = tx.Rollback(context.Background()) }()
	// An upgraded test database may itself have a pass pending.
	if _, err := tx.Exec(ctx, `DELETE FROM marker_packing_cursor`); err != nil {
		t.Fatal(err)
	}
	if _, err := tx.Exec(ctx, `INSERT INTO marker_packing_cursor (last_file_id, through_file_id) VALUES ($1, $1)`, id); err != nil {
		t.Fatal(err)
	}

	raw := mediasample.EncodeRawFingerprint(samplePoints(500))
	cases := []struct {
		kind, format string
		payload      []byte
		pack         bool
	}{
		{ArtifactKindIntroFingerprint, ChromaprintFormat, []byte{1}, false},
		{ArtifactKindIntroFingerprint, ChromaprintFormat, raw, true},
		{ArtifactKindIntroFingerprint, chromaprintSilenceFormat, encodeFingerprintSilences(samplePoints(500), nil, 0), true},
		{ArtifactKindCreditsFingerprint, ChromaprintFormat, raw, true},
		{ArtifactKindCreditsTail, creditsTailFormat, sampleTailPayload(t), true},
		{"subtitle_speech", ChromaprintFormat, raw, false},
	}
	for i, tc := range cases {
		if _, err := tx.Exec(ctx, `
			INSERT INTO media_intro_fingerprints (
			    media_file_id, algorithm_version, config_hash, kind, file_hash, duration_seconds,
			    window_end_seconds, sample_duration_seconds, point_count, fingerprint_format,
			    points, updated_at, markers_invalidated_at
			) VALUES ($1, 1, $2, $3, 'hash', 1500, 60, 60, 500, $4, $5, '2026-01-02', '2026-01-01')`,
			id, strconv.Itoa(i), tc.kind, tc.format, tc.payload); err != nil {
			t.Fatal(err)
		}
	}
	// Start a new worker every batch. A pause after the first conversion
	// must neither write the next payload nor advance past it.
	run := func(space packingSpace, limit int) packingProgress {
		t.Helper()
		var p packingProgress
		if err := p.batch(ctx, tx, limit, space); err != nil {
			t.Fatal(err)
		}
		return p
	}
	// A broken mount is local to one node. It must not prevent an
	// unmonitored deployment from recovering after removing a bad path.
	unreadable := measurePackingSpace(filepath.Join(t.TempDir(), "missing"))
	if got := run(unreadable, 1); got != (packingProgress{}) {
		t.Fatalf("failed probe advanced progress: %+v", got)
	}
	first := run(packingSpace{}, 2)
	healthy := packingSpace{available: 30, reserve: 20}
	if err := tx.QueryRow(ctx, "SELECT clock_timestamp()").Scan(&healthy.checkedAt); err != nil {
		t.Fatal(err)
	}
	low := packingSpace{available: 10, reserve: 20, checkedAt: healthy.checkedAt}
	if got := run(low, 1); got != first {
		t.Fatalf("paused progress = %+v, want %+v", got, first)
	}
	// A second API node without a mount must not bypass the pause.
	var remote packingProgress
	if err := remote.batch(ctx, tx, 1, packingSpace{}); !errors.Is(err, errPackingProbeRequired) {
		t.Errorf("expected a missing probe diagnostic for pending work, got %v", err)
	}
	// The other node sampled a healthy volume before the pause and
	// arrived at the lock afterwards. Only a fresh reading can resume.
	var stale packingProgress
	if err := stale.batch(ctx, tx, 1, healthy); !errors.Is(err, errPackingStaleProbe) {
		t.Errorf("stale probe was not rejected: %v", err)
	}
	var nextFormat string
	if err := tx.QueryRow(ctx, `
		SELECT fingerprint_format FROM media_intro_fingerprints
		WHERE media_file_id = $1 AND config_hash = '2'`, id).Scan(&nextFormat); err != nil {
		t.Fatal(err)
	}
	if nextFormat != chromaprintSilenceFormat {
		t.Error("packed the next row during a disk space pause")
	}
	var retryAt time.Time
	if err := tx.QueryRow(ctx, "SELECT space_retry_at FROM marker_packing_cursor").Scan(&retryAt); err != nil {
		t.Fatal(err)
	}
	if retryAt.Sub(healthy.checkedAt) < time.Minute {
		t.Fatal("the cluster pause ended too soon")
	}
	// Simulate expiry without sleeping. A delayed low reading from
	// before the deadline must not put a recovered cluster back on hold.
	if err := tx.QueryRow(ctx, `UPDATE marker_packing_cursor SET space_retry_at=clock_timestamp() - interval '1 second'
		RETURNING space_retry_at`).Scan(&retryAt); err != nil {
		t.Fatal(err)
	}
	low.checkedAt = retryAt.Add(-time.Second)
	if err := stale.batch(ctx, tx, 1, low); !errors.Is(err, errPackingStaleProbe) {
		t.Errorf("outdated low reading renewed the pause: %v", err)
	}
	// The database clock moved back between a low reading and the
	// lock. A pre-pause healthy probe can still appear to be in the past.
	var corrected time.Time
	if err := tx.QueryRow(ctx, `UPDATE marker_packing_cursor SET space_retry_at=clock_timestamp() + interval '2 days'
		RETURNING clock_timestamp()`).Scan(&corrected); err != nil {
		t.Fatal(err)
	}
	healthy.checkedAt = corrected.Add(-5 * time.Second)
	if got := run(healthy, 1); got.scanned != first.scanned || got.packed != first.packed || got.saved != first.saved {
		t.Fatalf("pre-pause reading advanced the cursor after clock correction: %+v", got)
	}
	if err := tx.QueryRow(ctx, `SELECT space_retry_at FROM marker_packing_cursor
		WHERE space_retry_at <= clock_timestamp() + interval '1 minute'`).Scan(&retryAt); err != nil || retryAt.Before(corrected.Add(time.Minute)) {
		t.Fatalf("clock correction did not restart the one-minute pause: %v, %v", retryAt, err)
	}
	if err := stale.batch(ctx, tx, 1, healthy); !errors.Is(err, errPackingStaleProbe) {
		t.Fatalf("pre-pause probe bypassed the renewed deadline: %v", err)
	}
	if err := tx.QueryRow(ctx, `UPDATE marker_packing_cursor SET space_retry_at=clock_timestamp()
		RETURNING clock_timestamp()`).Scan(&healthy.checkedAt); err != nil {
		t.Fatal(err)
	}
	last := run(healthy, len(cases))
	if err := remote.batch(ctx, tx, 1, packingSpace{}); !errors.Is(err, pgx.ErrNoRows) {
		t.Errorf("finished pass should exit quietly: %v", err)
	}
	if !last.done || last.scanned != int64(len(cases)) || last.packed != 4 {
		t.Errorf("unexpected final progress: %+v", last)
	}
	var saved int64
	for i, tc := range cases {
		var got mediaartifact.Artifact
		if err := tx.QueryRow(ctx, `
			SELECT fingerprint_format, points FROM media_intro_fingerprints
			WHERE media_file_id = $1 AND algorithm_version = 1 AND config_hash = $2
			  AND updated_at = '2026-01-02' AND markers_invalidated_at = '2026-01-01'`,
			id, strconv.Itoa(i)).Scan(&got.PayloadFormat, &got.Payload); err != nil {
			t.Fatal(err)
		}
		saved += int64(len(tc.payload) - len(got.Payload))
		if (got.PayloadFormat == tc.format+packedSuffix) != tc.pack {
			t.Errorf("%s stored as %s, want packed %v", tc.kind, got.PayloadFormat, tc.pack)
		}
		if a := unpackArtifact(got); a.PayloadFormat != tc.format || !bytes.Equal(a.Payload, tc.payload) {
			t.Errorf("%s did not round trip", tc.kind)
		}
	}
	if last.saved != saved || first.packed != 1 || first.saved <= 0 || first.saved >= saved {
		t.Fatalf("first %+v, final %+v, measured %d bytes saved", first, last, saved)
	}
}

// Interleave a real detector commit between the worker's read and write.
type packingRaceTx struct {
	pgx.Tx
	beforeWrite func()
}

func (tx packingRaceTx) SendBatch(ctx context.Context, b *pgx.Batch) pgx.BatchResults {
	tx.beforeWrite()
	return tx.Tx.SendBatch(ctx, b)
}

func TestPackingYieldsToConcurrentWritersPostgres(t *testing.T) {
	ctx := t.Context()
	pool := movieTestPool(t)
	id := seedSilenceBackfillFixture(t, pool)[0]
	raw := mediasample.EncodeRawFingerprint(samplePoints(500))
	if _, err := pool.Exec(ctx, `INSERT INTO media_intro_fingerprints (
		media_file_id, algorithm_version, config_hash, kind, file_hash, duration_seconds,
		window_end_seconds, sample_duration_seconds, point_count, fingerprint_format, points
	) VALUES ($1, 1, 'race', $2, 'hash', 1500, 60, 60, 500, $3, $4)`,
		id, ArtifactKindIntroFingerprint, ChromaprintFormat, raw); err != nil {
		t.Fatal(err)
	}
	tx, err := pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = tx.Rollback(context.Background()) }()
	if _, err := tx.Exec(ctx, `DELETE FROM marker_packing_cursor; SET LOCAL statement_timeout = '3s'`); err != nil {
		t.Fatal(err)
	}
	if _, err := tx.Exec(ctx, `INSERT INTO marker_packing_cursor (last_file_id, through_file_id) VALUES ($1, $1)`, id); err != nil {
		t.Fatal(err)
	}
	// A scanner can already hold the next row in a cascade delete.
	// Waiting here could deadlock it against earlier rows in this page.
	scan, err := pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = scan.Rollback(context.Background()) }()
	if _, err := scan.Exec(ctx, "DELETE FROM media_files WHERE id = $1", id); err != nil {
		t.Fatal(err)
	}
	err = pgx.BeginFunc(ctx, tx, func(sp pgx.Tx) error {
		var p packingProgress
		return p.batch(ctx, sp, 64, packingSpace{})
	})
	var pgErr *pgconn.PgError
	if !errors.As(err, &pgErr) || pgErr.Code != "55P03" {
		t.Errorf("packing should yield a busy row to cleanup: %v", err)
	}
	if err := scan.Rollback(ctx); err != nil {
		t.Fatal(err)
	}

	replacement := mediasample.EncodeRawFingerprint(samplePoints(501))
	writer := packingRaceTx{tx, func() {
		if _, err := pool.Exec(ctx, "UPDATE media_intro_fingerprints SET points=$2 WHERE media_file_id=$1", id, replacement); err != nil {
			t.Fatal(err)
		}
	}}
	var p packingProgress
	if err := p.batch(ctx, writer, 64, packingSpace{}); err != nil {
		t.Fatal(err)
	}
	var got []byte
	if err := tx.QueryRow(ctx, "SELECT points FROM media_intro_fingerprints WHERE media_file_id=$1", id).Scan(&got); err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(got, replacement) || !p.done || p.scanned != 1 || p.packed != 0 || p.saved != 0 {
		t.Fatalf("packing overwrote or counted a newer detector result: %+v", p)
	}
}
