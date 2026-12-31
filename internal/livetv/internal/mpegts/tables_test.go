package mpegts

import (
	"encoding/binary"
	"slices"
	"testing"

	"github.com/Silo-Server/silo-server/internal/livetv"
)

// tablePacket is one packet of a section on pid, its checksum added.
func tablePacket(pid uint16, sec []byte) []byte {
	pkt := slices.Repeat([]byte{0xFF}, livetv.TSPacketBytes)
	pkt[0], pkt[1], pkt[2], pkt[3], pkt[4] = 0x47, 0x40|byte(pid>>8), byte(pid), 0x10, 0
	copy(pkt[5:], binary.BigEndian.AppendUint32(sec, checksum(sec)))
	return pkt
}

// Damage on a weak signal changes no tracks: a table whose checksum is wrong,
// or whose packet the receiver flagged, is passed over. A muxer that writes a
// wrong checksum every time is still read.
func TestTablesPassOverDamage(t *testing.T) {
	const pmtPID = 0x1000
	pat := tablePacket(0, []byte{0, 0xB0, 13, 0, 1, 0xC1, 0, 0, 0, 1, 0xE0 | pmtPID>>8, pmtPID & 0xFF})
	pmt := func(audio byte) []byte {
		return tablePacket(pmtPID, []byte{2, 0xB0, 23, 0, 1, 0xC1, 0, 0, 0xE1, 0, 0xF0, 0, 0x1B, 0xE1, 0, 0xF0, 0, audio, 0xE1, 1, 0xF0, 0})
	}
	var tables Tables
	read := func(pkt []byte) string {
		tables.Read(uint16(pkt[1]&0x1F)<<8|uint16(pkt[2]), true, pkt, pkt[4:])
		return tables.Current.Audio.Codec
	}
	damaged := pmt(0x0F)
	damaged[5+17] = 0x81 // the audio's stream type
	flagged := pmt(0x81)
	flagged[1] |= 0x80
	read(pat)
	for i, step := range []struct {
		pkt  []byte
		want string
	}{{damaged, ""}, {pmt(0x0F), "aac"}, {flagged, "aac"}, {damaged, "aac"}, {damaged, "ac3"}} {
		if got := read(step.pkt); got != step.want {
			t.Errorf("map %d: audio %q, want %q", i, got, step.want)
		}
	}
	// A section as FFmpeg writes it.
	if got := checksum([]byte{0, 0xB0, 0x0D, 0, 1, 0xC1, 0, 0, 0, 1, 0xF0, 0}); got != 0x2AB104B2 {
		t.Errorf("checksum %08X", got)
	}
}

// A map is given audio from the section that was read, not from a broken one that
// came behind it in the same packet.
func TestAudioMapPassesOverABrokenSection(t *testing.T) {
	const pmtPID = 0x1000
	pmt := tablePacket(pmtPID, []byte{2, 0xB0, 18, 0, 1, 0xC1, 0, 0, 0xE1, 0, 0xF0, 0, 0x1B, 0xE1, 0, 0xF0, 0})
	copy(pmt[5+21:], []byte{2, 0xB0, 3, 0, 1, 0xC1})
	var tables Tables
	for _, pkt := range [][]byte{tablePacket(0, []byte{0, 0xB0, 13, 0, 1, 0xC1, 0, 0, 0, 1, 0xE0 | pmtPID>>8, pmtPID & 0xFF}), pmt} {
		tables.Read(uint16(pkt[1]&0x1F)<<8|uint16(pkt[2]), true, pkt, pkt[4:])
	}
	given, ok := tables.WithAudio(Stream{Type: ADTS}, 0x100)
	if _, list := entries(Seal(given.Section, 1)); !ok || given.PID != 0x101 || len(list) != 2 || list[1].pid != 0x101 {
		t.Errorf("map %+v, %v, streams %+v", given, ok, list)
	}
}

func TestClassifyPrivateStreamsByDescriptor(t *testing.T) {
	for _, tc := range []struct {
		descriptors []byte
		kind        esKind
		codec       string
	}{
		{[]byte{0x6A, 1, 0}, esAudio, "ac3"},
		{[]byte{0x7A, 1, 0}, esAudio, "eac3"},
		{[]byte{0x7F, 1, 0x15}, esAudio, "ac4"},
		{[]byte{0x59, 8, 0, 0, 0, 0, 0, 0, 0, 0}, esOther, ""},
		{[]byte{0x6A, 200}, esOther, ""}, // a descriptor longer than the loop
		{[]byte{0x05, 4, 'A', 'C', '-', '3'}, esAudio, "ac3"},
		{[]byte{0x05, 4, 'O', 'p', 'u', 's'}, esAudio, "opus"},
		{[]byte{0x05, 4, 'D', 'T', 'S', '2'}, esAudio, "dts"},
		{[]byte{0x7B, 0}, esAudio, "dts"},
		{[]byte{0x05, 4, 'K', 'L', 'V', 'A'}, esOther, ""},
	} {
		kind, codec := classify(0x06, tc.descriptors)
		if kind != tc.kind || codec != tc.codec {
			t.Fatalf("% x: %d %q", tc.descriptors, kind, codec)
		}
	}
}
