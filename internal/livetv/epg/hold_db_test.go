package epg

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/Silo-Server/silo-server/internal/auditmutation"
	"github.com/Silo-Server/silo-server/internal/clientip"
	"github.com/Silo-Server/silo-server/internal/livetv"
)

// bigGuide is a document of channels stations, "s000.example" on, each
// with perChannel hourly programs from two hours before hour.
//
//nolint:misspell // the format names a program's element "programme"
func bigGuide(hour time.Time, channels, perChannel int) string {
	var doc strings.Builder
	doc.WriteString(`<?xml version="1.0" encoding="UTF-8"?>` + "\n<tv>\n")
	for c := range channels {
		fmt.Fprintf(&doc, `<channel id="s%03d.example"><display-name>Station %03d</display-name></channel>`+"\n", c, c)
	}
	for c := range channels {
		for p := range perChannel {
			start := hour.Add(time.Duration(p-2) * time.Hour)
			fmt.Fprintf(&doc, `<programme start="%s" stop="%s" channel="s%03d.example"><title>Show %d</title></programme>`+"\n",
				xmltvTime(start, "+0000"), xmltvTime(start.Add(time.Hour), "+0000"), c, p)
		}
	}
	doc.WriteString("</tv>\n")
	return doc.String()
}

// heldGuide refreshes the source and expects it held at channels and
// programs, the guide as it was with its last channels; it answers the hold.
func (f *guideFixture) heldGuide(id string, channels, programs, kept int) livetv.HeldError {
	f.t.Helper()
	_, err := f.refresher().RefreshReport(context.Background(), id, false)
	held, ok := errors.AsType[*livetv.HeldError](err)
	if !ok || held.Code != livetv.HeldShrank || held.To != channels || held.ToPrograms != programs {
		f.t.Fatalf("refresh: %v (%+v); want it held at %d channels and %d programs", err, held, channels, programs)
	}
	source, err := f.store.GetGuideSource(context.Background(), id)
	if err != nil {
		f.t.Fatal(err)
	}
	if source.Status != livetv.SourceHeld || source.StatusCode != livetv.HeldShrank || source.Held == nil || source.Held.Channels != channels ||
		source.Held.Programs != programs || !source.Held.Since.Equal(held.Since) || source.ChannelCount != kept {
		f.t.Fatalf("held guide source: %+v held %+v; want held, still its %d channels", source, source.Held, kept)
	}
	if n := f.count(`SELECT count(*) FROM tv_epg_source_channels WHERE epg_source_id = $1`, id); n != kept {
		f.t.Fatalf("the held refresh left %d guide channels; want the %d it had", n, kept)
	}
	return *held
}

// publishedGuide refreshes the source, forced or not, and expects it
// published with channels channels.
func (f *guideFixture) publishedGuide(id string, channels int, force ...bool) {
	f.t.Helper()
	if _, err := f.refresher().RefreshReport(context.Background(), id, len(force) > 0 && force[0]); err != nil {
		f.t.Fatalf("refresh: %v; want it published", err)
	}
	source, err := f.store.GetGuideSource(context.Background(), id)
	if err != nil {
		f.t.Fatal(err)
	}
	if source.Status != livetv.SourceOK || source.Held != nil || source.ChannelCount != channels {
		f.t.Fatalf("after the refresh: %s held %+v, %d channels; want ok with %d", source.Status, source.Held, source.ChannelCount, channels)
	}
}

