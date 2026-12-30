package tv

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/Silo-Server/silo-server/internal/catalog"
)

type storedSettings map[string]string

func (s storedSettings) GetAll(context.Context) (map[string]string, error) { return s, nil }

// scheduleFixture is a library with one movie, one file each, per entry of
// minutes, and a scheduled channel whose rule selects that library.
type scheduleFixture struct {
	pool         *pgxpool.Pool
	repo         *Repository
	source       *CatalogCandidates
	materializer *Materializer
	// prefix starts every content id and file path the fixture seeds.
	prefix    string
	folderID  int
	selector  string
	channelID string
	fileIDs   []int
}

func newScheduleFixture(t *testing.T, minutes ...int) *scheduleFixture {
	t.Helper()
	dsn := os.Getenv("SILO_TEST_DATABASE_URL")
	if dsn == "" {
		t.Skip("SILO_TEST_DATABASE_URL is not set")
	}
	return newScheduleFixtureAt(t, dsn, minutes...)
}

// newScheduleFixtureAt is newScheduleFixture in the database dsn names.
func newScheduleFixtureAt(t *testing.T, dsn string, minutes ...int) *scheduleFixture {
	t.Helper()
	ctx := context.Background()
	pool, err := pgxpool.New(ctx, dsn)
	if err != nil {
		t.Fatalf("connect test database: %v", err)
	}
	t.Cleanup(pool.Close)

	f := &scheduleFixture{pool: pool, repo: NewRepository(pool), prefix: fmt.Sprintf("tv-schedule-%d-", time.Now().UnixNano())}
	t.Cleanup(func() {
		_, _ = pool.Exec(context.Background(), `DELETE FROM media_items WHERE starts_with(content_id, $1)`, f.prefix)
	})
	f.folderID = f.addLibrary(t, "main")
	for i, m := range minutes {
		item := f.addItem(t, fmt.Sprintf("movie-%d", i), "movie", fmt.Sprintf("Movie %d", i), "Drama", f.folderID)
		f.fileIDs = append(f.fileIDs, f.addFile(t, fileSeed{Item: item, Folder: f.folderID, Minutes: m}))
	}
	f.selector = fmt.Sprintf(`{"library_ids": [%d]}`, f.folderID)
	f.channelID = f.addChannel(t, "Movies", true, f.selector)
	f.source = NewCatalogCandidates(catalog.NewBrowseRepository(pool), pool)
	f.materializer = NewMaterializer(f.repo, f.source, nil)
	return f
}

func (f *scheduleFixture) exec(t *testing.T, query string, args ...any) {
	t.Helper()
	if _, err := f.pool.Exec(context.Background(), query, args...); err != nil {
		t.Fatalf("%s: %v", query, err)
	}
}

func (f *scheduleFixture) addLibrary(t *testing.T, name string) int {
	t.Helper()
	var id int
	if err := f.pool.QueryRow(context.Background(),
		`INSERT INTO media_folders (type, name, enabled) VALUES ('movies', $1, true) RETURNING id`, f.prefix+name).Scan(&id); err != nil {
		t.Fatalf("seed library: %v", err)
	}
	t.Cleanup(func() { _, _ = f.pool.Exec(context.Background(), `DELETE FROM media_folders WHERE id = $1`, id) })
	return id
}

// addItem seeds a movie or series that belongs to folders and returns its
// content id.
func (f *scheduleFixture) addItem(t *testing.T, name, kind, title, genre string, folders ...int) string {
	t.Helper()
	id := f.prefix + name
	f.exec(t, `INSERT INTO media_items (content_id, type, title, genres) VALUES ($1, $2, $3, ARRAY[$4])`, id, kind, title, genre)
	f.exec(t, `INSERT INTO media_item_libraries (content_id, media_folder_id) SELECT $1, unnest($2::int[])`, id, folders)
	return id
}

// fileSeed is one media file: of a movie (Item), of an episode (Item is its
// series, Episode the episode) or of an extra (Extra alone).
type fileSeed struct {
	Item, Episode, Extra string
	Folder, Minutes      int
	Missing              bool
	Part, Parts          int
}

func (f *scheduleFixture) addFile(t *testing.T, seed fileSeed) int {
	t.Helper()
	var id int
	err := f.pool.QueryRow(context.Background(), `
		INSERT INTO media_files (content_id, episode_id, extra_id, media_folder_id, file_path, duration, missing_since,
			presentation_part_index, presentation_part_total)
		VALUES (NULLIF($1, ''), NULLIF($2, ''), NULLIF($3, ''), $4, $5 || nextval(pg_get_serial_sequence('media_files', 'id')),
			$6, CASE WHEN $7 THEN now() END, NULLIF($8, 0), NULLIF($9, 0))
		RETURNING id`,
		seed.Item, seed.Episode, seed.Extra, seed.Folder, "/"+f.prefix, seed.Minutes*60, seed.Missing, seed.Part, seed.Parts).Scan(&id)
	if err != nil {
		t.Fatalf("seed file %+v: %v", seed, err)
	}
	return id
}

// addChannel creates a scheduled channel, with a shuffle rule over selector
// unless that is empty.
func (f *scheduleFixture) addChannel(t *testing.T, name string, enabled bool, selector string) string {
	t.Helper()
	ctx := context.Background()
	channel, err := f.repo.CreateChannel(ctx, Channel{SourceID: ScheduledSourceID, Name: name, Enabled: enabled, Present: true})
	if err != nil {
		t.Fatalf("create channel: %v", err)
	}
	t.Cleanup(func() { _, _ = f.pool.Exec(context.Background(), `DELETE FROM tv_channels WHERE id = $1`, channel.ID) })
	if selector == "" {
		return channel.ID
	}
	if _, err := f.repo.CreateRule(ctx, Rule{
		ChannelID: channel.ID, Selector: json.RawMessage(selector),
		Ordering: RuleOrderingShuffle, Seed: 7, AnchorAt: time.Now().Add(-30 * 24 * time.Hour),
	}); err != nil {
		t.Fatalf("create rule: %v", err)
	}
	return channel.ID
}

func (f *scheduleFixture) slots(t *testing.T) []Program {
	t.Helper()
	return f.channelSlots(t, f.channelID)
}

