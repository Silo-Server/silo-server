package remote

import (
	"testing"

	"github.com/google/uuid"

	"github.com/Silo-Server/silo-server/internal/playback"
)

// refuse answers a start the way a screen does whose plan was refused.
func (s *screen) refuse(reason string) {
	s.fixture.t.Helper()
	s.report(0)
	if len(s.snap.Commands) != 1 || s.snap.Commands[0].Action != commandStart {
		s.fixture.t.Fatalf("%s expected a start, got %+v", s.name, s.snap.Commands)
	}
	cmd, f := s.snap.Commands[0], s.fixture
	if err := f.plans.SaveAttempt(f.t.Context(), playback.AttemptRecordV3{PlaybackAttemptID: cmd.PlaybackAttemptID, UserID: s.UserID, ProfileID: s.ProfileID,
		LoginSessionID: s.LoginID, RequestedMediaFileID: f.files[0], EffectiveMediaFileID: f.files[0],
		StartResponse: playback.NewTerminalResponseV3(reason, "refused", false)}); err != nil {
		f.t.Fatal(err)
	}
	s.keep(f.api.Respond(f.t.Context(), s.Actor, response(cmd, statusFailed)))
}

func TestScreenThatCannotPlayTheVersionSaysSoDB(t *testing.T) {
	for _, test := range []struct{ name, action, refusal, want string }{
		{"add", actionAdd, playback.TerminalNoAlternateVersionV3, reasonUnsupported},
		{"add, other failure", actionAdd, "transcode_start_failed", statusFailed},
		{"move", actionMove, playback.TerminalNoAlternateVersionV3, reasonUnsupported},
	} {
		t.Run(test.name, func(t *testing.T) {
			f := newSeriesFixture(t, 1)
			tv, old := f.screen("TV"), f.screen("Old TV")
			old.report(0)
			tv.play(0, uuid.NewString(), 20)
			req := OperationRequest{ID: uuid.NewString(), Action: test.action, SourceID: tv.snap.SelfID, SessionID: tv.session, TargetIDs: []string{old.snap.SelfID}}
			tv.keep(f.api.Operate(t.Context(), tv.Actor, req))
			old.obey(commandOffer)
			if test.action == actionMove {
				tv.obey(commandYield)
			}
			old.refuse(test.refusal)
			if test.action == actionMove {
				tv.obey(commandRestore)
			}
			tv.report(21)
			op := tv.snap.Operations[len(tv.snap.Operations)-1]
			if op.Status != statusFailed || op.Reason != test.want || len(op.Skipped) != 1 || op.Skipped[0] != "Old TV" {
				t.Fatalf("the viewer is told %+v, want %q", op, test.want)
			}
		})
	}
}

// Home on a TV's remote stops its player, but the app cannot say so anymore.
func TestLeaderSentToTheBackgroundLeavesItsGroupDB(t *testing.T) {
	f := newSeriesFixture(t, 1)
	bedroom, office, phone := f.screen("Bedroom"), f.screen("Office"), f.screen("Phone")
	phone.platform = "ios"
	office.report(0)
	bedroom.play(0, uuid.NewString(), 20)
	add := OperationRequest{ID: uuid.NewString(), Action: actionAdd, SourceID: bedroom.snap.SelfID, SessionID: bedroom.session, TargetIDs: []string{office.snap.SelfID}}
	bedroom.keep(f.api.Operate(t.Context(), bedroom.Actor, add))
	office.obey(commandOffer)
	office.obey(commandStart)
	office.report(21)
	phone.report(0)

	bedroom.stop()
	pause := func(source *screen, session string) error {
		_, err := f.api.Operate(t.Context(), phone.Actor, OperationRequest{ID: uuid.NewString(), Action: actionPause, SourceID: source.snap.SelfID, SessionID: session})
		return err
	}
	if _, err := f.pool.Exec(t.Context(), `UPDATE playback_v3_attempts SET stopped_at=stopped_at-interval '3 seconds' WHERE user_id=$1 AND stopped_at IS NOT NULL`, f.user); err != nil {
		t.Fatal(err)
	}
	phone.report(0)
	for _, d := range phone.snap.Devices {
		if d.ID == bedroom.snap.SelfID && (d.SessionID != "" || d.GroupID != "") {
			t.Fatalf("the phone still sees the stopped TV playing: %+v", d)
		}
	}
	if err := pause(office, office.session); err != nil {
		t.Fatalf("the TV still playing cannot be controlled: %v", err)
	}
	// It is free to be added again.
	add = OperationRequest{ID: uuid.NewString(), Action: actionAdd, SourceID: office.snap.SelfID, SessionID: office.session, TargetIDs: []string{bedroom.snap.SelfID}}
	if _, err := f.api.Operate(t.Context(), phone.Actor, add); err != nil {
		t.Fatalf("the TV cannot come back: %v", err)
	}
}
