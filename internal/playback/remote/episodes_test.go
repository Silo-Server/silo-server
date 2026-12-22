package remote

import (
	"cmp"
	"context"
	"errors"
	"strconv"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/Silo-Server/silo-server/internal/cache"
	"github.com/Silo-Server/silo-server/internal/playback"
	"github.com/Silo-Server/silo-server/internal/playback/planstore"
)

type seriesFixture struct {
	t        *testing.T
	pool     *pgxpool.Pool
	plans    *planstore.Postgres
	api      *Service
	user     int
	episodes []string
	files    []int
}

type screen struct {
	Actor
	fixture *seriesFixture
	name    string
	snap    Snapshot
	session string
	episode int
	// Defaults to an Apple TV.
	platform string
}

// The catalog keeps an episode's file on its series and links the episode.
func newSeriesFixture(t *testing.T, episodes int) *seriesFixture {
	t.Helper()
	pool, user, _, _, _, must := transferFixture(t)
	f := &seriesFixture{t: t, pool: pool, plans: planstore.NewPostgres(pool), user: user}
	f.api = New(pool, playback.NewSessionManager(4, 0))
	series := "series-" + uuid.NewString()
	var folder int
	must(pool.QueryRow(f.t.Context(), `INSERT INTO media_folders(type,name) VALUES('series',$1) RETURNING id`, series).Scan(&folder))
	deferExec(t, pool, `DELETE FROM media_folders WHERE id=$1`, folder)
	exec := func(sql string, args ...any) {
		t.Helper()
		_, err := pool.Exec(f.t.Context(), sql, args...)
		must(err)
	}
	exec(`INSERT INTO media_items(content_id,type,title) VALUES($1,'series',$1)`, series)
	deferExec(t, pool, `DELETE FROM media_items WHERE content_id=$1`, series)
	exec(`INSERT INTO seasons(content_id,series_id,season_number) VALUES($1,$2,1)`, series+"-s1", series)
	for n := range episodes {
		episode := series + "-e" + strconv.Itoa(n+1)
		exec(`INSERT INTO episodes(content_id,series_id,season_id,season_number,episode_number) VALUES($1,$2,$3,1,$4)`, episode, series, series+"-s1", n+1)
		var file int
		must(pool.QueryRow(f.t.Context(), `INSERT INTO media_files(content_id,episode_id,media_folder_id,file_path,season_number,episode_number,duration)
			VALUES($1,$2,$3,$4,1,$5,1200) RETURNING id`, series, episode, folder, "/fixtures/"+episode+".mkv", n+1).Scan(&file))
		f.episodes = append(f.episodes, episode)
		f.files = append(f.files, file)
	}
	return f
}

func (f *seriesFixture) screen(name string) *screen {
	return &screen{Actor: Actor{f.user, "viewer", uuid.NewString()}, fixture: f, name: name}
}

// play saves the attempt the native player would, then reports it.
func (s *screen) play(episode int, attempt string, position float64) {
	s.fixture.t.Helper()
	f := s.fixture
	s.session, s.episode = uuid.NewString(), episode
	if err := f.plans.SaveAttempt(f.t.Context(), playback.AttemptRecordV3{PlaybackAttemptID: attempt, SessionID: s.session, UserID: s.UserID, ProfileID: s.ProfileID,
		LoginSessionID: s.LoginID, RequestedMediaFileID: f.files[episode], EffectiveMediaFileID: f.files[episode], CurrentPlanID: "playing", ExpiresAt: time.Now().Add(time.Hour)}); err != nil {
		f.t.Fatal(err)
	}
	if position >= 0 {
		s.report(position)
	}
}

func (s *screen) report(position float64) {
	s.fixture.t.Helper()
	req := SyncRequest{Name: s.name, Platform: cmp.Or(s.platform, platformTVOS)}
	if s.session != "" {
		req.SessionID, req.ContentID, req.Position = s.session, s.fixture.episodes[s.episode], position
	}
	s.keep(s.fixture.api.Sync(s.fixture.t.Context(), s.Actor, req))
}

func (s *screen) keep(snap Snapshot, err error) {
	s.fixture.t.Helper()
	if err != nil {
		s.fixture.t.Fatalf("%s: %v", s.name, err)
	}
	s.snap = snap
}

