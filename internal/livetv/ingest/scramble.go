package ingest

import (
	"fmt"

	"github.com/Silo-Server/silo-server/internal/livetv"
	"github.com/Silo-Server/silo-server/internal/livetv/internal/mpegts"
)

// errScrambled is a stream that ended early with all of its video scrambled, or
// whose video became scrambled. A tuner can send such until it is authorized,
// and a provider while it changes keys, so the channel is dialed again and not
// marked. The feed ends as livetv.ErrUnsupportedSource when it stays so.
var errScrambled = fmt.Errorf("%w: its video is scrambled", livetv.ErrUpstreamUnavailable)

// scrambleWindow is how many packets of the video are judged together once a
// stream plays: a second or so of HD. The probe's bound counts every packet and
// takes one clear packet for an answer. Here most decide, since scrambling can
// leave some packets in the clear.
const scrambleWindow = 2 << 20 / tsBytes

// scrambleWatch sees a playing stream's video become scrambled. Nothing is
// ever descrambled.
type scrambleWatch struct {
	tables           mpegts.Tables
	pid              uint16
	clear, scrambled int // packets of the video in this window
	ended            bool
}

// mostly reports that most of the window so far is scrambled.
func (w *scrambleWatch) mostly() bool { return w.scrambled > w.clear }

func (w *scrambleWatch) read(packets []byte) {
	for ; len(packets) >= tsBytes; packets = packets[tsBytes:] {
		pkt := packets[:tsBytes]
		// A damaged packet, or one without a payload, says nothing.
		if pkt[1]&0x80 != 0 || pkt[3]&0x10 == 0 {
			continue
		}
		pid := uint16(pkt[1]&0x1F)<<8 | uint16(pkt[2])
		payload := 4
		if pkt[3]&0x20 != 0 {
			payload += 1 + int(pkt[4])
		}
		if payload < tsBytes && w.tables.Read(pid, pkt[1]&0x40 != 0, pkt, pkt[payload:]) {
			if video := w.tables.Current.Video.PID; video != w.pid {
				w.pid, w.clear, w.scrambled = video, 0, 0
			}
			continue
		}
		switch {
		case w.pid == 0 || pid != w.pid:
			continue
		case pkt[3]&0xC0 != 0:
			w.scrambled++
		default:
			w.clear++
		}
		if w.clear+w.scrambled == scrambleWindow {
			w.ended = w.ended || w.mostly()
			w.clear, w.scrambled = 0, 0
		}
	}
}
