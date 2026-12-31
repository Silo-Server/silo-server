// Package mpegts reads the program tables and video headers used by the
// live probe, ring and packager.
package mpegts

import (
	"encoding/binary"
	"slices"

	"github.com/Silo-Server/silo-server/internal/livetv"
)

// ADTS is the stream type for AAC with ADTS framing.
const ADTS = 0x0f

// Track is the first video or audio stream in the selected program.
type Track struct {
	PID   uint16
	Type  byte
	Codec string
}

// Program describes the current program's selected tracks. Number is zero
// until a current PMT for the program named in the PAT has arrived.
type Program struct {
	Number, PCRPID uint16
	Video, Audio   Track
	Encrypted      bool
	// Others reports that the PAT names more programs than this one.
	Others bool
}

// SameStreams ignores the clock and tracks the player does not receive.
func (p Program) SameStreams(q Program) bool {
	return p.Number == q.Number && p.Video == q.Video && p.Audio == q.Audio && p.Encrypted == q.Encrypted
}

// Update carries forward header facts only for tracks still in the map.
// A new AAC track, for example, cannot inherit the old one's LC profile.
func (p Program) Update(info livetv.StreamInfo) livetv.StreamInfo {
	if info.ProgramNumber != p.Number || info.VideoPID != p.Video.PID || info.VideoCodec != p.Video.Codec {
		info.VideoPID, info.VideoCodec = p.Video.PID, p.Video.Codec
		info.Width, info.Height, info.FrameRate, info.Interlaced = 0, 0, 0, false
		info.VideoProfile, info.VideoLevel, info.BitDepth, info.Chroma, info.Captions = "", 0, 0, "", livetv.CaptionServices{}
		info.DynamicRange = ""
	}
	if info.ProgramNumber != p.Number || info.AudioPID != p.Audio.PID || info.AudioCodec != p.Audio.Codec || info.AudioType != p.Audio.Type {
		info.AudioPID, info.AudioCodec, info.AudioType = p.Audio.PID, p.Audio.Codec, p.Audio.Type
		info.AudioProfile, info.AudioCoreProfile, info.AudioChannels, info.AudioSampleRate = "", "", 0, 0
	}
	info.ProgramNumber, info.OtherPrograms = p.Number, p.Others
	return info
}

// Tables assembles sections only on the PAT and the first program's map
// PID. It retains the packets of each current table for a decoder joining
// the stream later.
type Tables struct {
	Current        Program
	number, pmtPID uint16
	others         bool
	pat, pmt       section
	head           []byte
	// program is the section Current was read from.
	program []byte
}

// Read consumes a PAT or PMT packet and returns true for those PIDs, even
// when the section is incomplete or only announces a future version, and for
// a packet the receiver flagged as damaged (transport_error_indicator), which
// it does not read.
func (t *Tables) Read(pid uint16, start bool, pkt, body []byte) bool {
	if pkt[1]&0x80 != 0 {
		return pid == 0 || pid == t.pmtPID
	}
	switch pid {
	case 0:
		t.pat.read(start, pkt, body, t.readPAT)
	case t.pmtPID:
		t.pmt.read(start, pkt, body, t.readPMT)
	default:
		return false
	}
	return true
}

// Head returns immutable packets for the current program.
func (t *Tables) Head() []byte {
	if t.head == nil && t.Current.Number != 0 {
		t.head = slices.Concat(t.pat.last, t.pmt.last)
	}
	return t.head
}

// A PAT can have more than one section. The first program is in section
// zero. Ignore the network information entry (program number zero).
func (t *Tables) readPAT(sec, packets []byte) {
	if len(sec) < 12 || sec[0] != 0 || sec[6] != 0 || !t.pat.intact(sec) {
		return
	}
	for i := 8; i+4 <= len(sec)-4; i += 4 {
		number := binary.BigEndian.Uint16(sec[i:])
		pid := binary.BigEndian.Uint16(sec[i+2:]) & 0x1fff
		if number == 0 || pid == 0 || pid == 0x1fff {
			continue
		}
		if number != t.number || pid != t.pmtPID {
			t.number, t.pmtPID = number, pid
			t.Current, t.pmt, t.head = Program{}, section{}, nil
		}
		// A second section, or another program in this one.
		t.others = sec[7] > 0
		for j := i + 4; j+4 <= len(sec)-4; j += 4 {
			t.others = t.others || binary.BigEndian.Uint16(sec[j:]) != 0
		}
		t.Current.Others = t.others && t.Current.Number != 0
		if t.pat.keep(packets) {
			t.head = nil
		}
		return
	}
}

