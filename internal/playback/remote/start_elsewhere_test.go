package remote

import (
	"errors"
	"slices"
	"strconv"
	"testing"

	"github.com/google/uuid"
)

func launchOn(target string) OperationRequest {
	return OperationRequest{ID: uuid.NewString(), Action: actionLaunch, TargetIDs: []string{target}, ContentID: "film", FileID: "7", Position: new(12.0), AudioTrackID: "a", SubtitlesOff: true}
}

func again(req OperationRequest) OperationRequest {
	req.ID = uuid.NewString()
	return req
}

func TestLaunchPlaysOnAScreenThatOnlyHasTheAppOpen(t *testing.T) {
	r := newRooms(t)
	r.Devices["tablet"] = &device{RemoteDevice: RemoteDevice{ID: "tablet", Name: "Tablet", Platform: "android"}, Until: 1 << 40}
	r.must(r.operate("phone", launchOn("tablet"), r.now))
	offer := r.snapshot("tablet", r.now).Commands[0]
	if offer.RequestedBy != signInID(r.Devices["phone"].Login) || offer.RequestedByName != "phone" || offer.SourceName != "phone" || offer.ExpiresAtMS != r.now+consentMS {
		t.Fatalf("the tablet cannot tell who asks: %+v", offer)
	}
	asker := r.Devices["phone"]
	delete(r.Devices, "phone") // The app was closed right after.
	r.answer("tablet", commandOffer, resultReady)
	start := r.snapshot("tablet", r.now).Commands[0]
	if start.RequestedBy != offer.RequestedBy || start.RequestedByName != "phone" {
		t.Fatalf("nobody seems to have asked: %+v", start)
	}
	r.Devices["phone"] = asker
	want := RemotePlayback{ContentID: "film", FileID: "7", Position: 12, AudioTrackID: "a", SubtitlesOff: true}
	if start.Action != commandStart || start.RemotePlayback != want || start.PlaybackAttemptID == "" {
		t.Fatalf("it is told to play %+v", start)
	}
	r.answer("tablet", commandStart, resultStarted)
	if op := r.snapshot("phone", r.now).Operations[0]; op.Status != statusCompleted {
		t.Fatalf("launch: %+v", op)
	}
	if d := r.Devices["tablet"]; d.SessionID != "tablet" || d.GroupID != "" || r.Devices["phone"].SessionID != "phone" {
		t.Fatalf("the phone's own film must play on by itself: %+v", d)
	}
}

func TestLaunchSaysWhoDidNotStart(t *testing.T) {
	for _, test := range []struct {
		name, want string
		happens    func(*rooms)
	}{
		{"declined", resultDeclined, func(r *rooms) { r.answer("phone", commandOffer, resultDeclined) }},
		{"no answer", reasonTimeout, func(r *rooms) { r.expire(r.now + consentMS) }},
		{"fails to start", statusFailed, func(r *rooms) {
			r.answer("phone", commandOffer, resultReady)
			r.answer("phone", commandStart, statusFailed)
		}},
		{"goes away", reasonTimeout, func(r *rooms) {
			r.answer("phone", commandOffer, resultReady)
			r.Devices["phone"].Until = r.now + 1000
			r.expire(r.now + 1000)
		}},
		{"never starts", reasonTimeout, func(r *rooms) {
			r.answer("phone", commandOffer, resultReady)
			r.expire(r.now + startupMS)
		}},
	} {
		r := newRooms(t)
		r.Devices["phone"].RemotePlayback = RemotePlayback{}
		r.must(r.operate("bed", launchOn("phone"), r.now))
		test.happens(r)
		if op := r.snapshot("bed", r.now).Operations[0]; op.Status != statusFailed || op.Reason != test.want || !slices.Equal(op.Skipped, []string{"phone"}) {
			t.Errorf("%s: %+v, want %s", test.name, op, test.want)
		}
	}
}

