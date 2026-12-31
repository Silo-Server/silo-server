package dialogue

import (
	"context"
	"testing"
	"time"

	"github.com/Silo-Server/silo-server/internal/models"
)

// TestEnsureHonorsBackoffOfAFailedRowDB pins what a build does with a file
// whose last build failed: while the backoff runs it reads nothing, and once
// the backoff is over it reads again and the failure count goes on counting,
// so the delay doubles. It runs against the real store: only the claim
// statement decides, and it compares the source the caller hands it with the
// stored one.
func TestEnsureHonorsBackoffOfAFailedRowDB(t *testing.T) {
	pool := openTestPool(t)
	ctx := t.Context()
	ids := seedMediaFiles(t, pool, 1)

	// One embedded track the index cannot read: every build of the file fails.
	w := newWorld(t).addEmbedded(0)
	w.file.ID = ids[0]
	index := &fakeIndex{}
	builder := NewBuilder(BuilderConfig{Node: "n1", Store: NewStore(pool), Lister: w.lister(), Index: index, Downloads: &fakeDownloads{}})
	ensure := func() {
		t.Helper()
		if err := builder.Ensure(ctx, w.file, describeLanguage); err != nil {
			t.Fatalf("Ensure: %v", err)
		}
	}
	failureCount := func() int {
		t.Helper()
		var n int
		if err := pool.QueryRow(ctx, `SELECT failure_count FROM dialogue_transcripts WHERE media_file_id = $1 AND language = $2`,
			ids[0], describeLanguage).Scan(&n); err != nil {
			t.Fatalf("read failure count: %v", err)
		}
		return n
	}

	ensure()
	if index.calls != 1 || failureCount() != 1 {
		t.Fatalf("first build: %d index reads, failure count %d; want 1 and 1", index.calls, failureCount())
	}

	ensure()
	if index.calls != 1 || failureCount() != 1 {
		t.Fatalf("a build during the backoff: %d index reads in all, failure count %d; want it to read nothing (1 and 1)", index.calls, failureCount())
	}

	if _, err := pool.Exec(ctx, `UPDATE dialogue_transcripts SET retry_after = now() - interval '1 second' WHERE media_file_id = $1`, ids[0]); err != nil {
		t.Fatal(err)
	}
	ensure()
	if index.calls != 2 || failureCount() != 2 {
		t.Fatalf("a build after the backoff: %d index reads in all, failure count %d; want it to read again and count on (2 and 2)", index.calls, failureCount())
	}

	// A node that stopped while retrying leaves the row building under the
	// claim's descriptor, which skips every source, with its lease run out.
	// The next build is a retry still: it reads the source, and does not
	// record a failure of reading nothing.
	if _, err := pool.Exec(ctx, `UPDATE dialogue_transcripts SET status = 'building', claimed_by = 'stopped-node',
		claim_expires_at = now() - interval '1 second', retry_after = NULL WHERE media_file_id = $1`, ids[0]); err != nil {
		t.Fatal(err)
	}
	ensure()
	if index.calls != 3 || failureCount() != 3 {
		t.Fatalf("a build after a stopped retry: %d index reads in all, failure count %d; want it to read again (3 and 3)", index.calls, failureCount())
	}
}

