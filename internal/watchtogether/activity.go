package watchtogether

import (
	"context"
	"encoding/json"
	"time"

	"github.com/google/uuid"

	"github.com/Silo-Server/silo-server/internal/cache"
)

const partyLeaveGrace = 3 * time.Second
const activityEventType = "watch_together_activity"

// The internal envelope routes a notice to other nodes. Clients receive
// only the display name and the explicit action, never the routing identity.
type roomActivity struct {
	Source   string
	RoomID   string
	Actor    string
	Revision int64
	Payload  map[string]any
}

func (s *Service) activityLocked(ctx context.Context, live *liveRoom, member *memberState, action string, position float64) {
	if live.room.Phase != RoomPhasePlaying || live.UpNext != nil {
		return
	}
	actor := buildMemberKey(member.userID, member.profileID)
	event := roomActivity{Source: s.instanceID, RoomID: live.room.ID, Actor: actor, Revision: live.room.SelectionRevision,
		Payload: map[string]any{"type": "room_activity", "event_id": uuid.NewString(), "actor_name": member.displayName, "action": action, "position_seconds": position}}
	s.sendDispatches(ctx, activityRecipients(live, event))
	afterRoomCommit(ctx, func() {
		s.clusterMu.Lock()
		bus := s.clusterBus
		s.clusterMu.Unlock()
		if bus == nil {
			return
		}
		data, err := json.Marshal(event)
		if err != nil {
			return
		}
		go func() {
			ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
			defer cancel()
			_ = bus.Publish(ctx, cache.ChannelPlayback, cache.Event{Type: activityEventType, Payload: string(data)})
		}()
	})
}

func activityRecipients(live *liveRoom, event roomActivity) []snapshotDispatch {
	if live == nil || live.room.SelectionRevision != event.Revision || live.room.Phase != RoomPhasePlaying {
		return nil
	}
	var deliveries []snapshotDispatch
	for key, m := range live.members {
		if key != event.Actor && m.connection != nil && m.partyFeatures {
			deliveries = append(deliveries, snapshotDispatch{conn: m.connection, payload: event.Payload})
		}
	}
	return deliveries
}

func (s *Service) receiveActivity(raw string) {
	var event roomActivity
	if json.Unmarshal([]byte(raw), &event) != nil || event.Source == s.instanceID || event.Payload["type"] != "room_activity" {
		return
	}
	s.mu.Lock()
	deliveries := activityRecipients(s.rooms[event.RoomID], event)
	s.mu.Unlock()
	s.runDispatches(deliveries)
}

func (s *Service) departureLocked(ctx context.Context, live *liveRoom, m *memberState, explicit bool) {
	if explicit {
		s.activityLocked(ctx, live, m, "left", 0)
		return
	}
	roomID, key, connID, revision := live.room.ID, buildMemberKey(m.userID, m.profileID), m.connectionID, live.room.SelectionRevision
	afterRoomCommit(ctx, func() {
		time.AfterFunc(partyLeaveGrace, func() {
			select {
			case <-s.janitorStop:
				return
			default:
			}
			_, _ = withRoomOperation(context.Background(), s, roomID, func(ctx context.Context) (struct{}, error) {
				s.mu.Lock()
				defer s.mu.Unlock()
				if current := s.rooms[roomID]; current != nil && current.room.SelectionRevision == revision {
					if prior := current.members[key]; prior != nil && prior.connectionID == connID && !memberConnected(prior) {
						s.activityLocked(ctx, current, prior, "left", 0)
					}
				}
				return struct{}{}, nil
			})
		})
	})
}
