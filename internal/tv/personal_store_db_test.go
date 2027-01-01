package tv

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/Silo-Server/silo-server/internal/access"
	"github.com/Silo-Server/silo-server/internal/catalog"
	"github.com/Silo-Server/silo-server/internal/database/dbtest"
	"github.com/Silo-Server/silo-server/internal/userstore"
	"github.com/Silo-Server/silo-server/internal/userstore/pgstore"
)

// The switches, queue and server limit are global. Migrate one isolated
// database for these cases so no concurrent test can change them.
func TestPersonalStoreDB(t *testing.T) {
	dsn := dbtest.Own(t)
	for _, test := range []struct {
		name string
		run  func(*testing.T, *projectionFixture, *PersonalService, access.Scope)
	}{
		{"batch", personalBatchTest},
		{"recovery", personalRecoveryTest},
		{"retention", personalRetentionTest},
		{"replaced files", personalReplacedFilesTest},
	} {
		t.Run(test.name, func(t *testing.T) {
			f := newProjectionFixtureOn(t, newScheduleFixtureAt(t, dsn, 90))
			f.exec(t, `INSERT INTO server_settings (key, value) VALUES ('tv.enabled','true'), ('tv.personal_channels_enabled','true')
				ON CONFLICT (key) DO UPDATE SET value = 'true'`)
			owner := f.addProfile(t, "owner", false)
			pool := f.pool
			if test.name == "recovery" {
				config := pool.Config()
				config.MaxConns = 1
				var err error
				pool, err = pgxpool.NewWithConfig(t.Context(), config)
				if err != nil {
					t.Fatal(err)
				}
				defer pool.Close()
			}
			s := NewPersonalService(pool, pgstore.NewPostgresProvider(pool), func(_ context.Context, uid int, profile string) (access.Scope, error) {
				return access.Scope{UserID: uid, ProfileID: profile}, nil
			}, nil)
			test.run(t, f, s, owner)
		})
	}
}

func libraryDraft(folder int) PersonalDraft {
	return PersonalDraft{RequestID: uuid.NewString(), Name: "Movies", Edit: RuleEdit{
		Ordering: RuleOrderingShuffleShows,
		Content:  &Content{Filter: &catalog.QueryDefinition{LibraryIDs: []int{folder}, MediaScope: ScopeMovies, Match: "all"}, Rotation: &Rotation{}},
	}}
}

