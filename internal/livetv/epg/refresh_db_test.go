package epg

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/Silo-Server/silo-server/internal/access"
	"github.com/Silo-Server/silo-server/internal/livetv"
	"github.com/Silo-Server/silo-server/internal/tv"
)

// guideDoc writes a synthetic guide document: each channel with its display
// names, and for each a program on air at hour and the next, written at
// offset, plus one that aired yesterday.
//
//nolint:misspell // the format names a program's element "programme"
func guideDoc(hour time.Time, offset string, channels map[string][]string) string {
	var b strings.Builder
	b.WriteString(`<?xml version="1.0" encoding="UTF-8"?>` + "\n<tv>\n")
	for key, names := range channels {
		b.WriteString(`<channel id="` + key + `">`)
		for _, name := range names {
			b.WriteString("<display-name>" + name + "</display-name>")
		}
		b.WriteString("</channel>\n")
	}
	for key := range channels {
		for i, title := range []string{"now", "next"} {
			start := hour.Add(time.Duration(i) * time.Hour)
			fmt.Fprintf(&b, `<programme start="%s" stop="%s" channel="%s"><title>%s %s</title><rating><value>TV-PG</value></rating></programme>`+"\n",
				xmltvTime(start, offset), xmltvTime(start.Add(time.Hour), offset), key, key, title)
		}
		fmt.Fprintf(&b, `<programme start="%s" stop="%s" channel="%s"><title>%s yesterday</title></programme>`+"\n",
			xmltvTime(hour.Add(-24*time.Hour), offset), xmltvTime(hour.Add(-23*time.Hour), offset), key, key)
	}
	b.WriteString("</tv>\n")
	return b.String()
}

// refreshed is a lineup that exercises every matching rule, refreshed once
// from a document in the import directory.
type refreshed struct {
	*guideFixture
	hour      time.Time
	source    livetv.GuideSource
	channels  map[string]string
	refresher *Refresher
	report    Report
}

func newRefreshed(t *testing.T) *refreshed {
	t.Helper()
	f := newGuideFixture(t)
	r := &refreshed{guideFixture: f, hour: f.now.Truncate(time.Hour), refresher: f.refresher()}
	f.writeDoc("guide.xml", guideDoc(r.hour, "+0100", map[string][]string{
		"exact.example": {"Exact"}, "Case.Example": {"Case one"}, "named.example": {"Named Channel"},
		"twin1.example": {"Twin"}, "twin2.example": {"Twin"}, "shared.example": {"Shared"},
	}))
	r.source = f.guideSource("refresh", "guide.xml")
	r.channels = map[string]string{
		"exact":   f.channel("Exact", "exact.example"),
		"case":    f.channel("Case", "case.example"),
		"named":   f.channel("Named-Channel!", ""),
		"twin":    f.channel("Twin", "missing.example"),
		"shared1": f.channel("Shared East", "shared.example"),
		"shared2": f.channel("Shared West", "shared.example"),
		"pinned":  f.channel("Pinned", "exact.example"),
		"off":     f.channel("Off", "exact.example"),
		"nothing": f.channel("Nothing", " "),
	}
	f.exec(`UPDATE tv_channels SET guide_match = 'override', guide_source_id = $2, guide_channel_key = 'gone.example' WHERE id = $1`, r.channels["pinned"], r.source.ID)
	f.exec(`UPDATE tv_channels SET guide_match = 'off' WHERE id = $1`, r.channels["off"])
	var err error
	if r.report, err = r.refresher.RefreshReport(context.Background(), r.source.ID, false); err != nil {
		t.Fatalf("refresh: %v", err)
	}
	return r
}

