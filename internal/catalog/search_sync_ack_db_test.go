package catalog

import "testing"

// A 2xx answer to a write or a delete that carries no task UID leaves the
// write's fate unknown: the task may exist and apply later. Reading the missing
// UID as task 0 would poll an unrelated task, find it finished, and drop the
// title's row while the write is still pending. An explicit task UID 0 is a
// task like any other.
func TestSearchSyncKeepsATitlePinnedWhenTheAcknowledgmentHasNoTaskDB(t *testing.T) {
	for _, tt := range []struct {
		name string
		ack  string
		// wantTask is the task UID the row holds afterwards; nil means the row has
		// none, which is what an unknown outcome leaves.
		wantTask *int64
	}{
		{"an empty object", `{}`, nil},
		{"a null task UID", `{"taskUid":null}`, nil},
		{"an explicit task 0", `{"taskUid":0}`, new(int64(0))},
	} {
		for _, kind := range []string{"write", "delete"} {
			t.Run(kind+" with "+tt.name, func(t *testing.T) {
				fx := newSearchSyncFixture(t, 10)
				fx.serveFetch()
				fx.addMovie("T", "Title A")
				fx.addEvent(fx.pool, SearchIndexEventUpsert, "T", "")
				fx.runUntilCaughtUp()

				if kind == "write" {
					fx.setTitle("T", "Title B")
					fx.addEvent(fx.pool, SearchIndexEventUpsert, "T", "")
				} else {
					if _, err := fx.pool.Exec(t.Context(), `DELETE FROM media_items WHERE content_id = $1`, fx.id("T")); err != nil {
						t.Fatal(err)
					}
					fx.addEvent(fx.pool, SearchIndexEventDelete, "T", "")
				}
				fx.fake.mu.Lock()
				fx.fake.ack = tt.ack
				fx.fake.mu.Unlock()
				fx.resetSent()
				if _, err := fx.run(); err == nil {
					t.Fatal("the run succeeded, want the acknowledgment's error")
				}

				exists, uid := fx.unconfirmed("T")
				switch {
				case !exists:
					t.Fatal("the title has no row after an acknowledgment that cannot be trusted")
				case tt.wantTask == nil && uid != nil:
					t.Errorf("row holds task %d, want no task", *uid)
				case tt.wantTask != nil && (uid == nil || *uid != *tt.wantTask):
					t.Errorf("row holds task %v, want %d", uid, *tt.wantTask)
				}
			})
		}
	}
}