func personalBatchTest(t *testing.T, f *projectionFixture, s *PersonalService, owner access.Scope) {
	ctx := t.Context()
	a, b := libraryDraft(f.folderID), libraryDraft(f.folderID)
	b.Name = "Two"
	b.Edit.Content.Sources.SeriesIDs = []string{"x", "x"}
	_, err := s.Create(ctx, owner, []PersonalDraft{a, b}, false)
	var field *FieldError
	if !errors.As(err, &field) || field.Field != "items[1].schedule_rule.sources.series_ids" {
		t.Fatalf("invalid second draft = %v", err)
	}
	b.Edit.Content.Sources = ContentSources{}
	if rows, err := s.Create(ctx, owner, []PersonalDraft{a, b}, true); err != nil || len(rows) != 2 || rows[0].Movies != 1 {
		t.Fatalf("review = %+v, %v", rows, err)
	}
	if rows, err := s.List(ctx, owner); err != nil || len(rows) != 0 {
		t.Fatalf("review or invalid batch wrote channels: %+v, %v", rows, err)
	}

	type result struct {
		rows []PersonalResult
		err  error
	}
	race := func(left, right []PersonalDraft) (result, result) {
		ch := make(chan result, 2)
		for _, batch := range [][]PersonalDraft{left, right} {
			go func() { rows, err := s.Create(ctx, owner, batch, false); ch <- result{rows, err} }()
		}
		return <-ch, <-ch
	}
	first, second := race([]PersonalDraft{a, b}, []PersonalDraft{b, a})
	if first.err != nil || second.err != nil || len(first.rows) != 2 || len(second.rows) != 2 || first.rows[0].Channel.ID != second.rows[1].Channel.ID || first.rows[1].Channel.ID != second.rows[0].Channel.ID {
		t.Fatalf("lost response retry = %+v, %+v", first, second)
	}
	changed := b
	changed.Name = "Different"
	if _, err := s.Create(ctx, owner, []PersonalDraft{libraryDraft(f.folderID), changed}, false); !errors.Is(err, ErrPersonalConflict) {
		t.Fatalf("changed retry = %v", err)
	}
	other := f.addProfile(t, "other", false)
	otherResult, err := s.Create(ctx, other, []PersonalDraft{a}, false)
	if err != nil {
		t.Fatal(err)
	}
	owned, err := s.List(ctx, owner)
	if err != nil || len(owned) != 2 {
		t.Fatalf("owner channels = %+v, %v", owned, err)
	}
	if _, err := s.Get(ctx, owner, otherResult[0].Channel.ID); !errors.Is(err, ErrNotFound) {
		t.Fatalf("read another profile's retry = %v", err)
	}
	if err := s.Delete(ctx, other, owned[0].ID, owned[0].Revision); !errors.Is(err, ErrNotFound) {
		t.Fatalf("delete from another profile = %v", err)
	}

	f.exec(t, `INSERT INTO tv_personal_channels (id,user_id,profile_id,name,selector,ordering,seed,anchor_at)
		SELECT 'pc_'||i, user_id,profile_id,name,selector,ordering,seed,anchor_at FROM tv_personal_channels CROSS JOIN generate_series(1,$2::int) i WHERE id=$1`, owned[0].ID, MaxPersonalChannels-3)
	first, second = race([]PersonalDraft{libraryDraft(f.folderID)}, []PersonalDraft{libraryDraft(f.folderID)})
	if first.err != nil {
		first, second = second, first
	}
	if first.err != nil || !errors.Is(second.err, ErrPersonalCapacity) {
		t.Fatalf("race for final place = %v, %v", first.err, second.err)
	}
	if _, err := s.Create(ctx, owner, []PersonalDraft{a, b}, false); err != nil {
		t.Fatalf("retry when full = %v", err)
	}
	review, err := s.Create(ctx, owner, []PersonalDraft{libraryDraft(f.folderID)}, true)
	if err != nil || review[0].ExistingChannelID == "" {
		t.Fatalf("duplicate name review when full = %+v, %v", review, err)
	}
	if err := s.Delete(ctx, owner, owned[0].ID, owned[0].Revision); err != nil {
		t.Fatal(err)
	}
	if _, err := s.Create(ctx, owner, []PersonalDraft{a, b}, false); !errors.Is(err, ErrPersonalConflict) {
		t.Fatalf("recreated after delete = %v", err)
	}
	f.exec(t, `UPDATE tv_personal_requests SET deleted_at=now()-interval '25 hours' WHERE channel_id IS NULL`)
	if _, err := s.Create(ctx, owner, []PersonalDraft{a, b}, false); err != nil {
		t.Fatalf("reuse after protection expires = %v", err)
	}
	// Leave one place on the server. Two requests may not partially commit.
	f.exec(t, `INSERT INTO tv_personal_channels (id,user_id,profile_id,name,selector,ordering,seed,anchor_at)
		SELECT 'pc_limit_'||i, user_id,profile_id,name,selector,ordering,seed,anchor_at
		FROM tv_personal_channels CROSS JOIN generate_series(1,$2::int) i WHERE id=$1`, otherResult[0].Channel.ID, MaxPersonalServerChannels-MaxPersonalChannels-2)
	last := f.addProfile(t, "last", false)
	if remaining, err := s.Remaining(ctx, last); err != nil || remaining != 1 {
		t.Fatalf("remaining = %d, %v", remaining, err)
	}
	if _, err := s.Create(ctx, last, []PersonalDraft{a, b}, false); !errors.Is(err, ErrPersonalCapacity) {
		t.Fatalf("server capacity = %v", err)
	}
	if remaining, err := s.Remaining(ctx, last); err != nil || remaining != 1 {
		t.Fatalf("partial save, remaining = %d, %v", remaining, err)
	}
}