func (t *Tables) readPMT(sec, packets []byte) {
	if len(sec) < 16 || sec[0] != 2 || binary.BigEndian.Uint16(sec[3:]) != t.number || !t.pmt.intact(sec) {
		return
	}
	end := len(sec) - 4 // CRC
	i := 12 + int(binary.BigEndian.Uint16(sec[10:])&0xfff)
	if i > end {
		return
	}
	p := Program{Number: t.number, Others: t.others, PCRPID: binary.BigEndian.Uint16(sec[8:]) & 0x1fff, Encrypted: conditionalAccess(sec[12:i])}
	for i < end {
		if i+5 > end {
			return
		}
		next := i + 5 + int(binary.BigEndian.Uint16(sec[i+3:])&0xfff)
		if next > end {
			return
		}
		descs := sec[i+5 : next]
		p.Encrypted = p.Encrypted || conditionalAccess(descs)
		kind, codec := classify(sec[i], descs)
		track := Track{PID: binary.BigEndian.Uint16(sec[i+1:]) & 0x1fff, Type: sec[i], Codec: codec}
		switch {
		case kind == esVideo && p.Video.Codec == "":
			p.Video = track
		case kind == esAudio && p.Audio.Codec == "":
			p.Audio = track
		}
		i = next
	}
	t.Current = p
	t.program = append(t.program[:0], sec...)
	if t.pmt.keep(packets) {
		t.head = nil
	}
}

func conditionalAccess(descs []byte) bool {
	for len(descs) >= 2 && 2+int(descs[1]) <= len(descs) {
		if descs[0] == 0x09 {
			return true
		}
		descs = descs[2+int(descs[1]):]
	}
	return false
}

// section bounds both a section and the packets carrying it. A large
// adaptation field can leave a packet with very little payload.
type section struct {
	data, packets []byte
	last          []byte
	// suspect is the last table whose checksum was wrong (intact).
	suspect []byte
}

const maxSection = 4096

// A payload unit start can finish an earlier section before its pointer,
// then carry several sections followed by stuffing.
func (s *section) read(start bool, pkt, body []byte, whole func([]byte, []byte)) {
	if start {
		if len(body) == 0 || int(body[0])+1 > len(body) {
			s.reset()
			return
		}
		offset := 1 + int(body[0])
		if len(s.data) != 0 && offset > 1 {
			s.extend(pkt, body[1:offset], whole)
		}
		s.reset()
		body = body[offset:]
	} else if len(s.data) == 0 {
		return
	}
	for len(body) > 0 && (len(s.data) != 0 || body[0] != 0xff) {
		body = s.extend(pkt, body, whole)
	}
}

func (s *section) reset() {
	s.data, s.packets = s.data[:0], s.packets[:0]
}

func (s *section) extend(pkt, body []byte, whole func([]byte, []byte)) []byte {
	if len(s.packets)+len(pkt) > maxSection {
		s.reset()
		return nil
	}
	s.packets = append(s.packets, pkt...)
	if len(s.data) < 3 {
		n := min(3-len(s.data), len(body))
		s.data, body = append(s.data, body[:n]...), body[n:]
		if len(s.data) < 3 {
			return nil
		}
	}
	total := 3 + int(binary.BigEndian.Uint16(s.data[1:])&0xfff)
	if total > maxSection {
		s.reset()
		return nil
	}
	n := min(total-len(s.data), len(body))
	s.data = append(s.data, body[:n]...)
	if len(s.data) != total {
		return nil
	}
	// current_next_indicator is checked here, before updating either
	// the program or the packets given to the next reader.
	if total > 5 && s.data[5]&1 != 0 {
		whole(s.data, s.packets)
	}
	s.reset()
	return body[n:]
}

