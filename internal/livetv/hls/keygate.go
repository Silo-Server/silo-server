package hls

import (
	"slices"
	"time"

	"github.com/Silo-Server/silo-server/internal/livetv/internal/mpegts"
)

// keyGate holds back the input of an H.265 copy until a picture a player can
// begin at, with its parameter sets. FFmpeg cannot write an init file without
// them, and gives up when it does not find them soon. A new reader of the
// ring begins at such a picture, so its first packets open the gate. After a
// jump of the clock, as when a source was redialed, the input goes on from the
// middle of a group of pictures.
type keyGate struct {
	open bool
	// waited is how long input has been arriving, up to the last block, at
	// last.
	waited time.Duration
	last   time.Time
	tables mpegts.Tables
	video  videoWatch
	// held is the access unit being read, behind the program tables.
	held []byte
}

const (
	// keyGateWait is how much of a stream a copy waits for its first picture:
	// more than the widest gap between keyframes a copy is cut at.
	keyGateWait = 2 * copyTargetMax * time.Second
	// keyGatePause is the longest wait for a block that counts whole: a
	// source that is away longer has sent nothing a keyframe could be in.
	keyGatePause = 2 * time.Second
	// maxHeldUnit bounds one access unit.
	maxHeldUnit = 16 << 20
)

func newKeyGate() *keyGate {
	return &keyGate{last: time.Now(), video: gatherWatch()}
}

func gatherWatch() videoWatch {
	w := newVideoWatch(codecHEVC)
	w.gather = true
	return w
}

// pass is what of the block goes on to FFmpeg: nothing while the gate is
// shut, and all of it once it is open.
func (g *keyGate) pass(block []byte) []byte {
	if g.open {
		return block
	}
	for off := 0; off+188 <= len(block); off += 188 {
		if g.packet(block[off : off+188]) {
			g.open = true
			out := slices.Concat(g.held, block[off+188:])
			g.held = nil
			return out
		}
	}
	return nil
}

// overdue takes the arrival of a block, and reports a gate that has let too
// much of a stream go by.
func (g *keyGate) overdue(now time.Time) bool {
	g.waited += min(now.Sub(g.last), keyGatePause)
	g.last = now
	return !g.open && g.waited > keyGateWait
}

// packet takes one packet, and reports whether it completes what a player
// needs to begin.
func (g *keyGate) packet(pkt []byte) bool {
	if pkt[0] != tsSync {
		return false
	}
	pusi := pkt[1]&0x40 != 0
	pid := uint16(pkt[1]&0x1F)<<8 | uint16(pkt[2])
	payload := 4
	if pkt[3]&0x20 != 0 {
		payload = 5 + int(pkt[4])
	}
	if pkt[3]&0x10 == 0 {
		payload = 188
	}
	video := pid == g.tables.Current.Video.PID && g.tables.Current.Number != 0
	if video && pusi && (g.held == nil || g.video.sawPicture) || len(g.held) > maxHeldUnit {
		// A new access unit: the one before was no start.
		g.held = slices.Clone(g.tables.Head())
		g.video = gatherWatch()
	}
	if g.held != nil {
		g.held = append(g.held, pkt...)
	}
	if payload >= 188 || g.tables.Read(pid, pusi, pkt, pkt[payload:]) || !video {
		return false
	}
	g.video.payload(pusi, pkt[payload:])
	return g.video.sawIDR && g.video.hasSets()
}