// TestRefreshMapsEveryRuleDB pins a refresh's matching and publication:
// guide id exactly and without case, a unique name, a name two guide
// channels share matching nothing, a guide id two channels share feeding
// both, an override and off kept, times read through their offsets, and no
// row for a channel with no guide.
func TestRefreshMapsEveryRuleDB(t *testing.T) {
	r := newRefreshed(t)
	ctx := context.Background()
	source := r.source.ID
	want := map[string]livetv.GuideMapping{
		"exact":   {GuideSourceID: source, ChannelKey: "exact.example", Match: livetv.GuideMatchID},
		"case":    {GuideSourceID: source, ChannelKey: "Case.Example", Match: livetv.GuideMatchID},
		"named":   {GuideSourceID: source, ChannelKey: "named.example", Match: livetv.GuideMatchName},
		"twin":    {Match: livetv.GuideMatchNone},
		"shared1": {GuideSourceID: source, ChannelKey: "shared.example", Match: livetv.GuideMatchID},
		"shared2": {GuideSourceID: source, ChannelKey: "shared.example", Match: livetv.GuideMatchID},
		"pinned":  {GuideSourceID: source, ChannelKey: "gone.example", Match: livetv.GuideMatchOverride},
		"off":     {Match: livetv.GuideMatchOff},
		"nothing": {Match: livetv.GuideMatchNone},
	}
	for name, mapping := range want {
		got := mapped(r.guideFixture, r.channels[name])
		got.Placeholder = 0
		if got != mapping {
			t.Errorf("%s mapped %+v; want %+v", name, got, mapping)
		}
	}
	// Six channels written: five with programs and the override with none.
	// The twins' programs are kept while reading, since a lineup channel
	// has their name, and dropped once matching finds two share it.
	report := r.report
	if report.Stats.Channels != 6 || report.Stats.Programs != 18 || report.Published.Channels != 6 || report.Published.Kept != 0 || report.Published.Programs != 15 ||
		report.Kept != 12 || report.Unmapped != 6 {
		t.Errorf("report = %+v", report)
	}
	stored, _ := r.store.GetGuideSource(ctx, source)
	if stored.Status != livetv.SourceOK || stored.ChannelCount != 6 || stored.ProgramCount != 18 || stored.PublishedGeneration != stored.ConfigGeneration {
		t.Errorf("recorded = %+v", stored)
	}
	exact := titles(r.rows(r.channels["exact"], r.hour.Add(-25*time.Hour)))
	if got := exact["exact.example now"]; !got.Start.Equal(r.hour) || !got.End.Equal(r.hour.Add(time.Hour)) || got.Origin != "xmltv" {
		t.Errorf("exact now = %+v; want the +0100 time read as the hour on air", got)
	}
	if exact["exact.example yesterday"].ID == "" {
		t.Error("a program within the 48 hours before now was not published")
	}
	for _, name := range []string{"shared1", "shared2"} {
		if titles(r.rows(r.channels[name], r.hour))["shared.example now"].ID == "" {
			t.Errorf("%s did not get the shared guide channel's programs", name)
		}
	}
	for _, name := range []string{"twin", "pinned", "off", "nothing"} {
		if rows := r.rows(r.channels[name], r.now); len(rows) != 0 {
			t.Errorf("%s: %v; want no rows", name, rows)
		}
	}
	if page, _ := r.store.ListGuideChannels(ctx, source, livetv.GuideChannelQuery{}); len(page.Channels) != 6 {
		t.Errorf("listed %d guide channels; want the document's six, mapped or not", len(page.Channels))
	}
}

// TestAFailedRefreshKeepsTheGuideDB pins a refresh that fails: a document
// over a bound, and a new address that answers a web page, each fail with
// their code and leave every published row as it was; the same document
// read again under a new generation changes no row.
func TestAFailedRefreshKeepsTheGuideDB(t *testing.T) {
	r := newRefreshed(t)
	ctx := context.Background()
	exact := r.channels["exact"]
	before := r.rows(exact, r.hour.Add(-25*time.Hour))
	unchanged := func(when string) {
		t.Helper()
		if after := r.rows(exact, r.hour.Add(-25*time.Hour)); fmt.Sprint(after) != fmt.Sprint(before) {
			t.Errorf("%s changed the guide:\n%v\n%v", when, before, after)
		}
	}
	small := r.guideFixture.refresher()
	small.Parser = &Parser{Limits: Limits{Programs: 3}}
	_, err := small.Refresh(ctx, r.source.ID, false)
	if failure, ok := errors.AsType[*livetv.RefreshError](err); !ok || failure.Code != livetv.FailureTooLarge {
		t.Fatalf("an oversized document: %v", err)
	}
	unchanged("a document over a bound")
	if failed, _ := r.store.GetGuideSource(ctx, r.source.ID); failed.Status != livetv.SourceFailed || failed.StatusCode != livetv.FailureTooLarge || failed.ProgramCount != 18 {
		t.Errorf("recorded = %+v", failed)
	}
	r.writeDoc("broken.xml", "<html><body>sign in</body></html>")
	r.moveTo(t, "broken.xml")
	if _, err := r.refresher.Refresh(ctx, r.source.ID, false); FailureCode(err) != livetv.FailureUnsupportedFormat {
		t.Errorf("a web page: %v", err)
	}
	unchanged("a web page at a new address")
	r.moveTo(t, "guide.xml")
	if _, err := r.refresher.Refresh(ctx, r.source.ID, false); err != nil {
		t.Fatal(err)
	}
	unchanged("the same programs under a new generation")
}

