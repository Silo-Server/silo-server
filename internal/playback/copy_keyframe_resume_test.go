package playback

import (
	"errors"
	"math"
	"os"
	"path/filepath"
	"testing"

	"github.com/Silo-Server/silo-server/internal/playback/keyframes"
)

// A resume starts at the keyframe its copy seek anchor resolved to. Its plan
// starts there too, so the player gets the complete playlist from that point
// on instead of FFmpeg's growing one (#1466).
func TestPlanCopySegmentsForAResume(t *testing.T) {
	stubKeyframeIndex(t, keyframes.Index{Keyframes: []float64{0, 2, 4, 6, 8}, VideoEnd: 10}, nil)
	opts := plannedOpts()
	opts.SeekSeconds, opts.StartSegmentNumber = 4.5, 2
	opts.StreamOriginSeconds, opts.CopySeekAnchorResolved = 4, true
	plan := planOrNil(t, opts)
	if plan == nil {
		t.Fatal("no plan for a resume at a resolved keyframe")
	}
	if want := []float64{2, 2, 2}; !sameSegmentDurations(plan.durations, want) {
		t.Fatalf("durations = %v, want %v", plan.durations, want)
	}
	// The first run seeks to the keyframe before the resume keyframe, as a
	// restart for segment 0 does.
	if got := plan.restartSeekSeconds(0); got != 2 {
		t.Fatalf("restartSeekSeconds(0) = %v, want 2", got)
	}

	t.Run("anchor between keyframes", func(t *testing.T) {
		opts := opts
		opts.StreamOriginSeconds = 5
		if plan := planOrNil(t, opts); plan != nil {
			t.Fatalf("plan = %v, want none for an origin no keyframe is at", plan.durations)
		}
	})
	t.Run("anchor not resolved", func(t *testing.T) {
		opts := opts
		opts.CopySeekAnchorResolved = false
		if plan := planOrNil(t, opts); plan != nil {
			t.Fatalf("plan = %v, want none", plan.durations)
		}
	})
}

// A session moved to another node plans on the timeline its first node's runs
// used, rather than whatever the new node's first run measures. One that isn't
// a number is ignored.
func TestResolveCopyPlanKeepsAMovedSessionsTimeline(t *testing.T) {
	stubKeyframeIndex(t, keyframes.Index{Keyframes: []float64{0, 2, 4, 6, 8}, VideoEnd: 10}, nil)
	for name, tc := range map[string]struct {
		timeline float64
		want     bool
	}{
		"B-frame delay": {timeline: 0.083, want: true},
		"not a number":  {timeline: math.NaN()},
	} {
		t.Run(name, func(t *testing.T) {
			opts := plannedOpts()
			opts.OutputDir = t.TempDir()
			opts.KeyframePlanTimeline = &tc.timeline
			plan := mustResolveCopyPlan(t, t.Context(), opts)
			if plan == nil {
				t.Fatal("no plan")
			}
			if got := plan.timeline != nil; got != tc.want || got && *plan.timeline != tc.timeline {
				t.Fatalf("plan timeline = %v, want %v set %v", plan.timeline, tc.timeline, tc.want)
			}
			a := newCopyGroupAssembler(opts.OutputDir, plan)
			if _, ok := a.timelineOffset(); ok != tc.want {
				t.Fatalf("assembler has a timeline %v, want %v", ok, tc.want)
			}
		})
	}
}

// A session moved back to a node that still has its directory plans on the
// timeline it carries, whatever the directory's record says, and keeps it
// there.
func TestResolveCopyPlanPutsARecordOnTheCarriedTimeline(t *testing.T) {
	stubKeyframeIndex(t, keyframes.Index{Keyframes: []float64{0, 2, 4, 6, 8}, VideoEnd: 10}, nil)
	opts := plannedOpts()
	opts.OutputDir = t.TempDir()
	recorded := 0.04
	opts.KeyframePlanTimeline = &recorded
	mustResolveCopyPlan(t, t.Context(), opts)
	carried := 0.083
	opts.KeyframePlanTimeline = &carried
	if plan := mustResolveCopyPlan(t, t.Context(), opts); plan == nil || plan.timeline == nil || *plan.timeline != carried {
		t.Fatalf("plan = %+v, want the carried timeline %v", plan, carried)
	}
	opts.KeyframePlanTimeline = nil
	if plan := mustResolveCopyPlan(t, t.Context(), opts); plan == nil || plan.timeline == nil || *plan.timeline != carried {
		t.Fatalf("the record didn't keep the carried timeline: %+v", plan)
	}
}