func (f *scheduleFixture) channelSlots(t *testing.T, channelID string) []Program {
	t.Helper()
	slots, err := f.repo.ListPrograms(context.Background(), ProgramFilter{ChannelIDs: []string{channelID}})
	if err != nil {
		t.Fatalf("list slots: %v", err)
	}
	return slots
}

func slotIDs(slots []Program) []string {
	ids := make([]string, len(slots))
	for i, slot := range slots {
		ids[i] = slot.ID
	}
	return ids
}

// storedQuery asks for what a rule stored as selector plays.
func storedQuery(selector Selector) CandidateQuery {
	return CandidateQuery{Rule: RuleContent{Content: selector.Content(), Legacy: &selector}}
}

// hookedCandidates answers from its source and then lets after, which gets the
// number of the call, change the answer or the library behind it.
type hookedCandidates struct {
	CandidateSource
	calls int
	after func(call int, candidates []Candidate) []Candidate
}

func (h *hookedCandidates) Candidates(ctx context.Context, db catalog.RowQuerier, query CandidateQuery) ([]Candidate, bool, error) {
	candidates, truncated, err := h.CandidateSource.Candidates(ctx, db, query)
	h.calls++
	return h.after(h.calls, candidates), truncated, err
}

// TestScheduleFiringsWriteTheSameRowsDB pins the task against the real
// catalog and store: it writes nothing while TV channels are off, fills the
// window when they are on, and a second firing leaves every slot as the
// first wrote it, with the same id, instead of adding or rewriting rows.
func TestScheduleFiringsWriteTheSameRowsDB(t *testing.T) {
	f := newScheduleFixture(t, 95, 118, 63, 41)
	ctx := context.Background()
	settings := storedSettings{}
	task := NewScheduleTask(NewSettingsReader(settings), f.materializer, nil)
	fire := func() []Program {
		t.Helper()
		if err := task.Execute(ctx, discardProgress{}); err != nil {
			t.Fatalf("run task: %v", err)
		}
		return f.slots(t)
	}

	if slots := fire(); len(slots) != 0 {
		t.Fatalf("with TV channels off the task wrote %d slots", len(slots))
	}

	settings[SettingEnabled] = "true"
	before := time.Now()
	first := fire()
	// The firing's own clock read lies between before and now, and its window
	// is cut to whole seconds.
	if len(first) == 0 || first[0].StartAt.After(time.Now().Add(-ScheduleWindowBack)) ||
		first[len(first)-1].EndAt.Before(before.Add(ScheduleWindowAhead-time.Second)) {
		t.Fatalf("the first firing wrote %d slots that do not cover the window", len(first))
	}
	for i, slot := range first {
		if i > 0 && !slot.StartAt.Equal(first[i-1].EndAt) {
			t.Fatalf("slot %d starts at %s, but the one before ends at %s", i, slot.StartAt, first[i-1].EndAt)
		}
		if slot.Title == "" || slot.FileID == nil {
			t.Fatalf("slot %d has no title or file: %+v", i, slot)
		}
	}

	// The second firing's window lies a moment later, so it may drop the
	// oldest slot and add one at the end; it must not touch the others.
	second := fire()
	if len(second) > len(first)+1 {
		t.Fatalf("the second firing left %d slots, the first wrote %d", len(second), len(first))
	}
	byID := make(map[string]Program, len(second))
	for _, slot := range second {
		byID[slot.ID] = slot
	}
	for i, slot := range first[1:] {
		again, ok := byID[slot.ID]
		if !ok || !again.StartAt.Equal(slot.StartAt) || !again.EndAt.Equal(slot.EndAt) || *again.FileID != *slot.FileID {
			t.Fatalf("slot %d changed between firings: %+v then %+v (still stored: %t)", i+1, slot, again, ok)
		}
	}

	// A slot gives way to the next exactly at its end.
	onAir, err := f.repo.SlotAt(ctx, f.channelID, before)
	if err != nil {
		t.Fatalf("slot on air: %v", err)
	}
	if last, err := f.repo.SlotAt(ctx, f.channelID, onAir.EndAt.Add(-time.Microsecond)); err != nil || last.ID != onAir.ID {
		t.Fatalf("an instant before its end the slot on air is %s (%v), want %s", last.ID, err, onAir.ID)
	}
	if next, err := f.repo.SlotAt(ctx, f.channelID, onAir.EndAt); err != nil || next.ID == onAir.ID || !next.StartAt.Equal(onAir.EndAt) {
		t.Fatalf("at its end the slot on air is %+v (%v), want the next slot", next, err)
	}
	if _, err := f.repo.SlotAt(ctx, f.channelID, second[len(second)-1].EndAt); !errors.Is(err, ErrNotFound) {
		t.Fatalf("past the timeline: got %v, want ErrNotFound", err)
	}
}

// TestMissingFileLeavesNoGapDB pins what happens when the scanner marks the
// file on air missing. The row stays in media_files, so nothing cascades: the
// next run must drop that file's slots itself, stop selecting it, and refill
// the time from where the slot on air began.
func TestMissingFileLeavesNoGapDB(t *testing.T) {
	f := newScheduleFixture(t, 95, 118, 63, 41)
	ctx := context.Background()
	now := time.Now()
	if _, err := f.materializer.Materialize(ctx, f.channelID, now); err != nil {
		t.Fatalf("materialize: %v", err)
	}
	onAir, err := f.repo.SlotAt(ctx, f.channelID, now)
	if err != nil {
		t.Fatalf("slot on air: %v", err)
	}
	following, err := f.repo.SlotAt(ctx, f.channelID, onAir.EndAt)
	if err != nil {
		t.Fatalf("following slot: %v", err)
	}

	if _, err := f.pool.Exec(ctx, `UPDATE media_files SET missing_since = now() WHERE id = $1`, *onAir.FileID); err != nil {
		t.Fatalf("mark file missing: %v", err)
	}
	result, err := f.materializer.Materialize(ctx, f.channelID, now)
	if err != nil || !result.Changed() {
		t.Fatalf("materialize after the file went missing = %+v, %v, want a changed timeline", result, err)
	}

	// The file that followed moves up to where the hole began, and from there
	// the timeline is whole again, through now.
	replacement, err := f.repo.SlotAt(ctx, f.channelID, onAir.StartAt)
	if err != nil {
		t.Fatalf("slot at the start of the hole: %v", err)
	}
	if !replacement.StartAt.Equal(onAir.StartAt) || *replacement.FileID != *following.FileID {
		t.Fatalf("the hole at %s was filled with file %d from %s, want file %d from its start",
			onAir.StartAt, *replacement.FileID, replacement.StartAt, *following.FileID)
	}
	if _, err := f.repo.SlotAt(ctx, f.channelID, now); err != nil {
		t.Fatalf("slot on air after the file went missing: %v", err)
	}
	var previousEnd time.Time
	for _, slot := range f.slots(t) {
		if slot.StartAt.Before(onAir.StartAt) {
			continue
		}
		if *slot.FileID == *onAir.FileID {
			t.Fatalf("the missing file is still scheduled at %s", slot.StartAt)
		}
		if !previousEnd.IsZero() && !slot.StartAt.Equal(previousEnd) {
			t.Fatalf("a gap from %s to %s", previousEnd, slot.StartAt)
		}
		previousEnd = slot.EndAt
	}
}