// A guide document cut short, empty or far smaller than the last one would
// blank the guide: a cut one and an empty one fail, a small one is held,
// and the published guide stays. One back within bounds is published and
// clears the hold.
func TestAGuideThatShrinksIsHeldUntilItRecoversDB(t *testing.T) {
	f := newGuideFixture(t)
	hour := f.now.Truncate(time.Hour)
	full := bigGuide(hour, 30, 40)
	f.writeDoc("guide.xml", full)
	source := f.guideSource("shrinks", "guide.xml")
	channel := f.channel("Station 001", "s001.example")
	f.publishedGuide(source.ID, 30)
	before := f.rows(channel, hour.Add(-3*time.Hour))

	// Cut in the middle of the document, in the middle of an element.
	f.writeDoc("guide.xml", full[:len(full)*6/10])
	if _, err := f.refresher().RefreshReport(context.Background(), source.ID, false); err == nil {
		t.Fatal("a document cut short was published")
	}
	f.writeDoc("guide.xml", `<?xml version="1.0" encoding="UTF-8"?>`+"\n<tv></tv>\n")
	if _, err := f.refresher().RefreshReport(context.Background(), source.ID, false); err == nil {
		t.Fatal("an empty document was published")
	}
	f.writeDoc("guide.xml", bigGuide(hour, 3, 40))
	f.heldGuide(source.ID, 3, 120, 30)
	if after := f.rows(channel, hour.Add(-3*time.Hour)); fmt.Sprint(after) != fmt.Sprint(before) {
		t.Errorf("the guide changed while held:\n%v\nwant\n%v", after, before)
	}
	// Most programs gone, every channel still there, is held too; so is
	// every program gone.
	f.writeDoc("guide.xml", bigGuide(hour, 30, 4))
	f.heldGuide(source.ID, 30, 120, 30)
	f.writeDoc("guide.xml", bigGuide(hour, 30, 0))
	f.heldGuide(source.ID, 30, 0, 30)

	// Equal counts can hide a document that has no remaining coverage.
	f.writeDoc("guide.xml", bigGuide(hour.Add(-7*24*time.Hour), 30, 40))
	_, err := f.refresher().Refresh(context.Background(), source.ID, false)
	if held, ok := errors.AsType[*livetv.HeldError](err); !ok || held.Code != livetv.HeldExpired || held.ToPrograms != 1200 {
		t.Fatalf("a week old document: %v, want expired with its actual counts", err)
	}
	if after := f.rows(channel, hour.Add(-3*time.Hour)); fmt.Sprint(after) != fmt.Sprint(before) {
		t.Error("an expired document replaced the published schedule")
	}
	f.publishedGuide(source.ID, 30, true)
	f.writeDoc("guide.xml", bigGuide(hour, 29, 40))
	f.publishedGuide(source.ID, 29)
}

// An administrator publishes a held document by forcing a refresh: what
// that refresh reads is published, and the gate is back for the next.
func TestAForcedGuideRefreshIsPublishedOnceDB(t *testing.T) {
	f := newGuideFixture(t)
	hour := f.now.Truncate(time.Hour)
	f.writeDoc("guide.xml", bigGuide(hour, 30, 40))
	source := f.guideSource("forced", "guide.xml")
	f.publishedGuide(source.ID, 30)
	f.writeDoc("guide.xml", bigGuide(hour, 3, 40))
	f.heldGuide(source.ID, 3, 120, 30)
	f.publishedGuide(source.ID, 3, true)
	f.writeDoc("guide.xml", bigGuide(hour, 30, 40))
	f.publishedGuide(source.ID, 30)
	f.writeDoc("guide.xml", bigGuide(hour, 3, 40))
	f.heldGuide(source.ID, 3, 120, 30)
}

// Nothing publishes a held document on its own: the same small document
// read twice a day for four days stays held, since the first, and the hold
// is reported (logged) when it starts and once a day after.
func TestAHeldGuideStaysHeldDB(t *testing.T) {
	f := newGuideFixture(t)
	hour := f.now.Truncate(time.Hour)
	f.writeDoc("guide.xml", bigGuide(hour, 30, 40))
	source := f.guideSource("stays", "guide.xml")
	f.publishedGuide(source.ID, 30)
	f.writeDoc("guide.xml", bigGuide(hour, 3, 40))
	var first time.Time
	var reported []bool
	for i := range 8 {
		held := f.heldGuide(source.ID, 3, 120, 30)
		if i == 0 {
			first = held.Since
		}
		if !held.Since.Equal(first) {
			t.Fatalf("held since %s; want %s, the first hold", held.Since, first)
		}
		reported = append(reported, held.Report)
		f.now = f.now.Add(12 * time.Hour)
	}
	if want := []bool{true, false, true, false, true, false, true, false}; fmt.Sprint(reported) != fmt.Sprint(want) {
		t.Errorf("reported %v; want %v: when the hold starts, then once a day", reported, want)
	}
}

