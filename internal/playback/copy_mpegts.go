package playback

import (
	"errors"
	"fmt"
	"io"
	"iter"
	"math"
)

// MPEG-TS keyframe groups for a keyframe-planned copy (copy_group_assembler.go).
// FFmpeg's HLS muxer starts every group file with its own PAT and PMT, so a
// planned segment is its groups' bytes in order: the PAT and PMT of the
// groups after the first repeat mid-segment, as a muxer repeats them anyway.
// A group's start is its first video PES's presentation time, and moving a
// run onto the session's timeline rewrites every PTS, DTS and PCR in place,
// then each PID gets continuous packet counters across segment boundaries.

const (
	mpegtsSegmentExt = ".ts"
	mpegtsPacketSize = 188
	mpegtsSyncByte   = 0x47
	// mpegtsClockWrap is where PTS, DTS and the PCR base wrap: 2^33 ticks of
	// the 90 kHz clock, about 26.5 h.
	mpegtsClockWrap = int64(1) << 33

	mpegtsStreamTypeH264 = 0x1B
	mpegtsStreamTypeHEVC = 0x24
)

var errMPEGTS = errors.New("malformed MPEG-TS")

// mpegtsGroups packages a planned session's groups and segments as MPEG-TS.
var mpegtsGroups = copyGroupFormat{ext: mpegtsSegmentExt, newReader: func(string) copyGroupReader {
	return mpegtsGroupReader{}
}}

// mpegtsGroupReader reads one run's MPEG-TS groups. Each group carries its
// own PAT and PMT, so it needs no state from the run.
type mpegtsGroupReader struct{}

// start returns the group's first video presentation time less the muxer's
// fixed offset (HLSMPEGTSTimestampOffset90k), which fMP4 doesn't add: with it
// every run would sit that much after its keyframes. FFmpeg's output starts
// at zero (-start_at_zero), so the time is never negative, and a planned
// source is shorter than the clock's wrap (mpegtsPlannable).
func (mpegtsGroupReader) start(group []byte) (float64, error) {
	return mpegtsStart(mpegtsFirstVideoPTS(group))
}

func mpegtsStart(pts int64, err error) (float64, error) {
	if err != nil {
		return 0, err
	}
	ticks := (pts - HLSMPEGTSTimestampOffset90k) % mpegtsClockWrap
	if ticks < 0 {
		ticks += mpegtsClockWrap
	}
	return float64(ticks) / 90_000, nil
}

// mpegtsPlannable reports whether a source whose video ends videoEnd seconds
// after FFmpeg's zero fits the MPEG-TS clock with the muxer's offset and a
// run's shift: past it, PTS wraps and a group's time no longer says which
// keyframe it starts at. That takes over 26 hours.
func mpegtsPlannable(videoEnd float64) bool {
	return videoEnd+float64(HLSMPEGTSTimestampOffset90k)/90_000+anchorShift < float64(mpegtsClockWrap)/90_000
}

func (mpegtsGroupReader) join(w io.Writer, groups [][]byte, shift float64) error {
	return joinMPEGTSPackets(w, packetBlocks(groups...), shift)
}

func packetBlocks(groups ...[]byte) iter.Seq2[[]byte, error] {
	return func(yield func([]byte, error) bool) {
		for _, group := range groups {
			if !yield(group, nil) {
				return
			}
		}
	}
}

const mpegtsNullPID = 0x1fff

type mpegtsPadding [mpegtsNullPID]byte

func (p *mpegtsPadding) paddedSize(size int) int {
	for _, n := range p {
		size += int(n) * mpegtsPacketSize
	}
	return size
}

type mpegtsHint struct {
	last, actual mpegtsPadding
}

var errMPEGTSCounters = errors.New("MPEG-TS continuity counters differed from packet counts")

