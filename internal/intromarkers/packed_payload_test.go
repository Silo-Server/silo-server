package intromarkers

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"math/rand/v2"
	"strconv"
	"testing"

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
	if _, err := tx.Exec(ctx, `INSERT INTO marker_packing_cursor (last_file_id, through_file_id) VALUES ($1, $2)`, id-1, id); err != nil {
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
	for i := 0; ; i++ {
		if i > len(cases) {
			t.Fatal("packing did not finish")
		}
		done, err := packMarkerBatch(ctx, tx, 1)
		if err != nil {
			t.Fatal(err)
		}
		if done {
			break
		}
	}
	for i, tc := range cases {
		var got mediaartifact.Artifact
		if err := tx.QueryRow(ctx, `
			SELECT fingerprint_format, points FROM media_intro_fingerprints
			WHERE media_file_id = $1 AND algorithm_version = 1 AND config_hash = $2
			  AND updated_at = '2026-01-02' AND markers_invalidated_at = '2026-01-01'`,
			id, strconv.Itoa(i)).Scan(&got.PayloadFormat, &got.Payload); err != nil {
			t.Fatal(err)
		}
		if (got.PayloadFormat == tc.format+packedSuffix) != tc.pack {
			t.Errorf("%s stored as %s, want packed %v", tc.kind, got.PayloadFormat, tc.pack)
		}
		if a := unpackArtifact(got); a.PayloadFormat != tc.format || !bytes.Equal(a.Payload, tc.payload) {
			t.Errorf("%s did not round trip", tc.kind)
		}
	}
}
