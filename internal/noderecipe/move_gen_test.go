package noderecipe

import (
	"testing"

	"github.com/alicebob/miniredis/v2"
	"github.com/redis/go-redis/v9"

	"github.com/Silo-Server/silo-server/internal/playback"
)

func TestMoveGenerationFencesStaleCardWritesAndDeletes(t *testing.T) {
	mr := miniredis.RunT(t)
	store := NewStore(redis.NewClient(&redis.Options{Addr: mr.Addr()}), 0)
	ctx := t.Context()

	cardGen2 := playback.RecipeCard{TranscodeNodeURL: "http://node-2", MoveGeneration: 2}
	applied, err := store.PutIfMoveGenAtLeast(ctx, "sess-1", cardGen2)
	if err != nil || !applied {
		t.Fatalf("gen 2 put = (%v, %v), want (true, nil)", applied, err)
	}

	// A delayed gen 1 write from another replica must be rejected.
	cardGen1 := playback.RecipeCard{TranscodeNodeURL: "http://node-1", MoveGeneration: 1}
	applied, err = store.PutIfMoveGenAtLeast(ctx, "sess-1", cardGen1)
	if err != nil || applied {
		t.Fatalf("stale gen 1 put = (%v, %v), want (false, nil)", applied, err)
	}
	got, ok, err := store.Lookup(ctx, "sess-1")
	if err != nil || !ok || got.TranscodeNodeURL != "http://node-2" {
		t.Fatalf("card after stale gen 1 put = (%+v, %v, %v), want node-2", got, ok, err)
	}

	// A delayed gen 1 delete (move to API) must not delete gen 2's card.
	applied, err = store.DeleteIfMoveGenAtLeast(ctx, "sess-1", 1)
	if err != nil || applied {
		t.Fatalf("stale gen 1 delete = (%v, %v), want (false, nil)", applied, err)
	}
	if _, ok, _ := store.Lookup(ctx, "sess-1"); !ok {
		t.Fatal("stale gen 1 delete wiped gen 2 card")
	}

	// A newer gen 3 delete succeeds and blocks any late gen 2 write.
	applied, err = store.DeleteIfMoveGenAtLeast(ctx, "sess-1", 3)
	if err != nil || !applied {
		t.Fatalf("gen 3 delete = (%v, %v), want (true, nil)", applied, err)
	}
	if _, ok, _ := store.Lookup(ctx, "sess-1"); ok {
		t.Fatal("card survived gen 3 delete")
	}
	applied, err = store.PutIfMoveGenAtLeast(ctx, "sess-1", cardGen2)
	if err != nil || applied {
		t.Fatalf("stale gen 2 put after gen 3 delete = (%v, %v), want (false, nil)", applied, err)
	}
}