func (s *screen) stop() {
	s.fixture.t.Helper()
	if _, _, err := s.fixture.plans.StopAttempt(s.fixture.t.Context(), s.session, uuid.NewString(), nil); err != nil {
		s.fixture.t.Fatal(err)
	}
	s.session = ""
}

// obey carries out the command waiting for this screen.
func (s *screen) obey(want string) RemoteCommand {
	s.fixture.t.Helper()
	s.report(0)
	if len(s.snap.Commands) != 1 || s.snap.Commands[0].Action != want {
		s.fixture.t.Fatalf("%s expected %s, got %+v", s.name, want, s.snap.Commands)
	}
	cmd := s.snap.Commands[0]
	answer := response(cmd, resultReady)
	switch want {
	case commandYield, commandStop:
		s.stop()
		answer.Result = resultEnded
	case commandStart, commandRestore:
		for n, id := range s.fixture.episodes {
			if id == cmd.ContentID {
				s.play(n, cmd.PlaybackAttemptID, -1)
			}
		}
		answer.Result, answer.SessionID = resultStarted, s.session
	}
	s.keep(s.fixture.api.Respond(s.fixture.t.Context(), s.Actor, answer))
	return cmd
}

func (s *screen) self() RemoteDevice {
	for _, d := range s.snap.Devices {
		if d.ID == s.snap.SelfID {
			return d
		}
	}
	return RemoteDevice{}
}

func (f *seriesFixture) add(lead *screen, others ...*screen) {
	f.t.Helper()
	req := OperationRequest{ID: uuid.NewString(), Action: actionAdd, SourceID: lead.snap.SelfID, SessionID: lead.session}
	for _, s := range others {
		s.report(0)
		req.TargetIDs = append(req.TargetIDs, s.snap.SelfID)
	}
	lead.keep(f.api.Operate(f.t.Context(), lead.Actor, req))
	for _, s := range others {
		s.obey(commandOffer)
		s.obey(commandStart)
	}
}

func TestGroupFollowsAnEpisodeChangeDB(t *testing.T) {
	f := newSeriesFixture(t, 3)
	lead, bed, den := f.screen("Office"), f.screen("Bedroom"), f.screen("Den")
	lead.play(0, uuid.NewString(), 100)
	if got := lead.self(); got.ContentID != f.episodes[0] {
		t.Fatalf("an episode is not a playable Remote source: %+v", got)
	}
	f.add(lead, bed, den)

	together := func(episode int, leader *screen) {
		t.Helper()
		group := ""
		for _, s := range []*screen{lead, bed, den} {
			s.report(1)
			self := s.self()
			if group == "" {
				group = self.GroupID
			}
			if self.GroupID == "" || self.GroupID != group || self.ContentID != f.episodes[episode] || self.Leader != (s == leader) || len(s.snap.Commands) != 0 {
				t.Fatalf("%s left the group: %+v", s.name, self)
			}
			policy, err := f.plans.RemoteHistory(f.t.Context(), f.user, s.ProfileID, s.session)
			if err != nil || policy.ViewingID != leader.session || policy.Writer != (s == leader) {
				t.Fatalf("%s writes its own history for the shared episode: %+v, %v", s.name, policy, err)
			}
		}
	}

	// Next on one TV. It stops, reports nothing while it loads, then plays.
	bed.stop()
	bed.report(0)
	bed.play(1, uuid.NewString(), 0)
	for _, s := range []*screen{lead, den} {
		old := s.session
		if cmd := s.obey(commandYield); cmd.OperationAction != actionNext || cmd.ContentID != f.episodes[0] {
			t.Fatalf("%s was asked to close the wrong episode: %+v", s.name, cmd)
		}
		if policy, err := f.plans.RemoteHistory(f.t.Context(), f.user, s.ProfileID, old); err != nil || s == den && (policy.Checkpoint || !policy.LastFollower) {
			t.Fatalf("the last screen did not finish the first episode: %+v, %v", policy, err)
		}
		if cmd := s.obey(commandRestore); cmd.ContentID != f.episodes[1] {
			t.Fatalf("%s opened the wrong episode: %+v", s.name, cmd)
		}
	}
	together(1, bed)

	// Autoplay advances every screen by itself, a moment apart.
	for _, s := range []*screen{lead, bed, den} {
		s.stop()
		s.report(0)
	}
	for _, s := range []*screen{den, lead, bed} {
		s.play(2, uuid.NewString(), 0)
	}
	together(2, den)
}

