package remote

import (
	"errors"
	"math"
	"slices"
	"strconv"
	"testing"

	"github.com/google/uuid"
)

type rooms struct {
	*testing.T
	*room
	now int64
}

// A phone plays and three TVs are ready.
func newRooms(t *testing.T) *rooms {
	r := &rooms{T: t, room: &room{Devices: map[string]*device{}}, now: 1000}
	for id, platform := range map[string]string{"phone": "ios", "bed": platformTVOS, "den": platformAndroidTV, "attic": platformRoku} {
		r.Devices[id] = &device{RemoteDevice: RemoteDevice{ID: id, Name: id, Platform: platform}, Login: id, Until: 1 << 40, Direct: platform != "ios"}
	}
	r.Devices["phone"].RemotePlayback = RemotePlayback{SessionID: "phone", FileID: "1", ContentID: "film", Position: 60}
	r.Devices["phone"].SampleMS = r.now
	return r
}

func (r *rooms) ask(action, source string, targets ...string) error {
	r.now += 100
	return r.operate("phone", OperationRequest{ID: uuid.NewString(), Action: action, SourceID: source, SessionID: r.Devices[source].SessionID, TargetIDs: targets}, r.now)
}

func (r *rooms) must(err error) {
	r.Helper()
	if err != nil {
		r.Fatal(err)
	}
}

func (r *rooms) answer(id, want, result string) {
	r.Helper()
	r.now += 100
	cmds := r.snapshot(id, r.now).Commands
	if len(cmds) != 1 || cmds[0].Action != want {
		r.Fatalf("%s expected %s, got %+v", id, want, cmds)
	}
	session := ""
	if want == commandStart {
		session = id
	}
	r.must(r.respond(id, response(cmds[0], result), session, r.now))
}

func (r *rooms) group(want ...string) {
	r.Helper()
	got := r.groupMembers(r.Devices[want[0]])
	if !slices.Equal(got, want) {
		r.Fatalf("playing together: %v, want %v", got, want)
	}
}

func (r *rooms) seek(source string, position float64) {
	r.Helper()
	r.now += 100
	r.must(r.operate("phone", OperationRequest{ID: uuid.NewString(), Action: actionSeek, SourceID: source, SessionID: r.Devices[source].SessionID, Position: &position}, r.now))
}

func (r *rooms) leads(want string) {
	r.Helper()
	for id, d := range r.Devices {
		if d.Leader != (id == want) {
			r.Fatalf("%s leads: %v, want %s", id, d.Leader, want)
		}
	}
}

func TestSeveralRoomsChangeAtOnce(t *testing.T) {
	r := newRooms(t)
	for _, tv := range []string{"bed", "den", "attic"} {
		r.must(r.ask(actionAdd, "phone", tv))
	}
	if err := r.ask(actionAdd, "phone", "den"); !errors.Is(err, ErrConflict) {
		t.Fatalf("one screen joined twice: %v", err)
	}
	r.must(r.ask(actionPause, "phone"))
	r.answer("den", commandStart, resultStarted)
	// The viewer turns the attic off again before it starts.
	r.must(r.ask(actionRemove, "phone", "attic"))
	if cmds := r.snapshot("attic", r.now).Commands; len(cmds) != 0 {
		t.Fatalf("a removed screen would still start: %+v", cmds)
	}
	r.answer("phone", actionPause, resultApplied)
	r.answer("den", actionPause, resultApplied)
	// The phone leaves while the bedroom still loads. It joins the den.
	r.must(r.ask(actionRemove, "phone", "phone"))
	r.answer("phone", commandStop, resultEnded)
	r.answer("bed", commandStart, resultStarted)
	r.group("bed", "den")
	for _, op := range r.Operations {
		if op.State.Status == statusPending && op.Request.Action != actionPause && op.Request.Action != actionPlay {
			t.Errorf("unsettled %+v", op.State)
		}
	}
}

