package watchtogether

import (
	"encoding/json"
	"errors"
	"fmt"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
)

type stubRoomRow struct {
	values []any
	err    error
}

func (r stubRoomRow) Scan(dest ...any) error {
	if r.err != nil {
		return r.err
	}
	if len(dest) != len(r.values) {
		return fmt.Errorf("scan dest count = %d, want %d", len(dest), len(r.values))
	}
	for i, val := range r.values {
		dstVal := reflect.ValueOf(dest[i])
		if val == nil {
			dstVal.Elem().SetZero()
			continue
		}
		dstVal.Elem().Set(reflect.ValueOf(val))
	}
	return nil
}

func TestSelectRoomWithRuntimeForUpdateSingleQueryAndScan(t *testing.T) {
	if !strings.Contains(selectRoomWithRuntimeForUpdateSQL, ", runtime FROM watch_together_rooms WHERE id=$1 FOR UPDATE") {
		t.Fatalf("unexpected combined lock query: %s", selectRoomWithRuntimeForUpdateSQL)
	}

	now := time.Now().UTC().Truncate(time.Second)
	selectedContentID := "movie-1"
	selectedFileID := 42
	selectedLibraryID := 7
	runtimeBytes := []byte(`{"selection_revision":3,"members":{"1:p1":{"user_id":1,"profile_id":"p1","connected":true}}}`)
	room, raw, err := scanRoomWithRuntime(stubRoomRow{values: []any{
		"room-1", "ABCD12", "join-tok", 1, "p1",
		RoomPhasePlaying, RoomPlaybackStatePlaying, true, RoomSelectionModeHostPick, int64(3),
		&selectedContentID, &selectedFileID, &selectedLibraryID,
		GuestControlPolicyHostOnly,
		125.5, false, now,
		int64(9), now, (*time.Time)(nil),
		runtimeBytes,
	}})
	if err != nil {
		t.Fatalf("scanRoomWithRuntime: %v", err)
	}
	if room.ID != "room-1" || room.SelectionRevision != 3 || room.SelectedFileID == nil || *room.SelectedFileID != 42 || room.Generation != 9 {
		t.Fatalf("scanned room = %+v", room)
	}
	var state roomRuntime
	if err := json.Unmarshal(raw, &state); err != nil {
		t.Fatalf("unmarshal runtime: %v", err)
	}
	if state.SelectionRevision != 3 || !state.Members["1:p1"].Connected {
		t.Fatalf("unmarshaled runtime = %+v", state)
	}

	if _, _, err := scanRoomWithRuntime(stubRoomRow{err: pgx.ErrNoRows}); !errors.Is(err, ErrRoomNotFound) {
		t.Fatalf("scanRoomWithRuntime(ErrNoRows) = %v, want ErrRoomNotFound", err)
	}
}
