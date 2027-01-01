package handlers

import (
	"cmp"
	"context"
	"errors"
	"os"
	"slices"
	"sync"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/Silo-Server/silo-server/internal/catalog"
	"github.com/Silo-Server/silo-server/internal/tv"
)

// backgroundBuilds counts the background builds the handler asked for.
func (f *tvAdminFixture) backgroundBuilds() *int {
	var asked int
	f.h.SetScheduleStarter(func() { asked++ })
	return &asked
}

// fillRebuildPlaces takes every place a request needs to rebuild or preview
// a timeline, as that many requests in progress would, until the test ends.
func (f *tvAdminFixture) fillRebuildPlaces() {
	for range cap(f.h.rebuilds) {
		f.h.rebuilds <- struct{}{}
	}
	f.t.Cleanup(func() {
		for range cap(f.h.rebuilds) {
			<-f.h.rebuilds
		}
	})
}

// TestTVAdminRebuildLeftToTheBackgroundDB pins what a write answers when it
// does not rebuild a timeline itself. With every rebuild place taken, or its
// time spent, a rule write is stored, builds nothing, answers
// schedule_not_built and asks for a background build. A build that finishes
// answers no such warning and asks for none.
func TestTVAdminRebuildLeftToTheBackgroundDB(t *testing.T) {
	notBuilt := []tv.ScheduleWarning{tv.WarningScheduleNotBuilt}
	for name, hold := range map[string]func(f *tvAdminFixture){
		"no place free": func(f *tvAdminFixture) { f.fillRebuildPlaces() },
		"out of time":   func(f *tvAdminFixture) { f.h.rebuildBudget = time.Nanosecond },
	} {
		t.Run(name, func(t *testing.T) {
			f := newTVAdminFixture(t)
			asked := f.backgroundBuilds()
			folder, _ := f.library("main", "Drama", 60)
			channel := f.channel("held")
			hold(f)
			written, warnings := f.rule(channel.ID, tv.Selector{LibraryIDs: []int{folder}})
			if !slices.Equal(warnings, notBuilt) || *asked != 1 {
				t.Fatalf("warnings %v, %d background builds asked for; want %v and 1", warnings, *asked, notBuilt)
			}
			if written.Rule == nil || written.Rule.BuiltAt != nil || len(f.slots(channel.ID)) != 0 {
				t.Fatalf("rule %+v with %d slots; want the rule stored and nothing built", written.Rule, len(f.slots(channel.ID)))
			}
		})
	}

	f := newTVAdminFixture(t)
	asked := f.backgroundBuilds()
	folder, _ := f.library("main", "Drama", 60)
	channel := f.channel("built")
	written, warnings := f.rule(channel.ID, tv.Selector{LibraryIDs: []int{folder}})
	if len(warnings) != 0 || *asked != 0 {
		t.Fatalf("a finished build: warnings %v, %d background builds asked for", warnings, *asked)
	}
	// The answer is read after the build, so it reports it. A build's clock
	// is the handler's moved on by its wait for the channel's lock.
	if at := written.Rule.BuiltAt; at == nil || at.Before(f.clock) || at.Sub(f.clock) > time.Minute || *written.Rule.BuiltCandidates != 1 || written.HorizonAt == nil {
		t.Fatalf("the answer reports built_at %v, candidates %v, horizon %v", written.Rule.BuiltAt, written.Rule.BuiltCandidates, written.HorizonAt)
	}
}

