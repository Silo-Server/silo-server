package pgstore

import (
	"context"
	"testing"
	"time"

	"github.com/google/uuid"
)

// Finishing part one offline, then playing part two on another device, must not
// mark the whole film or episode watched when the first device syncs: its event
// carries a position inside one file. A single-file title still latches.
func TestLatchCompletionLeavesMultipartVideosDB(t *testing.T) {
	pool := testPool(t)
	ctx := t.Context()
	store := newStore(pool, seedTestUser(t, pool, "latch-multipart"))
	var library int
	if err := pool.QueryRow(ctx, `INSERT INTO media_folders(type,name,enabled) VALUES('movies',$1,true) RETURNING id`, uuid.NewString()).Scan(&library); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		_, _ = pool.Exec(context.WithoutCancel(ctx), `DELETE FROM media_files WHERE media_folder_id = $1`, library)
		_, _ = pool.Exec(context.WithoutCancel(ctx), `DELETE FROM media_folders WHERE id = $1`, library)
	})
	finishedAt := time.Now().UTC().Add(-time.Hour).Truncate(time.Second)
	for _, tc := range []struct {
		name    string
		episode bool
		parts   int
		want    bool
	}{
		{name: "single file", parts: 1, want: true},
		{name: "multipart movie", parts: 2},
		{name: "split episode", episode: true, parts: 2},
	} {
		t.Run(tc.name, func(t *testing.T) {
			item := uuid.NewString()
			content, episode := item, (*string)(nil)
			if tc.episode {
				content, episode = uuid.NewString(), &item
				if _, err := pool.Exec(ctx, `INSERT INTO media_items(content_id,type,title,genres) VALUES($1,'series','Title','{}')`, content); err != nil {
					t.Fatal(err)
				}
				t.Cleanup(func() {
					_, _ = pool.Exec(context.WithoutCancel(ctx), `DELETE FROM media_items WHERE content_id = $1`, content)
				})
				if _, err := pool.Exec(ctx, `INSERT INTO episodes(content_id,series_id,season_number,episode_number) VALUES($1,$2,1,1)`, item, content); err != nil {
					t.Fatal(err)
				}
			}
			for part := 1; part <= tc.parts; part++ {
				if _, err := pool.Exec(ctx, `INSERT INTO media_files(media_folder_id,file_path,content_id,episode_id,presentation_part_index,presentation_part_total)
					VALUES($1,$2,$3,$4,$5,$6)`, library, "/latch/"+uuid.NewString()+".mkv", content, episode, part, tc.parts); err != nil {
					t.Fatal(err)
				}
			}
			if applied, err := store.SetProgressIfNewer(ctx, "p1", item, 600, 3600, false, finishedAt.Add(30*time.Minute)); err != nil || !applied {
				t.Fatalf("newer progress = %v, %v", applied, err)
			}
			if latched, err := store.LatchCompletion(ctx, "p1", item, finishedAt); err != nil || latched != tc.want {
				t.Fatalf("latched = %v, %v; want %v", latched, err, tc.want)
			}
		})
	}
}