// A seek can assemble either neighbor first, even on another node. Start
// each PID at zero and end it at 15, so the four-bit counter continues at
// every join without reading or rewriting a neighbor (RFC 8216 §3).
// Only packets with payload advance the counter.
func joinMPEGTSPackets(w io.Writer, groups iter.Seq2[[]byte, error], shift float64) error {
	var extra mpegtsPadding
	size := 0
	for group, err := range groups {
		if err != nil {
			return err
		}
		size += len(group)
		err = mpegtsPackets(group, func(pkt mpegtsPacket) (bool, error) {
			if pkt.pid != mpegtsNullPID && pkt.payload != nil {
				extra[pkt.pid] = (extra[pkt.pid] - 1) & 15
			}
			return false, nil
		})
		if err != nil {
			return err
		}
	}
	return writeMPEGTSPackets(w, groups, shift, size, extra, nil)
}

func writeMPEGTSPackets(w io.Writer, groups iter.Seq2[[]byte, error], shift float64, size int, extra mpegtsPadding, hint *mpegtsHint) error {
	ticks := int64(math.Round(shift * 90_000))
	var next mpegtsPadding
	if hint == nil {
		size = extra.paddedSize(size)
	}
	if size > maxPlannedSegmentBytes {
		return errPlannedSegmentTooLarge
	}
	// Timestamps lie within one packet and the counters live across writes.
	// Leave space for a packet and up to 15 padding packets.
	const chunkSize = 64 << 10
	out := make([]byte, 0, min(size, chunkSize+16*mpegtsPacketSize))
	written := 0
	flush := func() error {
		if ticks != 0 {
			if err := shiftMPEGTS(out, ticks); err != nil {
				return err
			}
		}
		n, err := w.Write(out)
		if err == nil && n != len(out) {
			return io.ErrShortWrite
		}
		written += n
		out = out[:0]
		return err
	}
	for group, err := range groups {
		if err != nil {
			return err
		}
		if len(group)%mpegtsPacketSize != 0 {
			return errMPEGTS
		}
		for len(group) != 0 {
			// A bad guess could exceed the available space even when the
			// corrected segment fits. Hold bytes beyond the input size
			// until the counters agree. Only sampled PIDs can add padding.
			if len(out) >= chunkSize && (hint == nil || written+len(out) <= size) {
				if err := flush(); err != nil {
					return err
				}
			}
			p := group[:mpegtsPacketSize]
			group = group[mpegtsPacketSize:]
			// A file may have changed since the counting pass.
			pkt, err := parseMPEGTSPacket(p)
			if err != nil {
				return err
			}
			pid := pkt.pid
			if pid == mpegtsNullPID {
				out = append(out, p...)
				continue
			}
			start := len(out)
			out = append(out, p...)
			if pkt.payload == nil {
				out[start+3] = p[3]&0xf0 | (next[pid]-1)&15
				continue
			}
			if hint != nil {
				hint.actual[pid] = (hint.actual[pid] - 1) & 15
				if end := hint.last[pid]; end != 0 {
					// A continuous PID advances once per payload packet.
					extra[pid] = (p[3] - end) & 15
					hint.last[pid] = 0
				}
			}
			if n := extra[pid]; n != 0 {
				out = stretchMPEGTSPacket(out, p, pkt, int(n))
				if len(out) > start+mpegtsPacketSize {
					extra[pid] = 0
				}
			}
			for i := start + 3; i < len(out); i += mpegtsPacketSize {
				out[i] = out[i]&0xf0 | next[pid]
				next[pid] = (next[pid] + 1) & 15
			}
		}
	}
	if hint != nil {
		// Every PID must have emitted a multiple of 16 payload packets.
		// Each was padded at most once, by at most 15, so this verifies
		// the count even if the input had missing or discontinuous PIDs.
		if next != (mpegtsPadding{}) {
			return errMPEGTSCounters
		}
		size = hint.actual.paddedSize(size)
	}
	if written+len(out) != size {
		return fmt.Errorf("%w: no packet can carry the continuity padding", errMPEGTS)
	}
	return flush()
}

// FFmpeg starts its program tables with a zero pointer and the table ID.
// Only repeat a complete section, never an unrecognized PES.
func completeMPEGTSTable(payload []byte) bool {
	if len(payload) < 2 || payload[0] != 0 {
		return false
	}
	switch id := payload[1]; id {
	case 0x00, 0x02, 0x42: // PAT, PMT, SDT
		_, err := mpegtsSection(payload, id)
		return err == nil
	}
	return false
}