// A refresh that read a config an administrator has since replaced holds
// nothing: it is stale, the source is not marked held, and the refresher
// reads the new config instead.
func TestAStaleGuideRefreshIsNotHeldDB(t *testing.T) {
	f := newGuideFixture(t)
	hour := f.now.Truncate(time.Hour)
	f.writeDoc("guide.xml", bigGuide(hour, 30, 40))
	source := f.guideSource("stale", "guide.xml")
	f.publishedGuide(source.ID, 30)
	f.writeDoc("other.xml", bigGuide(hour, 30, 40))
	if _, err := f.store.UpdateGuideSource(context.Background(), source.ID, source.Revision,
		livetv.GuideSourceEdit{Config: &livetv.GuideSourceConfig{Location: livetv.Location{File: "other.xml"}}}); err != nil {
		t.Fatal(err)
	}
	held, err := f.store.holdGuide(context.Background(), source.ID, source.ConfigGeneration, livetv.GuideStats{Channels: 3, Programs: 120},
		false, false, f.now)
	if !errors.Is(err, livetv.ErrStale) || held != nil {
		t.Fatalf("a hold read under the old address: %v (%+v); want ErrStale", err, held)
	}
	if got, err := f.store.GetGuideSource(context.Background(), source.ID); err != nil || got.Status == livetv.SourceHeld {
		t.Fatalf("a stale refresh marked the source %s (%v)", got.Status, err)
	}
}

// A guide source whose address an administrator changed expects another
// document: its first refresh after the change is published, and the gate
// is back under the new address. An edit that keeps the address keeps the
// gate.
func TestTheFirstGuideRefreshAfterAnAddressChangeIsPublishedDB(t *testing.T) {
	f := newGuideFixture(t)
	hour := f.now.Truncate(time.Hour)
	f.writeDoc("guide.xml", bigGuide(hour, 30, 40))
	source := f.guideSource("moved", "guide.xml")
	f.publishedGuide(source.ID, 30)
	renamed := f.prefix + "moved again"
	source, err := f.store.UpdateGuideSource(context.Background(), source.ID, source.Revision, livetv.GuideSourceEdit{Name: &renamed})
	if err != nil {
		t.Fatal(err)
	}
	// Far fewer programs: held under the same address, published under a
	// new one.
	f.writeDoc("guide.xml", bigGuide(hour, 22, 10))
	f.heldGuide(source.ID, 22, 220, 30)
	f.writeDoc("other.xml", bigGuide(hour, 22, 10))
	if _, err := f.store.UpdateGuideSource(context.Background(), source.ID, source.Revision,
		livetv.GuideSourceEdit{Config: &livetv.GuideSourceConfig{Location: livetv.Location{File: "other.xml"}}}); err != nil {
		t.Fatal(err)
	}
	f.publishedGuide(source.ID, 22)
	f.writeDoc("other.xml", bigGuide(hour, 5, 10))
	f.heldGuide(source.ID, 5, 50, 22)
}

// auditedContext is an administrator's request to path, as the audit log
// reads it.
func auditedContext(path string) (context.Context, *auditmutation.LogContext) {
	r := httptest.NewRequest(http.MethodPost, path+"?force=true", nil)
	lc := &auditmutation.LogContext{Request: r, Started: time.Now()}
	var ctx context.Context
	clientip.Middleware(clientip.NewResolver(nil))(http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) {
		ctx = r.Context() //nolint:fatcontext // captures the one request context the middleware builds
	})).ServeHTTP(httptest.NewRecorder(), r)
	return auditmutation.SetLogContext(ctx, lc), lc
}

// Every forced guide refresh an administrator asks for is in the audit log,
// and is published to the audit stream once written: the same request
// twice is two rows.
func TestAForcedGuideRefreshIsAuditedEachTimeDB(t *testing.T) {
	f := newGuideFixture(t)
	source := f.guideSource("audited", "guide.xml")
	ctx, lc := auditedContext("/api/v2/admin/tv/guide-sources/" + source.ID + "/refresh")
	for range 2 {
		if err := f.store.RecordForcedRefresh(ctx, source.ID); err != nil {
			t.Fatal(err)
		}
	}
	rows := f.count(`SELECT count(*) FROM activity_log WHERE action = $1 AND target_id = $2`, auditmutation.ActionTVGuideSourceRefreshForced, source.ID)
	if rows != 2 || len(lc.Committed) != 2 {
		t.Fatalf("%d audit rows, %d committed; want 2 of each", rows, len(lc.Committed))
	}
	if err := f.store.RecordForcedRefresh(ctx, "00000000-0000-0000-0000-000000000000"); !errors.Is(err, livetv.ErrNotFound) {
		t.Errorf("a guide source that is not there: %v; want ErrNotFound", err)
	}
}
