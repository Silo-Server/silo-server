package playback

import (
	"bytes"
	"context"
	"errors"
	"io"
	"os"
	"path/filepath"
	"testing"
)

// tsPacket builds one 188-byte packet: an adaptation field (after its length
// byte) when af isn't nil, then payload, padded with stuffing.
func tsPacket(pid uint16, pusi bool, af, payload []byte) []byte {
	p := []byte{mpegtsSyncByte, byte(pid >> 8 & 0x1F), byte(pid), 0x10}
	if pusi {
		p[1] |= 0x40
	}
	if af != nil {
		p[3] |= 0x20
		stuffing := mpegtsPacketSize - 5 - len(af) - len(payload)
		p = append(p, byte(len(af)+stuffing))
		p = append(p, af...)
		p = append(p, bytes.Repeat([]byte{0xFF}, stuffing)...)
	}
	p = append(p, payload...)
	return append(p, bytes.Repeat([]byte{0xFF}, mpegtsPacketSize-len(p))...)
}

func tsSection(tableID byte, body []byte) []byte {
	n := len(body) + 4 // CRC, which nothing here checks
	s := append([]byte{0, tableID, 0xB0 | byte(n>>8), byte(n)}, body...)
	return append(s, 0, 0, 0, 0)
}

func tsTimestamp(prefix byte, v int64) []byte {
	b := make([]byte, 5)
	b[0] = prefix << 4
	putMPEGTSTimestamp(b, v)
	return b
}

func tsPCR(base int64) []byte {
	a := []byte{0x50, 0, 0, 0, 0, 0x7E, 0x2A} // random access, PCR; extension 42
	a[1], a[2], a[3], a[4] = byte(base>>25), byte(base>>17), byte(base>>9), byte(base>>1)
	a[5] |= byte(base&1) << 7
	return a
}

// tsGroup is a small group the way FFmpeg writes one: PAT, PMT (H.264 on
// 0x100, AAC on 0x101), the keyframe's PES with the PCR, its continuation, and
// an audio PES with only a PTS.
func tsGroup(videoPTS, videoDTS, pcr, audioPTS int64) []byte {
	pat := tsPacket(0, true, nil, tsSection(0x00, []byte{0, 1, 0xC1, 0, 0, 0, 1, 0xF0, 0x00}))
	pmt := tsPacket(0x1000, true, nil, tsSection(0x02, []byte{0, 1, 0xC1, 0, 0, 0xE1, 0x00, 0xF0, 0,
		mpegtsStreamTypeH264, 0xE1, 0x00, 0xF0, 0, 0x0F, 0xE1, 0x01, 0xF0, 0}))
	videoPES := append([]byte{0, 0, 1, 0xE0, 0, 0, 0x80, 0xC0, 10}, tsTimestamp(3, videoPTS)...)
	videoPES = append(videoPES, tsTimestamp(1, videoDTS)...)
	videoPES = append(videoPES, 0, 0, 0, 1, 0x09, 0xF0)
	// A continuation whose payload happens to start like a PES.
	more := tsPacket(0x100, false, nil, []byte{0, 0, 1, 0xE0, 0, 0, 0x80, 0xC0, 10, 0x31, 0, 1, 0, 1})
	audioPES := append([]byte{0, 0, 1, 0xC0, 0, 0, 0x80, 0x80, 5}, tsTimestamp(2, audioPTS)...)
	var g []byte
	for _, p := range [][]byte{pat, pmt, tsPacket(0x100, true, tsPCR(pcr), videoPES), more, tsPacket(0x101, true, nil, audioPES)} {
		g = append(g, p...)
	}
	return g
}

// A group's start is its first video PES's PTS less the muxer's 10 s, and a
// shift moves every PTS, DTS and PCR together, through the 33-bit wrap and
// back, and nothing else.
func TestMPEGTSGroupsStartAndShift(t *testing.T) {
	const offset = HLSMPEGTSTimestampOffset90k
	group := tsGroup(offset+7470, offset, offset-450_000, offset+7020)
	reader := mpegtsGroups.newReader("")
	at, err := reader.start(group)
	if err != nil || at != 0.083 {
		t.Fatalf("start = %v, %v; want 0.083s", at, err)
	}

	// A source's clock runs past 2^32 ticks, about 13 hours, well before it
	// wraps.
	late := tsGroup(offset+1<<32+7470, offset+1<<32, offset+1<<32-450_000, offset+1<<32+7020)
	if at, err := reader.start(late); err != nil || at != float64(1<<32+7470)/90_000 {
		t.Fatalf("start past 2^32 ticks = %v, %v", at, err)
	}

	// Past the wrap: the shift brings every clock back down to near zero.
	shift := float64(mpegtsClockWrap-offset+900) / 90_000
	shifted := append([]byte(nil), group...)
	if err := shiftMPEGTS(shifted, int64(shift*90_000)); err != nil {
		t.Fatal(err)
	}
	want := tsGroup(7470+900, 900, mpegtsClockWrap-450_000+900, 7020+900)
	if !bytes.Equal(shifted, want) {
		t.Fatal("shifted groups don't match the groups written at the shifted times")
	}
	if err := shiftMPEGTS(shifted, -int64(shift*90_000)); err != nil || !bytes.Equal(shifted, group) {
		t.Fatalf("shifting back = %v; want the original group", err)
	}

	for name, bad := range map[string][]byte{
		"partial packet": group[:len(group)-1],
		"lost sync":      append([]byte{0}, group[1:]...),
	} {
		if err := reader.join(io.Discard, [][]byte{bad}, 0); !errors.Is(err, errMPEGTS) {
			t.Fatalf("%s: join err = %v, want errMPEGTS", name, err)
		}
	}
	noVideo := append(append([]byte(nil), group[:2*mpegtsPacketSize]...), group[4*mpegtsPacketSize:]...)
	noVideo[mpegtsPacketSize+17] = 0x06 // the PMT's video stream becomes private data
	if _, err := reader.start(noVideo); !errors.Is(err, errMPEGTS) {
		t.Fatalf("start without H.264 or HEVC = %v, want errMPEGTS", err)
	}
}