// A record from before plans kept their keyframe groups holds only the
// segment durations. A session moved back to such a directory still plans on
// the timeline it carries.
func TestResolveCopyPlanPutsAMigratedRecordOnTheCarriedTimeline(t *testing.T) {
	stubKeyframeIndex(t, keyframes.Index{Keyframes: []float64{0, 2, 4, 6, 8}, VideoEnd: 10}, nil)
	opts := plannedOpts()
	opts.OutputDir = t.TempDir()
	record := `{"planned":true,"durations":[2,2,2,2,2]}`
	if err := os.WriteFile(filepath.Join(opts.OutputDir, copyPlanRecordFile), []byte(record), 0o600); err != nil {
		t.Fatal(err)
	}
	carried := 0.083
	opts.KeyframePlanTimeline = &carried
	if plan := mustResolveCopyPlan(t, t.Context(), opts); plan == nil || plan.timeline == nil || *plan.timeline != carried {
		t.Fatalf("plan = %+v, want the carried timeline %v", plan, carried)
	}
}

// A planned session's recipe carries the timeline its runs are on, so a
// rebuild without this directory's plan record, such as one on another API
// server, lines its segments up with the ones the player has.
func TestRecipeOptsCarriesThePlanTimeline(t *testing.T) {
	timeline := 0.083
	plan := &copySegmentPlan{durations: []float64{2, 2}, keyframes: []float64{0, 2}, firstKey: []int{0, 1}, timeline: &timeline}
	s := &TranscodeSession{opts: plannedOpts(), copyPlan: plan, copyGroups: newCopyGroupAssembler(t.TempDir(), plan)}
	if got := s.RecipeOpts().KeyframePlanTimeline; got == nil || *got != timeline {
		t.Fatalf("recipe timeline = %v, want %v", got, timeline)
	}
}

// A rebuild of a session whose recipe says it served a keyframe plan, which
// its player holds, fails rather than serve FFmpeg's playlist when the plan
// can't be made again.
func TestResolveCopyPlanFailsAPlannedRebuildThatCannotPlan(t *testing.T) {
	stubKeyframeIndex(t, keyframes.Index{}, keyframes.ErrNoIndex)
	opts := plannedOpts()
	opts.OutputDir = t.TempDir()
	opts.Reconstructed, opts.KeyframePlanned = true, true
	if plan, err := resolveCopyPlan(t.Context(), opts); !errors.Is(err, ErrKeyframePlanChanged) {
		t.Fatalf("rebuild = %v, %v; want ErrKeyframePlanChanged", plan, err)
	}
	// Nor does a record it can't read, or one that says otherwise, let it
	// serve FFmpeg's playlist.
	for _, record := range []string{`{"planned":tr`, `{"planned":false}`} {
		if err := os.WriteFile(filepath.Join(opts.OutputDir, copyPlanRecordFile), []byte(record), 0o600); err != nil {
			t.Fatal(err)
		}
		if plan, err := resolveCopyPlan(t.Context(), opts); !errors.Is(err, ErrKeyframePlanChanged) {
			t.Fatalf("rebuild with record %s = %v, %v; want ErrKeyframePlanChanged", record, plan, err)
		}
	}
}

