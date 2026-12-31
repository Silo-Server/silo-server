package mpegts

import (
	"bytes"
	"encoding/binary"
	"slices"
)

// Stream is how a program map lists an elementary stream, but for its PID.
type Stream struct {
	Type        byte
	Descriptors []byte
}

// entry is one elementary stream of a program map.
type entry struct {
	pid  uint16
	raw  []byte
	kind esKind
}

// entries reads a program map's section: what comes before its streams, and the
// streams.
func entries(sec []byte) (head []byte, list []entry) {
	end := len(sec) - 4 // CRC
	at := 12 + int(binary.BigEndian.Uint16(sec[10:])&0xfff)
	head = sec[:at]
	for at < end {
		next := at + 5 + int(binary.BigEndian.Uint16(sec[at+3:])&0xfff)
		kind, _ := classify(sec[at], sec[at+5:next])
		list = append(list, entry{pid: binary.BigEndian.Uint16(sec[at+1:]) & 0x1fff, raw: sec[at:next], kind: kind})
		at = next
	}
	return head, list
}

// currentMap is the section of the current program map, which readPMT found
// whole, nil before there is one.
func (t *Tables) currentMap() (sec []byte) {
	if t.Current.Number == 0 {
		return nil
	}
	var s section
	for pkt := range slices.Chunk(t.pmt.last, 188) {
		s.read(pkt[1]&0x40 != 0, pkt, Payload(pkt), func(b, _ []byte) {
			if b[0] == 2 && binary.BigEndian.Uint16(b[3:]) == t.number {
				sec = bytes.Clone(b)
			}
		})
	}
	return sec
}

// AudioStream is the current program's audio as its map lists it.
func (t *Tables) AudioStream() (Stream, bool) {
	sec := t.currentMap()
	if sec == nil || t.Current.Audio.Codec == "" {
		return Stream{}, false
	}
	_, list := entries(sec)
	for _, e := range list {
		if e.pid == t.Current.Audio.PID {
			return Stream{Type: e.raw[0], Descriptors: e.raw[5:]}, true
		}
	}
	return Stream{}, false
}

// AudioMap is a program map with one audio stream in place of the program's
// own.
type AudioMap struct {
	// Section is the map, of version 0, without its checksum (Seal).
	Section []byte
	// PID is the audio's: the wanted one, or the next no other stream has.
	PID uint16
	// Replaced are the PIDs of the program's own audio.
	Replaced []uint16
}

// WithAudio is the current program's map with audio in place of its own, false
// before there is a program.
func (t *Tables) WithAudio(audio Stream, pid uint16) (AudioMap, bool) {
	sec := t.currentMap()
	if sec == nil {
		return AudioMap{}, false
	}
	head, list := entries(sec)
	out := AudioMap{Section: bytes.Clone(head), PID: pid}
	taken := []uint16{t.pmtPID, t.Current.PCRPID}
	for _, e := range list {
		if e.kind == esAudio {
			out.Replaced = append(out.Replaced, e.pid)
			continue
		}
		taken = append(taken, e.pid)
		out.Section = append(out.Section, e.raw...)
	}
	for slices.Contains(taken, out.PID) {
		out.PID++
	}
	out.Section = append(out.Section, audio.Type, 0xe0|byte(out.PID>>8), byte(out.PID))             //nolint:gosec // G115: a byte of it at a time
	out.Section = binary.BigEndian.AppendUint16(out.Section, 0xf000|uint16(len(audio.Descriptors))) //nolint:gosec // G115: read from a field of 12 bits, or ours
	out.Section = append(out.Section, audio.Descriptors...)
	length := len(out.Section) - 3 + 4                          // from behind the field, with the checksum
	out.Section[1] = out.Section[1]&0xf0 | byte(length>>8)&0x0f //nolint:gosec // G115: a byte of it at a time
	out.Section[2] = byte(length)                               //nolint:gosec // G115: a byte of it at a time
	out.Section[5] &^= 0x3e
	return out, true
}

// Seal gives a section its version and its checksum.
func Seal(section []byte, version byte) []byte {
	out := bytes.Clone(section)
	out[5] = out[5]&^0x3e | version&0x1f<<1
	return binary.BigEndian.AppendUint32(out, checksum(out))
}

// Payload is what a packet carries, nil for nothing.
func Payload(pkt []byte) []byte {
	body := pkt[4:]
	switch pkt[3] >> 4 & 3 {
	case 1:
		return body
	case 3:
		if n := 1 + int(body[0]); n < len(body) {
			return body[n:]
		}
	}
	return nil
}

// AppendPackets puts payload into packets of a PID, the first of which begins a
// unit. counter is the PID's continuity counter, which goes on.
func AppendPackets(out []byte, pid uint16, counter *byte, payload []byte) []byte {
	for first := true; first || len(payload) > 0; first = false {
		n := min(len(payload), 184)
		pkt := [4]byte{0x47, byte(pid >> 8 & 0x1f), byte(pid), 0x10 | *counter&0x0f} //nolint:gosec // G115: a byte of it at a time
		*counter++
		if first {
			pkt[1] |= 0x40
		}
		stuffing := 184 - n
		if stuffing > 0 {
			pkt[3] |= 0x20
		}
		out = append(out, pkt[:]...)
		if stuffing > 0 {
			out = append(out, byte(stuffing-1))
		}
		if stuffing > 1 {
			out = append(append(out, 0), bytes.Repeat([]byte{0xff}, stuffing-2)...)
		}
		out = append(out, payload[:n]...)
		payload = payload[n:]
	}
	return out
}

// PESTime is the presentation time in the header of a PES packet, in ticks of
// 90 kHz, -1 for none.
func PESTime(pes []byte) int64 {
	if len(pes) < 14 || pes[0] != 0 || pes[1] != 0 || pes[2] != 1 || pes[7]&0x80 == 0 {
		return -1
	}
	return pesTicks(pes[9:])
}

// PESDecodeTime is when a PES packet is decoded, which is its presentation time
// unless it says otherwise.
func PESDecodeTime(pes []byte) int64 {
	if at := PESTime(pes); at < 0 || pes[7]&0x40 == 0 || len(pes) < 19 {
		return at
	}
	return pesTicks(pes[14:])
}

func pesTicks(ts []byte) int64 {
	return int64(ts[0]>>1&0x07)<<30 | int64(ts[1])<<22 | int64(ts[2]>>1)<<15 | int64(ts[3])<<7 | int64(ts[4]>>1)
}
