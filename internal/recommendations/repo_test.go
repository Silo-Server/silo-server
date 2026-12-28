package recommendations

import (
	"context"
	"slices"
	"testing"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"
)

// seedRecoMediaItem inserts a minimal embed-eligible media item whose title is
// its content_id. Delegates to seedRecoMediaItemTitled so both the cheap-query
// and EmbedAll tests seed rows that survive ItemRepository.GetByIDs.
func seedRecoMediaItem(t *testing.T, pool *pgxpool.Pool, contentID, mediaType, status string) {
	t.Helper()
	seedRecoMediaItemTitled(t, pool, contentID, mediaType, status, contentID)
}

func cleanupRecoMediaItems(t *testing.T, pool *pgxpool.Pool, prefix string) {
	t.Helper()
	t.Cleanup(func() {
		// media_item_embeddings and item_people rows cascade on media_items delete.
		_, _ = pool.Exec(context.Background(), `DELETE FROM media_items WHERE content_id LIKE $1`, prefix+"%")
	})
}

// Short vectors are padded to 3072 dimensions for the shared HNSW index.
// Persisting that tail uncompressed wastes pages on every embedded item.
func TestPaddedEmbeddingStoragePostgres(t *testing.T) {
	ctx := t.Context()
	pool := newEngineTestPool(t)
	id := "padded-" + uuid.NewString()
	cleanupRecoMediaItems(t, pool, id)
	seedRecoMediaItem(t, pool, id, "movie", "matched")
	vec := make([]float32, 768)
	for i := range vec {
		vec[i] = float32(i*i%9887) / 10003
	}
	if err := NewRepo(pool).UpsertEmbedding(ctx, id, vec, "test", id); err != nil {
		t.Fatal(err)
	}
	var supported bool
	var method string
	var stored []float32
	if err := pool.QueryRow(ctx, `
		SELECT 'lz4' = ANY(s.enumvals), COALESCE(pg_column_compression(e.embedding), ''), e.embedding::real[]
		FROM media_item_embeddings e, pg_settings s
		WHERE e.media_item_id = $1 AND s.name = 'default_toast_compression'`, id).Scan(&supported, &method, &stored); err != nil {
		t.Fatal(err)
	}
	want := make([]float32, CanonicalEmbeddingDimensions)
	copy(want, vec)
	if !slices.Equal(stored, want) {
		t.Fatal("embedding values or zero padding changed")
	}
	if supported && method != "lz4" {
		t.Errorf("stored padded vector with compression %q, want lz4", method)
	}
}