func TestLaunchRefusesWhatItCannotDo(t *testing.T) {
	r := newRooms(t)
	for name, test := range map[string]struct {
		change func(*OperationRequest)
		want   error
	}{
		"to itself":             {func(q *OperationRequest) { q.TargetIDs = []string{"bed"} }, ErrInvalid},
		"two screens":           {func(q *OperationRequest) { q.TargetIDs = []string{"den", "attic"} }, ErrInvalid},
		"no file":               {func(q *OperationRequest) { q.FileID = "" }, ErrInvalid},
		"no title":              {func(q *OperationRequest) { q.ContentID = " " }, ErrInvalid},
		"a source":              {func(q *OperationRequest) { q.SourceID = "phone" }, ErrInvalid},
		"a screen that is gone": {func(q *OperationRequest) { q.TargetIDs = []string{"gone"} }, ErrNotFound},
		"a screen that plays":   {func(q *OperationRequest) { q.TargetIDs = []string{"phone"} }, ErrConflict},
	} {
		req := launchOn("den")
		test.change(&req)
		if err := r.operate("bed", req, r.now); !errors.Is(err, test.want) {
			t.Errorf("%s: %v, want %v", name, err, test.want)
		}
	}
	if len(r.Operations) != 0 {
		t.Errorf("left behind: %+v", r.Operations)
	}
	add := OperationRequest{ID: uuid.NewString(), Action: actionAdd, SourceID: "phone", SessionID: "phone", TargetIDs: []string{"bed"}, ContentID: "film"}
	if err := r.operate("den", add, r.now); !errors.Is(err, ErrInvalid) {
		t.Errorf("an add must play what its source plays: %v", err)
	}
}

func TestANewerLaunchReplacesAnUnansweredOne(t *testing.T) {
	r := newRooms(t)
	first, second := launchOn("den"), launchOn("den")
	second.ContentID = "other"
	r.must(r.operate("bed", first, r.now))
	if err := r.operate("attic", launchOn("den"), r.now); !errors.Is(err, ErrConflict) {
		t.Fatalf("someone else took over the question: %v", err)
	}
	r.must(r.operate("bed", second, r.now))
	if cmds := r.snapshot("den", r.now).Commands; len(cmds) != 1 || cmds[0].ContentID != "other" {
		t.Fatalf("the screen is asked %+v", cmds)
	}
	r.must(r.operate("bed", launchOn("attic"), r.now))
	if cmds := r.snapshot("den", r.now).Commands; len(cmds) != 0 {
		t.Fatalf("a late yes would start a second film: %+v", cmds)
	}
	r.must(r.operate("bed", again(second), r.now))
	r.answer("den", commandOffer, resultReady)
	if err := r.operate("bed", launchOn("den"), r.now); !errors.Is(err, ErrConflict) {
		t.Fatalf("a player that is opening was replaced: %v", err)
	}
}

func TestLaunchedTitlePlaysLikeAnyOtherDB(t *testing.T) {
	f := newSeriesFixture(t, 1)
	phone, tablet := f.screen("Phone"), f.screen("Tablet")
	phone.report(0)
	tablet.report(0)
	req := launchOn(tablet.snap.SelfID)
	req.ContentID, req.FileID, req.AudioTrackID = f.episodes[0], strconv.Itoa(f.files[0]), ""
	other := again(req)
	other.ContentID = "another title"
	if _, err := f.api.Operate(t.Context(), phone.Actor, other); !errors.Is(err, ErrConflict) {
		t.Fatalf("asked for a file of another title: %v", err)
	}
	phone.keep(f.api.Operate(t.Context(), phone.Actor, req))
	tablet.obey(commandOffer)
	tablet.obey(commandStart)
	tablet.report(13)
	phone.report(0)
	op := phone.snap.Operations[len(phone.snap.Operations)-1]
	if op.Status != statusCompleted || tablet.self().SessionID == "" || tablet.self().ContentID != req.ContentID {
		t.Fatalf("launch %+v, tablet %+v", op, tablet.self())
	}
	var shared bool
	if err := f.pool.QueryRow(t.Context(), `SELECT EXISTS(SELECT FROM playback_remote_history WHERE user_id=$1)`, f.user).Scan(&shared); err != nil {
		t.Fatal(err)
	}
	if shared {
		t.Fatal("a title that plays alone shares its history with another screen")
	}
}