// TestCandidatesPickOneFilePerTitleDB pins which files a selector schedules,
// against the real catalog: one per movie and listed episode, never an
// extra, a part of a split title or a missing file, and only files stored in
// the libraries the selector names.
func TestCandidatesPickOneFilePerTitleDB(t *testing.T) {
	f := newScheduleFixture(t, 90)
	ctx := context.Background()
	main, other := f.folderID, f.addLibrary(t, "other")

	versions := f.addItem(t, "versions", "movie", "Two Versions", "Drama", main)
	firstVersion := f.addFile(t, fileSeed{Item: versions, Folder: main, Minutes: 100})
	f.addFile(t, fileSeed{Item: versions, Folder: main, Minutes: 104})

	parts := f.addItem(t, "parts", "movie", "Two Discs", "Drama", main)
	f.addFile(t, fileSeed{Item: parts, Folder: main, Minutes: 60, Part: 2, Parts: 2})
	f.addFile(t, fileSeed{Item: parts, Folder: main, Minutes: 60, Part: 1, Parts: 2})

	f.addFile(t, fileSeed{Item: f.addItem(t, "gone", "movie", "Gone", "Drama", main), Folder: main, Minutes: 90, Missing: true})

	withExtra := f.addItem(t, "extra", "movie", "With A Trailer", "Drama", main)
	f.exec(t, `INSERT INTO media_extras (content_id, parent_id, kind) VALUES ($1, $2, 'trailer')`, withExtra+"-trailer", withExtra)
	f.addFile(t, fileSeed{Extra: withExtra + "-trailer", Folder: main, Minutes: 2})
	feature := f.addFile(t, fileSeed{Item: withExtra, Folder: main, Minutes: 95})

	// The older file of this movie is in the other library.
	both := f.addItem(t, "both", "movie", "In Both", "Drama", main, other)
	f.addFile(t, fileSeed{Item: both, Folder: other, Minutes: 80})
	bothInMain := f.addFile(t, fileSeed{Item: both, Folder: main, Minutes: 80})

	comedy := f.addFile(t, fileSeed{Item: f.addItem(t, "comedy", "movie", "Elsewhere", "Comedy-"+f.prefix, other), Folder: other, Minutes: 85})

	show := f.addItem(t, "show", "series", "The Show", "Drama", main)
	f.exec(t, `INSERT INTO episodes (content_id, series_id, season_number, episode_number, title, air_date, unlisted) VALUES
		($1 || '-e1', $1, 1, 1, 'Pilot', '2019-03-04', false), ($1 || '-e2', $1, 1, 2, 'Unlisted', NULL, true)`, show)
	pilot := f.addFile(t, fileSeed{Item: show, Episode: show + "-e1", Folder: main, Minutes: 42})
	f.addFile(t, fileSeed{Item: show, Episode: show + "-e2", Folder: main, Minutes: 42})

	collection := f.prefix + "collection"
	f.exec(t, `INSERT INTO library_collections (id, library_id, slug, title, collection_type) VALUES ($1, $2, $1, $1, 'manual')`, collection, other)
	f.exec(t, `INSERT INTO library_collection_items (collection_id, media_item_id) VALUES ($1, $2), ($1, $3)`,
		collection, f.prefix+"movie-0", f.prefix+"comedy")

	for name, tc := range map[string]struct {
		selector string
		want     []int
	}{
		"library":                   {f.selector, []int{f.fileIDs[0], firstVersion, feature, bothInMain, pilot}},
		"genre":                     {fmt.Sprintf(`{"genres": ["Comedy-%s"]}`, f.prefix), []int{comedy}},
		"series":                    {fmt.Sprintf(`{"series_id": %q}`, show), []int{pilot}},
		"collection":                {fmt.Sprintf(`{"library_collection_id": %q}`, collection), []int{f.fileIDs[0], comedy}},
		"collection in one library": {fmt.Sprintf(`{"library_collection_id": %q, "library_ids": [%d]}`, collection, main), []int{f.fileIDs[0]}},
		"nothing set":               {`{}`, nil},
	} {
		selector, err := ParseSelector(json.RawMessage(tc.selector))
		if err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		candidates, truncated, err := f.source.Candidates(ctx, f.pool, storedQuery(selector))
		if err != nil || truncated {
			t.Fatalf("%s: Candidates = truncated %t, %v", name, truncated, err)
		}
		var got []int
		for _, c := range candidates {
			got = append(got, c.FileID)
		}
		slices.Sort(got)
		if !slices.Equal(got, tc.want) {
			t.Errorf("%s: files %v, want %v", name, got, tc.want)
		}
		if name != "series" {
			continue
		}
		c := candidates[0]
		if c.ItemID != show || c.Title != "The Show" || c.Subtitle != "Pilot" || c.Duration != 42*time.Minute ||
			c.SeasonNumber == nil || *c.SeasonNumber != 1 || c.EpisodeNumber == nil || *c.EpisodeNumber != 1 ||
			!c.AiredAt.Equal(time.Date(2019, 3, 4, 0, 0, 0, 0, time.UTC)) || !slices.Equal(c.Categories, []string{"Drama"}) {
			t.Errorf("the episode's candidate is %+v", c)
		}
	}
}

