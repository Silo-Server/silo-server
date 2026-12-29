package directconn

import (
	"context"
	"errors"
	"testing"

	"github.com/darthShadow/shunpike/coordination/protocol"
	"github.com/darthShadow/shunpike/coordination/server"
)

type auditedEnrollment struct {
	device string
	key    protocol.NodeKey
}

// The enrollment audit runs once per first enrollment of a node key for a
// device: not on a renewal of the same key, again on a key replacement, and an
// audit that cannot be written withdraws the entry it audited.
func TestEnrollmentAudit(t *testing.T) {
	var audited []auditedEnrollment
	var auditErr error
	c, err := NewCoordination(CoordinationConfig{Store: newMemoryStore(), AuthSecret: testAuthSecret, Clock: newTestClock().Now,
		Audit: func(_ context.Context, device string, key protocol.NodeKey) error {
			audited = append(audited, auditedEnrollment{device, key})
			return auditErr
		}})
	if err != nil {
		t.Fatal(err)
	}
	enroll := func(device string, key protocol.NodeKey) (Enrollment, error) {
		return c.Enroll(t.Context(), EnrollRequest{UserID: 7, ProfileID: "profile-1", SessionID: testSessionID, DeviceID: device, NodeKey: key, ConnectionPath: "automatic"})
	}
	requireAudited := func(step string, want ...auditedEnrollment) {
		t.Helper()
		if len(audited) != len(want) {
			t.Fatalf("%s: %d audit calls %v, want %d", step, len(audited), audited, len(want))
		}
		for i := range want {
			if audited[i] != want[i] {
				t.Fatalf("%s: audit call %d = %v, want %v", step, i, audited[i], want[i])
			}
		}
	}

	first, err := enroll("tv", testNodeKey(1))
	if err != nil {
		t.Fatal(err)
	}
	requireAudited("first enrollment", auditedEnrollment{"tv", testNodeKey(1)})

	if _, err := enroll("tv", testNodeKey(1)); err != nil {
		t.Fatal(err)
	}
	requireAudited("renewal of the same key", auditedEnrollment{"tv", testNodeKey(1)})

	if _, err := enroll("tv", testNodeKey(2)); err != nil {
		t.Fatal(err)
	}
	requireAudited("a new key on an enrolled device", auditedEnrollment{"tv", testNodeKey(1)}, auditedEnrollment{"tv", testNodeKey(2)})
	if _, _, err := c.Authorize(t.Context(), first.Ticket); !errors.Is(err, ErrInvalidTicket) {
		t.Fatalf("ticket of the replaced key: %v, want invalid", err)
	}

	auditErr = errors.New("audit store down")
	got, err := enroll("phone", testNodeKey(3))
	if !errors.Is(err, auditErr) {
		t.Fatalf("enrollment with a failed audit: err = %v, want it to wrap the audit error", err)
	}
	if got.Ticket != "" {
		t.Fatal("a ticket was issued for an enrollment whose audit failed")
	}
	requireAudited("failed audit", auditedEnrollment{"tv", testNodeKey(1)}, auditedEnrollment{"tv", testNodeKey(2)}, auditedEnrollment{"phone", testNodeKey(3)})
	if _, err := c.cfg.Store.Device(t.Context(), deviceRef(7, "phone"), c.clock()); !errors.Is(err, server.ErrNotFound) {
		t.Fatalf("entry after a failed audit: %v, want not found", err)
	}

	// A renewal needs no audit row, so a failing audit does not touch it.
	if _, err := enroll("tv", testNodeKey(2)); err != nil {
		t.Fatalf("renewal with a failing audit: %v", err)
	}
}