// intact reports a table that arrived as it was sent. One with a wrong
// checksum was damaged on its way, and is passed over, unless it comes twice
// running just the same: then its muxer writes wrong checksums. One that
// leaves zeros there writes none.
func (s *section) intact(sec []byte) bool {
	n := len(sec) - 4
	if sum := binary.BigEndian.Uint32(sec[n:]); sum == 0 || sum == checksum(sec[:n]) {
		s.suspect = s.suspect[:0]
		return true
	}
	if slices.Equal(s.suspect, sec) {
		return true
	}
	s.suspect = append(s.suspect[:0], sec...)
	return false
}

// checksum is a section's CRC-32 as MPEG-2 has it: most significant bit
// first, which hash/crc32 does not do.
func checksum(b []byte) uint32 {
	crc := ^uint32(0)
	for _, c := range b {
		crc ^= uint32(c) << 24
		for range 8 {
			if crc&(1<<31) != 0 {
				crc = crc<<1 ^ 0x04C11DB7
			} else {
				crc <<= 1
			}
		}
	}
	return crc
}

// Ignore continuity counters when reusing an identical table.
func (s *section) keep(packets []byte) bool {
	if len(s.last) == len(packets) {
		equal := true
		for i, b := range packets {
			if b != s.last[i] && (i%livetv.TSPacketBytes != 3 || b&0xf0 != s.last[i]&0xf0) {
				equal = false
				break
			}
		}
		if equal {
			return false
		}
	}
	s.last = append(s.last[:0], packets...)
	return true
}

// esKind is what an elementary stream is to the packager.
type esKind uint8

const (
	esOther esKind = iota
	esVideo
	esAudio
)

const (
	codecAC3  = "ac3"
	codecEAC3 = "eac3"
	codecDTS  = "dts"
)

// registeredAudio is the audio a registration descriptor names on a private
// stream, as FFmpeg's demuxer maps it.
var registeredAudio = map[string]string{
	"AC-3": codecAC3, "EAC3": codecEAC3, "AC-4": "ac4",
	"DTS1": codecDTS, "DTS2": codecDTS, "DTS3": codecDTS,
	"Opus": "opus", "BSSD": "s302m",
}

// classify names a stream type, with its descriptors for the private type
// 0x06 that DVB uses for AC-3, E-AC-3, AAC, DTS, AC-4 and the audio a
// registration descriptor names, so the first audio stream is the one
// FFmpeg maps.
func classify(ptype uint8, descriptors []byte) (esKind, string) {
	switch ptype {
	case 0x01:
		return esVideo, "mpeg1video"
	case 0x02:
		return esVideo, "mpeg2video"
	case 0x1B:
		return esVideo, "h264"
	case 0x24:
		return esVideo, "hevc"
	case 0x10:
		return esVideo, "mpeg4"
	case 0xEA:
		return esVideo, "vc1"
	case 0x33:
		return esVideo, "vvc"
	case 0xd1:
		return esVideo, "dirac"
	case 0x42:
		return esVideo, "cavs"
	case 0x03, 0x04:
		return esAudio, "mp2"
	case ADTS:
		return esAudio, "aac"
	case 0x11:
		return esAudio, "aac_latm"
	case 0x81:
		return esAudio, codecAC3
	case 0x87:
		return esAudio, codecEAC3
	case 0x06:
		for d := descriptors; len(d) >= 2 && len(d) >= 2+int(d[1]); d = d[2+int(d[1]):] {
			switch d[0] {
			case 0x6A:
				return esAudio, codecAC3
			case 0x7A:
				return esAudio, codecEAC3
			case 0x7C:
				// AAC whose framing the probe does not read: never the
				// ADTS AAC a copy is planned for.
				return esAudio, "aac"
			case 0x7B:
				return esAudio, codecDTS
			case 0x7F: // extension descriptor: AC-4 is tag extension 0x15
				if d[1] >= 1 && d[2] == 0x15 {
					return esAudio, "ac4"
				}
			case 0x05: // registration: a format identifier FFmpeg reads too
				if d[1] >= 4 {
					if string(d[2:6]) == "HEVC" {
						return esVideo, "hevc"
					}
					if codec, ok := registeredAudio[string(d[2:6])]; ok {
						return esAudio, codec
					}
				}
			}
		}
	}
	return esOther, ""
}