// TestOldestFirstPlacesATitleByItsYearDB pins the oldest-first order against
// the real catalog for titles whose file has no date of its own: a movie with
// a year and no release date is placed at the start of that year, an episode
// no episode of its series can date is placed by the series' first air date,
// a first air date that is not a date falls back to the year, and only a
// title the catalog cannot date at all goes last.
func TestOldestFirstPlacesATitleByItsYearDB(t *testing.T) {
	f := newScheduleFixture(t)
	main := f.folderID
	movie := func(name string, year int, released string) int {
		id := f.addItem(t, name, "movie", name, "Drama", main)
		f.exec(t, `UPDATE media_items SET year = $2, release_date = NULLIF($3, '')::date WHERE content_id = $1`, id, year, released)
		return f.addFile(t, fileSeed{Item: id, Folder: main, Minutes: 90})
	}
	// Seeded newest first, so content id order and file id order both disagree with the dates.
	undatable := movie("a-undatable", 0, "")
	from2003 := movie("b-year-2003", 2003, "")
	released2002 := movie("c-released-2002", 2011, "2002-06-15")
	from2001 := movie("d-year-2001", 2001, "")

	series := func(name, firstAir string, year int) int {
		id := f.addItem(t, name, "series", name, "Drama", main)
		f.exec(t, `UPDATE media_items SET first_air_date = NULLIF($2, ''), year = $3 WHERE content_id = $1`, id, firstAir, year)
		f.exec(t, `INSERT INTO episodes (content_id, series_id, season_number, episode_number, title, unlisted) VALUES ($1 || '-e1', $1, 1, 1, 'One', false)`, id)
		return f.addFile(t, fileSeed{Item: id, Episode: id + "-e1", Folder: main, Minutes: 30})
	}
	aired1998 := series("e-first-aired-1998", "1998-09-21", 2005)
	badDate2000 := series("f-bad-first-air-date", "sometime", 2000)

	selector, err := ParseSelector(json.RawMessage(f.selector))
	if err != nil {
		t.Fatal(err)
	}
	candidates, _, err := f.source.Candidates(context.Background(), f.pool, storedQuery(selector))
	if err != nil {
		t.Fatalf("Candidates: %v", err)
	}
	var got []int
	for _, c := range orderCandidates(Rule{Ordering: RuleOrderingOldest}, candidates) {
		got = append(got, c.FileID)
	}
	if want := []int{aired1998, badDate2000, from2001, released2002, from2003, undatable}; !slices.Equal(got, want) {
		t.Errorf("oldest first = %v, want %v", got, want)
	}
}

// TestFileRemovedDuringARunDB pins a run that loses a file to the scanner
// between reading the catalog and writing: it starts over and schedules what
// is left, and when the library changes under every attempt it says so,
// writes nothing, and does not call the rule invalid.
func TestFileRemovedDuringARunDB(t *testing.T) {
	f := newScheduleFixture(t, 95, 118, 63, 41)
	ctx := context.Background()
	now := time.Now()

	removed := f.fileIDs[1]
	once := &hookedCandidates{CandidateSource: f.source, after: func(call int, candidates []Candidate) []Candidate {
		if call == 1 {
			f.exec(t, `DELETE FROM media_files WHERE id = $1`, removed)
		}
		return candidates
	}}
	if _, err := NewMaterializer(f.repo, once, nil).Materialize(ctx, f.channelID, now); err != nil {
		t.Fatalf("materialize while a file is deleted: %v", err)
	}
	written := f.slots(t)
	if _, err := f.repo.SlotAt(ctx, f.channelID, now); err != nil || once.calls != 2 {
		t.Fatalf("after %d catalog reads the slot on air is %v, want two reads and a slot", once.calls, err)
	}
	for _, slot := range written {
		if *slot.FileID == removed {
			t.Fatalf("the deleted file is scheduled at %s", slot.StartAt)
		}
	}

	// A file that is never there when the slots are written.
	always := &hookedCandidates{CandidateSource: f.source, after: func(_ int, candidates []Candidate) []Candidate {
		return append(candidates, Candidate{FileID: removed, Duration: time.Hour, Title: "Deleted"})
	}}
	_, err := NewMaterializer(f.repo, always, nil).Materialize(ctx, f.channelID, now.Add(time.Hour))
	if !errors.Is(err, ErrScheduleInterrupted) || errors.Is(err, ErrInvalidInput) || always.calls != materializeAttempts {
		t.Fatalf("after %d catalog reads the error is %v, want ErrScheduleInterrupted after %d", always.calls, err, materializeAttempts)
	}
	if after := f.slots(t); !slices.Equal(slotIDs(after), slotIDs(written)) {
		t.Fatalf("the interrupted run left %d slots where there were %d", len(after), len(written))
	}
}

// awaitScheduleLockWaiter returns once a session waits for the channel's
// schedule lock. done, when it can be read first, means the run that should
// have waited finished instead, and the test fails.
func (f *scheduleFixture) awaitScheduleLockWaiter(t *testing.T, done <-chan struct{}) {
	t.Helper()
	deadline := time.Now().Add(30 * time.Second)
	for {
		var waiting int
		err := f.pool.QueryRow(context.Background(), `
			SELECT count(*) FROM pg_locks
			WHERE locktype = 'advisory' AND NOT granted AND objsubid = 1
			  AND ((classid::bigint << 32) | objid::bigint) = hashtextextended('tv-schedule:' || $1, 0)`,
			f.channelID).Scan(&waiting)
		if err != nil {
			t.Fatalf("read the lock table: %v", err)
		}
		if waiting > 0 {
			return
		}
		select {
		case <-done:
			t.Fatal("a run for the channel finished while another held its schedule lock")
		case <-time.After(10 * time.Millisecond):
		}
		if time.Now().After(deadline) {
			t.Fatal("no run came to wait for the channel's schedule lock")
		}
	}
}