func TestLastPlayingScreenStaysUntilAnotherJoins(t *testing.T) {
	r := newRooms(t)
	r.must(r.ask(actionAdd, "phone", "bed"))
	if err := r.ask(actionRemove, "phone", "phone"); !errors.Is(err, ErrConflict) {
		t.Fatalf("nothing would be left to join: %v", err)
	}
	r.answer("bed", commandStart, resultStarted)
	r.must(r.ask(actionRemove, "phone", "phone"))
	r.answer("phone", commandStop, resultEnded)
	if r.Devices["bed"].SessionID == "" || r.Devices["phone"].SessionID != "" {
		t.Fatal("the wrong screen stopped")
	}
}

func TestPhoneFollowsTheTV(t *testing.T) {
	r := newRooms(t)
	r.must(r.ask(actionAdd, "phone", "bed", "den"))
	r.answer("bed", commandStart, resultStarted)
	r.answer("den", commandStart, resultStarted)
	if !r.Devices["bed"].Leader || r.Devices["phone"].Leader || r.Devices["den"].Leader {
		t.Fatal("a TV that cannot change speed has to follow the phone")
	}
	r.must(r.ask(actionRemove, "phone", "bed"))
	r.answer("bed", commandStop, resultEnded)
	if !r.Devices["den"].Leader {
		t.Fatal("the remaining TV does not lead")
	}
}

func TestTVCanRefuseADirectStart(t *testing.T) {
	r := newRooms(t)
	r.Devices["den"].Direct = false
	r.must(r.ask(actionAdd, "phone", "bed", "den"))
	r.answer("bed", commandStart, resultDeclined)
	r.answer("den", commandOffer, resultReady)
	r.answer("den", commandStart, resultStarted)
	state := r.Operations[0].State
	if state.Status != statusCompleted || !slices.Equal(state.Skipped, []string{"bed"}) {
		t.Fatalf("refusal lost: %+v", state)
	}
	r.group("den", "phone")
}

// Both adds pass the limit on their own.
func TestGroupLimitCountsScreensStillJoining(t *testing.T) {
	r := newRooms(t)
	for n := range maxScreens - 2 {
		id := "wall" + strconv.Itoa(n)
		r.Devices[id] = &device{RemoteDevice: RemoteDevice{ID: id, GroupID: "watching", RemotePlayback: RemotePlayback{SessionID: id, ContentID: "film"}}, Until: 1 << 40}
	}
	r.Devices["phone"].GroupID = "watching"
	r.must(r.ask(actionAdd, "phone", "bed"))
	if err := r.ask(actionAdd, "phone", "den"); !errors.Is(err, ErrInvalid) {
		t.Fatalf("group outgrew its limit: %v", err)
	}
}

func TestLateScreenDoesNotJoinAnotherEpisode(t *testing.T) {
	r := newRooms(t)
	r.must(r.ask(actionAdd, "phone", "bed"))
	r.answer("bed", commandStart, resultStarted)
	r.must(r.ask(actionAdd, "phone", "den"))
	bed := r.Devices["bed"]
	r.leave(bed, r.now)
	was := *bed.Was
	bed.RemotePlayback = RemotePlayback{SessionID: "bed-2", FileID: "2", ContentID: "sequel"}
	r.follow(bed, was, r.now)
	r.answer("phone", commandYield, resultEnded)
	r.answer("den", commandStart, resultStarted)
	if den := r.Devices["den"]; den.SessionID == "" || den.GroupID != "" {
		t.Fatalf("grouped with a screen playing something else: %+v", den.RemoteDevice)
	}
}

// A control that waits for a slow leader takes effect on the others first.
func TestWaitingControlKeepsUpWithTheGroup(t *testing.T) {
	r := newRooms(t)
	r.must(r.ask(actionAdd, "phone", "bed"))
	r.answer("bed", commandStart, resultStarted)
	r.must(r.ask(actionPlay, "bed"))
	r.now = 10_000
	r.must(r.operate("phone", OperationRequest{ID: uuid.NewString(), Action: actionSeek, SourceID: "bed", SessionID: "bed", Position: new(300.0)}, r.now))
	devices := r.snapshot("phone", 13_500).Devices
	if lead := devices[slices.IndexFunc(devices, func(d RemoteDevice) bool { return d.ID == "bed" })]; lead.Position != 303 {
		t.Errorf("followers are corrected back to %v", lead.Position)
	}
	r.now = 13_900
	r.answer("bed", actionPlay, resultApplied)
	if cmds := r.snapshot("bed", r.now).Commands; len(cmds) != 1 || cmds[0].Position != 304 {
		t.Errorf("the leader would seek behind the group: %+v", cmds)
	}
}

