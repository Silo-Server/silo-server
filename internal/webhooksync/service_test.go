package webhooksync

import (
	"context"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/Silo-Server/silo-server/internal/config"
	"github.com/Silo-Server/silo-server/internal/userstore"
)

func TestResolveWebhookProfileRequiresExplicitMapping(t *testing.T) {
	t.Parallel()

	linkedProfileID := "linked-profile"

	cases := []struct {
		name    string
		mapping *ProfileMapping
		want    string
		wantOK  bool
	}{
		{
			name:   "missing mapping is skipped",
			wantOK: false,
		},
		{
			name:    "unmapped external user is skipped",
			mapping: &ProfileMapping{},
			wantOK:  false,
		},
		{
			name:    "empty profile mapping is skipped",
			mapping: &ProfileMapping{SiloProfileID: ptrString("")},
			wantOK:  false,
		},
		{
			name:    "explicit profile mapping is used",
			mapping: &ProfileMapping{SiloProfileID: &linkedProfileID},
			want:    linkedProfileID,
			wantOK:  true,
		},
	}

	for _, tc := range cases {
		tc := tc
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()

			got, ok := resolveWebhookProfileID(tc.mapping)
			if ok != tc.wantOK || got != tc.want {
				t.Fatalf("resolveWebhookProfileID() = (%q, %v), want (%q, %v)", got, ok, tc.want, tc.wantOK)
			}
		})
	}
}

// An item shorter than the admin's minimum never earns a resume point, even
// from a stop past Silo's watched threshold that the provider calls incomplete.
func TestShortItemStopStaysBelowMinimumResumeTime(t *testing.T) {
	svc := &Service{settings: staticSettings{
		userstore.MinResumeUnitSettingKey:    userstore.MinResumeUnitMinutes,
		userstore.MinResumeMinutesSettingKey: "10",
	}}
	// Providers can report a position just past the runtime.
	for _, position := range []float64{400, 421} {
		if !svc.stoppedBeforeResumePoint(t.Context(), &CanonicalEvent{PositionSeconds: position, DurationSeconds: 420}) {
			t.Errorf("an incomplete stop at %v of 420 seconds passes a 10 minute minimum", position)
		}
	}
}

type countingWebhookSettings struct {
	mu        sync.Mutex
	values    map[string]string
	manyCalls atomic.Int32
}

func (c *countingWebhookSettings) GetMany(_ context.Context, keys ...string) (map[string]string, error) {
	c.manyCalls.Add(1)
	c.mu.Lock()
	defer c.mu.Unlock()
	out := make(map[string]string, len(keys))
	for _, key := range keys {
		if value, ok := c.values[key]; ok {
			out[key] = value
		}
	}
	return out, nil
}

func (c *countingWebhookSettings) set(key, value string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.values[key] = value
}

func TestWebhookSyncUsesAdminDefaultsThresholdsCache(t *testing.T) {
	backing := &countingWebhookSettings{values: map[string]string{
		userstore.MinResumeUnitSettingKey:    userstore.MinResumeUnitMinutes,
		userstore.MinResumeMinutesSettingKey: "10",
	}}
	defaults := config.NewAdminDefaults(backing)
	svc := &Service{}
	svc.SetSettings(defaults)

	event := &CanonicalEvent{PositionSeconds: 400, DurationSeconds: 1200}
	for range 3 {
		if !svc.stoppedBeforeResumePoint(t.Context(), event) {
			t.Fatal("expected 400s stop to fall below 10m minimum")
		}
	}
	if got := backing.manyCalls.Load(); got != 1 {
		t.Fatalf("AdminDefaults backing GetMany calls across 3 webhook stops = %d, want 1", got)
	}

	backing.set(userstore.MinResumeMinutesSettingKey, "5")
	defaults.Changed(t.Context(), userstore.MinResumeMinutesSettingKey)
	if svc.stoppedBeforeResumePoint(t.Context(), event) {
		t.Fatal("expected 400s stop to pass after minimum lowered to 5m")
	}
	if got := backing.manyCalls.Load(); got != 2 {
		t.Fatalf("AdminDefaults backing GetMany calls after Changed = %d, want 2", got)
	}
}

func ptrString(value string) *string {
	return &value
}