// TestTVAdminReplaceOnAirDB pins a rule write that replaces the program on
// air: it ends then, the new rule's first program starts in its place, and
// only the plays of it on this channel are ended: not a library play of the
// title, and not one of another channel that has it on at another position. A
// rule that matches nothing, a rebuild that did not run, a program that is no
// longer on and a rule another write replaced leave the program and its
// viewers alone.
func TestTVAdminReplaceOnAirDB(t *testing.T) {
	f := newTVAdminFixture(t)
	f.backgroundBuilds()
	old, oldFiles := f.library("old", "Drama", 120)
	next, nextFiles := f.library("next", "Drama", 60)
	empty, _ := f.library("empty", "Drama")
	other, channel := f.channel("other"), f.channel("main")
	f.rule(other.ID, tv.Selector{LibraryIDs: []int{old}})
	f.clock = f.clock.Add(4 * time.Minute)
	f.rule(channel.ID, tv.Selector{LibraryIDs: []int{old}})
	f.clock = f.clock.Add(10 * time.Minute)

	account := f.account()
	play := func(name, origin string, file int, position, reported time.Duration) string {
		id := f.prefix + name
		f.exec(`INSERT INTO playback_sessions_sync (session_id, user_id, media_file_id, origin, position_seconds, started_at, updated_at, last_sync_at)
			VALUES ($1, $2, $3, $4, $5, $6, $7, $7)`, id, account, file, origin, position.Seconds(), f.clock.Add(-min(position, 10*time.Minute)), f.clock.Add(-reported))
		return id
	}
	// Another version of the title, half an hour longer: it ends with the slot
	// too, so its viewers are half an hour further in.
	var longer int
	if err := f.pool.QueryRow(t.Context(), `INSERT INTO media_files (content_id, media_folder_id, file_path, duration, created_at)
		SELECT content_id, media_folder_id, file_path || '-long', duration + 1800, created_at + interval '1 day' FROM media_files WHERE id = $1 RETURNING id`,
		oldFiles[0]).Scan(&longer); err != nil {
		t.Fatal(err)
	}
	watching := []string{play("here", "tv", oldFiles[0], 10*time.Minute, 0), play("here-long", "tv", longer, 40*time.Minute, 0)}
	play("elsewhere", "tv", oldFiles[0], 14*time.Minute, 0)
	// Reported six minutes ago, when the other channel was at 8 minutes
	// and this one at 4.
	play("elsewhere-earlier", "tv", oldFiles[0], 8*time.Minute, 6*time.Minute)
	// Began before this program did, so it is another channel's, now ended or not.
	f.exec(`UPDATE playback_sessions_sync SET started_at = started_at - interval '1 hour' WHERE session_id = $1`,
		play("ended-elsewhere", "tv", oldFiles[0], 9*time.Minute, 0))
	play("elsewhere-long", "tv", longer, 44*time.Minute, 0)
	play("library", "library", oldFiles[0], 10*time.Minute, 0)
	// The title is also on a personal channel, a minute further in. That
	// explains its owner's play there, and no other profile's.
	f.exec(`INSERT INTO user_profiles (user_id, id, name) VALUES ($1, $2, 'owner')`, account, f.prefix+"owner")
	personal := "pc_" + f.prefix
	f.exec(`INSERT INTO tv_personal_channels (id, user_id, profile_id, name, selector, ordering, seed, anchor_at) VALUES ($1, $2, $3, 'Mine', '{}', 'added', 0, $4)`,
		personal, account, f.prefix+"owner", f.clock)
	f.exec(`INSERT INTO tv_personal_programs (id, channel_id, start_at, end_at, title, origin, file_id) VALUES ($1, $1, $2, $3, 'mine', 'scheduled', $4)`,
		personal, f.clock.Add(-11*time.Minute), f.clock.Add(time.Hour), oldFiles[0])
	for name, profile := range map[string]string{"own-channel": "owner", "here-too": "another"} {
		id := play(name, "tv", oldFiles[0], 11*time.Minute, 0)
		f.exec(`UPDATE playback_sessions_sync SET profile_id = $2 WHERE session_id = $1`, id, f.prefix+profile)
		if profile != "owner" {
			watching = append(watching, id)
		}
	}
	// Buffering near the beginning as another channel is about to start the title.
	watching = append(watching, play("here-buffering", "tv", oldFiles[0], 0, 0))
	soon := f.channel("soon")
	f.exec(`UPDATE playback_sessions_sync SET started_at = $2 WHERE session_id = $1`, f.prefix+"here-buffering", f.clock.Add(-time.Minute))
	f.exec(`INSERT INTO tv_epg_programs (id, channel_id, start_at, end_at, title, origin, file_id) VALUES ($1, $1, $2, $3, 'soon', 'scheduled', $4)`,
		soon.ID, f.clock.Add(2*time.Second), f.clock.Add(2*time.Hour), oldFiles[0])
	slices.Sort(watching)
	var (
		mu    sync.Mutex
		ended []string
	)
	f.h.lateViewersAfter = time.Hour
	f.h.endPlay = func(_ context.Context, id string, actor int) error {
		mu.Lock()
		defer mu.Unlock()
		if actor != account {
			t.Errorf("ended by %d, want %d", actor, account)
		}
		ended = append(ended, id)
		return nil
	}
	replace := func(library int, program string) []tv.ScheduleWarning {
		t.Helper()
		current, err := f.h.GetAdminTVChannel(t.Context(), channel.ID)
		if err != nil {
			t.Fatal(err)
		}
		_, warnings, err := f.h.PutAdminTVScheduleRule(t.Context(), channel.ID, current.Revision, tv.RuleEdit{
			Selector: tv.Selector{LibraryIDs: []int{library}}, Ordering: tv.RuleOrderingShuffle, ReplaceProgramID: program, ActorID: account})
		if err != nil {
			t.Fatal(err)
		}
		return warnings
	}

	before, err := f.h.AdminTVChannelOnAir(t.Context(), channel.ID)
	if err != nil || before.Program == nil || *before.Program.FileID != oldFiles[0] || before.Viewers != 4 {
		t.Fatalf("on air before = %+v, %v; want the old file with 4 viewers", before, err)
	}
	if warnings := replace(empty, before.Program.ID); !slices.Contains(warnings, tv.WarningOnAirKept) {
		t.Errorf("a rule that matches nothing: warnings %v, want %s", warnings, tv.WarningOnAirKept)
	}
	budget := f.h.rebuildBudget
	f.h.rebuildBudget = time.Nanosecond
	if warnings := replace(next, before.Program.ID); !slices.Contains(warnings, tv.WarningOnAirKept) {
		t.Errorf("a rebuild that did not run: warnings %v, want %s", warnings, tv.WarningOnAirKept)
	}
	f.h.rebuildBudget = budget
	if warnings := replace(next, "a program that ended"); !slices.Contains(warnings, tv.WarningOnAirKept) {
		t.Errorf("another program than the one on air: warnings %v, want %s", warnings, tv.WarningOnAirKept)
	}
	stale := tv.OnAirReplacement{ProgramID: before.Program.ID, RuleRevision: 1}
	if result, err := f.h.materializer.ReplaceOnAir(t.Context(), channel.ID, stale, f.clock); err != nil || result.Replaced != nil || !result.OnAirKept {
		t.Errorf("a rule written since: %+v, %v; want the program kept", result, err)
	}
	if kept, err := f.onAir(channel.ID, f.clock); err != nil || kept.ID != before.Program.ID || !kept.EndAt.Equal(before.Program.EndAt) || len(ended) != 0 {
		t.Fatalf("on air after all = %+v, %v, ended %v; want the program untouched and nobody ended", kept, err, ended)
	}

	if warnings := replace(next, before.Program.ID); len(warnings) != 0 {
		t.Errorf("replacing: warnings %v", warnings)
	}
	slots := f.slots(channel.ID)
	i := slices.IndexFunc(slots, func(p tv.Program) bool { return p.ID == before.Program.ID })
	if i < 0 || i+1 >= len(slots) {
		t.Fatalf("the replaced program is slot %d of %d", i, len(slots))
	}
	was, now := slots[i], slots[i+1]
	if was.EndAt.Before(f.clock) || was.EndAt.Sub(f.clock) > time.Minute || !now.StartAt.Equal(was.EndAt) || *now.FileID != nextFiles[0] || now.EndAt.Sub(now.StartAt) != time.Hour {
		t.Errorf("replaced at %v by file %d from %v to %v; want at %v by file %d, whole", was.EndAt, *now.FileID, now.StartAt, now.EndAt, f.clock, nextFiles[0])
	}
	slices.Sort(ended)
	if !slices.Equal(ended, watching) {
		t.Errorf("ended %v, want only %v", ended, watching)
	}
}