func TestShuffledEpisodeDropsTheOldControl(t *testing.T) {
	r := newRooms(t)
	r.must(r.ask(actionAdd, "phone", "bed", "den"))
	r.answer("bed", commandStart, resultStarted)
	r.answer("den", commandStart, resultStarted)
	r.must(r.ask(actionPause, "bed"))
	for _, id := range []string{"bed", "den"} {
		r.leave(r.Devices[id], r.now)
	}
	for n, id := range []string{"bed", "den"} {
		d := r.Devices[id]
		was := *d.Was
		d.Was = nil
		d.RemotePlayback = RemotePlayback{SessionID: id + "-2", ContentID: "episode " + strconv.Itoa(n)}
		r.follow(d, was, r.now)
	}
	if cmds := r.snapshot("den", r.now).Commands; len(cmds) != 1 || cmds[0].Action != commandYield {
		t.Fatalf("still owes a control for the last episode: %+v", cmds)
	}
}

func (r *rooms) join(ids ...string) {
	r.Helper()
	r.must(r.ask(actionAdd, "phone", ids...))
	for _, id := range ids {
		r.answer(id, commandStart, resultStarted)
	}
}

func TestStopEverywhereReachesScreensThatLostTheirSource(t *testing.T) {
	r := newRooms(t)
	r.must(r.ask(actionAdd, "phone", "bed"))
	r.must(r.ask(actionAdd, "phone", "den"))
	r.answer("bed", commandStart, resultStarted)
	r.must(r.ask(actionRemove, "phone", "phone"))
	r.answer("phone", commandStop, resultEnded)
	r.must(r.ask(actionStopAll, "bed"))
	if cmds := r.snapshot("den", r.now).Commands; len(cmds) != 0 {
		t.Fatalf("would play on alone: %+v", cmds)
	}
}

// A TV that ignores its stop, asleep or still loading, holds up nobody else.
func TestUnansweredStopDoesNotLockTheOthers(t *testing.T) {
	r := newRooms(t)
	r.join("den")
	r.must(r.ask(actionAdd, "phone", "bed"))
	r.admitted = map[string]string{"bed": "loading"}
	r.must(r.ask(actionRemove, "phone", "bed"))
	r.admitted = nil
	if stop := r.snapshot("bed", r.now).Commands; len(stop) != 1 || stop[0].SessionID != "loading" {
		t.Fatalf("bed plays on: %+v", stop)
	}
	r.now += leaseMS
	if r.Devices["bed"].Until < r.now {
		t.Error("the stop outlives the screen's place in the roster")
	}
	r.must(r.ask(actionPause, "phone"))
	for _, id := range []string{"den", "phone"} {
		r.answer(id, actionPause, resultApplied)
	}
	r.must(r.ask(actionRemove, "phone", "den"))
	r.must(r.ask(actionStopAll, "phone"))
	r.answer("phone", commandStop, resultEnded)
	r.answer("den", commandStop, resultEnded)
	r.Devices["phone"].RemotePlayback = RemotePlayback{SessionID: "phone-2", ContentID: "sequel"}
	r.must(r.ask(actionAdd, "phone", "den"))
	if err := r.ask(actionAdd, "phone", "bed"); !errors.Is(err, ErrConflict) {
		t.Errorf("a screen still stopping was asked to start: %v", err)
	}
}

// The last thing the viewer asked for wins on a slow screen too.
func TestSlowScreenEndsUpWithTheLatestControls(t *testing.T) {
	for name, steps := range map[string]func(*rooms){
		"pause after seek": func(r *rooms) {
			r.must(r.ask(actionPlay, "bed"))
			r.seek("bed", 300)
			r.must(r.ask(actionPause, "bed"))
		},
		"seek after pause": func(r *rooms) { r.seek("bed", 20); r.must(r.ask(actionPause, "bed")); r.seek("bed", 300) },
	} {
		t.Run(name, func(t *testing.T) {
			r := newRooms(t)
			r.T = t
			r.join("bed")
			steps(r)
			for range 3 {
				if cmds := r.snapshot("bed", r.now).Commands; len(cmds) > 0 {
					r.answer("bed", cmds[0].Action, resultApplied)
				}
			}
			if bed := r.Devices["bed"]; !bed.Paused || math.Abs(bed.Position-300) > 2 {
				t.Errorf("ended up at %v, paused %v", bed.Position, bed.Paused)
			}
		})
	}
}