// TestRunsForOneChannelTakeTurnsDB pins the schedule lock: a second run for
// the channel waits until the first is done, its catalog read included, and
// then finds nothing left to write.
func TestRunsForOneChannelTakeTurnsDB(t *testing.T) {
	f := newScheduleFixture(t, 95, 118, 63, 41)
	ctx := context.Background()
	now := time.Now()

	type outcome struct {
		result MaterializeResult
		err    error
	}
	second, finished := make(chan outcome, 1), make(chan struct{})
	first := &hookedCandidates{CandidateSource: f.source, after: func(_ int, candidates []Candidate) []Candidate {
		go func() {
			result, err := f.materializer.Materialize(ctx, f.channelID, now)
			second <- outcome{result, err}
			close(finished)
		}()
		// The first run has read the catalog and written nothing yet.
		f.awaitScheduleLockWaiter(t, finished)
		return candidates
	}}
	if result, err := NewMaterializer(f.repo, first, nil).Materialize(ctx, f.channelID, now); err != nil || !result.Changed() {
		t.Fatalf("first run = %+v, %v", result, err)
	}
	select {
	case got := <-second:
		if got.err != nil || got.result.Inserted != 0 || got.result.Changed() {
			t.Fatalf("second run = %+v, %v, want nothing left to write", got.result, got.err)
		}
	case <-time.After(30 * time.Second):
		t.Fatal("the second run did not finish after the first")
	}
}

// TestSlotStartingWhileARunWaitsStaysOnAirDB pins the clock a run reads: a
// slot that starts while the run waits for the channel's lock is on air when
// the run goes on, so it keeps its file even though the rule no longer
// selects it.
func TestSlotStartingWhileARunWaitsStaysOnAirDB(t *testing.T) {
	f := newScheduleFixture(t, 95, 118, 63, 41)
	ctx := context.Background()
	base := time.Now()
	if _, err := f.materializer.Materialize(ctx, f.channelID, base); err != nil {
		t.Fatalf("first run: %v", err)
	}
	var next Program
	for _, slot := range f.slots(t) {
		if slot.StartAt.After(base) {
			next = slot
			break
		}
	}
	if next.ID == "" {
		t.Fatal("the first run wrote no slot that starts later")
	}

	// The second run is called half a second before next starts and is held
	// at the lock until after that. By then the rule has stopped selecting
	// next's file.
	withoutNext := &hookedCandidates{CandidateSource: f.source, after: func(_ int, candidates []Candidate) []Candidate {
		return slices.DeleteFunc(candidates, func(c Candidate) bool { return c.FileID == *next.FileID })
	}}
	finished, failed := make(chan struct{}), make(chan error, 1)
	err := f.repo.inTx(ctx, func(tx *Repository) error {
		if err := tx.lockSchedule(ctx, f.channelID); err != nil {
			return err
		}
		go func() {
			_, err := NewMaterializer(f.repo, withoutNext, nil).Materialize(ctx, f.channelID, next.StartAt.Add(-500*time.Millisecond))
			failed <- err
			close(finished)
		}()
		f.awaitScheduleLockWaiter(t, finished)
		// The run's clock is the wall clock, so nothing else can be observed:
		// the lock is held until that clock has passed the slot's start.
		time.Sleep(1200 * time.Millisecond) //nolint:forbidigo // waits out the half second to the slot's start, which only the wall clock marks
		return nil
	})
	if err != nil {
		t.Fatalf("hold the schedule lock: %v", err)
	}
	if err := <-failed; err != nil {
		t.Fatalf("the run that waited: %v", err)
	}
	if withoutNext.calls != 1 {
		t.Fatalf("the run read the catalog %d times, want once", withoutNext.calls)
	}
	got, err := f.repo.SlotAt(ctx, f.channelID, next.StartAt)
	if err != nil || got.ID != next.ID || *got.FileID != *next.FileID {
		t.Fatalf("the slot that started during the wait is %+v, %v; want slot %s still playing file %d", got, err, next.ID, *next.FileID)
	}
}

// A rule stops selecting the next file. The build reaches its start
// either during the catalog read or between changing the rows and commit.
func TestSlotStartingDuringABuildStaysOnAirDB(t *testing.T) {
	for _, phase := range []string{"catalog", "publication"} {
		t.Run(phase, func(t *testing.T) {
			f := newScheduleFixture(t, 95, 118, 63, 41)
			ctx := t.Context()
			now := time.Now()
			if _, err := f.materializer.Materialize(ctx, f.channelID, now); err != nil {
				t.Fatal(err)
			}
			current, err := f.repo.SlotAt(ctx, f.channelID, now)
			if err != nil {
				t.Fatal(err)
			}
			next, err := f.repo.SlotAt(ctx, f.channelID, current.EndAt)
			if err != nil {
				t.Fatal(err)
			}
			now = next.StartAt.Add(-time.Second)
			source := &hookedCandidates{CandidateSource: f.source, after: func(_ int, candidates []Candidate) []Candidate {
				if phase == "catalog" {
					now = next.StartAt
				}
				return slices.DeleteFunc(candidates, func(c Candidate) bool { return c.FileID == *next.FileID })
			}}
			clock := func() time.Time {
				at := now
				if source.calls > 0 {
					now = next.StartAt
				}
				return at
			}
			if _, err := NewMaterializer(f.repo, source, nil).materialize(ctx, f.channelID, OnAirReplacement{}, clock); err != nil {
				t.Fatal(err)
			}
			got, err := f.repo.SlotAt(ctx, f.channelID, next.StartAt)
			if err != nil || got.ID != next.ID || *got.FileID != *next.FileID {
				t.Fatalf("slot on air after %s: %+v, %v, want %s playing file %d", phase, got, err, next.ID, *next.FileID)
			}
			if _, err := f.repo.SlotAt(ctx, f.channelID, next.EndAt); err != nil {
				t.Fatalf("next slot after the build: %v", err)
			}
			for _, later := range f.slots(t) {
				if later.StartAt.After(next.StartAt) && *later.FileID == *next.FileID {
					t.Fatalf("file %d remained in the new schedule at %v", *later.FileID, later.StartAt)
				}
			}
		})
	}
}