func (r *refreshed) moveTo(t *testing.T, file string) {
	t.Helper()
	current, _ := r.store.GetGuideSource(context.Background(), r.source.ID)
	if _, err := r.store.UpdateGuideSource(context.Background(), r.source.ID, current.Revision,
		livetv.GuideSourceEdit{Config: &livetv.GuideSourceConfig{Location: livetv.Location{File: file}}}); err != nil {
		t.Fatal(err)
	}
}

// TestAdministratorsMappingDB pins an administrator's mapping: an override
// takes effect at the next refresh and survives it, off takes effect at
// once and survives the refresh, a stale validator and a scheduled channel
// are refused, and deleting the source unmaps every channel it fed.
func TestAdministratorsMappingDB(t *testing.T) {
	r := newRefreshed(t)
	ctx := context.Background()
	// A guide source is chosen by hand only while it is on.
	if _, err := r.pool.Exec(ctx, `UPDATE tv_epg_sources SET enabled = true WHERE id = $1`, r.source.ID); err != nil {
		t.Fatal(err)
	}
	twin, _ := r.store.sourceChannel(ctx, r.pool, r.channels["twin"], "")
	set, err := r.store.SetChannelMapping(ctx, twin.ID, twin.Revision,
		livetv.GuideMapping{GuideSourceID: r.source.ID, ChannelKey: "twin2.example", Match: livetv.GuideMatchOverride, Placeholder: -1}, nil)
	if err != nil || set.Guide.Match != livetv.GuideMatchOverride || set.Guide.Placeholder != time.Hour || set.Revision != twin.Revision+1 {
		t.Fatalf("override = %+v, %v", set.Guide, err)
	}
	if _, err := r.store.SetChannelMapping(ctx, twin.ID, twin.Revision, livetv.GuideMapping{Match: livetv.GuideMatchOff, Placeholder: -1}, nil); !errors.Is(err, livetv.ErrStale) {
		t.Errorf("a mapping at an old revision: %v", err)
	}
	// The mapping response carries the same removal countdown and current
	// playability mark as the channel list.
	id := r.channels["nothing"]
	r.exec(`UPDATE tv_channels SET present = false, unsupported_reason = 'unsupported_source', unsupported_at = $2 WHERE id = $1`, id, r.now)
	missing, _ := r.store.sourceChannel(ctx, r.pool, id, "")
	edit := livetv.GuideMapping{Match: livetv.GuideMatchOff, Placeholder: -1}
	updated, err := r.store.SetChannelMapping(ctx, id, missing.Revision, edit, nil)
	if err != nil || updated.RemovalIn == nil || updated.UnsupportedAt == nil || !updated.UnsupportedAt.Equal(r.now) {
		t.Fatalf("absent channel after mapping: %+v, %v", updated, err)
	}
	r.exec(`UPDATE tv_channels SET unsupported_at = $2 WHERE id = $1`, id, r.now.Add(-livetv.UnplayableFor-time.Second))
	if updated, err := r.store.SetChannelMapping(ctx, id, updated.Revision, edit, nil); err != nil || updated.Unsupported != "" || updated.UnsupportedAt != nil {
		t.Fatalf("expired mark after mapping: %+v, %v", updated, err)
	}
	exact, _ := r.store.sourceChannel(ctx, r.pool, r.channels["exact"], "")
	if _, err := r.store.SetChannelMapping(ctx, exact.ID, exact.Revision, livetv.GuideMapping{Match: livetv.GuideMatchOff, Placeholder: -1}, nil); err != nil {
		t.Fatal(err)
	}
	offRows := titles(r.rows(exact.ID, r.now))
	if offRows["exact.example now"].ID == "" || offRows["exact.example next"].ID != "" {
		t.Errorf("turned off: %v; want the program on air kept and the next gone", r.rows(exact.ID, r.now))
	}
	if _, err := r.refresher.Refresh(ctx, r.source.ID, false); err != nil {
		t.Fatal(err)
	}
	if titles(r.rows(twin.ID, r.now))["twin2.example now"].ID == "" {
		t.Error("the override's programs did not come with the next refresh")
	}
	if got := mapped(r.guideFixture, exact.ID); got.Match != livetv.GuideMatchOff {
		t.Errorf("a refresh changed an administrator's off to %+v", got)
	}
	scheduled := r.prefix + "scheduled"
	r.exec(`INSERT INTO tv_channels (id, source_id, source_channel_id, name) VALUES ($1, $2, $1, 'Scheduled')`, scheduled, tv.ScheduledSourceID)
	t.Cleanup(func() { _, _ = r.pool.Exec(context.Background(), `DELETE FROM tv_channels WHERE id = $1`, scheduled) })
	if _, err := r.store.SetChannelMapping(ctx, scheduled, 1, livetv.GuideMapping{Match: livetv.GuideMatchOff, Placeholder: -1}, nil); !errors.As(err, new(*livetv.FieldError)) {
		t.Errorf("a scheduled channel's mapping: %v", err)
	}

	current, _ := r.store.GetGuideSource(ctx, r.source.ID)
	fed, err := r.store.DeleteGuideSourceChannels(ctx, r.source.ID, current.Revision)
	// The six mapped to it, and the channel turned off that still airs its
	// program.
	if err != nil || len(fed) != 7 || !slices.Contains(fed, exact.ID) {
		t.Fatalf("delete = %v, %v; want the seven channels it fed", fed, err)
	}
	for _, id := range fed {
		rows := r.rows(id, r.hour.Add(-25*time.Hour))
		want := livetv.GuideMatchNone
		if id == exact.ID {
			want = livetv.GuideMatchOff // an administrator's choice stays
		}
		if len(rows) != 0 || mapped(r.guideFixture, id).Match != want {
			t.Errorf("after delete, channel %s: %v %+v", id, rows, mapped(r.guideFixture, id))
		}
	}
	if n := r.count(`SELECT count(*) FROM tv_epg_programs WHERE epg_source_id = $1`, r.source.ID); n != 0 {
		t.Errorf("%d programs of the deleted source are left", n)
	}
}

