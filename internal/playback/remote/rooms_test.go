package remote

import (
	"errors"
	"slices"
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
	var got []string
	for id, d := range r.Devices {
		if d.GroupID != "" {
			got = append(got, id)
		}
	}
	slices.Sort(got)
	if !slices.Equal(got, want) {
		r.Fatalf("playing together: %v, want %v", got, want)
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
