package dialogue

import (
	"context"
	"errors"
	"fmt"
	"os"
	"reflect"
	"slices"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/Silo-Server/silo-server/internal/database"
	"github.com/Silo-Server/silo-server/internal/mediaartifact"
	"github.com/Silo-Server/silo-server/migrations"
)

func openTestPool(t *testing.T) *pgxpool.Pool {
	t.Helper()
	dsn := os.Getenv("SILO_TEST_DATABASE_URL")
	if dsn == "" {
		t.Skip("SILO_TEST_DATABASE_URL is not set")
	}
	pool, err := pgxpool.New(t.Context(), dsn)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(pool.Close)
	if err := database.RunMigrations(t.Context(), pool, migrations.FS, "sql"); err != nil {
		t.Fatalf("migrate test database: %v", err)
	}
	return pool
}

// seedMediaFiles inserts count media files in one folder and returns their
// IDs. Removing the files removes their transcripts by cascade.
func seedMediaFiles(t *testing.T, pool *pgxpool.Pool, count int) []int {
	t.Helper()
	ctx := t.Context()
	name := fmt.Sprintf("dialogue-store-%d", time.Now().UnixNano())
	var folderID int
	if err := pool.QueryRow(ctx, `INSERT INTO media_folders (type, name) VALUES ('series', $1) RETURNING id`, name).Scan(&folderID); err != nil {
		t.Fatalf("seed media folder: %v", err)
	}
	t.Cleanup(func() {
		cleanup := context.Background()
		for _, stmt := range []string{
			`DELETE FROM media_files WHERE media_folder_id = $1`,
			`DELETE FROM media_folders WHERE id = $1`,
		} {
			if _, err := pool.Exec(cleanup, stmt, folderID); err != nil {
				t.Errorf("clean dialogue fixture: %v", err)
			}
		}
	})
	rows, err := pool.Query(ctx, `
		INSERT INTO media_files (media_folder_id, file_path)
		SELECT $1::int, '/' || $2::text || '/e' || n || '.mkv' FROM generate_series(1, $3::int) AS n
		RETURNING id`, folderID, name, count)
	if err != nil {
		t.Fatalf("seed media files: %v", err)
	}
	defer rows.Close()
	var ids []int
	for rows.Next() {
		var id int
		if err := rows.Scan(&id); err != nil {
			t.Fatal(err)
		}
		ids = append(ids, id)
	}
	if err := rows.Err(); err != nil {
		t.Fatal(err)
	}
	slices.Sort(ids)
	return ids
}

func fileIdentity(fileID int) Identity {
	return Identity{FileHash: fmt.Sprintf("hash-%d", fileID), FileSize: 1_000_000 + int64(fileID), DurationSeconds: 1500}
}

func sidecarSource() Source {
	return Source{Chosen: &SourceRef{Kind: "sidecar", Path: "/m/e1.en.srt", Size: 2048, ModifiedAt: 1_700_000_000_000_000_000, ContentHash: "aa"}}
}

func embeddedSource() Source {
	return Source{
		Chosen: &SourceRef{Kind: "embedded", StreamIndex: 3, ContainerTrackID: "4", Codec: "subrip", FileModifiedAt: 1_700_000_000_000_000_000},
	}
}

func mustPayload(t *testing.T, text string) []byte {
	t.Helper()
	payload, err := Encode(Transcript{Cues: []Cue{{Start: time.Second, End: 2 * time.Second, Text: text}}})
	if err != nil {
		t.Fatal(err)
	}
	return payload
}

// storeFixture is the store under test, its pool and the files its cases use.
type storeFixture struct {
	pool  *pgxpool.Pool
	store *Store
	ids   []int
}

const fixtureLanguage = "en"

func (f *storeFixture) claim(t *testing.T, id int, node string, src Source) bool {
	t.Helper()
	rows, _, err := f.store.Status(t.Context(), []int{id}, fixtureLanguage)
	if err != nil {
		t.Fatal(err)
	}
	ok, err := f.store.Claim(t.Context(), Key{id, fixtureLanguage}, node, fileIdentity(id), src, rows[id].UpdatedAt)
	if err != nil {
		t.Fatalf("Claim(file %d, %s): %v", id, node, err)
	}
	return ok
}