// TestARunNeedsOneConnectionDB pins a run on a pool of one connection, the
// smallest database.max_connections accepts: it reads the catalog on the
// connection it already holds and finishes.
func TestARunNeedsOneConnectionDB(t *testing.T) {
	f := newScheduleFixture(t, 95, 118, 63, 41)
	config, err := pgxpool.ParseConfig(os.Getenv("SILO_TEST_DATABASE_URL"))
	if err != nil {
		t.Fatalf("parse the database url: %v", err)
	}
	config.MaxConns = 1
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	one, err := pgxpool.NewWithConfig(ctx, config)
	if err != nil {
		t.Fatalf("connect: %v", err)
	}
	defer one.Close()

	materializer := NewMaterializer(NewRepository(one), NewCatalogCandidates(catalog.NewBrowseRepository(one), one), nil)
	result, err := materializer.Materialize(ctx, f.channelID, time.Now())
	if err != nil || result.Inserted == 0 {
		t.Fatalf("a run on one connection = %+v, %v, want a written timeline", result, err)
	}
}

// TestACutSelectionKeepsTheOldestTitlesDB pins which files a selector that
// matches more than the limit keeps: those of the titles the catalog has had
// longest, a series' in episode order, whatever their ids sort like.
func TestACutSelectionKeepsTheOldestTitlesDB(t *testing.T) {
	f := newScheduleFixture(t)
	ctx := context.Background()

	show := f.addItem(t, "z-older-show", "series", "Older Show", "Drama", f.folderID)
	f.exec(t, `INSERT INTO episodes (content_id, series_id, season_number, episode_number, title, unlisted) VALUES
		($1 || '-c', $1, 1, 1, 'One', false), ($1 || '-b', $1, 1, 2, 'Two', false), ($1 || '-a', $1, 2, 1, 'Three', false)`, show)
	// The files are added last episode first, so neither the episodes' ids
	// nor the files' give the order.
	want := make([]int, 3)
	for _, i := range []int{2, 1, 0} {
		episode := show + []string{"-c", "-b", "-a"}[i]
		want[i] = f.addFile(t, fileSeed{Item: show, Episode: episode, Folder: f.folderID, Minutes: 40})
	}
	movie := f.addItem(t, "a-newer-movie", "movie", "Newer Movie", "Drama", f.folderID)
	f.addFile(t, fileSeed{Item: movie, Folder: f.folderID, Minutes: 90})
	f.exec(t, `UPDATE media_items SET created_at = now() - interval '1 day' WHERE content_id = $1`, show)

	selector, err := ParseSelector(json.RawMessage(f.selector))
	if err != nil {
		t.Fatalf("selector: %v", err)
	}
	source := NewCatalogCandidates(catalog.NewBrowseRepository(f.pool), f.pool)
	source.limit = len(want)
	candidates, truncated, err := source.Candidates(ctx, f.pool, storedQuery(selector))
	if err != nil || !truncated {
		t.Fatalf("Candidates = truncated %t, %v, want a cut listing", truncated, err)
	}
	var got []int
	for _, c := range candidates {
		got = append(got, c.FileID)
	}
	if !slices.Equal(got, want) {
		t.Fatalf("the cut selection keeps files %v, want the older show's episodes in order, %v", got, want)
	}
}

// TestRunsWriteOnlyWhatDiffersDB pins what a run leaves alone: one that only
// follows the moving window reports no change, one with a clock behind an
// earlier run deletes nothing that run wrote, and a renamed title is
// relabeled on its coming slots without a slot getting a new id.
func TestRunsWriteOnlyWhatDiffersDB(t *testing.T) {
	f := newScheduleFixture(t, 95, 118, 63, 41)
	ctx := context.Background()
	now := time.Now()
	run := func(at time.Time) MaterializeResult {
		t.Helper()
		result, err := f.materializer.Materialize(ctx, f.channelID, at)
		if err != nil {
			t.Fatalf("materialize: %v", err)
		}
		return result
	}

	if result := run(now); !result.Changed() || result.Inserted == 0 {
		t.Fatalf("the first run = %+v, want a changed guide", result)
	}
	later := now.Add(6 * time.Hour)
	if result := run(later); result.Changed() || result.Inserted == 0 || result.Deleted != 0 {
		t.Fatalf("the run six hours on = %+v, want new slots at the end and no change reported", result)
	}
	extended := f.slots(t)
	if result := run(now); result.Changed() || result.Deleted != 0 || !slices.Equal(slotIDs(f.slots(t)), slotIDs(extended)) {
		t.Fatalf("the run with the earlier clock = %+v, want the later run's slots untouched", result)
	}

	playing, err := f.repo.SlotAt(ctx, f.channelID, later)
	if err != nil {
		t.Fatalf("slot on air: %v", err)
	}
	f.exec(t, `UPDATE media_items SET title = 'Renamed' WHERE content_id = (SELECT content_id FROM media_files WHERE id = $1)`, *playing.FileID)
	result := run(later)
	if !result.Changed() || result.Relabeled == 0 || result.Inserted != 0 || result.Deleted != 0 {
		t.Fatalf("the run after a rename = %+v, want only relabeled slots", result)
	}
	renamed := f.slots(t)
	if !slices.Equal(slotIDs(renamed), slotIDs(extended)) {
		t.Fatal("a rename gave slots new ids")
	}
	for _, slot := range renamed {
		if *slot.FileID != *playing.FileID {
			continue
		}
		if want := map[bool]string{true: "Renamed", false: playing.Title}[slot.StartAt.After(later)]; slot.Title != want {
			t.Fatalf("the slot at %s is titled %q, want %q (on air since %s)", slot.StartAt, slot.Title, want, playing.StartAt)
		}
	}
}

