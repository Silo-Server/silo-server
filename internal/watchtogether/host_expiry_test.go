package watchtogether

import (
	"testing"
	"time"
)

func TestRoomRuntimeSweepsUncachedHostPG(t *testing.T) {
	for _, disconnect := range []bool{false, true} {
		t.Run(map[bool]string{false: "node_loss", true: "disconnect"}[disconnect], func(t *testing.T) {
			f := newRoomClusterFixture(t)
			deadline := f.now.Add(f.host.hostDisconnectTTL)
			if disconnect {
				f.host.Disconnect(f.hostReg, false)
			} else {
				deadline = deadline.Add(connectionLease)
			}
			// Simulate loss of every socket-owning process. The survivor has
			// neither a cached room nor a disconnect notification.
			f.host.Close()
			clear(f.guest.rooms)
			f.now = deadline.Add(-time.Second)
			f.guest.sweepExpiredHosts(t.Context())
			room, err := f.repo.GetRoomByID(t.Context(), f.roomID)
			if err != nil || room.Phase == RoomPhaseEnded {
				t.Fatalf("room closed before grace period: %+v %v", room, err)
			}
			f.now = deadline.Add(time.Second)
			f.guest.sweepExpiredHosts(t.Context())
			room, err = f.repo.GetRoomByID(t.Context(), f.roomID)
			if err != nil || room.Phase != RoomPhaseEnded {
				t.Fatalf("uncached room survived host expiry: %+v %v", room, err)
			}
		})
	}
}

func TestRoomRuntimeHostSweepRechecksReplacementPG(t *testing.T) {
	f := newRoomClusterFixture(t)
	f.host.Disconnect(f.hostReg, false)
	f.now = f.now.Add(f.host.hostDisconnectTTL + time.Second)
	ids, err := f.repo.listExpiredHostRoomIDs(t.Context(), f.now.Add(-f.host.hostDisconnectTTL), 100)
	if err != nil || len(ids) != 1 || ids[0] != f.roomID {
		t.Fatalf("expired host was not selected: %v %v", ids, err)
	}
	if _, _, err = f.guest.Connect(t.Context(), f.roomID, 7, "host", new(recordingConn), ""); err != nil {
		t.Fatal(err)
	}
	// The sweep's candidate list predates a successful remote reconnect.
	f.host.reconcileRooms(t.Context(), ids)
	room, err := f.repo.GetRoomByID(t.Context(), f.roomID)
	if err != nil || room.Phase == RoomPhaseEnded {
		t.Fatalf("stale sweep closed replacement connection: %+v %v", room, err)
	}
	ids, err = f.repo.listExpiredHostRoomIDs(t.Context(), f.now.Add(-f.host.hostDisconnectTTL), 100)
	if err != nil || len(ids) != 0 {
		t.Fatalf("connected host remains an expiry candidate: %v %v", ids, err)
	}
}