func groupOfTwo(t *testing.T) (*seriesFixture, *screen, *screen) {
	f := newSeriesFixture(t, 3)
	lead, bed := f.screen("Office"), f.screen("Bedroom")
	lead.play(0, uuid.NewString(), 100)
	f.add(lead, bed)
	return f, lead, bed
}

func (f *seriesFixture) settled(episode int, screens ...*screen) {
	f.t.Helper()
	for _, s := range screens {
		s.report(1)
		if self := s.self(); self.GroupID == "" || self.ContentID != f.episodes[episode] || len(s.snap.Commands) != 0 {
			f.t.Fatalf("%s is not with the group: %+v", s.name, self)
		}
	}
}

func TestGroupSettlesOnOneEpisodeDB(t *testing.T) {
	t.Run("next pressed twice", func(t *testing.T) {
		f, lead, bed := groupOfTwo(t)
		lead.stop()
		lead.play(1, uuid.NewString(), 0)
		if yield := bed.obey(commandYield); yield.ExpiresAtMS-yield.ExecuteAtMS != commandMS-transportLeadMS {
			t.Errorf("waits for the end of an episode it has just begun: %+v", yield)
		}
		first := bed.snap.Commands[0]
		lead.stop()
		lead.play(2, uuid.NewString(), 0)
		second := bed.obey(commandRestore)
		if second.ID == first.ID || second.OperationID != first.OperationID || second.ContentID != f.episodes[2] {
			t.Fatalf("kept opening the skipped episode: %+v then %+v", first, second)
		}
		f.settled(2, lead, bed)
	})
	t.Run("shuffle picks two episodes", func(t *testing.T) {
		f, lead, bed := groupOfTwo(t)
		for _, s := range []*screen{lead, bed} {
			s.stop()
			s.report(0)
		}
		lead.play(1, uuid.NewString(), 0)
		bed.play(2, uuid.NewString(), 0)
		bed.obey(commandYield)
		bed.obey(commandRestore)
		f.settled(1, lead, bed)
	})
	t.Run("autoplay keeps its own stream", func(t *testing.T) {
		f, lead, bed := groupOfTwo(t)
		f.api = New(f.pool, playback.NewSessionManager(2, 0))
		lead.stop()
		lead.play(1, uuid.NewString(), 0)
		bed.report(100)
		if len(bed.snap.Commands) != 1 {
			t.Fatalf("commands %+v", bed.snap.Commands)
		}
		bed.stop()
		if _, err := f.api.sessions.StartSessionWithFilesContext(f.t.Context(), f.user, bed.ProfileID, f.files[1], f.files[1], playback.PlayDirect, false); err != nil {
			t.Fatalf("a TV lost its own stream slot between episodes: %v", err)
		}
	})
	t.Run("viewer leaves for another title", func(t *testing.T) {
		f, lead, bed := groupOfTwo(t)
		other := newSeriesFixture(t, 1)
		f.episodes, f.files = append(f.episodes, other.episodes[0]), append(f.files, other.files[0])
		lead.stop()
		lead.play(3, uuid.NewString(), 0)
		bed.report(100)
		if len(bed.snap.Commands) != 0 || bed.self().GroupID != "" || lead.self().GroupID != "" {
			t.Fatalf("an unrelated title took the group along: %+v", bed.snap)
		}
	})
}

// version adds another file of the same episode.
func (f *seriesFixture) version(episode int) (id int) {
	f.t.Helper()
	if err := f.pool.QueryRow(f.t.Context(), `INSERT INTO media_files(content_id,episode_id,media_folder_id,file_path,duration)
		SELECT content_id,episode_id,media_folder_id,file_path||'.720p',duration FROM media_files WHERE id=$1 RETURNING id`, f.files[episode]).Scan(&id); err != nil {
		f.t.Fatal(err)
	}
	return id
}

