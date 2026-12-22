package handlers

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"os"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"
)

func TestPatchUnmatchedItemsIgnoredDB(t *testing.T) {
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

	prefix := fmt.Sprintf("unmatched-batch-%d", time.Now().UnixNano())
	u1, u2, matched, book := prefix+"-u1", prefix+"-u2", prefix+"-matched", prefix+"-book"
	t.Cleanup(func() {
		bg := context.Background()
		_, _ = pool.Exec(bg, `DELETE FROM media_items WHERE content_id LIKE $1`, prefix+"%")
	})

	for _, row := range []struct {
		id, kind, status string
		ignored          bool
	}{
		{u1, "movie", " UNMATCHED ", false},
		{u2, "series", "ambiguous", true},
		{matched, "movie", "matched", false},
		{book, "ebook", "unmatched", false},
	} {
		if row.ignored {
			if _, err := pool.Exec(ctx, `INSERT INTO media_items(content_id,type,title,status,genres,default_metadata_language,match_ignored_at) VALUES($1,$2,'Title',$3,'{}','en',NOW())`, row.id, row.kind, row.status); err != nil {
				t.Fatal(err)
			}
		} else {
			if _, err := pool.Exec(ctx, `INSERT INTO media_items(content_id,type,title,status,genres,default_metadata_language) VALUES($1,$2,'Title',$3,'{}','en')`, row.id, row.kind, row.status); err != nil {
				t.Fatal(err)
			}
		}
	}

	h := &LibraryHandler{pool: pool}
	var apiErr *APIError

	// Missing item in unignore fails atomically with 404; u1 untouched.
	if _, err := h.PatchUnmatchedItemsIgnored(ctx, []string{u1}, []string{prefix + "-missing"}); !errors.As(err, &apiErr) || apiErr.Status != http.StatusNotFound {
		t.Fatalf("missing unignore err = %v, want 404", err)
	}

	// Matched movie in ignore fails atomically with 409; u2 stays ignored.
	if _, err := h.PatchUnmatchedItemsIgnored(ctx, []string{u1, matched}, []string{u2}); !errors.As(err, &apiErr) || apiErr.Status != http.StatusConflict {
		t.Fatalf("matched ignore err = %v, want 409", err)
	}

	// Book in ignore fails atomically with 409.
	if _, err := h.PatchUnmatchedItemsIgnored(ctx, []string{book}, nil); !errors.As(err, &apiErr) || apiErr.Status != http.StatusConflict {
		t.Fatalf("book ignore err = %v, want 409", err)
	}

	// Valid mixed ignore (trimmed/case-folded status) + unignore commits atomically.
	res, err := h.PatchUnmatchedItemsIgnored(ctx, []string{u1}, []string{u2})
	if err != nil {
		t.Fatalf("PatchUnmatchedItemsIgnored valid: %v", err)
	}
	if res.Ignored != 1 || res.Unignored != 1 || res.Unchanged != 0 {
		t.Fatalf("result = %+v, want {1 1 0}", res)
	}

	// Replay is an idempotent no-op with 2 unchanged.
	res, err = h.PatchUnmatchedItemsIgnored(ctx, []string{u1}, []string{u2})
	if err != nil {
		t.Fatalf("replay: %v", err)
	}
	if res.Ignored != 0 || res.Unignored != 0 || res.Unchanged != 2 {
		t.Fatalf("replay result = %+v, want {0 0 2}", res)
	}
}