// TestMaterializeAllDB pins the hourly pass over every channel: a channel
// whose rule cannot be read fails alone and is named in the error, disabled
// channels and channels without a rule are skipped, and scheduled slots that
// ended before the window are deleted while other origins' are not.
func TestMaterializeAllDB(t *testing.T) {
	f := newScheduleFixture(t, 95, 63)
	ctx := context.Background()
	broken := f.addChannel(t, "Broken", true, `{"library_ids": [99999999999]}`)
	afterBroken := f.addChannel(t, "After the broken one", true, f.selector)
	disabled := f.addChannel(t, "Disabled", false, f.selector)
	f.addChannel(t, "No rule yet", true, "")

	ended := time.Now().Add(-ScheduleWindowBack - 24*time.Hour)
	old := Program{ChannelID: f.channelID, StartAt: ended.Add(-time.Hour), EndAt: ended, Origin: ProgramOriginScheduled, FileID: &f.fileIDs[0]}
	if _, err := f.repo.CreateProgram(ctx, old); err != nil {
		t.Fatalf("seed an ended slot: %v", err)
	}
	old.StartAt, old.Origin, old.FileID = old.StartAt.Add(-time.Hour), ProgramOriginXMLTV, nil
	listing, err := f.repo.CreateProgram(ctx, old)
	if err != nil {
		t.Fatalf("seed an ended listing: %v", err)
	}

	changed, err := f.materializer.MaterializeAllWhile(ctx, nil)
	if !errors.Is(err, ErrInvalidInput) || !strings.Contains(err.Error(), "channel "+broken) {
		t.Fatalf("MaterializeAllWhile error = %v, want the broken channel's invalid selector", err)
	}
	if !slices.Contains(changed, f.channelID) || !slices.Contains(changed, afterBroken) ||
		slices.Contains(changed, broken) || slices.Contains(changed, disabled) {
		t.Fatalf("changed channels = %v, want the two with a readable rule", changed)
	}
	if _, err := f.repo.SlotAt(ctx, afterBroken, time.Now()); err != nil {
		t.Fatalf("the channel after the broken one has nothing on air: %v", err)
	}
	if slots := f.channelSlots(t, disabled); len(slots) != 0 {
		t.Fatalf("the disabled channel got %d slots", len(slots))
	}
	remaining := f.slots(t)
	if len(remaining) < 2 || remaining[0].ID != listing.ID || remaining[1].EndAt.Before(time.Now().Add(-ScheduleWindowBack)) {
		t.Fatalf("before the window the channel keeps %+v, want only the listing", remaining[:min(len(remaining), 2)])
	}
}

type discardProgress struct{}

func (discardProgress) Report(float64, string)        {}
func (discardProgress) SetResultData(json.RawMessage) {}

// TestScanChangingAFilesLengthRebuildsUpcomingSlotsDB pins what happens after
// a library scan stored a new length for a scheduled file, against the real
// catalog and store. The channel is rebuilt at once instead of at the hourly
// run: the slot on air keeps its id and its times, every later slot of the
// file has the new length, and the timeline stays gapless. Only channels
// with such a slot are rebuilt: one whose files did not change is left
// alone, and so is every channel when the scan was of another library. A
// second pass finds nothing to do, though the slot on air still has the old
// length, so a file that changed under the slot on air does not rebuild its
// channel again and again.
func TestScanChangingAFilesLengthRebuildsUpcomingSlotsDB(t *testing.T) {
	f := newScheduleFixture(t, 60, 60, 60)
	ctx := context.Background()
	otherLibrary := f.addLibrary(t, "other")
	otherItem := f.addItem(t, "other-movie", "movie", "Other", "Drama", otherLibrary)
	f.addFile(t, fileSeed{Item: otherItem, Folder: otherLibrary, Minutes: 45})
	untouched := f.addChannel(t, "Untouched", true, fmt.Sprintf(`{"library_ids": [%d]}`, otherLibrary))
	for _, id := range []string{f.channelID, untouched} {
		if _, err := f.materializer.Materialize(ctx, id, time.Now()); err != nil {
			t.Fatalf("build the schedule: %v", err)
		}
	}
	onAir, err := f.repo.SlotAt(ctx, f.channelID, time.Now())
	if err != nil {
		t.Fatalf("the slot on air: %v", err)
	}
	untouchedBefore := slotIDs(f.channelSlots(t, untouched))

	// The file on air is replaced by a shorter one, as a scan stores it.
	const shorter = 25 * time.Minute
	f.exec(t, `UPDATE media_files SET duration = $2 WHERE id = $1`, *onAir.FileID, int(shorter.Seconds()))

	if changed, err := f.materializer.RebuildStale(ctx, []int{otherLibrary}); err != nil || len(changed) != 0 {
		t.Fatalf("a scan of another library rebuilt %v (%v); want nothing", changed, err)
	}
	if changed, err := f.materializer.RebuildStale(ctx, nil); err != nil || len(changed) != 0 {
		t.Fatalf("a pass for no library rebuilt %v (%v); want nothing", changed, err)
	}
	changed, err := f.materializer.RebuildStale(ctx, []int{otherLibrary, f.folderID})
	if err != nil || !slices.Equal(changed, []string{f.channelID}) {
		t.Fatalf("the scan rebuilt %v (%v); want only the channel that plays the file", changed, err)
	}

	slots := f.slots(t)
	now := time.Now()
	var later int
	for i, slot := range slots {
		if i > 0 && !slot.StartAt.Equal(slots[i-1].EndAt) {
			t.Fatalf("slot %d starts at %s, but the one before ends at %s", i, slot.StartAt, slots[i-1].EndAt)
		}
		switch {
		case slot.ID == onAir.ID:
			if !slot.StartAt.Equal(onAir.StartAt) || !slot.EndAt.Equal(onAir.EndAt) || slot.EndAt.Sub(slot.StartAt) != time.Hour {
				t.Errorf("the slot on air is now %s to %s; want it as it was, %s to %s", slot.StartAt, slot.EndAt, onAir.StartAt, onAir.EndAt)
			}
		case slot.StartAt.After(now) && *slot.FileID == *onAir.FileID:
			later++
			if got := slot.EndAt.Sub(slot.StartAt); got != shorter {
				t.Fatalf("a later slot of the file is %s long; want the file's new length %s", got, shorter)
			}
		}
	}
	if kept, err := f.repo.SlotAt(ctx, f.channelID, now); err != nil || kept.ID != onAir.ID {
		t.Errorf("the slot on air after the rebuild = %+v, %v; want slot %s", kept, err, onAir.ID)
	}
	if later == 0 {
		t.Fatal("the file has no later slot to check")
	}
	if got := slotIDs(f.channelSlots(t, untouched)); !slices.Equal(got, untouchedBefore) {
		t.Errorf("the channel whose files did not change was rewritten")
	}
	if changed, err := f.materializer.RebuildStale(ctx, []int{otherLibrary, f.folderID}); err != nil || len(changed) != 0 {
		t.Errorf("a second pass rebuilt %v (%v); want nothing: the slot on air keeps its old length and must not list its channel", changed, err)
	}
	if stale, err := f.repo.staleScheduleChannels(ctx, []int{f.folderID}, time.Now()); err != nil || len(stale) != 0 {
		t.Errorf("channels still stale after the rebuild: %v (%v)", stale, err)
	}
}

