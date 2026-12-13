package catalog

import (
	"context"
	"strings"
	"testing"
)

// addEpisode adds a series, and an episode of it in a library, so the episode
// has a search document.
func (fx *searchSyncFixture) addEpisode(seriesName, name, title string) {
	fx.t.Helper()
	ctx := fx.t.Context()
	if _, err := fx.pool.Exec(ctx,
		`INSERT INTO media_items (content_id, type, title) VALUES ($1, 'series', $2)`, fx.id(seriesName), "Series "+seriesName); err != nil {
		fx.t.Fatal(err)
	}
	var folder int
	if err := fx.pool.QueryRow(ctx,
		`INSERT INTO media_folders (type, name, enabled) VALUES ('series', $1, true) RETURNING id`, fx.id(name)).Scan(&folder); err != nil {
		fx.t.Fatal(err)
	}
	fx.t.Cleanup(func() {
		bg := context.Background()
		_, _ = fx.pool.Exec(bg, `DELETE FROM episodes WHERE starts_with(content_id, $1)`, fx.prefix)
		_, _ = fx.pool.Exec(bg, `DELETE FROM media_folders WHERE id = $1`, folder)
	})
	if _, err := fx.pool.Exec(ctx, `
		INSERT INTO episodes (content_id, series_id, season_number, episode_number, title)
		VALUES ($1, $2, 1, 1, $3)`, fx.id(name), fx.id(seriesName), title); err != nil {
		fx.t.Fatal(err)
	}
	if _, err := fx.pool.Exec(ctx,
		`INSERT INTO episode_libraries (episode_id, media_folder_id) VALUES ($1, $2)`, fx.id(name), folder); err != nil {
		fx.t.Fatal(err)
	}
}

// setEmbedding gives the title a 3072-dimension vector of value in every position.
func (fx *searchSyncFixture) setEmbedding(name string, value float32) {
	fx.t.Helper()
	if _, err := fx.pool.Exec(fx.t.Context(), `
		INSERT INTO media_item_embeddings (media_item_id, embedding, model, canonical_text)
		VALUES ($1, array_fill($2::real, ARRAY[3072])::vector, 'test-model', '')
		ON CONFLICT (media_item_id) DO UPDATE SET embedding = EXCLUDED.embedding`, fx.id(name), value); err != nil {
		fx.t.Fatal(err)
	}
}

// sentRaw returns the last document sent for each title under the prefix, by
// content ID without it.
func (fx *searchSyncFixture) sentRaw() map[string]searchSyncRawDoc {
	fx.fake.mu.Lock()
	defer fx.fake.mu.Unlock()
	out := map[string]searchSyncRawDoc{}
	for _, doc := range fx.fake.raw {
		if name, ok := strings.CutPrefix(doc.ContentID, fx.prefix); ok {
			out[name] = doc
		}
	}
	return out
}

// With semantic search on, a sync sends nothing for a title the index holds
// unchanged, sends a changed title without the vector the index already holds,
// and still sends the explicit null an episode needs and a vector that changed.
func TestSearchSyncSendsOnlyWhatTheIndexLacksDB(t *testing.T) {
	fx := newSearchSyncFixture(t, 10)
	fx.serveFetch()
	fx.settings.SemanticEnabled = true
	embedder := DefaultMeilisearchEmbedder
	fx.addMovie("M", "Movie")
	fx.setEmbedding("M", 0.5)
	fx.addMovie("N", "No embedding")
	fx.addEpisode("S", "E", "Pilot")
	event := func(names ...string) {
		t.Helper()
		for _, name := range names {
			fx.addEvent(fx.pool, SearchIndexEventUpsert, name, "")
		}
		fx.resetSent()
	}

	event("M", "N", "E")
	fx.runUntilCaughtUp()
	if got := fx.sentRaw(); string(got["M"].Vectors[embedder]) == "null" || len(got["M"].Vectors[embedder]) < 100 || string(got["N"].Vectors[embedder]) != "null" {
		t.Fatalf("the first sync sent M's vector as %.20s and N's as %.20s, want a vector and a null", got["M"].Vectors[embedder], got["N"].Vectors[embedder])
	}

	event("M", "N", "E")
	stats := fx.requireSyncOK()
	fx.requireSentCounts(map[string]int{})
	if stats.Unchanged != 3 || stats.VectorsOmitted != 0 {
		t.Errorf("unchanged run: unchanged %d, vectors omitted %d, want 3 and 0", stats.Unchanged, stats.VectorsOmitted)
	}

	fx.setTitle("M", "Movie, renamed")
	event("M")
	stats = fx.requireSyncOK()
	fx.requireSentCounts(map[string]int{"M": 1})
	if sent := fx.sentRaw()["M"]; sent.Vectors != nil {
		t.Errorf("a changed field on an embedded movie sent `_vectors` %v, want none", sent.Vectors)
	}
	if stats.VectorsOmitted != 1 {
		t.Errorf("vectors omitted = %d, want 1", stats.VectorsOmitted)
	}

	if _, err := fx.pool.Exec(t.Context(), `UPDATE episodes SET title = 'Pilot, retitled' WHERE content_id = $1`, fx.id("E")); err != nil {
		t.Fatal(err)
	}
	event("E")
	stats = fx.requireSyncOK()
	fx.requireSentCounts(map[string]int{"E": 1})
	if sent := fx.sentRaw()["E"]; len(sent.Vectors) != 1 || string(sent.Vectors[embedder]) != "null" {
		t.Errorf("a changed episode sent `_vectors` %v, want the explicit null for %q", sent.Vectors, embedder)
	}
	if stats.VectorsOmitted != 0 {
		t.Errorf("vectors omitted = %d for an episode, want 0", stats.VectorsOmitted)
	}

	fx.setEmbedding("M", 0.25)
	event("M")
	stats = fx.requireSyncOK()
	fx.requireSentCounts(map[string]int{"M": 1})
	if sent := fx.sentRaw()["M"]; len(sent.Vectors[embedder]) < 100 || string(sent.Vectors[embedder]) == "null" {
		t.Errorf("a changed vector sent `_vectors` %.20s, want the vector", sent.Vectors[embedder])
	}
	if stats.VectorsOmitted != 0 {
		t.Errorf("vectors omitted = %d for a changed vector, want 0", stats.VectorsOmitted)
	}
}