// FFmpeg emits single-packet PAT, PMT and SDT sections. Repeat a table,
// or split the tail of one PES packet into at most 15 continuation packets.
// Keep its PES header, random access flags and PCR in the original packet.
// Adaptation stuffing fills the space without adding any elementary bytes.
func stretchMPEGTSPacket(out, p []byte, pkt mpegtsPacket, n int) []byte {
	if pkt.pusi && completeMPEGTSTable(pkt.payload) {
		for range n {
			out = append(out, p...)
		}
		return out
	}
	var header []byte
	if pkt.pusi {
		var pes bool
		if header, pes = mpegtsPESHeader(pkt.payload); !pes {
			return out
		}
	}
	if len(pkt.payload) <= len(header)+n {
		return out // Try a larger packet of this PID.
	}
	first := out[len(out)-mpegtsPacketSize:]
	offset := len(p) - len(pkt.payload)
	copy(first[offset+n:], pkt.payload[:len(pkt.payload)-n])
	first[3] |= 0x20
	first[4] = byte(offset + n - 5) //nolint:gosec // The new payload still fits in the 188-byte packet.
	stuff := max(offset, 5)
	if stuff == 5 && first[4] != 0 {
		first[5] = 0
		stuff = 6
	}
	for i := stuff; i < offset+n; i++ {
		first[i] = 0xff
	}
	for _, b := range p[len(p)-n:] {
		out = append(out, mpegtsSyncByte, p[1]&0x1f, p[2], 0x30, 182, 0)
		for range 181 {
			out = append(out, 0xff)
		}
		out = append(out, b)
	}
	return out
}

// mpegtsSignedTicks wraps a 90 kHz tick count into (-2^32, 2^32].
func mpegtsSignedTicks(ticks int64) int64 {
	ticks %= mpegtsClockWrap
	switch {
	case ticks > mpegtsClockWrap/2:
		ticks -= mpegtsClockWrap
	case ticks <= -mpegtsClockWrap/2:
		ticks += mpegtsClockWrap
	}
	return ticks
}

// mpegtsPacket is one transport packet's header fields, with its adaptation
// field (after its length byte) and payload as views of the packet.
type mpegtsPacket struct {
	pid        uint16
	pusi       bool
	adaptation []byte
	payload    []byte
}

func parseMPEGTSPacket(p []byte) (mpegtsPacket, error) {
	if len(p) != mpegtsPacketSize || p[0] != mpegtsSyncByte {
		return mpegtsPacket{}, fmt.Errorf("%w: lost packet sync", errMPEGTS)
	}
	pkt := mpegtsPacket{pid: uint16(p[1]&0x1F)<<8 | uint16(p[2]), pusi: p[1]&0x40 != 0}
	control := p[3] >> 4 & 0x3
	off := 4
	if control&0x2 != 0 {
		n := int(p[4])
		if 5+n > len(p) {
			return mpegtsPacket{}, fmt.Errorf("%w: adaptation field overruns its packet", errMPEGTS)
		}
		pkt.adaptation = p[5 : 5+n]
		off = 5 + n
	}
	if control&0x1 != 0 {
		pkt.payload = p[off:]
	}
	return pkt, nil
}

// mpegtsPackets calls fn with each packet of data, which must be whole
// packets, until fn returns done or an error.
func mpegtsPackets(data []byte, fn func(mpegtsPacket) (done bool, err error)) error {
	if len(data)%mpegtsPacketSize != 0 {
		return fmt.Errorf("%w: %d bytes aren't whole packets", errMPEGTS, len(data))
	}
	for off := 0; off < len(data); off += mpegtsPacketSize {
		pkt, err := parseMPEGTSPacket(data[off : off+mpegtsPacketSize])
		if err != nil {
			return err
		}
		if done, err := fn(pkt); done || err != nil {
			return err
		}
	}
	return nil
}