// The VOD playlist a planned MPEG-TS copy serves: version 3, no
// initialization map, .ts segments, every segment listed and an end tag.
func TestPlannedMPEGTSPlaylist(t *testing.T) {
	plan := &copySegmentPlan{durations: []float64{2.6, 4.4, 0.4, 1.6, 1.0}, mpegts: true}
	opts := plannedOpts()
	opts.CopyVideoMPEGTS = true
	got := plan.manifest(opts, "segment/", "token=abc")
	want, err := os.ReadFile(filepath.Join("testdata", "keyframe_plan", "mpegts_vod.m3u8"))
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(got, want) {
		t.Fatalf("playlist:\n%s\nwant:\n%s", got, want)
	}
}

// The playlist has no discontinuities. Check the stream as the player sees
// it, including both joins around a single segment replaced after a seek.
func checkTransportContinuity(t *testing.T, stream []byte) {
	t.Helper()
	last := map[uint16]byte{}
	for off := 0; off < len(stream); off += mpegtsPacketSize {
		p := stream[off : off+mpegtsPacketSize]
		pid := uint16(p[1]&31)<<8 | uint16(p[2])
		if pid == 0x1fff {
			continue
		}
		cc := p[3] & 15
		if want, ok := last[pid]; ok {
			if p[3]&0x10 != 0 {
				want = (want + 1) & 15
			}
			if cc != want {
				t.Fatalf("packet %d, PID %d: continuity counter %d, want %d", off/mpegtsPacketSize, pid, cc, want)
			}
		}
		last[pid] = cc
	}
}

// A continuation can start with an Annex B prefix that looks like a PES
// header. All its bytes are available for splitting, even in a short group.
func TestContinuityPaddingPreservesShortPES(t *testing.T) {
	start := tsGroup(9000, 8000, 7000, 6000)[2*mpegtsPacketSize : 3*mpegtsPacketSize]
	payload := []byte{0, 0, 1, 0xe0, 0, 0, 0x80, 0xc0, 10, 1, 2, 3, 4, 5, 6, 7, 8, 9, 10, 11}
	tail := tsPacket(0x100, false, []byte{0}, payload)
	var joined bytes.Buffer
	err := (mpegtsGroupReader{}).join(&joined, [][]byte{start, tail}, 0)
	if err != nil {
		t.Fatal(err)
	}
	var got []byte
	err = mpegtsPackets(joined.Bytes(), func(p mpegtsPacket) (bool, error) {
		if !p.pusi {
			got = append(got, p.payload...)
		}
		return false, nil
	})
	if err != nil || !bytes.Equal(got, payload) {
		t.Fatalf("continuation payload = %x, %v, want %x", got, err, payload)
	}
}

type cancelTSWriter struct{ cancel context.CancelFunc }

func (w cancelTSWriter) Write(p []byte) (int, error) {
	w.cancel()
	return len(p), nil
}

// A seek can cancel the run while joining a large group. Stop reading it
// after cancellation even if there is no next group to check.
func TestMPEGTSJoinCanceledDuringGroup(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	path := filepath.Join(t.TempDir(), "group.ts")
	data := bytes.Repeat(tsGroup(9000, 8000, 7000, 6000), 512)
	if err := os.WriteFile(path, data, 0o600); err != nil {
		t.Fatal(err)
	}
	info, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	run := copyGroupRun{reader: mpegtsGroupReader{}, canceled: ctx.Done()}
	files := []copyGroupFile{{path: path, info: info}}
	if err := run.joinGroups(cancelTSWriter{cancel}, files, nil); !errors.Is(err, context.Canceled) {
		t.Fatalf("canceled join: got %v, want context.Canceled", err)
	}
}

// All input counters stay at zero, but each PID already has a multiple of
// 16 payload packets. A join using the first and last counters alone would
// repeat or split each PID 15 times and leave bytes past the corrected end.
func TestMPEGTSJoinCounterReset(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "group.ts")
	data := bytes.Repeat(tsGroup(9000, 8000, 7000, 6000), 128)
	if err := os.WriteFile(path, data, 0o600); err != nil {
		t.Fatal(err)
	}
	info, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	group := copyGroupFile{path: path, info: info}
	var hint mpegtsHint
	if err := group.lastCounters(&hint.last); err != nil {
		t.Fatal(err)
	}
	// The corrected segment fits exactly. A speculative overrun would
	// fail the write before the assembler can retry it.
	var first bytes.Buffer
	err = writeMPEGTSPackets(&first, packetBlocks(data), 0, len(data), mpegtsPadding{}, &hint)
	if !errors.Is(err, errMPEGTSCounters) || first.Len() > len(data) {
		t.Fatalf("first pass wrote %d of %d bytes, error %v", first.Len(), len(data), err)
	}

	f, err := os.CreateTemp(dir, "segment")
	if err != nil {
		t.Fatal(err)
	}
	run := copyGroupRun{reader: mpegtsGroupReader{}}
	files := []copyGroupFile{group}
	if err := errors.Join(run.joinGroups(f, files, nil), f.Close()); err != nil {
		t.Fatal(err)
	}
	got, err := os.ReadFile(f.Name())
	if err != nil || len(got) != len(data) {
		t.Fatalf("joined %d bytes, %v, want %d", len(got), err, len(data))
	}
	checkTransportContinuity(t, got)
}
