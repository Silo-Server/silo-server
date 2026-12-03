package abssocket

import (
	"testing"
	"time"
)

func TestUnauthenticatedSocketDisconnectedAfterDeadline(t *testing.T) {
	srv := New(newBackend(), Options{AuthDeadline: 50 * time.Millisecond})
	sock := dial(t, serve(t, srv))

	select {
	case <-sock.closed:
	case <-time.After(5 * time.Second):
		t.Fatal("unauthenticated socket was not disconnected after AuthDeadline")
	}
}