func TestGroupSurvivesAPlayerChangeDB(t *testing.T) {
	t.Run("quality change plays another version", func(t *testing.T) {
		f, lead, bed := groupOfTwo(t)
		other := f.version(0)
		if _, err := f.pool.Exec(t.Context(), `UPDATE playback_v3_attempts SET effective_media_file_id=$2 WHERE session_id=$1`, lead.session, other); err != nil {
			t.Fatal(err)
		}
		lead.report(105)
		f.settled(0, lead, bed)
		if !lead.self().Leader || lead.self().FileID != strconv.Itoa(other) {
			t.Fatalf("leader after its quality changed: %+v", lead.self())
		}
		// The other screen reaches the next episode in the first version.
		for _, s := range []*screen{lead, bed} {
			s.stop()
			s.report(0)
		}
		f.files[1], other = other, f.files[1]
		if _, err := f.pool.Exec(t.Context(), `UPDATE media_files SET episode_id=$2 WHERE id=$1`, f.files[1], f.episodes[1]); err != nil {
			t.Fatal(err)
		}
		lead.play(1, uuid.NewString(), 0)
		f.files[1] = other
		bed.play(1, uuid.NewString(), 0)
		f.settled(1, lead, bed)
	})
	t.Run("player restarts on the same episode", func(t *testing.T) {
		f, lead, bed := groupOfTwo(t)
		lead.stop()
		lead.report(0)
		lead.play(0, uuid.NewString(), 5)
		f.settled(0, lead, bed)
		if lead.self().Leader || !bed.self().Leader {
			t.Fatal("a restarted player would pull the others to its position")
		}
	})
}

// Everyone corrects to the leader. A TV that is still behind would take the
// whole group back.
func TestTVLeadsOnceItHasCaughtUpDB(t *testing.T) {
	f := newSeriesFixture(t, 1)
	phone, tv := f.screen("Phone"), f.screen("Bedroom")
	phone.platform = "ios"
	phone.play(0, uuid.NewString(), 100)
	phone.ask(actionAdd, tv)
	tv.obey(commandOffer)
	phone.report(110)
	tv.obey(commandStart)
	leads := func(leader *screen, when string) {
		t.Helper()
		phone.report(110)
		if self := phone.self(); self.GroupID == "" || self.Leader != (leader == phone) {
			t.Fatalf("%s: %+v", when, self)
		}
		for _, s := range []*screen{phone, tv} {
			policy, err := f.plans.RemoteHistory(t.Context(), f.user, s.ProfileID, s.session)
			if err != nil || policy.ViewingID != phone.session || policy.Writer != (s == leader) {
				t.Fatalf("%s: %s history %+v, %v", when, s.name, policy, err)
			}
		}
	}
	leads(phone, "TV ten seconds behind")
	tv.report(110)
	leads(tv, "TV in step")
}

func TestSecondEpisodeOfAFileCanMoveDB(t *testing.T) {
	f := newSeriesFixture(t, 2)
	if _, err := f.pool.Exec(f.t.Context(), `UPDATE media_files SET multi_episode_start=1,multi_episode_end=2 WHERE id=$1`, f.files[0]); err != nil {
		t.Fatal(err)
	}
	f.files[1] = f.files[0]
	tv := f.screen("Office")
	tv.play(1, uuid.NewString(), 700)
	if got := tv.self().ContentID; got != f.episodes[1] {
		t.Fatalf("reported %q", got)
	}
}