func (f *storeFixture) complete(t *testing.T, id int, node string, src Source, payload []byte) bool {
	t.Helper()
	ok, err := f.store.Complete(t.Context(), Key{id, fixtureLanguage}, node, fileIdentity(id), src, payload, 1)
	if err != nil {
		t.Fatalf("Complete(file %d, %s): %v", id, node, err)
	}
	return ok
}

func (f *storeFixture) fail(t *testing.T, id int, node string, src Source) {
	t.Helper()
	if err := f.store.RecordFailure(t.Context(), Key{id, fixtureLanguage}, node, fileIdentity(id), src, errors.New("read failed")); err != nil {
		t.Fatal(err)
	}
}

func (f *storeFixture) exec(t *testing.T, query string, args ...any) {
	t.Helper()
	if _, err := f.pool.Exec(t.Context(), query, args...); err != nil {
		t.Fatalf("%s: %v", query, err)
	}
}

// row returns a file's row and the database's now() read with it.
func (f *storeFixture) row(t *testing.T, id int) (Row, time.Time) {
	t.Helper()
	rows, now, err := f.store.Status(t.Context(), []int{id}, fixtureLanguage)
	if err != nil {
		t.Fatal(err)
	}
	r, ok := rows[id]
	if !ok {
		t.Fatalf("file %d has no row", id)
	}
	return r, now
}

// wantBackoff checks that file id's row holds failures failed builds and that
// its retry_after lies RetryDelay(failures) ahead, both measured on the
// database's clock. The minute of slack covers the time between the write and
// this read.
func (f *storeFixture) wantBackoff(t *testing.T, id, failures int) {
	t.Helper()
	var (
		count int
		secs  float64
	)
	err := f.pool.QueryRow(t.Context(), `
		SELECT failure_count, extract(epoch FROM retry_after - now())::float8
		FROM dialogue_transcripts WHERE media_file_id = $1`, id).Scan(&count, &secs)
	if err != nil {
		t.Fatal(err)
	}
	want := mediaartifact.RetryDelay(failures)
	left := time.Duration(secs * float64(time.Second))
	if count != failures || left > want+time.Second || left < want-time.Minute {
		t.Errorf("after %d failures: failure_count = %d, retry_after in %v; want %d and about %v", failures, count, left, failures, want)
	}
}

// failedOverComplete leaves a complete row for source A, then node n1's
// failed rebuild for source B: n1 claims the row for B, then fails it.
func (f *storeFixture) failedOverComplete(t *testing.T, id int) {
	t.Helper()
	if !f.claim(t, id, "n1", sidecarSource()) || !f.complete(t, id, "n1", sidecarSource(), mustPayload(t, "a")) {
		t.Fatal("setup: n1 could not build source A")
	}
	if !f.claim(t, id, "n1", embeddedSource()) {
		t.Fatal("setup: n1 could not claim the row for source B")
	}
	f.fail(t, id, "n1", embeddedSource())
}

func (f *storeFixture) failureOverCompleteRowBacksOff(t *testing.T) {
	id := f.ids[0]
	f.failedOverComplete(t, id)
	r, now := f.row(t, id)
	if r.State != StateFailed || !reflect.DeepEqual(r.Source, embeddedSource()) {
		t.Fatalf("row = %s with source %+v, want failed with source B", r.State, r.Source)
	}
	if r.RetryAfter == nil || !r.RetryAfter.After(now) {
		t.Fatalf("retry_after = %v, want after the database's now() %v", r.RetryAfter, now)
	}
	if f.claim(t, id, "n2", embeddedSource()) {
		t.Fatal("n2 claimed a failed row that is backing off")
	}
	// A file with no row is absent, and now() still comes back.
	rows, now, err := f.store.Status(t.Context(), []int{f.ids[1]}, fixtureLanguage)
	if err != nil || len(rows) != 0 || now.IsZero() {
		t.Fatalf("Status of a file with no row = %v, %v, %v; want no rows and a time", rows, now, err)
	}
}