// TestViewerReadsLiveRowsDB reads the live rows the way a viewer's On Now,
// guide and program reads do, through the projection scheduled channels
// use: a guide program and time with no listing are on air, the guide row
// tiles the programs, and a program reads by its id.
func TestViewerReadsLiveRowsDB(t *testing.T) {
	r := newRefreshed(t)
	ctx := context.Background()
	// The live core offers live channels, as it does once it has started.
	t.Cleanup(tv.SetLiveChannelsOffered(func(context.Context) bool { return true }))
	repo := tv.NewRepository(r.pool)
	var userID int
	if err := r.pool.QueryRow(ctx, `INSERT INTO users (username, role, live_access) VALUES ($1, 'user', 'all') RETURNING id`, r.prefix+"viewer").Scan(&userID); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _, _ = r.pool.Exec(context.Background(), `DELETE FROM users WHERE id = $1`, userID) })
	r.exec(`INSERT INTO user_profiles (id, user_id, name) VALUES ($1, $2, 'Viewer')`, r.prefix+"profile", userID)
	collection, err := repo.CreateCollection(ctx, tv.Collection{Name: r.prefix + "live", DefaultVisible: true})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		_, _ = r.pool.Exec(context.Background(), `DELETE FROM tv_collections WHERE id = $1`, collection.ID)
	})
	exact, nothing := r.channels["exact"], r.channels["nothing"]
	if _, err := repo.ReplaceCollectionChannels(ctx, collection.ID, collection.Revision, []string{exact, nothing}); err != nil {
		t.Fatal(err)
	}
	scope := access.Scope{UserID: userID, ProfileID: r.prefix + "profile"}
	projector := tv.NewProjector(repo)
	onNow, err := projector.OnNow(ctx, scope, tv.OnNowQuery{ChannelQuery: tv.ChannelQuery{CollectionID: collection.ID}, Limit: 10, At: r.now, Upcoming: 2})
	if err != nil {
		t.Fatalf("on now: %v", err)
	}
	now := map[string]string{}
	for _, row := range onNow.Rows {
		if row.Now.Program != nil {
			now[row.Now.Channel.ID] = string(row.Now.Program.Origin) + " " + row.Now.Program.Title
		}
		if row.Now.Channel.ID == exact && (len(row.Upcoming) == 0 || row.Upcoming[0].Program.Title != "exact.example next") {
			t.Errorf("exact's upcoming = %+v", row.Upcoming)
		}
	}
	if now[exact] != "xmltv exact.example now" || now[nothing] != "placeholder Nothing" {
		t.Errorf("on now = %v; want the guide's program and the time with no listing", now)
	}
	guide, err := projector.GuideWindow(ctx, scope, []string{exact, nothing}, r.hour, r.hour.Add(2*time.Hour))
	if err != nil || len(guide.Rows) != 2 {
		t.Fatalf("guide = %+v, %v", guide, err)
	}
	var cells []string
	for _, cell := range guide.Rows[0].Cells {
		if cell.Program != nil {
			cells = append(cells, cell.Program.Title)
		}
	}
	if fmt.Sprint(cells) != "[exact.example now exact.example next]" {
		t.Errorf("exact's guide row = %v", cells)
	}
	program, err := projector.VisibleProgram(ctx, scope, r.rows(exact, r.now)[0].ID)
	if err != nil || program.Title != "exact.example now" {
		t.Errorf("program read = %+v, %v", program, err)
	}
}