// TestEnsureLeavesALiveLeaseOfASkippedSourceAloneDB pins what a build does
// when another node claimed the file after this node's read: the stored row
// is building, under a live lease, and its source skips a track that already
// failed. Ensure must claim with that same descriptor, so the claim statement
// refuses the live lease; with any other it would take the lease and read the
// failed track again with no backoff.
func TestEnsureLeavesALiveLeaseOfASkippedSourceAloneDB(t *testing.T) {
	pool := openTestPool(t)
	ctx := t.Context()
	ids := seedMediaFiles(t, pool, 1)

	// Two embedded tracks: the first failed for the other node, the second is what it builds from.
	w := newWorld(t).addEmbedded(0).addEmbedded(1)
	w.file.ID = ids[0]
	store := NewStore(pool)
	lists, err := w.lister().Candidates(ctx, []*models.MediaFile{w.file}, describeLanguage, nil)
	if err != nil {
		t.Fatal(err)
	}
	refs := refsOf(lists[ids[0]])
	if len(refs) != 2 {
		t.Fatalf("the world lists %d sources, want 2", len(refs))
	}
	const holder = "node-a/holder"
	key := Key{MediaFileID: ids[0], Language: describeLanguage}
	if won, err := store.Claim(ctx, key, holder, IdentityOf(w.file), Describe(refs, refs[:1]), time.Time{}); err != nil || !won {
		t.Fatalf("seed claim: won %v, error %v", won, err)
	}

	index := &fakeIndex{}
	builder := NewBuilder(BuilderConfig{Node: "n2", Store: store, Lister: w.lister(), Index: index, Downloads: &fakeDownloads{}})
	if err := builder.Ensure(ctx, w.file, describeLanguage); err != nil {
		t.Fatalf("Ensure: %v", err)
	}
	if index.calls != 0 {
		t.Fatalf("a build under another node's live lease made %d index reads, want none", index.calls)
	}
	var claimedBy string
	if err := pool.QueryRow(ctx, `SELECT claimed_by FROM dialogue_transcripts WHERE media_file_id = $1 AND language = $2`,
		ids[0], describeLanguage).Scan(&claimedBy); err != nil {
		t.Fatal(err)
	}
	if claimedBy != holder {
		t.Fatalf("the row is held by %q, want %q to keep it", claimedBy, holder)
	}
}

// statusThen runs then once, after a build has read the file's row and before
// it claims it.
type statusThen struct {
	*Store
	then func()
}

func (s *statusThen) Status(ctx context.Context, ids []int, language string) (map[int]Row, time.Time, error) {
	rows, now, err := s.Store.Status(ctx, ids, language)
	if s.then != nil {
		s.then()
		s.then = nil
	}
	return rows, now, err
}

// TestEnsureLeavesARowWrittenSinceItLookedDB: two servers build a file at once,
// whose only text cannot be read. The one with Tesseract stores what it read
// from the pictures; the one without, which looked before that, must not
// replace it with its own failure.
func TestEnsureLeavesARowWrittenSinceItLookedDB(t *testing.T) {
	pool := openTestPool(t)
	ctx := t.Context()
	ids := seedMediaFiles(t, pool, 1)
	w := newWorld(t)
	w.file.ID, w.file.Container = ids[0], "mkv"
	w.file.SubtitleTracks = []models.SubtitleTrack{
		{Index: 0, ContainerTrackID: "1", Language: "eng", Codec: "subrip"}, pgs(1, "eng"),
	}
	store := NewStore(pool)
	pictures := fakePictures{"2": 400}
	reads := NewBuilder(BuilderConfig{Node: "reads", Store: store, Lister: pictureLister(w, nil), Index: &fakeIndex{}, Pictures: pictures, PictureText: pictures})
	seen := &statusThen{Store: store, then: func() {
		if err := reads.Ensure(ctx, w.file, "en"); err != nil {
			t.Fatal(err)
		}
	}}
	bare := NewBuilder(BuilderConfig{Node: "bare", Store: seen, Lister: w.lister(), Index: &fakeIndex{}})
	if err := bare.Ensure(ctx, w.file, "en"); err != nil {
		t.Fatal(err)
	}
	rows, _, err := store.Status(ctx, ids, "en")
	if err != nil {
		t.Fatal(err)
	}
	if row := rows[ids[0]]; row.State != StateComplete || row.Source.Chosen == nil || row.Source.Chosen.Kind != KindPicture {
		t.Fatalf("row = %s from %+v, want the transcript read from pictures", row.State, row.Source)
	}
}
