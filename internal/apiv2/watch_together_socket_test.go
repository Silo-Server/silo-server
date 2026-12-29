package apiv2

import (
	"context"
	"net/http"
	"time"

	evt "github.com/Silo-Server/silo-server/internal/events"
)

type fakeRoomSocket struct {
}

func (f *fakeRoomSocket) MintRoomSocket(_ context.Context, room, proof string, identity evt.SocketIdentity, otherApp bool) (string, time.Time, error) {
	panic("unused")
}
func (f *fakeRoomSocket) ServeHTTP(w http.ResponseWriter, r *http.Request) { panic("unused") }