// TestTVAdminTurningChannelsOnSharesOneBudgetDB pins the bound on an edit
// that turns several channels on: they are rebuilt one after the other
// within one budget, and every channel the budget did not reach says so in
// its own warnings and is left to one background build. Within the budget
// each is built, a channel whose rule matches nothing says that, and one
// with no rule says nothing.
func TestTVAdminTurningChannelsOnSharesOneBudgetDB(t *testing.T) {
	f := newTVAdminFixture(t)
	ctx := t.Context()
	asked := f.backgroundBuilds()
	folder, _ := f.library("main", "Drama", 60)
	empty, _ := f.library("empty", "Drama")
	off := func(name string, library int) tv.Channel {
		channel, err := f.h.CreateAdminTVChannel(ctx, tv.Channel{Name: f.prefix + name, Enabled: false})
		if err != nil {
			t.Fatal(err)
		}
		written, _ := f.rule(channel.ID, tv.Selector{LibraryIDs: []int{library}})
		// A channel that is off keeps no timeline; drop the one the rule
		// write built, as the window's prune would.
		f.exec(`DELETE FROM tv_epg_programs WHERE channel_id = $1`, channel.ID)
		return written.Channel
	}
	turnOn := func(channels ...tv.Channel) []tv.ChannelWrite {
		t.Helper()
		for i := range channels {
			channels[i].Enabled = true
		}
		out, err := f.h.UpdateAdminTVChannels(ctx, channels)
		if err != nil {
			t.Fatal(err)
		}
		return out
	}

	f.h.bulkRebuildBudget = time.Nanosecond
	late := turnOn(off("late a", folder), off("late b", folder))
	for _, channel := range late {
		if !slices.Equal(channel.Warnings, []tv.ScheduleWarning{tv.WarningScheduleNotBuilt}) || len(f.slots(channel.ID)) != 0 {
			t.Errorf("past the budget %s answers %v with %d slots", channel.Name, channel.Warnings, len(f.slots(channel.ID)))
		}
	}
	if *asked != 1 {
		t.Errorf("%d background builds asked for two channels left over, want 1", *asked)
	}

	// Inside the edit's budget each channel still has only its own.
	slowChannel := off("slow", folder)
	f.h.bulkRebuildBudget, f.h.rebuildBudget = tvBulkRebuildBudget, time.Nanosecond
	slow := turnOn(slowChannel)
	if !slices.Equal(slow[0].Warnings, []tv.ScheduleWarning{tv.WarningScheduleNotBuilt}) || *asked != 2 {
		t.Errorf("a channel past its own budget answers %v, %d background builds asked for", slow[0].Warnings, *asked)
	}
	*asked = 1

	f.h.rebuildBudget = tvRebuildBudget
	built := turnOn(off("on", folder), off("on, nothing to play", empty))
	if len(built[0].Warnings) != 0 || built[0].Rule.BuiltAt == nil || len(f.slots(built[0].ID)) == 0 {
		t.Errorf("within the budget the channel answers %v, built_at %v, %d slots", built[0].Warnings, built[0].Rule.BuiltAt, len(f.slots(built[0].ID)))
	}
	if !slices.Equal(built[1].Warnings, []tv.ScheduleWarning{tv.WarningSelectorMatchesNothing}) {
		t.Errorf("a channel turned on with nothing to play answers %v", built[1].Warnings)
	}
	// A channel with no rule has no timeline to build: turning it on warns
	// of nothing and leaves nothing to the background.
	bare, err := f.h.CreateAdminTVChannel(ctx, tv.Channel{Name: f.prefix + "no rule", Enabled: false})
	if err != nil {
		t.Fatal(err)
	}
	if on := turnOn(bare.Channel); len(on[0].Warnings) != 0 {
		t.Errorf("a channel with no rule, turned on, answers %v", on[0].Warnings)
	}
	if *asked != 1 {
		t.Errorf("%d background builds asked for after builds that finished or had nothing to build, want still 1", *asked)
	}
}