// mpegtsFirstVideoPTS returns the presentation time, in 90 kHz ticks, of the
// first H.264 or HEVC PES in a group. It is the group's keyframe: a PES holds
// one frame, in decode order, so the B-frames that show before an open-GOP
// keyframe come after it.
func mpegtsFirstVideoPTS(data []byte) (int64, error) {
	return mpegtsVideoPTS(packetBlocks(data))
}

func mpegtsVideoPTS(blocks iter.Seq2[[]byte, error]) (int64, error) {
	pmts := map[uint16]bool{}
	video := -1
	var pts int64
	found := false
	scan := func(pkt mpegtsPacket) (bool, error) {
		if !pkt.pusi {
			return false, nil
		}
		switch {
		case int(pkt.pid) == video:
			header, ok := mpegtsPESHeader(pkt.payload)
			if !ok || header[7]&0x80 == 0 || len(header) < 14 {
				return false, fmt.Errorf("%w: video PES without a presentation time", errMPEGTS)
			}
			pts, found = mpegtsTimestamp(header[9:]), true
			return true, nil
		case pkt.pid == 0:
			programs, err := mpegtsPATPrograms(pkt.payload)
			for _, pid := range programs {
				pmts[pid] = true
			}
			return false, err
		case pmts[pkt.pid] && video < 0:
			pid, err := mpegtsPMTVideoPID(pkt.payload)
			video = pid
			return false, err
		}
		return false, nil
	}
	for data, err := range blocks {
		if err != nil {
			return 0, err
		}
		if err := mpegtsPackets(data, scan); err != nil || found {
			return pts, err
		}
	}
	if video < 0 {
		return 0, fmt.Errorf("%w: no H.264 or HEVC stream in the program map", errMPEGTS)
	}
	return 0, fmt.Errorf("%w: no video PES", errMPEGTS)
}

// mpegtsSection returns the PSI section that a packet starting one carries,
// without its CRC, after checking its table ID.
func mpegtsSection(payload []byte, tableID byte) ([]byte, error) {
	if len(payload) == 0 || 1+int(payload[0]) >= len(payload) {
		return nil, fmt.Errorf("%w: section pointer overruns its packet", errMPEGTS)
	}
	s := payload[1+int(payload[0]):]
	if len(s) < 3 || s[0] != tableID {
		return nil, fmt.Errorf("%w: expected table 0x%02x", errMPEGTS, tableID)
	}
	end := 3 + (int(s[1]&0x0F)<<8 | int(s[2]))
	if end > len(s) || end < 12 {
		return nil, fmt.Errorf("%w: table 0x%02x doesn't fit its packet", errMPEGTS, tableID)
	}
	return s[:end-4], nil
}

// mpegtsPATPrograms returns the PMT PIDs a program association table lists.
func mpegtsPATPrograms(payload []byte) ([]uint16, error) {
	s, err := mpegtsSection(payload, 0x00)
	if err != nil {
		return nil, err
	}
	var pids []uint16
	for i := 8; i+4 <= len(s); i += 4 {
		if program := int(s[i])<<8 | int(s[i+1]); program != 0 {
			pids = append(pids, uint16(s[i+2]&0x1F)<<8|uint16(s[i+3]))
		}
	}
	return pids, nil
}

// mpegtsPMTVideoPID returns the PID of a program map's first H.264 or HEVC
// stream, or -1 when it has none.
func mpegtsPMTVideoPID(payload []byte) (int, error) {
	s, err := mpegtsSection(payload, 0x02)
	if err != nil {
		return -1, err
	}
	if len(s) < 12 {
		return -1, fmt.Errorf("%w: short program map", errMPEGTS)
	}
	i := 12 + (int(s[10]&0x0F)<<8 | int(s[11]))
	for i+5 <= len(s) {
		streamType := s[i]
		pid := int(s[i+1]&0x1F)<<8 | int(s[i+2])
		if streamType == mpegtsStreamTypeH264 || streamType == mpegtsStreamTypeHEVC {
			return pid, nil
		}
		i += 5 + (int(s[i+3]&0x0F)<<8 | int(s[i+4]))
	}
	return -1, nil
}