func TestMoveRecoversWithoutAnAnswerDB(t *testing.T) {
	expire := func(f *seriesFixture, ids ...string) {
		if err := pgx.BeginFunc(f.t.Context(), f.pool, func(tx pgx.Tx) error {
			var r room
			if err := tx.QueryRow(f.t.Context(), `SELECT roster FROM playback_remote_profiles WHERE user_id=$1 FOR UPDATE`, f.user).Scan(&r); err != nil {
				return err
			}
			for _, op := range r.Operations {
				op.Deadline = 1
			}
			for _, id := range ids {
				r.Devices[id].Until = 1
			}
			_, err := tx.Exec(f.t.Context(), `UPDATE playback_remote_profiles SET roster=$2 WHERE user_id=$1`, f.user, r)
			return err
		}); err != nil {
			f.t.Fatal(err)
		}
	}
	begin := func(t *testing.T) (*seriesFixture, *screen, *screen) {
		f := newSeriesFixture(t, 1)
		tv, bed := f.screen("Office"), f.screen("Bedroom")
		tv.play(0, uuid.NewString(), 300)
		bed.report(0)
		tv.keep(f.api.Operate(f.t.Context(), tv.Actor, OperationRequest{ID: uuid.NewString(), Action: actionMove, SourceID: tv.snap.SelfID, SessionID: tv.session, TargetIDs: []string{bed.snap.SelfID}}))
		bed.obey(commandOffer)
		return f, tv, bed
	}
	t.Run("destination loses power", func(t *testing.T) {
		f, tv, bed := begin(t)
		tv.obey(commandYield)
		expire(f, bed.snap.SelfID)
		if cmd := tv.obey(commandRestore); cmd.Position < 300 {
			t.Fatalf("resumed at %v", cmd.Position)
		}
	})
	t.Run("destination owns the stream", func(t *testing.T) {
		f, tv, bed := begin(t)
		tv.obey(commandYield)
		bed.report(0)
		cmd := bed.snap.Commands[0]
		start := playback.StartRequestV3{PlaybackAttemptID: cmd.PlaybackAttemptID, AllowAlternateVersions: new(false), StartPosition: new(300.0)}
		if _, err := f.api.sessions.StartSessionWithFilesContext(WithAttempt(f.t.Context(), start, bed.LoginID), f.user, bed.ProfileID, f.files[0], f.files[0], playback.PlayDirect, false); err != nil {
			t.Fatal(err)
		}
		expire(f)
		tv.report(0)
		if len(tv.snap.Commands) != 0 {
			t.Fatalf("two screens could play one move: %+v", tv.snap.Commands)
		}
	})
	t.Run("source plays something new", func(t *testing.T) {
		f, tv, bed := begin(t)
		tv.stop()
		tv.play(0, uuid.NewString(), 20)
		if policy, err := f.plans.RemoteHistory(t.Context(), f.user, tv.ProfileID, tv.session); err != nil || policy.Checkpoint {
			t.Errorf("a player nobody asked to yield would not be recorded: %+v, %v", policy, err)
		}
		expire(f)
		bed.report(0)
		tv.report(21)
		if len(bed.snap.Commands) != 0 || tv.self().SessionID != tv.session {
			t.Fatalf("the move went on without its source: %+v", bed.snap.Commands)
		}
	})
	t.Run("source reply lost", func(t *testing.T) {
		f, tv, bed := begin(t)
		if _, _, err := f.plans.StopAttempt(f.t.Context(), tv.session, uuid.NewString(), &playback.ProgressSampleV3{Sequence: 1, Position: 333}); err != nil {
			t.Fatal(err)
		}
		expire(f)
		if cmd := bed.obey(commandStart); cmd.Position != 333 {
			t.Fatalf("continued at %v", cmd.Position)
		}
	})
}

// A version or quality switch admits its new session before the old one's
// lifecycle ends. Only that one session may be ignored.
func TestReplacedSessionDoesNotCountDB(t *testing.T) {
	pool, user, file, _, start, must := transferFixture(t)
	ctx := t.Context()
	viewer := Actor{user, "viewer", uuid.NewString()}
	old := start(viewer, uuid.NewString())
	manager := New(pool, playback.NewSessionManager(1, 0)).sessions
	begin := func(ctx context.Context) error {
		session, err := manager.StartSessionWithFilesContext(ctx, user, viewer.ProfileID, file, file, playback.PlayDirect, false)
		if err == nil {
			must(manager.StopSession(session.ID))
		}
		return err
	}
	if err := begin(playback.WithReplacedSession(ctx, uuid.NewString())); !errors.Is(err, playback.ErrTooManyStreams) {
		t.Fatalf("an unrelated replacement freed a stream: %v", err)
	}
	must(begin(playback.WithReplacedSession(ctx, old)))
}

type loopbackBus struct {
	cache.EventBus
	handlers []cache.EventHandler
}

func (b *loopbackBus) Subscribe(_ context.Context, _ string, handler cache.EventHandler) error {
	b.handlers = append(b.handlers, handler)
	return nil
}