// TestTVAdminRuleWriteOnAChannelDeletedMeanwhileDB pins the answer when the
// channel is deleted between the rule's write and its rebuild: not found, not
// a stored rule that matches nothing.
func TestTVAdminRuleWriteOnAChannelDeletedMeanwhileDB(t *testing.T) {
	f := newTVAdminFixture(t)
	ctx := t.Context()
	folder, _ := f.library("main", "Drama", 60)
	channel := f.channel("leaving")
	// The rebuild is the write's first read of the clock: the rule names its
	// anchor, so nothing before it asks the time.
	f.h.now = func() time.Time {
		f.exec(`DELETE FROM tv_channels WHERE id = $1`, channel.ID)
		return f.clock
	}
	anchor := f.clock
	_, warnings, err := f.h.PutAdminTVScheduleRule(ctx, channel.ID, channel.Revision,
		tv.RuleEdit{Selector: tv.Selector{LibraryIDs: []int{folder}}, Ordering: tv.RuleOrderingShuffle, AnchorAt: &anchor})
	if !errors.Is(err, tv.ErrNotFound) {
		t.Fatalf("a rule write whose channel was deleted before the rebuild: %v with warnings %v; want not found", err, warnings)
	}
}

// cutCandidates answers every selector with one file a second long, and says
// the selector matched more than it returns.
type cutCandidates struct {
	tv.CandidateSource
	fileID int
}