func (f *storeFixture) failurePastRetryAfterIsClaimable(t *testing.T) {
	id := f.ids[2]
	f.failedOverComplete(t, id)
	f.exec(t, `UPDATE dialogue_transcripts SET retry_after = now() - interval '1 minute' WHERE media_file_id = $1`, id)
	if !f.claim(t, id, "n2", embeddedSource()) {
		t.Fatal("n2 could not claim a failed row whose retry_after passed")
	}
	r, now := f.row(t, id)
	if r.State != StateBuilding || r.ClaimExpiresAt == nil || !r.ClaimExpiresAt.After(now) {
		t.Fatalf("row = %s, lease %v; want building with a lease after %v", r.State, r.ClaimExpiresAt, now)
	}
	var failures int
	if err := f.pool.QueryRow(t.Context(), `SELECT failure_count FROM dialogue_transcripts WHERE media_file_id = $1`, id).Scan(&failures); err != nil {
		t.Fatal(err)
	}
	if failures != 1 {
		t.Fatalf("failure_count after the claim = %d, want 1 (the claim keeps it)", failures)
	}
}

func (f *storeFixture) liveLeaseRefusesUntilItExpires(t *testing.T) {
	id := f.ids[3]
	if !f.claim(t, id, "n1", sidecarSource()) {
		t.Fatal("n1 could not claim a free file")
	}
	if f.claim(t, id, "n2", sidecarSource()) {
		t.Fatal("n2 claimed a file under n1's live lease")
	}
	f.exec(t, `UPDATE dialogue_transcripts SET claim_expires_at = now() - interval '1 minute' WHERE media_file_id = $1`, id)
	if !f.claim(t, id, "n2", sidecarSource()) {
		t.Fatal("n2 could not claim a file whose lease expired")
	}
}

func (f *storeFixture) completeFromAnotherNodeWritesNothing(t *testing.T) {
	id := f.ids[4]
	if !f.claim(t, id, "n1", sidecarSource()) {
		t.Fatal("n1 could not claim a free file")
	}
	if f.complete(t, id, "n2", sidecarSource(), mustPayload(t, "n2")) {
		t.Fatal("n2 completed a build n1 holds")
	}
	if r, _ := f.row(t, id); r.State != StateBuilding {
		t.Fatalf("row = %s after n2's Complete, want still building", r.State)
	}
	if !f.complete(t, id, "n1", sidecarSource(), mustPayload(t, "n1")) {
		t.Fatal("n1 could not complete its own build")
	}
	if r, _ := f.row(t, id); r.State != StateComplete {
		t.Fatalf("row = %s after n1's Complete, want complete", r.State)
	}
}

