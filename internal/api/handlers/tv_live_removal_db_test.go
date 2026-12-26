package handlers

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/jackc/pgx/v5"

	"github.com/Silo-Server/silo-server/internal/blobstore"
	"github.com/Silo-Server/silo-server/internal/blobstore/blobstoretest"
	"github.com/Silo-Server/silo-server/internal/livetv"
	"github.com/Silo-Server/silo-server/internal/livetv/ingest"
)

func (f *liveSourcesFixture) channelID(sourceID, key string) string {
	f.t.Helper()
	var id string
	if err := f.pool.QueryRow(context.Background(), `SELECT id FROM tv_channels WHERE source_id = $1 AND source_channel_id = $2`,
		sourceID, key).Scan(&id); err != nil {
		f.t.Fatal(err)
	}
	return id
}

// countingStore counts the prefix deletes a store is asked for.
type countingStore struct {
	blobstore.Store
	deletes atomic.Int64
}

func (c *countingStore) DeletePrefix(ctx context.Context, prefix string) (int, error) {
	c.deletes.Add(1)
	return c.Store.DeletePrefix(ctx, prefix)
}

// TestARemovedChannelsUploadedLogoGoesToTheCollectorDB pins what happens
// to uploaded logos when a refresh removes channels: the
// refresh deletes nothing from storage itself, however many it removes;
// the directory of each removed channel with an uploaded logo is queued,
// and the collector's namespace finds it dead while a kept channel's is
// live.
func TestARemovedChannelsUploadedLogoGoesToTheCollectorDB(t *testing.T) {
	f := newLiveSourcesFixture(t)
	ctx := context.Background()
	assets := &countingStore{Store: blobstoretest.New()}
	f.adapter.Channels = make([]livetv.LineupChannel, 60)
	for i := range f.adapter.Channels {
		f.adapter.Channels[i] = livetv.LineupChannel{Key: fmt.Sprintf("id:%d", i), KeyMethod: livetv.KeyChannelID, Name: fmt.Sprintf("Ch %d", i),
			Locator: livetv.NewSecret(fmt.Sprintf("http://media.example/%d.ts", i))}
	}
	zero := 0
	src := f.source("removal-logo", livetv.SourceEdit{Enabled: new(true), RemoveUnlistedAfterDays: &zero, ChangesHeavily: new(true)})
	f.refresh(src.ID)
	kept, removed := f.channelID(src.ID, "id:0"), f.channelID(src.ID, "id:59")
	dirs := map[string]string{}
	for _, id := range []string{kept, removed} {
		key := collectionImageDir(tvChannelImagePrefix, id, tvChannelLogoKind) + "/logo.1.webp"
		if err := assets.Put(ctx, key, []byte("logo")); err != nil {
			t.Fatal(err)
		}
		if _, err := f.pool.Exec(ctx, `UPDATE tv_channels SET artwork_ref = $2 WHERE id = $1`, id, key); err != nil {
			t.Fatal(err)
		}
		dir, ok := TVChannelImageBlobNamespace().Group(key)
		if !ok || dir != tvChannelImagePrefix+"/"+id+"/" {
			t.Fatalf("%s groups as %q, %v", key, dir, ok)
		}
		dirs[id] = dir
	}
	t.Cleanup(func() {
		_, _ = f.pool.Exec(context.Background(), `DELETE FROM blob_gc_queue WHERE prefix = ANY($1)`, []string{dirs[kept], dirs[removed]})
	})

	f.adapter.Channels = f.adapter.Channels[:1]
	f.refresh(src.ID)
	if n := assets.deletes.Load(); n != 0 {
		t.Fatalf("the refresh deleted %d prefixes from storage itself; want none", n)
	}
	var queued []string
	rows, err := f.pool.Query(ctx, `SELECT prefix FROM blob_gc_queue WHERE prefix = ANY($1)`, []string{dirs[kept], dirs[removed]})
	if err != nil {
		t.Fatal(err)
	}
	if queued, err = pgx.CollectRows(rows, pgx.RowTo[string]); err != nil || !slices.Equal(queued, []string{dirs[removed]}) {
		t.Fatalf("queued %v, %v; want the removed channel's logo directory only", queued, err)
	}
	live, err := TVChannelImageBlobNamespace().Live(ctx, f.pool, []string{dirs[kept], dirs[removed]})
	if err != nil || !live[dirs[kept]] || live[dirs[removed]] {
		t.Fatalf("live %v, %v; want the kept channel's directory only", live, err)
	}
}