func (c cutCandidates) Candidates(context.Context, catalog.RowQuerier, tv.CandidateQuery) ([]tv.Candidate, bool, error) {
	return []tv.Candidate{{FileID: c.fileID, Duration: time.Second, ItemID: "item", Title: "Short"}}, true, nil
}

// TestTVAdminRuleWriteSaysWhatWasCutDB pins that both cuts of a timeline
// reach the administrator: a selector that matches more files than a channel
// schedules from, and files so short that the timeline stops at the slot
// limit.
func TestTVAdminRuleWriteSaysWhatWasCutDB(t *testing.T) {
	f := newTVAdminFixture(t)
	folder, files := f.library("main", "Drama", 1)
	f.h.materializer = tv.NewMaterializer(f.repo, cutCandidates{fileID: files[0]}, nil)
	channel := f.channel("cut")
	_, warnings := f.rule(channel.ID, tv.Selector{LibraryIDs: []int{folder}})
	if want := []tv.ScheduleWarning{tv.WarningSelectorTruncated, tv.WarningScheduleCapped}; !slices.Equal(warnings, want) {
		t.Fatalf("warnings %v, want %v", warnings, want)
	}
}

// TestTVAdminRulePreviewDB pins the preview: it reports what the selector
// matches and the first slots from now on, checks the selector as a rule
// write does, takes a rebuild place, and writes nothing. The handler here
// reads through connections that refuse every write.
func TestTVAdminRulePreviewDB(t *testing.T) {
	f := newTVAdminFixture(t)
	ctx := t.Context()
	folder, _ := f.library("main", "Drama", 90, 60, 30)

	config, err := pgxpool.ParseConfig(os.Getenv("SILO_TEST_DATABASE_URL"))
	if err != nil {
		t.Fatal(err)
	}
	config.ConnConfig.RuntimeParams["default_transaction_read_only"] = "on"
	readOnly, err := pgxpool.NewWithConfig(ctx, config)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(readOnly.Close)
	h := NewTVAdminHandler(readOnly, tv.NewMaterializer(tv.NewRepository(readOnly),
		tv.NewCatalogCandidates(catalog.NewBrowseRepository(readOnly), readOnly), nil))
	h.now = func() time.Time { return f.clock }
	if _, err := h.CreateAdminTVChannel(ctx, tv.Channel{Name: f.prefix + "refused", Enabled: true}); err == nil {
		t.Fatal("the read-only handler stored a channel; the test proves nothing")
	}

	edit := tv.RuleEdit{Selector: tv.Selector{LibraryIDs: []int{folder}}, Ordering: tv.RuleOrderingAdded}
	preview, err := h.PreviewAdminTVScheduleRule(ctx, edit, tv.PreviewOptions{})
	if err != nil {
		t.Fatalf("preview: %v", err)
	}
	// 90, 60 and 30 minutes: three hours a pass, eight passes in 24 hours
	// from the anchor, which an edit that names none puts at now.
	if preview.Candidates != 3 || preview.Titles != 3 || preview.Movies != 3 || preview.Series != 0 || preview.Episodes != 0 ||
		preview.Truncated || preview.Capped || preview.Runtime != 3*time.Hour || len(preview.Entries) != 24 ||
		!preview.From.Equal(f.clock) || !preview.To.Equal(f.clock.Add(tv.PreviewWindow)) {
		t.Fatalf("preview = %d files, %d titles, %d movies, %v a pass, %d entries from %v to %v; want 3 movies, 3 hours a pass, 24 entries over 24 hours",
			preview.Candidates, preview.Titles, preview.Movies, preview.Runtime, len(preview.Entries), preview.From, preview.To)
	}
	if first := preview.Entries[0]; first.StartAt.After(f.clock) || !first.EndAt.After(f.clock) || first.Title == "" || first.ItemID == "" || first.Episode {
		t.Fatalf("the first entry %+v is not the one on air now, or is unlabeled", first)
	}
	for i := 1; i < len(preview.Entries); i++ {
		if !preview.Entries[i].StartAt.Equal(preview.Entries[i-1].EndAt) {
			t.Fatalf("entry %d starts at %v, the one before ends at %v", i, preview.Entries[i].StartAt, preview.Entries[i-1].EndAt)
		}
	}
	if _, err := h.PreviewAdminTVScheduleRule(ctx, tv.RuleEdit{Ordering: tv.RuleOrderingAdded}, tv.PreviewOptions{}); !errors.Is(err, tv.ErrInvalidInput) {
		t.Errorf("a preview of a selector that sets nothing: %v, want refused", err)
	}
	for range cap(h.rebuilds) {
		h.rebuilds <- struct{}{}
	}
	if _, err := h.PreviewAdminTVScheduleRule(ctx, edit, tv.PreviewOptions{}); !errors.Is(err, tv.ErrBusy) {
		t.Errorf("a preview with every place taken: %v, want busy", err)
	}
}