func (b *loopbackBus) Publish(_ context.Context, _ string, event cache.Event) error {
	for _, handler := range b.handlers {
		handler(event)
	}
	return nil
}

func TestChangeWakesDevicesOnOtherNodes(t *testing.T) {
	bus := &loopbackBus{}
	here, there := New(nil, nil), New(nil, nil)
	for _, node := range []*Service{here, there} {
		if err := node.UseEventBus(t.Context(), bus); err != nil {
			t.Fatal(err)
		}
	}
	tv := Actor{7, "profile with spaces", "tv"}
	remote, done := there.subscribe(tv)
	defer done()
	local, stop := here.subscribe(tv)
	defer stop()
	here.announce(t.Context(), viewer{tv.UserID, tv.ProfileID})
	select {
	case <-remote:
	case <-time.After(5 * time.Second):
		t.Fatal("the other node still waits for its next check")
	}
	select {
	case <-local:
		t.Fatal("a node woke its own devices twice")
	default:
	}
}

// load takes the stream for a pending start, as a player does well before
// its first frame.
func (s *screen) load() {
	s.fixture.t.Helper()
	f := s.fixture
	s.report(0)
	cmd := s.snap.Commands[0]
	start := playback.StartRequestV3{PlaybackAttemptID: cmd.PlaybackAttemptID, AllowAlternateVersions: new(false), StartPosition: new(cmd.Position)}
	session, err := f.api.sessions.StartSessionWithFilesContext(WithAttempt(f.t.Context(), start, s.LoginID), f.user, s.ProfileID, f.files[0], f.files[0], playback.PlayDirect, false)
	if err != nil {
		f.t.Fatal(err)
	}
	s.session = session.ID
	if err := f.plans.SaveAttempt(f.t.Context(), playback.AttemptRecordV3{PlaybackAttemptID: cmd.PlaybackAttemptID, SessionID: s.session, UserID: s.UserID, ProfileID: s.ProfileID,
		LoginSessionID: s.LoginID, RequestedMediaFileID: f.files[0], EffectiveMediaFileID: f.files[0], CurrentPlanID: "loading", ExpiresAt: time.Now().Add(time.Hour)}); err != nil {
		f.t.Fatal(err)
	}
}

func (s *screen) ask(action string, targets ...*screen) {
	s.fixture.t.Helper()
	req := OperationRequest{ID: uuid.NewString(), Action: action, SourceID: s.snap.SelfID, SessionID: s.session}
	for _, target := range targets {
		target.report(0)
		req.TargetIDs = append(req.TargetIDs, target.snap.SelfID)
	}
	s.keep(s.fixture.api.Operate(s.fixture.t.Context(), s.Actor, req))
}

func TestScreenRemovedWhileLoadingStopsDB(t *testing.T) {
	for _, name := range []string{"removed", "stop everywhere", "player never opened"} {
		t.Run(name, func(t *testing.T) {
			f := newSeriesFixture(t, 1)
			phone, tv := f.screen("Phone"), f.screen("Bedroom")
			phone.play(0, uuid.NewString(), 100)
			phone.ask(actionAdd, tv)
			tv.obey(commandOffer)
			tv.load()
			if name == "removed" {
				phone.ask(actionRemove, tv)
			} else {
				phone.ask(actionStopAll)
			}
			if op := phone.snap.Operations[1].Status; op != statusPending {
				t.Errorf("reported %s while the screen still plays", op)
			}
			if name == "player never opened" {
				tv.report(0)
				tv.keep(f.api.Respond(t.Context(), tv.Actor, response(tv.snap.Commands[0], statusFailed)))
			}
			// The phone finishes the viewing. The TV never showed a frame.
			watched := phone.session
			phone.stop()
			if policy, err := f.plans.RemoteHistory(t.Context(), f.user, phone.ProfileID, watched); err != nil || !policy.Writer || policy.Checkpoint {
				t.Errorf("no history entry: %+v, %v", policy, err)
			}
			if name == "player never opened" {
				return
			}
			if stop := tv.obey(commandStop); stop.SessionID == "" || tv.self().SessionID != "" {
				t.Fatalf("still playing after %+v", stop)
			}
		})
	}
}