// The origin trails its keyframe by up to a B-frame delay and never leads it,
// so a later keyframe nearer the origin isn't the one the stream starts at.
func TestPlanCopySegmentsForAResumeTakesTheKeyframeBefore(t *testing.T) {
	stubKeyframeIndex(t, keyframes.Index{Keyframes: []float64{0, 2, 4, 4.05, 6, 8}, VideoEnd: 10}, nil)
	opts := plannedOpts()
	opts.SeekSeconds, opts.StartSegmentNumber = 4.5, 2
	opts.StreamOriginSeconds, opts.CopySeekAnchorResolved = 4.04, true
	plan := planOrNil(t, opts)
	if plan == nil || plan.firstKey[0] != 2 {
		t.Fatalf("plan = %+v, want one starting at the keyframe at 4s", plan)
	}
}

func resumeOpts(t *testing.T) TranscodeOpts {
	t.Helper()
	stubKeyframeIndex(t, keyframes.Index{Keyframes: []float64{0, 2, 4, 6, 8}, VideoEnd: 10}, nil)
	opts := plannedOpts()
	opts.SeekSeconds, opts.StartSegmentNumber = 4.5, 2
	opts.StreamOriginSeconds, opts.CopySeekAnchorResolved = 4, true
	opts.OutputDir = t.TempDir()
	return opts
}

// A clean shutdown removes a planned resume's record with its output
// directory. Its recipe still says it planned, so the rebuild plans again and
// gets the playlist its player has.
func TestResolveCopyPlanReplansARebuiltResumeWithoutARecord(t *testing.T) {
	opts := resumeOpts(t)
	first, err := resolveCopyPlan(t.Context(), opts)
	if err != nil || first == nil {
		t.Fatalf("first start plan = %v, err = %v; want a plan", first != nil, err)
	}
	if err := os.Remove(filepath.Join(opts.OutputDir, copyPlanRecordFile)); err != nil {
		t.Fatal(err)
	}
	opts.Reconstructed, opts.KeyframePlanResume = true, true
	rebuilt, err := resolveCopyPlan(t.Context(), opts)
	if err != nil || rebuilt == nil || !rebuilt.resumes() || !sameSegmentDurations(rebuilt.durations, first.durations) {
		t.Fatalf("rebuilt plan = %+v, err = %v; want the first start's %v", rebuilt, err, first.durations)
	}
}

// A resume whose recipe says it planned, rebuilt or moved to another node
// after its file's index was rejected or lost, can't serve its playlist
// again, and FFmpeg's can't stand in for it. The start fails.
func TestResolveCopyPlanFailsAResumeThatMustPlanAndCannot(t *testing.T) {
	for name, tc := range map[string]struct {
		rebuilt, resume, planned bool
	}{
		"rebuilt":                         {rebuilt: true, resume: true},
		"moved to another node":           {resume: true},
		"rebuilt with only the plan flag": {rebuilt: true, planned: true},
	} {
		t.Run(name, func(t *testing.T) {
			opts := resumeOpts(t)
			stubKeyframeIndex(t, keyframes.Index{}, keyframes.ErrNoIndex)
			opts.Reconstructed, opts.KeyframePlanResume, opts.KeyframePlanned = tc.rebuilt, tc.resume, tc.planned
			if plan, err := resolveCopyPlan(t.Context(), opts); plan != nil || !errors.Is(err, ErrKeyframePlanChanged) {
				t.Fatalf("plan = %v, err = %v; want ErrKeyframePlanChanged", plan != nil, err)
			}
		})
	}
}

// A failed index read must not end a copy that never served a plan. A
// recorded plan, by contrast, must survive the outage without falling back.
func TestCopyRebuildDuringIndexOutage(t *testing.T) {
	stubKeyframeIndex(t, keyframes.Index{}, os.ErrPermission)
	opts := plannedOpts()
	opts.OutputDir = t.TempDir()
	opts.Reconstructed = true
	if plan, err := resolveCopyPlan(t.Context(), opts); plan != nil || err != nil {
		t.Fatalf("unplanned rebuild: got %v, %v, want FFmpeg's playlist", plan, err)
	}
	opts.KeyframePlanned = true
	if _, err := resolveCopyPlan(t.Context(), opts); !errors.Is(err, ErrKeyframePlanUnavailable) {
		t.Fatalf("planned rebuild: got %v, want a retryable index failure", err)
	}
}
