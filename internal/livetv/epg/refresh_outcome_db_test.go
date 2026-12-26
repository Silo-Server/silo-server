package epg

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/Silo-Server/silo-server/internal/livetv"
)

// resave saves a guide source's address again, as an administrator does:
// a new generation of the same location.
func (f *guideFixture) resave(id, file string) int64 {
	f.t.Helper()
	current, err := f.store.GetGuideSource(context.Background(), id)
	if err != nil {
		f.t.Fatal(err)
	}
	updated, err := f.store.UpdateGuideSource(context.Background(), id, current.Revision,
		livetv.GuideSourceEdit{Config: &livetv.GuideSourceConfig{Location: livetv.Location{File: file}}})
	if err != nil {
		f.t.Fatal(err)
	}
	return updated.ConfigGeneration
}

// TestARefreshThatCannotPublishIsRecordedDB fails the writes of a refresh
// that read its document: the refresh answers, and the source records,
// store_failed, since nothing was wrong with the source.
func TestARefreshThatCannotPublishIsRecordedDB(t *testing.T) {
	f := newGuideFixture(t)
	ctx := context.Background()
	hour := f.now.Truncate(time.Hour)
	channel := f.channel("Stored", "stored.example")
	f.writeDoc("guide.xml", guideDoc(hour, "+0000", map[string][]string{"stored.example": {"Stored"}}))
	source := f.guideSource("stored", "guide.xml")
	f.failWritesOn(channel, "xmltv")
	_, err := f.refresher().Refresh(ctx, source.ID, false)
	if failure, ok := errors.AsType[*livetv.RefreshError](err); !ok || failure.Code != livetv.FailureStoreFailed {
		t.Fatalf("refresh = %v; want %s", err, livetv.FailureStoreFailed)
	}
	if got, _ := f.store.GetGuideSource(ctx, source.ID); got.Status != livetv.SourceFailed || got.StatusCode != livetv.FailureStoreFailed || got.LastRefreshAt == nil {
		t.Errorf("recorded = %+v; want failed, %s", got, livetv.FailureStoreFailed)
	}
}

// TestARefreshReadsAgainAfterANewAddressDB saves the source's address
// while its refresh reads the old one: the refresh reads again, at the new
// generation, and records that one as published.
func TestARefreshReadsAgainAfterANewAddressDB(t *testing.T) {
	f := newGuideFixture(t)
	ctx := context.Background()
	hour := f.now.Truncate(time.Hour)
	f.channel("Again", "again.example")
	f.writeDoc("guide.xml", guideDoc(hour, "+0000", map[string][]string{"again.example": {"Again"}}))
	for _, old := range []string{"guide.xml", "missing.xml"} {
		source := f.guideSource("again-"+old, old)
		refresher := f.refresher()
		var saved int64
		refresher.Reader = beforeOpen{inner: refresher.Reader, first: func() {
			if saved == 0 {
				saved = f.resave(source.ID, "guide.xml")
				return
			}
			if got, err := f.store.GetGuideSource(ctx, source.ID); err != nil || got.LastRefreshAt != nil {
				t.Errorf("the old read altered the new address's schedule: %+v, %v", got, err)
			}
		}}
		if _, err := refresher.Refresh(ctx, source.ID, false); err != nil {
			t.Fatalf("refresh of %s: %v", old, err)
		}
		if got, _ := f.store.GetGuideSource(ctx, source.ID); got.Status != livetv.SourceOK || got.PublishedGeneration != saved || saved != source.ConfigGeneration+1 {
			t.Errorf("recorded = %+v; want ok at generation %d", got, saved)
		}
	}
}

// TestThePublishedGenerationIsTheOneReadDB saves a new address after a
// refresh published and before it recorded so: the generation recorded as
// published is the one the refresh read, not the new one, which nothing
// has published yet.
func TestThePublishedGenerationIsTheOneReadDB(t *testing.T) {
	f := newGuideFixture(t)
	ctx := context.Background()
	hour := f.now.Truncate(time.Hour)
	f.channel("Late", "late.example")
	f.writeDoc("guide.xml", guideDoc(hour, "+0000", map[string][]string{"late.example": {"Late"}}))
	source := f.guideSource("late", "guide.xml")
	f.publisher.Changed = func(context.Context, []string) { f.resave(source.ID, "guide.xml") }
	if _, err := f.refresher().Refresh(ctx, source.ID, false); err != nil {
		t.Fatalf("refresh: %v", err)
	}
	got, _ := f.store.GetGuideSource(ctx, source.ID)
	if got.PublishedGeneration != source.ConfigGeneration || got.ConfigGeneration != source.ConfigGeneration+1 {
		t.Errorf("published generation %d, config generation %d; want %d published", got.PublishedGeneration, got.ConfigGeneration, source.ConfigGeneration)
	}
}

// TestAnOlderPublicationDoesNotOverwriteANewerOneDB records two
// publications out of order, as two servers refreshing one source across a
// new address can: the later generation stays published, with its counts.
func TestAnOlderPublicationDoesNotOverwriteANewerOneDB(t *testing.T) {
	f := newGuideFixture(t)
	ctx := context.Background()
	source := f.guideSource("ordered", "guide.xml")
	newer := f.resave(source.ID, "guide.xml")
	if err := f.store.RecordPublished(ctx, source.ID, newer, livetv.GuideStats{Channels: 2, Programs: 20}, livetv.PublishResult{}, livetv.GuideEarly{}, nil); err != nil {
		t.Fatal(err)
	}
	if err := f.store.RecordPublished(ctx, source.ID, source.ConfigGeneration, livetv.GuideStats{Channels: 1, Programs: 10}, livetv.PublishResult{}, livetv.GuideEarly{}, nil); err != nil {
		t.Fatal(err)
	}
	if got, _ := f.store.GetGuideSource(ctx, source.ID); got.PublishedGeneration != newer || got.ProgramCount != 20 {
		t.Errorf("published generation %d with %d programs; want %d with 20", got.PublishedGeneration, got.ProgramCount, newer)
	}
	if err := f.store.RecordPublished(ctx, f.prefix+"missing", 1, livetv.GuideStats{}, livetv.PublishResult{}, livetv.GuideEarly{}, nil); !errors.Is(err, livetv.ErrNotFound) {
		t.Errorf("an unknown source: %v", err)
	}
}
