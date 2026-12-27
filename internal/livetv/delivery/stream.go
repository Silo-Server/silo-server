package delivery

import (
	"context"
	"errors"
	"io"
	"net/http"
	"time"

	"github.com/Silo-Server/silo-server/internal/livetv"
)

const (
	// directBehind is how far back a direct player begins: what it has in hand
	// from its first picture on. The hub begins further back on a channel known
	// to arrive unevenly.
	directBehind = 8 * time.Second
	// furthestLive is the furthest back for a profile without rewind.
	furthestLive = (livetv.LiveEdgeSegments*livetv.SegmentSeconds - 4) * time.Second
	// anyDistance bounds nothing: the ring holds far less.
	anyDistance = time.Hour
	// firstPicture is how long the answer waits for a picture to begin with.
	firstPicture = 10 * time.Second
	// recheckEvery is how often a stream that goes on is checked, as often as
	// the answers it asks for are read anew.
	recheckEvery = LoginFresh
	// streamWrite bounds one write. A player that has paused reads no more: its
	// stream ends then, and it opens another when it plays on.
	streamWrite = 15 * time.Second
	// passBuffer holds what one read of the owner's answer brings.
	passBuffer = 64 << 10
)

// stream sends a direct session the channel's transport stream as it came. The
// answer ends, as a whole one, where the stream breaks, when the player falls too far behind,
// when it opens another, and at the first check that is not passed or not made. A
// player that still wants the channel asks again, and is told then what is wrong.
func (h *Handler) stream(w http.ResponseWriter, r *http.Request, hub livetv.Hub, session livetv.Session) {
	w.Header().Set("Content-Type", livetv.ContentTypeTS)
	w.Header().Set("X-Accel-Buffering", "no")
	if r.Method == http.MethodHead {
		w.WriteHeader(http.StatusOK)
		return
	}
	checkAt := time.Now().Add(recheckEvery)
	behind, most := max(directBehind, session.Delay.Fixed)+session.Delay.Extra, anyDistance
	if session.Timeshift <= 0 {
		most = furthestLive
	}
	ctx := r.Context()
	reader, err := hub.SessionReader(ctx, session.ID, behind, most)
	if err != nil {
		h.refuse(w, r, answerSessionEnded)
		return
	}
	defer reader.Close()
	out := http.NewResponseController(w)
	// next is the reader's next block. The session is checked while it waits too.
	next := func() ([]byte, error) {
		for {
			if !time.Now().Before(checkAt) {
				checked, err := h.Guard.Recheck(ctx, session.ID)
				if err != nil || checked.Timeshift <= 0 && most > furthestLive {
					return nil, errNotAllowed
				}
				checkAt = time.Now().Add(recheckEvery)
			}
			waiting, cancel := context.WithDeadline(ctx, checkAt)
			block, err := reader.Next(waiting)
			cancel()
			if ctx.Err() != nil || !errors.Is(err, context.DeadlineExceeded) {
				return block, err
			}
		}
	}
	first := time.AfterFunc(firstPicture, reader.Close)
	block, err := next()
	if !first.Stop() || err != nil {
		h.refuse(w, r, answerStarting)
		return
	}
	for w.WriteHeader(http.StatusOK); err == nil; block, err = next() {
		if write(w, out, block) != nil {
			return
		}
	}
}

var errNotAllowed = errors.New("the check of a live stream was not passed")

func write(w io.Writer, out *http.ResponseController, block []byte) error {
	_ = out.SetWriteDeadline(time.Now().Add(streamWrite))
	if _, err := w.Write(block); err != nil {
		return err
	}
	return out.Flush()
}

// Pass sends on a stream that another server answers, as it comes.
func Pass(w http.ResponseWriter, from io.Reader) {
	out := http.NewResponseController(w)
	for buf := make([]byte, passBuffer); ; {
		n, err := from.Read(buf)
		if n > 0 && write(w, out, buf[:n]) != nil || err != nil {
			return
		}
	}
}