// TestScheduleTaskTellsWhichGuidesChangedDB pins the cue the hourly task
// publishes: one for the run, naming the channels whose guide it changed. A
// run that changed nothing for a channel does not name it.
func TestScheduleTaskTellsWhichGuidesChangedDB(t *testing.T) {
	f := newScheduleFixture(t, 60, 45)
	ctx := context.Background()
	settings := storedSettings{SettingEnabled: "true"}
	hub := &fakeEventHub{}
	task := NewScheduleTask(NewSettingsReader(settings), f.materializer, NewEvents(hub, NewSettingsReader(settings)))
	if err := task.Execute(ctx, discardProgress{}); err != nil {
		t.Fatalf("run task: %v", err)
	}
	if len(hub.published) != 1 || hub.published[0].Event != EventGuideChanged || !slices.Contains(hub.published[0].Cue.ChannelIDs, f.channelID) {
		t.Fatalf("the first run published %+v; want one cue naming the channel it filled", hub.published)
	}
	hub.published = nil
	if err := task.Execute(ctx, discardProgress{}); err != nil {
		t.Fatalf("run task again: %v", err)
	}
	for _, cue := range hub.published {
		if slices.Contains(cue.Cue.ChannelIDs, f.channelID) {
			t.Errorf("a run that changed nothing for the channel named it: %+v", cue)
		}
	}
}

// TestBuildFactsFollowTheRuleDB pins what the administrator's view of a
// channel reports: a build records its time and how many files the rule
// matched, a rule write clears both until the next build, and the channel is
// read with its rule, the end of its last slot and the collections that list
// it.
func TestBuildFactsFollowTheRuleDB(t *testing.T) {
	f := newScheduleFixture(t, 95, 63)
	ctx := context.Background()
	collection, err := f.repo.CreateCollection(ctx, Collection{Name: f.prefix + "group"})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		_, _ = f.pool.Exec(context.Background(), `DELETE FROM tv_collections WHERE id = $1`, collection.ID)
	})
	if _, err := f.repo.ReplaceCollectionChannels(ctx, collection.ID, collection.Revision, []string{f.channelID}); err != nil {
		t.Fatal(err)
	}

	before, err := f.repo.GetAdminChannel(ctx, f.channelID)
	if err != nil {
		t.Fatal(err)
	}
	if before.Rule == nil || before.Rule.BuiltAt != nil || before.Rule.BuiltCandidates != nil || before.HorizonAt != nil {
		t.Fatalf("before any build the channel reads %+v with rule %+v", before, before.Rule)
	}
	if !slices.Equal(before.CollectionIDs, []string{collection.ID}) {
		t.Fatalf("collections = %v, want the one that lists the channel", before.CollectionIDs)
	}

	now := time.Now().UTC().Truncate(time.Second)
	if _, err := f.materializer.Materialize(ctx, f.channelID, now); err != nil {
		t.Fatal(err)
	}
	built, err := f.repo.GetAdminChannel(ctx, f.channelID)
	if err != nil {
		t.Fatal(err)
	}
	slots := f.slots(t)
	// A run's clock is the caller's moved on by its wait for the channel's
	// lock, so the build is recorded at or just after now.
	if built.Rule.BuiltAt == nil || built.Rule.BuiltAt.Before(now) || built.Rule.BuiltAt.Sub(now) > time.Minute ||
		built.Rule.BuiltCandidates == nil || *built.Rule.BuiltCandidates != 2 {
		t.Fatalf("after a build the rule reads built_at %v, candidates %v; want %v or just after and 2", built.Rule.BuiltAt, built.Rule.BuiltCandidates, now)
	}
	if built.HorizonAt == nil || !built.HorizonAt.Equal(slots[len(slots)-1].EndAt) {
		t.Fatalf("horizon = %v, want the last slot's end %v", built.HorizonAt, slots[len(slots)-1].EndAt)
	}
	if built.Revision != before.Revision {
		t.Fatalf("a build moved the channel's revision from %d to %d", before.Revision, built.Revision)
	}

	if _, _, err := f.repo.PutRule(ctx, built.Revision, Rule{ChannelID: f.channelID, Selector: json.RawMessage(f.selector),
		Ordering: RuleOrderingAdded, Seed: 7, AnchorAt: now}); err != nil {
		t.Fatal(err)
	}
	replaced, err := f.repo.GetAdminChannel(ctx, f.channelID)
	if err != nil {
		t.Fatal(err)
	}
	if replaced.Rule.BuiltAt != nil || replaced.Rule.BuiltCandidates != nil {
		t.Fatalf("a replaced rule still reads its predecessor's build: %v, %v", replaced.Rule.BuiltAt, replaced.Rule.BuiltCandidates)
	}
}

// TestBuildOfEveryChannelStopsWhenTVIsTurnedOffDB pins that a pass over every
// channel asks the switch before each one: turned off after the first, it
// builds no other and says why it stopped.
func TestBuildOfEveryChannelStopsWhenTVIsTurnedOffDB(t *testing.T) {
	f := newScheduleFixture(t, 95, 63)
	ctx := context.Background()
	second := f.addChannel(t, "Second", true, f.selector)
	// Other tests' channels may be in the pass: the switch turns off once
	// one of this test's two has been built.
	built := func() int {
		n := 0
		for _, id := range []string{f.channelID, second} {
			if len(f.channelSlots(t, id)) > 0 {
				n++
			}
		}
		return n
	}
	_, err := f.materializer.MaterializeAllWhile(ctx, func(context.Context) (bool, error) { return built() == 0, nil })
	if !errors.Is(err, ErrTVDisabled) {
		t.Fatalf("a pass stopped by the switch answered %v", err)
	}
	if got := built(); got != 1 {
		t.Fatalf("%d of the two channels were built, want the one before TV channels were turned off", got)
	}
}
