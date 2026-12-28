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
	// furthestLive is the furthest back for a profile without rewind.
	furthestLive = (livetv.LiveEdgeSegments*livetv.SegmentSeconds - 4) * time.Second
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
	begin := func() {
		w.Header().Set("Content-Type", livetv.ContentTypeTS)
		w.Header().Set("X-Accel-Buffering", "no")
		w.WriteHeader(http.StatusOK)
	}
	if r.Method == http.MethodHead {
		begin()
		return
	}
	checkAt := time.Now().Add(recheckEvery)
	most := furthest(session)
	ctx := r.Context()
	reader, err := hub.SessionReader(ctx, session.ID, session.Delay, most)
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
				if err == nil && furthest(checked) < most {
					err = errNotAllowed
				}
				if err != nil {
					return nil, err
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
	if late := !first.Stop(); late || err != nil {
		refusal := answerStarting
		switch {
		case errors.Is(err, livetv.ErrCheckUnavailable):
			h.warn(ctx, "check", session.ID, err)
			refusal = answerUnavailable
		case errors.Is(err, livetv.ErrSessionEnded), !late && !hub.IsAttached(session.ID):
			refusal = answerSessionEnded
		}
		h.refuse(w, r, refusal)
		return
	}
	for begin(); err == nil; block, err = next() {
		if write(w, out, block) != nil {
			return
		}
	}
}

// furthest is how old a picture a session may be given: its rewind window, and what
// a player at live is given in any case.
func furthest(session livetv.Session) time.Duration { return max(furthestLive, session.Timeshift) }

var errNotAllowed = errors.New("the check of a live stream was not passed")

func write(w io.Writer, out *http.ResponseController, block []byte) error {
	_ = out.SetWriteDeadline(time.Now().Add(streamWrite))
	if _, err := w.Write(block); err != nil {
		return err
	}
	return out.Flush()
}

// Pass sends on a stream that another server answers, as it comes, and tells heard
// of each part.
func Pass(w http.ResponseWriter, from io.Reader, heard func()) {
	out := http.NewResponseController(w)
	for buf := make([]byte, passBuffer); ; {
		n, err := from.Read(buf)
		if n > 0 {
			heard()
		}
		if n > 0 && write(w, out, buf[:n]) != nil || err != nil {
			return
		}
	}
}