// mpegtsPESHeader returns the start of the PES a packet's payload opens, up to
// the end of its optional header, or false when the payload opens none, or a
// PES whose stream ID carries no timestamps (ISO/IEC 13818-1 Table 2-21).
// FFmpeg writes a PES's whole header into its first packet.
func mpegtsPESHeader(payload []byte) ([]byte, bool) {
	if len(payload) < 9 || payload[0] != 0 || payload[1] != 0 || payload[2] != 1 {
		return nil, false
	}
	switch payload[3] {
	case 0xBC, 0xBE, 0xBF, 0xF0, 0xF1, 0xF2, 0xF8, 0xFF:
		// Program stream map, padding, private stream 2, ECM, EMM, DSM-CC,
		// H.222.1 type E, and the program stream directory.
		return nil, false
	}
	end := 9 + int(payload[8])
	if end > len(payload) {
		return nil, false
	}
	return payload[:end], true
}

// mpegtsTimestamp reads a 33-bit PTS or DTS from its five bytes.
func mpegtsTimestamp(b []byte) int64 {
	return int64(b[0]>>1&0x07)<<30 | int64(b[1])<<22 | int64(b[2]>>1)<<15 | int64(b[3])<<7 | int64(b[4]>>1)
}

// putMPEGTSTimestamp writes a 33-bit PTS or DTS over its five bytes, keeping
// the leading 4-bit prefix and setting the marker bits.
func putMPEGTSTimestamp(b []byte, ticks int64) {
	v := uint64(ticks) & uint64(mpegtsClockWrap-1) //nolint:gosec // G115: masked to 33 bits.
	b[0] = b[0]&0xF0 | byte(v>>29&0x0E) | 1
	b[1] = byte(v >> 22 & 0xFF)
	b[2] = byte(v>>14&0xFE) | 1
	b[3] = byte(v >> 7 & 0xFF)
	b[4] = byte(v<<1&0xFE) | 1
}

// shiftMPEGTS moves every PTS, DTS and PCR in data, whole MPEG-TS packets,
// ticks later on the 90 kHz clock, modulo 2^33, in place. It moves them
// together so the decoder's buffer model holds. With ticks 0 it only checks
// the packets. FFmpeg writes no OPCR, so none is moved.
func shiftMPEGTS(data []byte, ticks int64) error {
	ticks = mpegtsSignedTicks(ticks)
	return mpegtsPackets(data, func(pkt mpegtsPacket) (bool, error) {
		if ticks == 0 {
			return false, nil
		}
		if a := pkt.adaptation; len(a) >= 7 && a[0]&0x10 != 0 {
			base := int64(a[1])<<25 | int64(a[2])<<17 | int64(a[3])<<9 | int64(a[4])<<1 | int64(a[5]>>7)
			v := uint64(base+ticks) & uint64(mpegtsClockWrap-1) //nolint:gosec // G115: masked to 33 bits.
			a[1], a[2], a[3], a[4] = byte(v>>25&0xFF), byte(v>>17&0xFF), byte(v>>9&0xFF), byte(v>>1&0xFF)
			a[5] = byte(v<<7&0x80) | a[5]&0x7F
		}
		if !pkt.pusi {
			return false, nil
		}
		header, ok := mpegtsPESHeader(pkt.payload)
		if !ok {
			// PSI, or a PES that carries no timestamps.
			return false, nil
		}
		switch header[7] >> 6 {
		case 0x2:
			if len(header) < 14 {
				return false, fmt.Errorf("%w: PES header too short for its PTS", errMPEGTS)
			}
			putMPEGTSTimestamp(header[9:], mpegtsTimestamp(header[9:])+ticks)
		case 0x3:
			if len(header) < 19 {
				return false, fmt.Errorf("%w: PES header too short for its PTS and DTS", errMPEGTS)
			}
			putMPEGTSTimestamp(header[9:], mpegtsTimestamp(header[9:])+ticks)
			putMPEGTSTimestamp(header[14:], mpegtsTimestamp(header[14:])+ticks)
		}
		return false, nil
	})
}