// TestASourceThatChangesHeavilyStillFailsAnEmptyOrUnreadableListDB pins the
// checks a source that changes heavily keeps: a list with no channels, and
// one that cannot be read, fail the refresh, and nothing is marked absent
// or removed, whatever the removal window.
func TestASourceThatChangesHeavilyStillFailsAnEmptyOrUnreadableListDB(t *testing.T) {
	f := newLiveSourcesFixture(t)
	ctx := context.Background()
	zero := 0
	src := f.source("heavy-fails", livetv.SourceEdit{Enabled: new(true), RemoveUnlistedAfterDays: &zero, ChangesHeavily: new(true)})
	f.refresh(src.ID)
	// The parser must refuse the whole list before the store can delete
	// either channel, including on the first counted refresh at zero days.
	dir := t.TempDir()
	doc := "#EXTM3U\n#EXTINF:-1 channel-id=1,One\nhttp://h.example/1.ts\n#EXTINF:-1 channel-id=2," +
		strings.Repeat("X", livetv.MaxPlaylistLineBytes) + "\nhttp://h.example/2.ts\n"
	if err := os.WriteFile(filepath.Join(dir, "heavy-fails.txt"), []byte(doc), 0600); err != nil {
		t.Fatal(err)
	}
	adapters := f.parts.Adapters
	f.parts.Adapters = ingest.Adapters{src.Kind: ingest.NewPlaylist(dir)}
	if job := f.refresh(src.ID); job.State != livetv.JobFailed || job.FailureCode != livetv.FailureTooLarge {
		t.Errorf("overlong line: %+v", job)
	}
	f.parts.Adapters = adapters
	for code, err := range map[string]error{
		livetv.FailureNoChannels:  ingest.ErrNoChannels,
		livetv.FailureUnreachable: errors.New("connection refused"),
		livetv.FailureDenied:      livetv.ErrUpstreamDenied,
	} {
		f.adapter.LineupErr = err
		_, got := f.admin.refresh(ctx, src, false)
		var refresh *livetv.RefreshError
		if !errors.As(got, &refresh) || refresh.Code != code {
			t.Errorf("%s: %v, want the refresh failed as %s", code, got, code)
		}
		channels, err := f.store.ListSourceChannels(ctx, src.ID)
		if err != nil || len(channels) != 2 || slices.ContainsFunc(channels, func(c livetv.SourceChannel) bool { return !c.Present }) {
			t.Fatalf("%s: %d channels, %v; want both kept and listed", code, len(channels), err)
		}
	}
}

// TestADeletedSourcesUploadedLogosGoToTheCollectorDB pins what happens to
// uploaded logos when a live source is deleted, as when a refresh removes
// channels: the delete deletes nothing from storage itself; in its own
// transaction it queues the directory of each of the source's channels
// with an uploaded logo, two days out, past any URL viewers were handed
// for it, and the collector's namespace finds it dead. A channel with no
// uploaded logo, and another source's, queue nothing; a delete refused for
// a stale revision queues nothing either.
func TestADeletedSourcesUploadedLogosGoToTheCollectorDB(t *testing.T) {
	f := newLiveSourcesFixture(t)
	ctx := context.Background()
	src := f.source("deleted-logo", livetv.SourceEdit{Enabled: new(true)})
	other := f.source("kept-logo", livetv.SourceEdit{Enabled: new(true)})
	f.refresh(src.ID)
	f.refresh(other.ID)
	withLogo, without, elsewhere := f.channelID(src.ID, "id:1"), f.channelID(src.ID, "id:2"), f.channelID(other.ID, "id:1")
	dir := func(id string) string { return tvChannelImagePrefix + "/" + id + "/" }
	dirs := []string{dir(withLogo), dir(without), dir(elsewhere)}
	for _, id := range []string{withLogo, elsewhere} {
		key := collectionImageDir(tvChannelImagePrefix, id, tvChannelLogoKind) + "/logo.1.webp"
		if _, err := f.pool.Exec(ctx, `UPDATE tv_channels SET artwork_ref = $2 WHERE id = $1`, id, key); err != nil {
			t.Fatal(err)
		}
	}
	t.Cleanup(func() {
		_, _ = f.pool.Exec(context.Background(), `DELETE FROM blob_gc_queue WHERE prefix = ANY($1)`, dirs)
	})
	queued := func() []string {
		t.Helper()
		rows, err := f.pool.Query(ctx, `SELECT prefix FROM blob_gc_queue WHERE prefix = ANY($1)
			AND not_before > now() + interval '47 hours' ORDER BY prefix`, dirs)
		if err != nil {
			t.Fatal(err)
		}
		got, err := pgx.CollectRows(rows, pgx.RowTo[string])
		if err != nil {
			t.Fatal(err)
		}
		return got
	}

	current, err := f.store.GetSource(ctx, src.ID)
	if err != nil {
		t.Fatal(err)
	}
	if err := f.admin.DeleteSource(ctx, src.ID, current.Revision-1); !errors.Is(err, livetv.ErrStale) {
		t.Fatalf("a stale delete: %v, want refused", err)
	}
	if got := queued(); len(got) != 0 {
		t.Fatalf("a refused delete queued %v", got)
	}
	if err := f.admin.DeleteSource(ctx, src.ID, current.Revision); err != nil {
		t.Fatal(err)
	}
	if got := queued(); !slices.Equal(got, []string{dir(withLogo)}) {
		t.Fatalf("queued %v; want the uploaded logo's directory of the deleted source only, two days out", got)
	}
	live, err := TVChannelImageBlobNamespace().Live(ctx, f.pool, dirs)
	if err != nil || live[dir(withLogo)] || !live[dir(elsewhere)] {
		t.Fatalf("live %v, %v; want the other source's directory only", live, err)
	}
}
