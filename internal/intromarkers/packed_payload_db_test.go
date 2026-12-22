package intromarkers

import (
	"bytes"
	"os"
	"strings"
	"testing"

	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/Silo-Server/silo-server/internal/database"
	"github.com/Silo-Server/silo-server/internal/mediaartifact"
	"github.com/Silo-Server/silo-server/internal/mediasample"
	"github.com/Silo-Server/silo-server/migrations"
)

// TestRepositoryPacksStoredPayloadsPostgres checks that the repository stores
// payloads packed and that both of its reads return them unpacked. A reader
// handed a packed payload takes it for a cache miss and reads the media again.
func TestRepositoryPacksStoredPayloadsPostgres(t *testing.T) {
	dsn := os.Getenv("SILO_TEST_DATABASE_URL")
	if dsn == "" {
		t.Skip("SILO_TEST_DATABASE_URL is not set")
	}
	ctx := t.Context()
	pool, err := pgxpool.New(ctx, dsn)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(pool.Close)
	if err := database.RunMigrations(ctx, pool, migrations.FS, "sql"); err != nil {
		t.Fatalf("migrate test database: %v", err)
	}
	fileID := seedSilenceBackfillFixture(t, pool)[0]
	repo := NewRepository(pool)
	for _, tc := range []struct {
		key     mediaartifact.Key
		format  string
		payload []byte
	}{
		{introFingerprintKey(DefaultConfig("ffmpeg")), chromaprintSilenceFormat, encodeFingerprintSilences(samplePoints(3600), []mediasample.Interval{{Start: 3, End: 4.5}}, 0)},
		{creditsFingerprintKey(), ChromaprintFormat, mediasample.EncodeRawFingerprint(samplePoints(3500))},
		{creditsTailKey(), creditsTailFormat, sampleTailPayload(t)},
	} {
		if err := repo.UpsertArtifact(ctx, mediaartifact.Artifact{
			MediaFileID: fileID, Key: tc.key, Identity: mediaartifact.Identity{FileHash: "hash", WindowEndSeconds: 450},
			Status: mediaartifact.StatusComplete, PayloadFormat: tc.format, ItemCount: 1, Payload: tc.payload,
		}); err != nil {
			t.Fatal(err)
		}
		var format string
		var size int
		if err := pool.QueryRow(ctx, `
			SELECT fingerprint_format, octet_length(points) FROM media_intro_fingerprints
			WHERE media_file_id = $1 AND algorithm_version = $2 AND config_hash = $3`,
			fileID, tc.key.AlgorithmVersion, tc.key.ConfigHash).Scan(&format, &size); err != nil {
			t.Fatal(err)
		}
		if !strings.HasSuffix(format, packedSuffix) || size >= len(tc.payload) {
			t.Errorf("%s is stored as %s in %d bytes, want it packed below %d", tc.key.Kind, format, size, len(tc.payload))
		}
		one, err := repo.LoadArtifact(ctx, fileID, tc.key)
		if err != nil {
			t.Fatal(err)
		}
		many, err := repo.LoadArtifacts(ctx, []int{fileID}, tc.key)
		if err != nil {
			t.Fatal(err)
		}
		for read, got := range map[string]mediaartifact.Artifact{"LoadArtifact": *one, "LoadArtifacts": many[fileID]} {
			if got.PayloadFormat != tc.format || !bytes.Equal(got.Payload, tc.payload) {
				t.Errorf("%s returns %s as %s, not as it was stored", read, tc.key.Kind, got.PayloadFormat)
			}
		}
	}
}
