package handlers

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"os"
	"slices"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/Silo-Server/silo-server/internal/livetv"
	"github.com/Silo-Server/silo-server/internal/livetv/epg"
	"github.com/Silo-Server/silo-server/internal/secret"
)

type taskResult struct{ data json.RawMessage }

func (r *taskResult) Report(float64, string)             {}
func (r *taskResult) SetResultData(data json.RawMessage) { r.data = data }

// TestAFailedGuideSourceIsTriedAgainSoonDB takes a guide source's file away
// and brings it back: the scheduled task tries again five minutes after the
// first failure and fifteen after the second, not a whole interval later;
// the source says since when it fails, how often and which file is missing;
// and a refresh that works ends all of it.
//
//nolint:misspell // the format names a program's element "programme"
func TestAFailedGuideSourceIsTriedAgainSoonDB(t *testing.T) {
	f := newGuideRetryFixture(t)
	ctx := context.Background()
	first := f.refresh()
	if first.Failures != 1 || first.FailingSince == nil || first.LastSuccessAt != nil || first.MissingFile != "guide.xml" {
		t.Fatalf("after one failure: %+v", first)
	}
	if last := *first.LastRefreshAt; f.due(last.Add(4*time.Minute)) || !f.due(last.Add(5*time.Minute)) {
		t.Error("the first retry is not five minutes after the failure")
	}
	second := f.refresh()
	if second.Failures != 2 || !second.FailingSince.Equal(*first.FailingSince) {
		t.Errorf("after two failures: %+v; want them counted from the first", second)
	}
	if last := *second.LastRefreshAt; f.due(last.Add(14*time.Minute)) || !f.due(last.Add(15*time.Minute)) {
		t.Error("the second retry is not fifteen minutes after the failure")
	}
	hour := time.Now().UTC().Truncate(time.Hour)
	doc := fmt.Sprintf(`<?xml version="1.0"?><tv><channel id="retry.example"><display-name>Retry</display-name></channel>`+
		`<programme start="%s +0000" stop="%s +0000" channel="retry.example"><title>On</title></programme></tv>`,
		hour.Format("20060102150405"), hour.Add(2*time.Hour).Format("20060102150405"))
	if err := os.WriteFile(f.dir+"/guide.xml", []byte(doc), 0o600); err != nil {
		t.Fatal(err)
	}
	task := &TVGuideRefreshTask{Guide: f.guide, Enabled: func(context.Context) (bool, error) { return true, nil },
		Now: func() time.Time { return second.LastRefreshAt.Add(15 * time.Minute) }}
	if run, err := task.ShouldRun(ctx); err != nil || !run {
		t.Fatalf("the task passes over a source that is due: %v, %v", run, err)
	}
	if err := task.Execute(ctx, &taskResult{}); err != nil {
		t.Fatal(err)
	}
	fixed := f.read()
	if fixed.Status != livetv.SourceOK || fixed.Failures != 0 || fixed.FailingSince != nil || fixed.LastSuccessAt == nil || fixed.MissingFile != "" {
		t.Errorf("after it worked: %+v", fixed)
	}
	if f.due(fixed.LastRefreshAt.Add(livetv.DefaultGuideRefresh - time.Minute)) {
		t.Error("a source that works is read before its interval is up")
	}
}

// guideRetryFixture is one guide source that reads guide.xml of dir, which
// is not there yet.
type guideRetryFixture struct {
	t     *testing.T
	guide *TVLiveGuide
	id    string
	dir   string
}

func newGuideRetryFixture(t *testing.T) *guideRetryFixture {
	t.Helper()
	dsn := os.Getenv("SILO_TEST_DATABASE_URL")
	if dsn == "" {
		t.Skip("SILO_TEST_DATABASE_URL is not set")
	}
	ctx := context.Background()
	pool, err := pgxpool.New(ctx, dsn)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(pool.Close)
	cipher, err := secret.New(bytes.Repeat([]byte{5}, secret.MinMasterKeyLen))
	if err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	store := epg.NewStore(pool, cipher)
	source, err := store.CreateGuideSource(ctx, livetv.GuideSourceEdit{Name: new(fmt.Sprintf("guide-retry-%d", time.Now().UnixNano())), Enabled: new(true),
		Config: &livetv.GuideSourceConfig{Location: livetv.Location{File: "guide.xml"}}})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _, _ = pool.Exec(context.Background(), `DELETE FROM tv_epg_sources WHERE id = $1`, source.ID) })
	refresher := &epg.Refresher{Store: store, Publisher: epg.NewPublisher(pool), Parser: &epg.Parser{}, Reader: &epg.Opener{ImportDir: dir}}
	return &guideRetryFixture{t: t, id: source.ID, dir: dir, guide: &TVLiveGuide{Store: store, Refresher: refresher, Jobs: livetv.NewMemoryJobs(ctx)}}
}

// due reports whether the source is due at at.
func (f *guideRetryFixture) due(at time.Time) bool {
	f.t.Helper()
	ids, err := f.guide.Store.Due(context.Background(), at)
	if err != nil {
		f.t.Fatal(err)
	}
	return slices.Contains(ids, f.id)
}

func (f *guideRetryFixture) read() livetv.GuideSource {
	f.t.Helper()
	source, err := f.guide.Store.GetGuideSource(context.Background(), f.id)
	if err != nil {
		f.t.Fatal(err)
	}
	return source
}

// refresh runs one refresh to its end and reads the source.
func (f *guideRetryFixture) refresh() livetv.GuideSource {
	f.t.Helper()
	job, err := f.guide.RefreshGuideSource(context.Background(), f.id)
	if err == nil {
		_, err = waitForJob(context.Background(), f.guide.Jobs, job.ID)
	}
	if err != nil {
		f.t.Fatal(err)
	}
	return f.read()
}