func personalRecoveryTest(t *testing.T, f *projectionFixture, s *PersonalService, owner access.Scope) {
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	f.exec(t, `INSERT INTO user_personal_collections (id,user_id,profile_id,creator_profile_id,name,native)
		VALUES ('source',$1,$2,$2,'Source',true)`, owner.UserID, owner.ProfileID)
	f.exec(t, `INSERT INTO user_personal_collection_items (user_id,collection_id,media_item_id,position) VALUES ($1,'source',$2,0)`, owner.UserID, f.prefix+"movie-0")
	draft := libraryDraft(f.folderID)
	library := (&contentFixture{scheduleFixture: f.scheduleFixture}).collection(t, "source", "manual", "movie-0")
	draft.Edit.Content = &Content{Sources: ContentSources{PersonalCollectionIDs: []string{"source"}, LibraryCollectionIDs: []string{library}}}
	rows, err := s.Create(ctx, owner, []PersonalDraft{draft}, false)
	if err != nil {
		t.Fatal(err)
	}
	ch := rows[0].Channel
	f.exec(t, `UPDATE users SET enabled=false WHERE id=$1`, owner.UserID)
	if _, err := s.claimPersonal(ctx); !errors.Is(err, ErrNotFound) {
		t.Fatalf("claimed a disabled account's build: %v", err)
	}
	f.exec(t, `UPDATE users SET enabled=true WHERE id=$1`, owner.UserID)
	job, err := s.claimPersonal(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s.claimPersonal(ctx); !errors.Is(err, ErrNotFound) {
		t.Fatalf("two workers claimed same build: %v", err)
	}
	// A dead worker left a lease. Move only its deadline into the past.
	f.exec(t, `UPDATE tv_personal_channels SET refresh_at=now()-interval '1 minute' WHERE id=$1`, ch.ID)
	replacement, err := s.claimPersonal(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if err := s.buildPersonal(ctx, job); !errors.Is(err, ErrStaleRevision) {
		t.Fatalf("expired worker published: %v", err)
	}
	draft.Name, draft.RequestID = "Changed", ""
	edited, err := s.Update(ctx, owner, ch.ID, ch.Revision, draft)
	if err != nil {
		t.Fatal(err)
	}
	if err := s.buildPersonal(ctx, replacement); !errors.Is(err, ErrStaleRevision) {
		t.Fatalf("stale revision published: %v", err)
	}
	if err := s.Delete(ctx, owner, ch.ID, ch.Revision); !errors.Is(err, ErrStaleRevision) {
		t.Fatalf("stale delete = %v", err)
	}
	build := func(want string) {
		t.Helper()
		// A restarted worker has no in-memory notification. Stop as soon
		// as publication is observable, without waiting for a poll interval.
		worker, stop := context.WithCancel(ctx)
		defer stop()
		hub := &fakeEventHub{}
		s.events = NewEvents(hub, NewSettingsReader(storedSettings{SettingEnabled: "true"}))
		s.events.personalPublished = func(int, string) { stop() }
		s.wake = make(chan struct{}, 1)
		s.Run(worker)
		if len(hub.published) != 1 || hub.published[0].Opts.UserID != owner.UserID ||
			hub.published[0].Opts.ProfileID != owner.ProfileID || !hub.published[0].Cue.Personal {
			t.Fatalf("owner schedule notification = %+v", hub.published)
		}
		got, err := s.Get(ctx, owner, ch.ID)
		if err != nil || got.BuildState != want || got.Revision != edited.Revision {
			t.Fatalf("build = %+v, %v, want %s", got, err, want)
		}
	}
	// Change each kind of collection after the final out-of-transaction
	// check, while the worker is waiting for its channel lock.
	for _, change := range []struct{ statement, id string }{
		{`UPDATE library_collection_items SET position=1 WHERE collection_id=$1`, library},
		{`UPDATE user_personal_collection_items SET position=1 WHERE collection_id=$1`, "source"},
	} {
		f.exec(t, `UPDATE tv_personal_channels SET refresh_at=now() WHERE id=$1`, ch.ID)
		job, err := s.claimPersonal(ctx)
		if err != nil {
			t.Fatal(err)
		}
		writer, err := f.pool.Begin(ctx)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = writer.Rollback(context.Background()) })
		if _, err = writer.Exec(ctx, `SELECT id FROM tv_personal_channels WHERE id=$1 FOR UPDATE`, ch.ID); err != nil {
			t.Fatal(err)
		}
		var pid int
		if err = s.repo.db.QueryRow(ctx, "SELECT pg_backend_pid()").Scan(&pid); err != nil {
			t.Fatal(err)
		}
		done := make(chan error, 1)
		go func() { done <- s.buildPersonal(ctx, job) }()
		for {
			var waiting bool
			if err := writer.QueryRow(ctx, `SELECT pg_backend_pid()=ANY(pg_blocking_pids($1))`, pid).Scan(&waiting); err != nil {
				t.Fatal(err)
			}
			if waiting {
				break
			}
			select {
			case err := <-done:
				t.Fatalf("worker did not wait: %v", err)
			default:
			}
		}
		if _, err = writer.Exec(ctx, change.statement, change.id); err != nil {
			t.Fatal(err)
		}
		if err = writer.Commit(ctx); err != nil {
			t.Fatal(err)
		}
		if err = <-done; !errors.Is(err, userstore.ErrCollectionChanged) {
			t.Errorf("published schedule for stale source %s: %v", change.id, err)
		}
	}
	resolve := s.resolve
	s.resolve = func(context.Context, int, string) (access.Scope, error) {
		return access.Scope{}, errors.New("unavailable")
	}
	for range 3 {
		f.exec(t, `UPDATE tv_personal_channels SET refresh_at=now() WHERE id=$1`, ch.ID)
		job, err := s.claimPersonal(ctx)
		if err != nil {
			t.Fatal(err)
		}
		s.runPersonal(ctx, job)
	}
	if got, err := s.Get(ctx, owner, ch.ID); err != nil || got.BuildState != "failed" {
		t.Fatalf("exhausted retries: %+v, %v", got, err)
	}
	s.resolve = resolve
	f.exec(t, `UPDATE tv_personal_channels SET refresh_at=now() WHERE id=$1`, ch.ID)
	build("ready")
	// A collection revision is cheap to check. An unchanged one should
	// keep its schedule until the regular catalog refresh, even if a new
	// version became available in the meantime.
	before, err := s.Get(ctx, owner, ch.ID)
	if err != nil {
		t.Fatal(err)
	}
	f.exec(t, `UPDATE tv_personal_channels SET refresh_at=now() WHERE id=$1`, ch.ID)
	check, err := s.claimPersonal(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if err := s.buildPersonal(ctx, check); err != nil {
		t.Fatal(err)
	}
	after, err := s.Get(ctx, owner, ch.ID)
	if err != nil || before.Rule.BuiltAt == nil || after.Rule.BuiltAt == nil || !before.Rule.BuiltAt.Equal(*after.Rule.BuiltAt) {
		t.Fatalf("unchanged collection rebuilt: %+v, %v", after, err)
	}
	// A deleted source leaves the channel on with the others. Without its
	// last one, or its last library, it schedules nothing more.
	f.exec(t, `DELETE FROM user_personal_collections WHERE user_id=$1 AND id='source'`, owner.UserID)
	f.exec(t, `UPDATE tv_personal_channels SET refresh_at=now() WHERE id=$1`, ch.ID)
	job, err = s.claimPersonal(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if err := s.buildPersonal(ctx, job); err != nil {
		t.Fatal(err)
	}
	if got, err := s.Get(ctx, owner, ch.ID); err != nil || got.BuildState != "ready" {
		t.Fatalf("one of two sources deleted: %+v, %v", got, err)
	}
	f.exec(t, `DELETE FROM library_collections WHERE id=$1`, library)
	f.exec(t, `UPDATE tv_personal_channels SET refresh_at=now() WHERE id=$1`, ch.ID)
	build("needs_attention")
	var future int
	if err := f.pool.QueryRow(ctx, `SELECT count(*) FROM tv_personal_programs WHERE channel_id=$1 AND start_at>now()`, ch.ID).Scan(&future); err != nil || future != 0 {
		t.Fatalf("removed source scheduled %d programs, %v", future, err)
	}
}

func personalRetentionTest(t *testing.T, f *projectionFixture, s *PersonalService, owner access.Scope) {
	ctx := t.Context()
	draft := libraryDraft(f.folderID)
	before, err := s.Preview(ctx, owner, draft, "", 0)
	if err != nil || len(before.Slots) != 3 {
		t.Fatalf("preview = %+v, %v", before, err)
	}
	rows, err := s.Create(ctx, owner, []PersonalDraft{draft}, false)
	if err != nil {
		t.Fatal(err)
	}
	ch := rows[0].Channel
	if before.Seed != ch.Rule.Seed || ch.BuildState != "pending" {
		t.Fatalf("create = %+v", ch)
	}
	// Overdue refreshes of other channels must not hold up a new one, and
	// channels without a schedule must not hold up a refresh forever.
	f.exec(t, `INSERT INTO tv_personal_channels (id,user_id,profile_id,name,selector,ordering,seed,anchor_at,built_at,refresh_at)
		SELECT 'pc_overdue',user_id,profile_id,name,selector,ordering,seed,anchor_at,now(),now()-interval '5 minutes' FROM tv_personal_channels WHERE id=$1`, ch.ID)
	if job, err := s.claimPersonal(ctx); err != nil || job.id != ch.ID {
		t.Fatalf("claimed %q before the new channel, %v", job.id, err)
	}
	f.exec(t, `UPDATE tv_personal_channels SET refresh_at=CASE WHEN id=$1 THEN now() ELSE now()-interval '20 minutes' END`, ch.ID)
	if job, err := s.claimPersonal(ctx); err != nil || job.id != "pc_overdue" {
		t.Fatalf("claimed %q before a refresh long overdue, %v", job.id, err)
	}
	f.exec(t, `DELETE FROM tv_personal_channels WHERE id='pc_overdue'`)
	f.exec(t, `UPDATE tv_personal_channels SET refresh_at=now() WHERE id=$1`, ch.ID)
	build := func() string {
		t.Helper()
		job, err := s.claimPersonal(ctx)
		if err != nil {
			t.Fatal(err)
		}
		if err := s.buildPersonal(ctx, job); err != nil {
			t.Fatal(err)
		}
		var id string
		err = f.pool.QueryRow(ctx, `SELECT id FROM tv_personal_programs WHERE channel_id=$1 AND start_at <= now() AND end_at>now()`, ch.ID).Scan(&id)
		if err != nil || !strings.HasPrefix(id, PersonalProgramPrefix) {
			t.Fatalf("on air = %q, %v", id, err)
		}
		return id
	}
	onAir := build()
	folder := f.addLibrary(t, "alternate")
	item := f.addItem(t, "other", "movie", "Alternate", "Comedy", folder)
	alternate := f.addFile(t, fileSeed{Item: item, Folder: folder, Minutes: 60})
	edit := libraryDraft(folder)
	edit.RequestID = ""
	preview, err := s.Preview(ctx, owner, edit, ch.ID, ch.Revision)
	if err != nil || preview.RetainedID != onAir || len(preview.Slots) != 3 || preview.Slots[1].Title != "Alternate" {
		t.Fatalf("edit preview = %+v, %v", preview, err)
	}
	limited := owner
	limited.AllowedLibraryIDs = []int{folder}
	resolve := s.resolve
	s.resolve = func(context.Context, int, string) (access.Scope, error) { return limited, nil }
	replay, err := s.Create(ctx, limited, []PersonalDraft{draft}, false)
	if err != nil || len(replay) != 1 || replay[0].Channel.ID != ch.ID || replay[0].Channel.BuildState != "pending" {
		t.Errorf("create replay before the policy rebuild = %+v, %v", replay, err)
	}
	if stale, err := s.Preview(ctx, owner, edit, ch.ID, ch.Revision); err == nil || len(stale.Slots) != 0 {
		t.Fatalf("stale policy returned unavailable title: %+v, %v", stale, err)
	}
	hidden, err := s.Preview(ctx, limited, edit, ch.ID, ch.Revision)
	s.resolve = resolve
	if err != nil || hidden.RetainedID != "" || len(hidden.Slots) == 0 || hidden.Slots[0].Title != "Alternate" {
		t.Fatalf("preview after revocation = %+v, %v", hidden, err)
	}
	updated, err := s.Update(ctx, owner, ch.ID, ch.Revision, edit)
	if err != nil || updated.Rule.Seed != before.Seed {
		t.Fatalf("edited channel lost seed: %+v, %v", updated, err)
	}
	// A worker may start after the old airing ends. The next program
	// from the previous rule must not then count as already aired.
	later := preview.Slots[0].EndAt.Add(time.Minute)
	v, err := s.repo.personalViewer(ctx, owner)
	if err != nil {
		t.Fatal(err)
	}
	if history, _, err := s.repo.personalHistory(ctx, v, ch.ID, updated.Revision, later); err != nil || len(history) != 1 || history[0].ID != onAir {
		t.Fatalf("history after a delayed edit build: %d programs, %v", len(history), err)
	}
	if build() != onAir {
		t.Fatal("edited channel lost on-air slot")
	}
	// Reconcile a lost cue without invalidating an open editor. A refresh
	// of an unchanged schedule must not invalidate any viewer.
	scheduleRevision := func() int64 {
		t.Helper()
		var schedule, definition int64
		if err := f.pool.QueryRow(ctx, `SELECT schedule_revision,revision FROM tv_personal_channels WHERE id=$1`, ch.ID).Scan(&schedule, &definition); err != nil || definition != updated.Revision {
			t.Fatalf("definition revision after refresh = %d, %v", definition, err)
		}
		return schedule
	}
	previous := scheduleRevision()
	f.exec(t, `UPDATE media_items SET title='New title' WHERE content_id=$1`, item)
	for range 2 {
		// Advance to the full catalog pass, past the one-minute policy checks.
		f.exec(t, `UPDATE tv_personal_channels SET built_at=now()-interval '16 minutes', refresh_at=now() WHERE id=$1`, ch.ID)
		if build() != onAir || scheduleRevision() != previous+1 {
			t.Fatal("future relabel did not advance the schedule revision exactly once")
		}
	}
	if _, err := s.Update(ctx, owner, ch.ID, ch.Revision, edit); !errors.Is(err, ErrStaleRevision) {
		t.Fatalf("stale edit = %v", err)
	}
	s.resolve = func(context.Context, int, string) (access.Scope, error) { return limited, nil }
	f.exec(t, `UPDATE tv_personal_channels SET refresh_at=now() WHERE id=$1`, ch.ID)
	if build() == onAir {
		t.Fatal("revoked slot survived rebuild")
	}
	// A scan marks a file missing without deleting its on-air program.
	// The next minute check should switch to the other playable version.
	backup := f.addFile(t, fileSeed{Item: item, Folder: folder, Minutes: 60})
	f.exec(t, `UPDATE media_files SET missing_since=now() WHERE id=$1`, alternate)
	f.exec(t, `UPDATE tv_personal_channels SET refresh_at=now() WHERE id=$1`, ch.ID)
	build()
	tune, err := f.projector.CanTune(ctx, limited, ch.ID, time.Now())
	if got, ok := tune.PlayableFile(); err != nil || !ok || got != backup {
		t.Errorf("tune after missing file check = %d, %v, want file %d", got, err, backup)
	}
}

// Every file of a show is replaced while its third episode is on. The
// channel goes on with that episode, not with the first.
func personalReplacedFilesTest(t *testing.T, f *projectionFixture, s *PersonalService, owner access.Scope) {
	ctx := t.Context()
	show := f.addItem(t, "show", "series", "Show", "Drama", f.folderID)
	addFiles := func() {
		for _, episode := range []string{"1", "2", "3", "4"} {
			f.exec(t, `INSERT INTO episodes (content_id, series_id, season_number, episode_number, title, unlisted)
				VALUES ($1 || '-e' || $2, $1, 1, $2::int, '', false) ON CONFLICT DO NOTHING`, show, episode)
			f.addFile(t, fileSeed{Item: show, Episode: show + "-e" + episode, Folder: f.folderID, Minutes: 30})
		}
	}
	addFiles()
	rows, err := s.Create(ctx, owner, []PersonalDraft{{RequestID: uuid.NewString(), Name: "Show", Edit: RuleEdit{
		Ordering: RuleOrderingOldest, Content: &Content{Sources: ContentSources{SeriesIDs: []string{show}}}}}}, false)
	if err != nil {
		t.Fatal(err)
	}
	ch := rows[0].Channel
	job, err := s.claimPersonal(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if err := s.buildPersonal(ctx, job); err != nil {
		t.Fatal(err)
	}
	f.exec(t, `UPDATE media_files SET missing_since=now() WHERE content_id=$1`, show)
	addFiles()
	parsed, err := ParseRuleContent(ch.Rule.Selector)
	if err != nil {
		t.Fatal(err)
	}
	files, err := s.personalCandidates(ctx, owner, parsed.Content, ch.Rule.Ordering)
	if err != nil {
		t.Fatal(err)
	}
	v, err := s.repo.personalViewer(ctx, owner)
	if err != nil {
		t.Fatal(err)
	}
	plan, err := s.repo.personalSchedule(ctx, v, ch.Rule, parsed.Content, files, ch.Revision, time.Now().Add(70*time.Minute), personalSlots)
	if err != nil {
		t.Fatal(err)
	}
	if len(plan.next) == 0 || *plan.next[0].EpisodeNumber != 3 {
		t.Fatalf("goes on with %+v, want episode 3", plan.next[:min(1, len(plan.next))])
	}
}