// TestTVAdminRulePreviewBlocksAndCountDB pins two shapes of the preview: with
// a guide minimum it merges short slots as the guide would, and asked for
// the count alone it counts titles and lays nothing out.
func TestTVAdminRulePreviewBlocksAndCountDB(t *testing.T) {
	f := newTVAdminFixture(t)
	ctx, h := t.Context(), f.h
	folder, _ := f.library("main", "Drama", 90, 60, 30)
	edit := tv.RuleEdit{Selector: tv.Selector{LibraryIDs: []int{folder}}, Ordering: tv.RuleOrderingAdded}
	// With a guide minimum, short files that start in one period of the
	// guide's cadence read as one block, as the guide would show them; the
	// long file between them stays a program.
	short, _ := f.library("short", "Drama", 4, 3, 2, 120)
	blocks, err := h.PreviewAdminTVScheduleRule(ctx, tv.RuleEdit{Selector: tv.Selector{LibraryIDs: []int{short}}, Ordering: tv.RuleOrderingAdded},
		tv.PreviewOptions{GuideMinimum: 5 * time.Minute})
	if err != nil {
		t.Fatalf("preview with a guide minimum: %v", err)
	}
	merged, programs := 0, 0
	for _, entry := range blocks.Entries {
		switch {
		case entry.Programs > 1 && entry.Title == "" && entry.ItemID == "":
			merged++
		case entry.Programs == 0 && entry.EndAt.Sub(entry.StartAt) == 2*time.Hour:
			programs++
		}
	}
	if merged < 5 || programs < 5 || blocks.Candidates != 4 {
		t.Fatalf("a 5-minute guide minimum gave %d blocks and %d long programs in %d entries; want the short files merged between the long one",
			merged, programs, len(blocks.Entries))
	}
	// Counting alone reads no file and takes none of the rebuilds' places.
	for range cap(h.rebuilds) {
		h.rebuilds <- struct{}{}
	}
	count, err := h.PreviewAdminTVScheduleRule(ctx, edit, tv.PreviewOptions{CountOnly: true})
	if err != nil || !count.CountOnly || count.Titles != 3 || count.Movies != 3 || count.Series != 0 || len(count.Entries) != 0 || !count.From.Equal(f.clock) {
		t.Fatalf("count-only preview = %+v, %v; want 3 movies and nothing laid out", count, err)
	}
	// It has places of its own, and answers busy with every one taken.
	for range cap(h.counts) {
		h.counts <- struct{}{}
	}
	if _, err := h.PreviewAdminTVScheduleRule(ctx, edit, tv.PreviewOptions{CountOnly: true}); !errors.Is(err, tv.ErrBusy) {
		t.Errorf("a count with every place taken: %v, want busy", err)
	}
}

