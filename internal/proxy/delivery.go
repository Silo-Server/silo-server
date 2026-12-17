package proxy

import (
	"net/http"
	"path"

	"github.com/Silo-Server/silo-server/internal/httpstream"
	"github.com/Silo-Server/silo-server/internal/playback"
	"github.com/Silo-Server/silo-server/internal/streamtoken"
)

// deliveryRecorder tells the API's idle sweep that this node is still
// delivering media for a playback session. The API cannot see the bytes this
// node serves, so without it a client that never reports progress (a Cast
// receiver whose sender phone went to sleep) is reaped mid-playback.
//
// meterEgress gives every stream request one recorder; a playback handler names
// the session, and the media it is about to send, with noteDelivery before it
// writes. Delivery is then recorded
// only as body bytes reach the client under a 2xx status, so a failed relay, an
// unsatisfiable range, or a client that stopped reading records nothing, and a
// long response keeps recording for as long as it flows.
type deliveryRecorder struct {
	record    func(sessionID string, segment int)
	sessionID string
	segment   int
	status    int
	// delivered is set once media bytes went out under a 2xx status.
	delivered bool
}

type deliveryRecorderKey struct{}

// noteDelivery marks the response to r as playback for the claims' session.
// segment is the media segment it carries, or httpstream.WholeStream or
// httpstream.NotMedia: a playlist keeps the session alive but is not playback
// progress. Responses that are not marked record nothing.
// HEAD is never marked: net/http accepts and discards body writes for it, so a
// handler that streams anyway would otherwise count bytes nobody received.
func noteDelivery(r *http.Request, claims *streamtoken.Claims, segment int) {
	if r.Method == http.MethodHead || claims == nil {
		return
	}
	if d, ok := r.Context().Value(deliveryRecorderKey{}).(*deliveryRecorder); ok {
		d.sessionID, d.segment = claims.SessionID, segment
	}
}

// deliveredSegment is the media segment a transcode route serves under name,
// or httpstream.NotMedia for a playlist, an init segment or a subtitle.
func deliveredSegment(name string) int {
	if segment, err := playback.ParseSegmentNumber(path.Base(name)); err == nil && segment >= 0 {
		return segment
	}
	return httpstream.NotMedia
}

func (d *deliveryRecorder) wroteHeader(status int) {
	if d != nil && d.status == 0 && status >= http.StatusOK {
		d.status = status
	}
}

func (d *deliveryRecorder) wroteBody(n int64) {
	if d == nil || n <= 0 || d.sessionID == "" {
		return
	}
	// A body written without an explicit header is sent as 200.
	d.wroteHeader(http.StatusOK)
	if d.status >= http.StatusMultipleChoices {
		return
	}
	d.delivered = true
	d.record(d.sessionID, d.segment)
	if d.segment >= 0 {
		// Other responses can evict this index while this body is in flight.
		d.segment = httpstream.NotMedia
	}
}

// deliveredMedia reports whether the response to r has sent playback media
// bytes under a 2xx status: false for a HEAD, a refusal, an unsatisfiable range
// and a request no handler marked with noteDelivery.
func deliveredMedia(r *http.Request) bool {
	d, ok := r.Context().Value(deliveryRecorderKey{}).(*deliveryRecorder)
	return ok && d.delivered
}