func (f *storeFixture) payloadsFollowTheOrderAsked(t *testing.T) {
	files := f.ids[10:]
	completeIDs := files[:120]
	for _, id := range completeIDs {
		text := fmt.Sprintf("line of %d", id)
		if !f.claim(t, id, "n1", sidecarSource()) || !f.complete(t, id, "n1", sidecarSource(), mustPayload(t, text)) {
			t.Fatalf("setup: could not build file %d", id)
		}
	}
	for _, id := range files[120:122] {
		if !f.claim(t, id, "n1", sidecarSource()) {
			t.Fatalf("setup: could not claim file %d", id)
		}
		f.fail(t, id, "n1", sidecarSource())
	}
	for _, id := range files[122:124] {
		if !f.claim(t, id, "n1", sidecarSource()) {
			t.Fatalf("setup: could not claim file %d", id)
		}
	}

	// Ask in reverse order, so an ID-ordered result cannot pass.
	asked := slices.Clone(files[:124])
	slices.Reverse(asked)
	var got []int
	err := f.store.Payloads(t.Context(), asked, fixtureLanguage, func(fileID int, ident Identity, src Source, payload []byte) error {
		got = append(got, fileID)
		if ident != fileIdentity(fileID) || !reflect.DeepEqual(src, sidecarSource()) {
			t.Errorf("file %d came back with identity %+v and source %+v", fileID, ident, src)
		}
		tr, err := Decode(payload)
		if err != nil {
			return err
		}
		if want := fmt.Sprintf("line of %d", fileID); len(tr.Cues) != 1 || tr.Cues[0].Text != want {
			t.Errorf("file %d came back with cues %+v, want one cue %q", fileID, tr.Cues, want)
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	want := slices.Clone(completeIDs)
	slices.Reverse(want)
	if !slices.Equal(got, want) {
		t.Fatalf("each ran for %d files in order %v, want the %d complete files in the order asked", len(got), got, len(want))
	}

	stopped := 0
	err = f.store.Payloads(t.Context(), asked, fixtureLanguage, func(int, Identity, Source, []byte) error {
		stopped++
		if stopped == 5 {
			return errStop
		}
		return nil
	})
	if err != nil || stopped != 5 {
		t.Fatalf("after errStop: err = %v, each ran %d times; want nil and 5", err, stopped)
	}
}

func (f *storeFixture) claimTakesARowOfAnotherSourceOrIdentity(t *testing.T) {
	for i, c := range []struct {
		name string
		grow int64
		src  Source
	}{
		{"source", 0, embeddedSource()},
		{"identity", 1, sidecarSource()},
	} {
		t.Run(c.name, func(t *testing.T) {
			id := f.ids[5+i]
			if !f.claim(t, id, "n1", sidecarSource()) || !f.complete(t, id, "n1", sidecarSource(), mustPayload(t, "a")) {
				t.Fatal("setup: n1 could not build source A")
			}
			if f.claim(t, id, "n2", sidecarSource()) {
				t.Fatal("n2 claimed a current complete row")
			}
			ident := fileIdentity(id)
			ident.FileSize += c.grow
			r, _ := f.row(t, id)
			ok, err := f.store.Claim(t.Context(), Key{id, fixtureLanguage}, "n2", ident, c.src, r.UpdatedAt)
			if err != nil {
				t.Fatal(err)
			}
			if !ok {
				t.Fatalf("n2 could not claim a complete row whose %s differs", c.name)
			}
			if r, _ := f.row(t, id); r.State != StateBuilding || r.Identity != ident || !reflect.DeepEqual(r.Source, c.src) {
				t.Fatalf("row = %s with identity %+v and source %+v, want building under n2's identity and source", r.State, r.Identity, r.Source)
			}
		})
	}
}

func (f *storeFixture) ownBuildFailureBacksOffAndCountsUp(t *testing.T) {
	id := f.ids[7]
	for failures := 1; failures <= 2; failures++ {
		if !f.claim(t, id, "n1", sidecarSource()) {
			t.Fatalf("n1 could not claim before failure %d", failures)
		}
		f.fail(t, id, "n1", sidecarSource())
		if r, _ := f.row(t, id); r.State != StateFailed {
			t.Fatalf("row = %s after n1's failure of its own build, want failed", r.State)
		}
		f.wantBackoff(t, id, failures)
		f.exec(t, `UPDATE dialogue_transcripts SET retry_after = now() - interval '1 minute' WHERE media_file_id = $1`, id)
	}
}

func (f *storeFixture) failureLeavesACurrentCompleteRow(t *testing.T) {
	id := f.ids[8]
	payload := mustPayload(t, "kept")
	if !f.claim(t, id, "n1", sidecarSource()) || !f.complete(t, id, "n1", sidecarSource(), payload) {
		t.Fatal("setup: n1 could not build the row")
	}
	f.fail(t, id, "n2", sidecarSource())
	var (
		failures int
		stored   []byte
	)
	if err := f.pool.QueryRow(t.Context(), `SELECT failure_count, payload FROM dialogue_transcripts WHERE media_file_id = $1`, id).Scan(&failures, &stored); err != nil {
		t.Fatal(err)
	}
	if r, _ := f.row(t, id); r.State != StateComplete || r.RetryAfter != nil || failures != 0 || !slices.Equal(stored, payload) {
		t.Fatalf("row = %s, retry_after %v, failure_count %d, payload kept %t; want a complete row untouched by n2's failure",
			r.State, r.RetryAfter, failures, slices.Equal(stored, payload))
	}
}

// TestDialogueStoreBackoffAndLeaseDB pins the store's rules against Postgres:
// a failed rebuild backs off for every node and counts up per identity and
// source, a current row survives another node's failure, a claim takes a row
// whose identity or source changed, one node holds a build at a time, and
// payloads come back in the order asked.
func TestDialogueStoreBackoffAndLeaseDB(t *testing.T) {
	pool := openTestPool(t)
	f := &storeFixture{pool: pool, store: NewStore(pool), ids: seedMediaFiles(t, pool, 140)}
	t.Run("failure_over_complete_row_backs_off_on_every_node", f.failureOverCompleteRowBacksOff)
	t.Run("failure_past_retry_after_is_claimable", f.failurePastRetryAfterIsClaimable)
	t.Run("live_lease_refuses_until_it_expires", f.liveLeaseRefusesUntilItExpires)
	t.Run("complete_from_another_node_writes_nothing", f.completeFromAnotherNodeWritesNothing)
	t.Run("claim_takes_a_row_of_another_source_or_identity", f.claimTakesARowOfAnotherSourceOrIdentity)
	t.Run("own_build_failure_backs_off_and_counts_up", f.ownBuildFailureBacksOffAndCountsUp)
	t.Run("failure_leaves_a_current_complete_row", f.failureLeavesACurrentCompleteRow)
	t.Run("payloads_follow_the_order_asked", f.payloadsFollowTheOrderAsked)
}

// versionedWriters is two stores over one table, one per payload version, and
// the files their cases use. Each case uses one file.
type versionedWriters struct {
	pool   *pgxpool.Pool
	v1, v2 *Store
	ids    []int
}

func (w *versionedWriters) claim(t *testing.T, s *Store, id int, node string, src Source) bool {
	t.Helper()
	rows, _, err := s.Status(t.Context(), []int{id}, fixtureLanguage)
	if err != nil {
		t.Fatal(err)
	}
	ok, err := s.Claim(t.Context(), Key{id, fixtureLanguage}, node, fileIdentity(id), src, rows[id].UpdatedAt)
	if err != nil {
		t.Fatalf("Claim(file %d, %s, version %d): %v", id, node, s.version, err)
	}
	return ok
}

func (w *versionedWriters) complete(t *testing.T, s *Store, id int, node string, src Source, payload []byte) bool {
	t.Helper()
	ok, err := s.Complete(t.Context(), Key{id, fixtureLanguage}, node, fileIdentity(id), src, payload, 1)
	if err != nil {
		t.Fatalf("Complete(file %d, %s, version %d): %v", id, node, s.version, err)
	}
	return ok
}

func (w *versionedWriters) fail(t *testing.T, s *Store, id int, node string, src Source) {
	t.Helper()
	if err := s.RecordFailure(t.Context(), Key{id, fixtureLanguage}, node, fileIdentity(id), src, errors.New("read failed")); err != nil {
		t.Fatal(err)
	}
}

// wantRow checks a file's state, version and source, and the payload when
// payload is not nil.
func (w *versionedWriters) wantRow(t *testing.T, id int, state State, version int, src Source, payload []byte) {
	t.Helper()
	rows, _, err := w.v2.Status(t.Context(), []int{id}, fixtureLanguage)
	if err != nil {
		t.Fatal(err)
	}
	r, ok := rows[id]
	if !ok || r.State != state || r.Version != version || !reflect.DeepEqual(r.Source, src) {
		t.Fatalf("row = %+v (found %t), want %s at version %d with source %+v", r, ok, state, version, src)
	}
	if payload == nil {
		return
	}
	var stored []byte
	if err := w.pool.QueryRow(t.Context(), `SELECT payload FROM dialogue_transcripts WHERE media_file_id = $1`, id).Scan(&stored); err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(stored, payload) {
		t.Fatalf("file %d payload was overwritten", id)
	}
}

// TestNoWriterDowngradesANewerRowDB is the two-writer proof of the payload
// version rule: a server at version 1 and one at version 2 share the table,
// and no sequence of their claims, completions and failures leaves a row at
// version 1 over one at version 2.
func TestNoWriterDowngradesANewerRowDB(t *testing.T) {
	pool := openTestPool(t)
	w := &versionedWriters{
		pool: pool, v1: &Store{pool: pool, version: 1}, v2: &Store{pool: pool, version: 2},
		ids: seedMediaFiles(t, pool, 7),
	}
	a, b := sidecarSource(), embeddedSource()

	t.Run("a version 2 row refuses a version 1 claim even with a changed source", func(t *testing.T) {
		id := w.ids[0]
		payload := mustPayload(t, "v2")
		if !w.claim(t, w.v2, id, "n2", a) || !w.complete(t, w.v2, id, "n2", a, payload) {
			t.Fatal("setup: the version 2 server could not build source A")
		}
		if w.claim(t, w.v1, id, "n1", b) {
			t.Fatal("the version 1 server took a version 2 row for a changed source")
		}
		w.wantRow(t, id, StateComplete, 2, a, payload)
	})

	t.Run("a version 1 complete row is taken by a version 2 claim of the same source", func(t *testing.T) {
		id := w.ids[1]
		if !w.claim(t, w.v1, id, "n1", a) || !w.complete(t, w.v1, id, "n1", a, mustPayload(t, "v1")) {
			t.Fatal("setup: the version 1 server could not build source A")
		}
		if !w.claim(t, w.v2, id, "n2", a) {
			t.Fatal("the version 2 server could not rebuild a version 1 row")
		}
		w.wantRow(t, id, StateBuilding, 2, a, nil)
	})

	t.Run("a version 1 live lease holds against version 2 until the source changes", func(t *testing.T) {
		id := w.ids[2]
		if !w.claim(t, w.v1, id, "n1", a) {
			t.Fatal("setup: the version 1 server could not claim")
		}
		if w.claim(t, w.v2, id, "n2", a) {
			t.Fatal("the version 2 server took a live lease for a version alone")
		}
		if !w.claim(t, w.v2, id, "n2", b) {
			t.Fatal("the version 2 server could not take the lease for a changed source")
		}
		w.wantRow(t, id, StateBuilding, 2, b, nil)
	})

	t.Run("a version 1 failure inside its backoff is claimed by version 2", func(t *testing.T) {
		id := w.ids[3]
		if !w.claim(t, w.v1, id, "n1", a) {
			t.Fatal("setup: the version 1 server could not claim")
		}
		w.fail(t, w.v1, id, "n1", a)
		w.wantRow(t, id, StateFailed, 1, a, nil)
		if w.claim(t, w.v1, id, "n1", a) {
			t.Fatal("the version 1 server claimed its own failure inside the backoff")
		}
		if !w.claim(t, w.v2, id, "n2", a) {
			t.Fatal("the version 2 server could not claim a version 1 failure inside its backoff")
		}
		w.wantRow(t, id, StateBuilding, 2, a, nil)
	})

	t.Run("a build that lost its lease to a version 2 build writes nothing", func(t *testing.T) {
		id := w.ids[4]
		payload := mustPayload(t, "v2")
		if !w.claim(t, w.v1, id, "n1", a) {
			t.Fatal("setup: the version 1 server could not claim")
		}
		if !w.claim(t, w.v2, id, "n2", b) || !w.complete(t, w.v2, id, "n2", b, payload) {
			t.Fatal("setup: the version 2 server could not take the lease and build source B")
		}
		w.fail(t, w.v1, id, "n1", a)
		w.wantRow(t, id, StateComplete, 2, b, payload)
		if w.complete(t, w.v1, id, "n1", a, mustPayload(t, "v1")) {
			t.Fatal("the version 1 build completed after losing its lease")
		}
		w.wantRow(t, id, StateComplete, 2, b, payload)
	})

	t.Run("each store reads only the payloads of its own version", func(t *testing.T) {
		w.eachStoreReadsItsOwnVersion(t, a)
	})
}

// eachStoreReadsItsOwnVersion builds a row at each version and checks that each store reads back only its own.
func (w *versionedWriters) eachStoreReadsItsOwnVersion(t *testing.T, a Source) {
	t.Helper()
	id1, id2 := w.ids[5], w.ids[6]
	if !w.claim(t, w.v1, id1, "n1", a) || !w.complete(t, w.v1, id1, "n1", a, mustPayload(t, "v1")) ||
		!w.claim(t, w.v2, id2, "n2", a) || !w.complete(t, w.v2, id2, "n2", a, mustPayload(t, "v2")) {
		t.Fatal("setup: could not build a row at each version")
	}
	for _, tc := range []struct {
		store *Store
		want  []int
	}{{w.v1, []int{id1}}, {w.v2, []int{id2}}} {
		var got []int
		err := tc.store.Payloads(t.Context(), []int{id1, id2}, fixtureLanguage, func(fileID int, _ Identity, _ Source, _ []byte) error {
			got = append(got, fileID)
			return nil
		})
		if err != nil || !slices.Equal(got, tc.want) {
			t.Errorf("Payloads at version %d = %v, %v; want %v", tc.store.version, got, err, tc.want)
		}
	}
}