// TestTVAdminCollectionListsWhoItIsGrantedToDB pins the collection's view of
// its grants: the profiles it is granted to, by account and profile, each
// with its account's and its own name, and their count in the collection's
// own read.
func TestTVAdminCollectionListsWhoItIsGrantedToDB(t *testing.T) {
	f := newTVAdminFixture(t)
	ctx := t.Context()
	collection := f.collection("granted")
	other := f.collection("not granted")
	user := f.account()
	kid, teen := f.profile(user, "kid", true), f.profile(user, "teen", false)
	f.grant(kid, user, collection.ID)
	f.grant(teen, user, collection.ID)
	var userName string
	if err := f.pool.QueryRow(ctx, `SELECT username FROM users WHERE id = $1`, user).Scan(&userName); err != nil {
		t.Fatal(err)
	}
	want := []tv.GrantedProfile{
		{ProfileRef: tv.ProfileRef{UserID: user, ProfileID: kid.ProfileID}, UserName: userName, ProfileName: "kid", IsChild: true},
		{ProfileRef: tv.ProfileRef{UserID: user, ProfileID: teen.ProfileID}, UserName: userName, ProfileName: "teen"},
	}
	slices.SortFunc(want, func(a, b tv.GrantedProfile) int { return cmp.Compare(a.ProfileID, b.ProfileID) })

	read, err := f.h.GetAdminTVCollection(ctx, collection.ID)
	if err != nil {
		t.Fatal(err)
	}
	profiles, err := f.h.AdminTVCollectionProfiles(ctx, collection.ID)
	if err != nil || !slices.Equal(profiles, want) || read.GrantedProfileCount != 2 {
		t.Fatalf("granted to %+v (count %d), %v; want %+v", profiles, read.GrantedProfileCount, err, want)
	}
	if read.Revision != collection.Revision {
		t.Errorf("granting the collection moved its revision from %d to %d", collection.Revision, read.Revision)
	}
	none, err := f.h.GetAdminTVCollection(ctx, other.ID)
	if err != nil || none.GrantedProfileCount != 0 {
		t.Fatalf("a collection granted to nobody counts %d (%v)", none.GrantedProfileCount, err)
	}
}
