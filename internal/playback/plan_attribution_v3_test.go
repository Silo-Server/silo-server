package playback

import (
	"reflect"
	"testing"
	"time"
)

// attributionEntryV3 is a plan's entry for a transport and path generation.
func attributionEntryV3(planID, transport string, generation uint64) PlanAttributionEntryV3 {
	return PlanAttributionEntryV3{PlanID: planID, MediaTransport: transport, PathGeneration: generation}
}

// TestPlanAttributionAdvance covers the value an attempt stores: the pure
// function both stores call, then the memory store through a start, a replan
// and a writer that moves the revision without the column.
func TestPlanAttributionAdvance(t *testing.T) {
	p1Direct7 := attributionEntryV3("plan-1", MediaTransportDirectV3, 7)
	p1Regular := attributionEntryV3("plan-1", MediaTransportRegularV3, 0)
	p2Regular := attributionEntryV3("plan-2", MediaTransportRegularV3, 0)

	t.Run("pure function", func(t *testing.T) {
		for _, tc := range []struct {
			name string
			got  *PlanAttributionV3
			want *PlanAttributionV3
		}{
			{"a playable start gives one entry with rev empty",
				StartPlanAttribution(&p1Direct7),
				&PlanAttributionV3{Rev: "", Plans: []PlanAttributionEntryV3{p1Direct7}}},
			{"a terminal start gives none",
				StartPlanAttribution(nil), nil},
			{"a playable replan with the matching base appends and stamps",
				AdvancePlanAttribution(StartPlanAttribution(&p1Direct7), "", ReplanPlanAttribution("replan-1", &p2Regular)),
				&PlanAttributionV3{Rev: "replan-1", Plans: []PlanAttributionEntryV3{p1Direct7, p2Regular}}},
			{"a repeated triple is not added twice",
				AdvancePlanAttribution(
					&PlanAttributionV3{Rev: "replan-1", Plans: []PlanAttributionEntryV3{p1Direct7, p2Regular}},
					"replan-1", ReplanPlanAttribution("replan-2", &p2Regular)),
				&PlanAttributionV3{Rev: "replan-2", Plans: []PlanAttributionEntryV3{p1Direct7, p2Regular}}},
			{"the same plan on another transport is a second entry",
				AdvancePlanAttribution(StartPlanAttribution(&p1Direct7), "", ReplanPlanAttribution("replan-1", &p1Regular)),
				&PlanAttributionV3{Rev: "replan-1", Plans: []PlanAttributionEntryV3{p1Direct7, p1Regular}}},
			{"a terminal replan advances rev only",
				AdvancePlanAttribution(StartPlanAttribution(&p1Direct7), "", ReplanPlanAttribution("replan-1", nil)),
				&PlanAttributionV3{Rev: "replan-1", Plans: []PlanAttributionEntryV3{p1Direct7}}},
			{"a base mismatch gives NULL",
				AdvancePlanAttribution(StartPlanAttribution(&p1Direct7), "replan-0", ReplanPlanAttribution("replan-1", &p2Regular)),
				nil},
			{"NULL stays NULL",
				AdvancePlanAttribution(nil, "", ReplanPlanAttribution("replan-1", &p2Regular)),
				nil},
		} {
			if !reflect.DeepEqual(tc.got, tc.want) {
				t.Errorf("%s: attribution = %+v, want %+v", tc.name, tc.got, tc.want)
			}
		}
	})

	t.Run("memory store", func(t *testing.T) {
		ctx := t.Context()
		store := NewMemoryPlanStoreV3()
		record := AttemptRecordV3{
			PlaybackAttemptID: "attempt-0001", SessionID: "session-0001", UserID: 1, ProfileID: "profile-1",
			CurrentPlanID: "plan-1", ExpiresAt: time.Now().Add(time.Hour),
			PlanAttribution: StartPlanAttribution(&p1Direct7),
		}
		if err := store.SaveAttempt(ctx, record); err != nil {
			t.Fatalf("SaveAttempt: %v", err)
		}
		read := func(step string, planID string, wantEntries []PlanAttributionEntryV3, wantTrusted bool) {
			t.Helper()
			identity, err := store.GetAttemptPlanIdentity(ctx, "session-0001", planID)
			if err != nil {
				t.Fatalf("%s: GetAttemptPlanIdentity: %v", step, err)
			}
			if !reflect.DeepEqual(identity.Entries, wantEntries) || identity.Trusted != wantTrusted {
				t.Errorf("%s: plan %s read as entries %+v trusted %v, want entries %+v trusted %v", step, planID, identity.Entries, identity.Trusted, wantEntries, wantTrusted)
			}
			byAttempt, err := store.GetAttemptPlanIdentityByPlaybackAttemptID(ctx, "attempt-0001", planID)
			if err != nil || !reflect.DeepEqual(byAttempt.Entries, identity.Entries) || byAttempt.Trusted != identity.Trusted || byAttempt.SessionID != "session-0001" {
				t.Errorf("%s: read by attempt = %+v (%v), want the read by session %+v", step, byAttempt, err, identity)
			}
		}
		read("after the start", "plan-1", []PlanAttributionEntryV3{p1Direct7}, true)
		read("after the start", "plan-2", nil, true)

		replan := func(base, id string, entry *PlanAttributionEntryV3) {
			t.Helper()
			if _, err := store.BeginReplan(ctx, "session-0001", id, "digest-"+id, base, time.Now().Add(time.Minute)); err != nil {
				t.Fatalf("BeginReplan %s: %v", id, err)
			}
			lease := store.replans["session-0001:"+id]
			next := record
			next.CurrentReplanRequestID = id
			next.PlanAttribution = ReplanPlanAttribution(id, entry)
			if err := store.CompleteReplan(ctx, "session-0001", id, lease.leaseToken, base, nil, next); err != nil {
				t.Fatalf("CompleteReplan %s: %v", id, err)
			}
		}
		replan("", "replan-1", &p1Regular)
		read("after a replan that served plan-1 on the proxy", "plan-1", []PlanAttributionEntryV3{p1Direct7, p1Regular}, true)
		replan("replan-1", "replan-2", nil)
		read("after a terminal replan", "plan-1", []PlanAttributionEntryV3{p1Direct7, p1Regular}, true)

		// A writer that predates the column moves the revision and leaves the
		// column alone, as a plain UPDATE of current_replan_request_id does.
		stale, err := store.GetAttempt(ctx, "session-0001")
		if err != nil {
			t.Fatal(err)
		}
		stale.CurrentReplanRequestID = "replan-3"
		store.ReplaceAttempt(ctx, *stale)
		read("after an older writer's replan", "plan-1", nil, false)
	})
}