// The stop names a player the screen has replaced since.
func TestStopEverywhereReachesARestartedPlayerDB(t *testing.T) {
	_, lead, bed := groupOfTwo(t)
	lead.ask(actionRemove, bed)
	bed.stop()
	bed.play(0, uuid.NewString(), 100)
	restarted := bed.session
	lead.ask(actionStopAll)
	if stop := bed.obey(commandStop); stop.SessionID != restarted {
		t.Fatalf("plays on after %+v", stop)
	}
}

func TestSourceChangesVersionBeforeATVAnswersDB(t *testing.T) {
	f := newSeriesFixture(t, 1)
	phone, tv := f.screen("Phone"), f.screen("Bedroom")
	phone.play(0, uuid.NewString(), 100)
	phone.ask(actionAdd, tv)
	other := f.version(0)
	if _, err := f.pool.Exec(t.Context(), `UPDATE playback_v3_attempts SET effective_media_file_id=$2 WHERE session_id=$1`, phone.session, other); err != nil {
		t.Fatal(err)
	}
	phone.report(101)
	tv.obey(commandOffer)
	if len(tv.snap.Commands) != 1 || tv.snap.Commands[0].FileID != strconv.Itoa(other) {
		t.Fatalf("the TV was turned away: %+v", tv.snap.Commands)
	}
}

// The leader's line must not move with the network.
func TestPositionHoldsWhenItWasReadDB(t *testing.T) {
	f := newSeriesFixture(t, 1)
	tv := f.screen("Office")
	tv.play(0, uuid.NewString(), 100)
	for _, tc := range []struct {
		name     string
		at       int64
		min, max float64
	}{
		{"no time", 0, 0, 0},
		{"read a second ago", tv.snap.ServerMS - 1000, 1, 2},
		{"clock far behind", 1, 5, 5},
		{"clock far ahead", tv.snap.ServerMS + 60_000, 0, 0},
	} {
		tv.keep(f.api.Sync(t.Context(), tv.Actor, SyncRequest{Name: tv.name, Platform: platformTVOS, SessionID: tv.session, ContentID: f.episodes[0], Position: 200, SampledAtMS: tc.at}))
		if ahead := tv.self().Position - 200; ahead < tc.min || ahead > tc.max {
			t.Errorf("%s: %v seconds on", tc.name, ahead)
		}
	}
}

// A leader that still loads reports the same position again and again. Each
// report is only a little off, but the others have to hear about it.
func TestStallingLeaderWakesTheOthersDB(t *testing.T) {
	f, lead, _ := groupOfTwo(t)
	base := lead.snap.ServerMS - 4000
	report := func(position float64, after int64) int64 {
		t.Helper()
		before := lead.snap.Revision
		lead.keep(f.api.Sync(t.Context(), lead.Actor, SyncRequest{Name: lead.name, Platform: platformTVOS, SessionID: lead.session, ContentID: f.episodes[0], Position: position, SampledAtMS: base + after}))
		return lead.snap.Revision - before
	}
	report(200, 0)
	for i := range int64(4) {
		if report(200+0.4*float64(i), 400*i) != 0 {
			t.Fatal("a leader that plays on woke the others")
		}
	}
	var woken int64
	for i := range int64(4) {
		woken += report(201.2, 1600+400*i)
	}
	if woken != 2 {
		t.Fatalf("the others heard %d times of a leader that stood still for 1.6 seconds", woken)
	}
}

// A player pauses on its way out. That is not the viewer pausing the group.
func TestLeavingScreenDoesNotPauseTheOthersDB(t *testing.T) {
	f, lead, bed := groupOfTwo(t)
	bed.ask(actionRemove, lead)
	if !lead.self().Leader {
		t.Fatal("the screen that leaves has to lead")
	}
	lead.keep(f.api.Sync(t.Context(), lead.Actor, SyncRequest{Name: lead.name, Platform: platformTVOS, SessionID: lead.session, ContentID: f.episodes[0], Position: 101, Paused: true}))
	if self := lead.self(); self.Paused {
		t.Fatalf("followers would pause: %+v", self)
	}
	lead.obey(commandStop)
	bed.report(101)
	if bed.self().Paused {
		t.Fatal("the remaining screen is paused")
	}
}