func TestScreenAddedAgainOwesNothing(t *testing.T) {
	r := newRooms(t)
	r.join("bed", "den")
	r.must(r.ask(actionPause, "phone"))
	r.leave(r.Devices["bed"], r.now)
	r.must(r.ask(actionAdd, "phone", "bed"))
	r.answer("bed", commandStart, resultStarted)
}

func TestRemovedScreenDoesNotOpenTheNextEpisode(t *testing.T) {
	r := newRooms(t)
	r.join("bed", "den")
	r.must(r.ask(actionRemove, "phone", "bed"))
	phone := r.Devices["phone"]
	r.leave(phone, r.now)
	was := *phone.Was
	phone.RemotePlayback = RemotePlayback{SessionID: "phone-2", ContentID: "sequel"}
	r.follow(phone, was, r.now)
	r.answer("bed", commandStop, resultEnded)
	r.answer("den", commandYield, resultEnded)
}

// Everyone corrects to the leader, so it has to be where the group belongs.
func TestScreenThatMissesASeekDoesNotLead(t *testing.T) {
	t.Run("still catching up", func(t *testing.T) {
		r := newRooms(t)
		r.must(r.ask(actionAdd, "phone", "bed"))
		r.now += 10_000
		r.answer("bed", commandStart, resultStarted)
		r.seek("phone", 3000)
		r.answer("phone", actionSeek, resultApplied)
		r.preferTV(r.Devices["phone"].GroupID, r.now)
		r.answer("bed", actionSeek, statusFailed)
		r.leads("phone")
	})
	for _, lost := range []bool{false, true} {
		t.Run("already leading, reply lost "+strconv.FormatBool(lost), func(t *testing.T) {
			r := newRooms(t)
			r.join("bed", "den")
			r.leads("bed")
			r.seek("phone", 3000)
			r.answer("phone", actionSeek, resultApplied)
			r.answer("den", actionSeek, resultApplied)
			if lost {
				r.now += commandMS
				r.expire(r.now)
			} else {
				r.answer("bed", actionSeek, statusFailed)
			}
			r.leads("den")
		})
	}
}

func TestWaitingPauseOutlivesAnUnansweredSeek(t *testing.T) {
	r := newRooms(t)
	r.join("bed")
	r.must(r.ask(actionPlay, "bed"))
	r.seek("bed", 300)
	r.must(r.ask(actionPause, "bed"))
	r.now += commandMS + 1000
	r.expire(r.now)
	r.answer("bed", actionPause, resultApplied)
	if op := r.Operations[len(r.Operations)-1]; op.State.Status == statusPending && op.Request.Action == actionPause && len(op.Commands) == 0 {
		t.Errorf("never settles: %+v", op)
	}
}

func TestStopEverywhereLeavesOtherTitlesAlone(t *testing.T) {
	r := newRooms(t)
	r.join("bed")
	r.must(r.ask(actionAdd, "phone", "den"))
	r.must(r.ask(actionRemove, "phone", "phone"))
	r.answer("phone", commandStop, resultEnded)
	r.Devices["phone"].RemotePlayback = RemotePlayback{SessionID: "phone-2", ContentID: "sequel"}
	r.must(r.ask(actionStopAll, "phone"))
	r.answer("den", commandStart, resultStarted)
	r.group("bed", "den")
}

func TestReturningScreenDoesNotSplitTheGroup(t *testing.T) {
	r := newRooms(t)
	r.join("bed")
	bed := r.Devices["bed"]
	player := bed.RemotePlayback
	r.leave(bed, r.now)
	was := *bed.Was
	r.join("den")
	bed.RemotePlayback = player
	r.rejoin(bed, was, r.now)
	r.group("bed", "den", "phone")
}
