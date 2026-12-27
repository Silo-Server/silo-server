package hls

import (
	"bytes"
	"context"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/Silo-Server/silo-server/internal/livetv"
)

// boundedRing is a ring that holds at most limit bytes and laps a slow
// reader, which livetvfake.Ring never does. A reader starts at the newest
// block that begins with a program association table, as the hub's ring
// starts at the newest program map and keyframe.
type boundedRing struct {
	limit int

	mu     sync.Mutex
	blocks [][]byte
	first  int64 // sequence number of blocks[0]
	size   int
	closed bool
	wake   chan struct{}
}

func newBoundedRing(limit int) *boundedRing {
	return &boundedRing{limit: limit, wake: make(chan struct{})}
}

func (r *boundedRing) WriteBlocks(p []byte) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.closed {
		return io.ErrClosedPipe
	}
	r.blocks = append(r.blocks, bytes.Clone(p))
	r.size += len(p)
	for r.size > r.limit && len(r.blocks) > 1 {
		r.size -= len(r.blocks[0])
		r.blocks = r.blocks[1:]
		r.first++
	}
	close(r.wake)
	r.wake = make(chan struct{})
	return nil
}

func (r *boundedRing) Reader() livetv.RingReader {
	r.mu.Lock()
	defer r.mu.Unlock()
	next := r.first + int64(len(r.blocks))
	for i := len(r.blocks) - 1; i >= 0; i-- {
		if startsWithPAT(r.blocks[i]) {
			next = r.first + int64(i)
			break
		}
	}
	return &boundedReader{ring: r, next: next}
}

func startsWithPAT(b []byte) bool {
	return len(b) >= 188 && b[0] == tsSync && b[1]&0x1F == 0 && b[2] == 0
}

func (r *boundedRing) Close() {
	r.mu.Lock()
	defer r.mu.Unlock()
	if !r.closed {
		r.closed = true
		close(r.wake)
	}
}

type boundedReader struct {
	ring   *boundedRing
	next   int64
	closed bool
}

func (b *boundedReader) Next(ctx context.Context) ([]byte, error) {
	for {
		r := b.ring
		r.mu.Lock()
		if b.next < r.first {
			b.next = r.first
			r.mu.Unlock()
			return nil, livetv.ErrRingLapped
		}
		if i := b.next - r.first; i < int64(len(r.blocks)) {
			block := r.blocks[i]
			b.next++
			r.mu.Unlock()
			return block, nil
		}
		closed, wake := r.closed, r.wake
		r.mu.Unlock()
		if closed {
			return nil, io.EOF
		}
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-wake:
		}
	}
}

func (b *boundedReader) Close() { b.closed = true }

// A synthetic transport stream: program tables, a clock, and padding on
// the elementary streams. It is enough for the packager's watcher and for
// the fake FFmpeg, which decodes nothing.

const (
	pidPAT       = 0
	tableIDPAT   = 0
	tableIDPMT   = 2
	testPMTPID   = 0x1000
	testVideoPID = 0x100
	testAudioPID = 0x101
)

type testStream struct {
	ptype uint8
	pid   uint16
	desc  []byte
}

func h264Program() []testStream {
	return []testStream{{ptype: 0x1B, pid: testVideoPID}, {ptype: 0x0F, pid: testAudioPID}}
}

func hevcProgram() []testStream {
	return []testStream{{ptype: 0x24, pid: testVideoPID}, {ptype: 0x0F, pid: testAudioPID}}
}

func tsPacket(pid uint16, pusi bool, af []byte, payload []byte) []byte {
	pkt := make([]byte, 188)
	pkt[0] = tsSync
	pkt[1] = byte(pid>>8) & 0x1F
	if pusi {
		pkt[1] |= 0x40
	}
	pkt[2] = byte(pid)
	i := 4
	switch {
	case af != nil:
		pkt[3] = 0x30
		pkt[4] = byte(len(af))
		copy(pkt[5:], af)
		i = 5 + len(af)
	default:
		pkt[3] = 0x10
	}
	n := copy(pkt[i:], payload)
	for j := i + n; j < 188; j++ {
		pkt[j] = 0xFF
	}
	return pkt
}

// psiPackets carries a section on pid, over as many packets as it takes.
func psiPackets(pid uint16, section []byte) []byte {
	data := append([]byte{0}, section...)
	var out []byte
	for first := true; len(data) > 0; first = false {
		n := min(len(data), 184)
		out = append(out, tsPacket(pid, first, nil, data[:n])...)
		data = data[n:]
	}
	return out
}

func patPacket() []byte {
	sec := []byte{tableIDPAT, 0xB0, 13, 0, 1, 0xC1, 0, 0, 0, 1, 0xE0 | byte(testPMTPID>>8), byte(testPMTPID & 0xFF), 0, 0, 0, 0}
	return psiPackets(pidPAT, sec)
}

func pmtPacket(streams []testStream) []byte {
	body := []byte{0, 1, 0xC1, 0, 0, 0xE0 | byte(testVideoPID>>8), byte(testVideoPID & 0xFF), 0xF0, 0}
	for _, s := range streams {
		body = append(body, s.ptype, 0xE0|byte(s.pid>>8), byte(s.pid), 0xF0|byte(len(s.desc)>>8), byte(len(s.desc)))
		body = append(body, s.desc...)
	}
	length := len(body) + 4
	sec := append([]byte{tableIDPMT, 0xB0 | byte(length>>8), byte(length)}, body...)
	return psiPackets(testPMTPID, append(sec, 0, 0, 0, 0))
}

func pcrPacket(pcr int64, discontinuity bool) []byte {
	flags := byte(0x10)
	if discontinuity {
		flags |= 0x80
	}
	af := []byte{flags, byte(pcr >> 25), byte(pcr >> 17), byte(pcr >> 9), byte(pcr >> 1), byte(pcr<<7) | 0x7E, 0}
	return tsPacket(testVideoPID, false, af, nil)
}

// tsSource writes a synthetic stream into a ring: blocks of 100 packets,
// each block a PAT, a PMT and a PCR packet followed by padding, the clock
// advancing by step per block.
type tsSource struct {
	streams []testStream
	pcr     int64
	step    int64
	// video is an access unit put in each block as one PES packet, after
	// the clock: none when nil.
	video []byte
	// audio is a whole audio packet put in each block after the video:
	// none when nil.
	audio []byte
}

func newTSSource() *tsSource {
	return &tsSource{streams: h264Program(), pcr: 1_000_000, step: pcrHz / 10}
}

// block is the next block; with discontinuity its clock jumps a minute
// ahead and says so, as a redialed upstream's does.
func (s *tsSource) block(discontinuity bool) []byte {
	if discontinuity {
		s.pcr += 60 * pcrHz
	}
	var b bytes.Buffer
	b.Write(patPacket())
	b.Write(pmtPacket(s.streams))
	b.Write(pcrPacket(s.pcr, discontinuity))
	if s.video != nil {
		pes := append([]byte{0, 0, 1, 0xE0, 0, 0, 0x80, 0, 0}, s.video...)
		b.Write(tsPacket(testVideoPID, true, nil, pes))
	}
	if s.audio != nil {
		b.Write(s.audio)
	}
	for b.Len() < 100*188 {
		b.Write(tsPacket(testVideoPID, false, nil, nil))
	}
	s.pcr += s.step
	return b.Bytes()
}

// The test binary stands in for FFmpeg when fakeEnv is set: it reads
// standard input 100 packets at a time and writes each read as a segment,
// with a playlist of the last ten, as FFmpeg's HLS muxer does. It records
// its pid in the file fakePIDsEnv names. fakeModeEnv changes what it does:
// "exit" fails at once, "stall" reads and writes nothing, "hang" does not
// even read, "exitonce" fails its first start only, "deadhw" hangs in every
// hardware encode, "slow" takes 150 ms a segment, "long" lists its third
// segment as 12 seconds, "sixes" does so with every third among segments of
// six, and "wider" makes segments of four seconds from its second start on.
// "tenths" lists each segment as the tenth of a second of input it holds,
// "late" too and takes 150 ms for it,
// "tires" does so from its twentieth on, and "room" while another fake runs.
// "heavy" converts HDR at half the speed while another fake runs, and all else
// fast.
// "wornhw" is a GPU that works for one start, and a CPU that is "late".
// "through" writes what it reads.
const (
	fakeEnv     = "SILO_HLS_TEST_FAKE_FFMPEG"
	fakePIDsEnv = "SILO_HLS_TEST_FAKE_PIDS"
	fakeModeEnv = "SILO_HLS_TEST_FAKE_MODE"
	// fakeLogEnv names a file the fake appends what it does to: its
	// starts, each segment it writes and how it ends, by pid.
	fakeLogEnv = "SILO_HLS_TEST_FAKE_LOG"
)

// fakeLogf appends a line to the fake's log, when the test asked for one.
func fakeLogf(format string, args ...any) {
	path := os.Getenv(fakeLogEnv)
	if path == "" {
		return
	}
	f, err := os.OpenFile(path, os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o600)
	if err != nil {
		return
	}
	defer func() { _ = f.Close() }()
	_, _ = fmt.Fprintf(f, "%s pid %d: %s\n", time.Now().Format("15:04:05.000"), os.Getpid(), fmt.Sprintf(format, args...))
}

func TestMain(m *testing.M) {
	if os.Getenv(fakeEnv) != "" {
		os.Exit(runFakeFFmpeg(os.Args[1:]))
	}
	os.Exit(m.Run())
}

func runFakeFFmpeg(args []string) int {
	out := args[len(args)-1]
	dir := filepath.Dir(out)
	stream := fakeStream{to: os.Stdout}
	fakeLogf("start, mode %q, writing %s", os.Getenv(fakeModeEnv), out)
	earlier, _ := os.ReadFile(os.Getenv(fakePIDsEnv))
	firstStart := len(bytes.TrimSpace(earlier)) == 0
	if f, err := os.OpenFile(os.Getenv(fakePIDsEnv), os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o600); err == nil {
		_, _ = fmt.Fprintln(f, os.Getpid())
		_ = f.Close()
	}
	switch os.Getenv(fakeModeEnv) {
	case "exit":
		fmt.Fprintln(os.Stderr, "Error opening input http://203.0.113.9/secret: Invalid data found when processing input")
		fmt.Fprintln(os.Stderr, "Invalid data found when processing input")
		return 1
	case "through":
		// What it reads is a stream FFmpeg could have written.
		_, _ = io.Copy(os.Stdout, os.Stdin)
		return 0
	case "stall":
		_, _ = io.Copy(io.Discard, os.Stdin)
		return 0
	case "hang":
		time.Sleep(time.Hour) //nolint:forbidigo // a packager that hangs, which the test kills
		return 0
	case "exitonce":
		if firstStart {
			fmt.Fprintln(os.Stderr, "No NVENC capable devices found")
			return 1
		}
	case "deadhw":
		if slices.Contains(args, "h264_nvenc") {
			time.Sleep(time.Hour) //nolint:forbidigo // an encode that hangs, which the test kills
		}
	case "wornhw":
		if slices.Contains(args, "h264_nvenc") && !firstStart {
			return 1
		}
	}
	mode := os.Getenv(fakeModeEnv)
	hdr := strings.Contains(strings.Join(args, " "), "setparams=color_primaries")
	buf := make([]byte, 100*188)
	for n := 1; ; n++ {
		read, err := io.ReadFull(os.Stdin, buf)
		if read == 0 {
			fakeLogf("input ended after %d segments: %v", n-1, err)
			if err == io.EOF || err == io.ErrUnexpectedEOF {
				return 0
			}
			return 1
		}
		if mode == "slow" || mode == "late" || (mode == "tires" && n > 20) || (mode == "room" && othersRun()) ||
			(mode == "wornhw" && !firstStart) {
			time.Sleep(150 * time.Millisecond) //nolint:forbidigo // a packager that takes its time
		}
		if mode == "heavy" && hdr && othersRun() {
			time.Sleep(200 * time.Millisecond) //nolint:forbidigo // as above
		}
		if out == ffmpegOutput {
			if err := stream.segment(buf[:read], fakeSeconds(mode, args, n, firstStart)); err != nil {
				return 1
			}
			fakeLogf("segment %d, %d bytes, read %v", n, read, err)
			continue
		}
		name := fmt.Sprintf("seg_%06d.ts", n)
		if err := os.WriteFile(filepath.Join(dir, name+".tmp"), buf[:read], 0o600); err != nil {
			return 1
		}
		if err := os.Rename(filepath.Join(dir, name+".tmp"), filepath.Join(dir, name)); err != nil {
			return 1
		}
		var b bytes.Buffer
		b.WriteString("#EXTM3U\n#EXT-X-TARGETDURATION:4\n")
		for i := max(1, n-9); i <= n; i++ {
			fmt.Fprintf(&b, "#EXTINF:%.6f,\n#EXT-X-PROGRAM-DATE-TIME:2026-12-07T10:00:%02d.000+0000\nseg_%06d.ts\n",
				fakeSeconds(mode, args, i, firstStart), i%60, i)
		}
		if err := os.WriteFile(out+".tmp", b.Bytes(), 0o600); err != nil {
			return 1
		}
		if err := os.Rename(out+".tmp", out); err != nil {
			fakeLogf("playlist after segment %d: %v", n, err)
			return 1
		}
		fakeLogf("segment %d, %d bytes, read %v", n, read, err)
	}
}

// tenthModes are the modes whose segments last a tenth of a second.
var tenthModes = []string{"tenths", "late", "tires", "room", "wornhw", "heavy"}

// fakeSeconds is how long the fake's n-th segment lasts: as long as -hls_time
// asks, or a cutter cuts at, unless its mode says otherwise.
func fakeSeconds(mode string, args []string, n int, firstStart bool) float64 {
	seconds := float64(copyCut)
	if at := slices.Index(args, "-hls_time"); at >= 0 && at+1 < len(args) {
		seconds, _ = strconv.ParseFloat(args[at+1], 64)
	}
	switch {
	case mode == "huge":
		seconds = 20000
	case mode == "sixes":
		seconds = 6
	case slices.Contains(tenthModes, mode):
		seconds = 0.1
	case mode == "wider" && !firstStart:
		seconds = 4
	}
	if (mode == "long" && n == 3) || (mode == "sixes" && n%3 == 0) {
		seconds = 12
	}
	return seconds
}

// fakeStream is the fake's output as FFmpeg writes a transport stream: each
// segment's input as it came, behind a keyframe that says when it is shown. The
// next one's keyframe follows at once, so a segment is over when it is written.
type fakeStream struct {
	to     io.Writer
	shown  int64
	tables []byte
}

func (s *fakeStream) segment(input []byte, seconds float64) error {
	// The program is the input's, as it is mapped.
	for off := 0; off+376 <= len(input); off += 188 {
		if startsWithPAT(input[off:]) {
			s.tables = bytes.Clone(input[off : off+376])
			break
		}
	}
	if s.tables == nil {
		s.tables = append(patPacket(), pmtPacket(h264Program())...)
	}
	var b bytes.Buffer
	if s.shown == 0 {
		s.shown = stampHz
		b.Write(s.tables)
		b.Write(fakeKeyframe(s.shown))
	}
	b.Write(input[:len(input)-len(input)%188])
	s.shown += int64(seconds * stampHz)
	b.Write(s.tables)
	b.Write(fakeKeyframe(s.shown))
	_, err := s.to.Write(b.Bytes())
	return err
}

// fakeKeyframe is the packet a keyframe begins with, with nothing of its picture.
func fakeKeyframe(shown int64) []byte {
	return tsPacket(testVideoPID, true, []byte{0x40}, pesHeader(shown, shown))
}

// pesHeader begins a picture's packet unit.
func pesHeader(shown, decoded int64) []byte {
	stamp := func(mark byte, t int64) []byte {
		t &= stampWrap - 1
		return []byte{mark<<4 | byte(t>>29)&0x0E | 1, byte(t >> 22), byte(t>>14) | 1, byte(t >> 7), byte(t<<1) | 1}
	}
	return slices.Concat([]byte{0, 0, 1, 0xE0, 0, 0, 0x80, 0xC0, 10}, stamp(3, shown), stamp(1, decoded))
}

// othersRun reports a fake that runs beside this one.
func othersRun() bool {
	pids, _ := os.ReadFile(os.Getenv(fakePIDsEnv))
	return slices.ContainsFunc(strings.Fields(string(pids)), func(field string) bool {
		pid, err := strconv.Atoi(field)
		if err != nil || pid == os.Getpid() {
			return false
		}
		process, err := os.FindProcess(pid)
		return err == nil && process.Signal(syscall.Signal(0)) == nil
	})
}

// fakeFFmpeg is the test binary set up as FFmpeg for one test.
type fakeFFmpeg struct {
	path string
	pids string
	log  string // what the fake did (fakeLogEnv)
}

func useFakeFFmpeg(t *testing.T, mode string) fakeFFmpeg {
	t.Helper()
	self, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	f := fakeFFmpeg{path: self, pids: filepath.Join(t.TempDir(), "pids")}
	t.Setenv(fakeEnv, "1")
	t.Setenv(fakePIDsEnv, f.pids)
	t.Setenv(fakeModeEnv, mode)
	if slices.Contains(tenthModes, mode) {
		old := cutEvery
		cutEvery = 0.1
		t.Cleanup(func() { cutEvery = old })
	}
	f.log = filepath.Join(t.TempDir(), "fake.log")
	t.Setenv(fakeLogEnv, f.log)
	return f
}

// lastPID is the pid the fake FFmpeg most recently started with.
func (f fakeFFmpeg) lastPID(t *testing.T) int {
	t.Helper()
	data, err := os.ReadFile(f.pids)
	if err != nil {
		t.Fatal(err)
	}
	fields := strings.Fields(string(data))
	pid, err := strconv.Atoi(fields[len(fields)-1])
	if err != nil {
		t.Fatal(err)
	}
	return pid
}

func (f fakeFFmpeg) starts() int {
	data, _ := os.ReadFile(f.pids)
	return len(strings.Fields(string(data)))
}

// testPackager is a packager on a fresh scratch, with fast restarts.
func testPackager(t *testing.T, ffmpeg string, budget int64) (*Packager, *Scratch) {
	t.Helper()
	oldBackoff, oldPoll, oldGap := restartBackoff, pollInterval, maxHoldGap
	restartBackoff = []time.Duration{0, 10 * time.Millisecond}
	pollInterval = 50 * time.Millisecond
	// The tests feed streams far faster than they play, which is a burst.
	maxHoldGap = 0
	t.Cleanup(func() { restartBackoff, pollInterval, maxHoldGap = oldBackoff, oldPoll, oldGap })
	scratch := NewScratch(filepath.Join(t.TempDir(), "scratch"), func(context.Context) int64 { return budget }, nil)
	if err := scratch.WipeOrphans(); err != nil {
		t.Fatal(err)
	}
	p := NewPackager(Config{FFmpegPath: func() string { return ffmpeg }, Scratch: scratch, Planner: NewPlanner()})
	t.Cleanup(func() {
		_ = p.Close(context.Background())
		_ = scratch.Close()
	})
	return p, scratch
}

// copyEdgeSegments is how many of a copy's segments, as the fake FFmpeg
// cuts them (copyCut seconds each), the live edge holds.
var copyEdgeSegments = int(liveEdge / (time.Duration(copyCut) * time.Second))

func copyPlan() livetv.RenditionPlan {
	return livetv.RenditionPlan{VideoCopy: true, VideoCodec: codecH264, AudioCodec: codecAAC, AudioChannels: 2, AudioBitrate: AudioBitrate}
}

// running is how many renditions a packager has.
func (p *Packager) running() int {
	p.mu.Lock()
	defer p.mu.Unlock()
	return len(p.renditions)
}

// dirOf is where the rendition writes, "" before the scratch is verified.
func (r *rendition) dirOf() string {
	inst := r.p.cfg.Scratch.instanceDir()
	if inst == "" {
		return ""
	}
	return filepath.Join(inst, r.req.IngestID, r.id)
}

// waitFor polls cond until it holds or the test's patience runs out.
func waitFor(t *testing.T, what string, cond func() bool) {
	t.Helper()
	waitForWithin(t, 20*time.Second, what, cond)
}

// waitForWithin is waitFor with a deadline of its own, for a wait that a
// loaded machine can make long.
func waitForWithin(t *testing.T, patience time.Duration, what string, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(patience)
	for !cond() {
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting for %s", what)
		}
		time.Sleep(20 * time.Millisecond) //nolint:forbidigo // the poll interval of a wait on observable state
	}
}

func waitDone(t *testing.T, r livetv.Rendition) {
	t.Helper()
	select {
	case <-r.Done():
	case <-time.After(20 * time.Second):
		t.Fatal("the rendition did not end")
	}
}

func requireGone(t *testing.T, path string) {
	t.Helper()
	if _, err := os.Stat(path); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("%s is still there (%v)", path, err)
	}
}

// Sequence parameter sets of a 16x16 baseline stream: one of frames only,
// one that may code fields.
var (
	spsFrames = []byte{0, 0, 0, 1, 0x67, 0x42, 0x00, 0x1E, 0xF4, 0xF0}
	spsFields = []byte{0, 0, 0, 1, 0x67, 0x42, 0x00, 0x1E, 0xF4, 0xD0}
)

// h264AccessUnit is a delimiter, a sequence parameter set, a picture
// parameter set, an SEI recovery point when recovery, and one slice: IDR
// when idr.
func h264AccessUnit(sps []byte, idr, recovery bool) []byte {
	au := []byte{0, 0, 0, 1, 0x09, 0xF0}
	au = append(au, sps...)
	au = append(au, 0, 0, 1, 0x68, 0xCE, 0x38, 0x80)
	if recovery {
		au = append(au, 0, 0, 1, 0x06, 0x06, 0x01, 0x84, 0x80)
	}
	if idr {
		return append(au, 0, 0, 1, 0x65, 0x88, 0x80)
	}
	return append(au, 0, 0, 1, 0x41, 0x9A, 0x00)
}

// Parameter sets from x265: 640 by 360 at 25 pictures a second in Main 10.
const (
	hevcTestVPS = "40010c01ffff02200000030090000003000003003f959409"
	hevcTestPPS = "4401c073c189"
	hevcTestSPS = "42010102200000030090000003000003003fa005020171f2b6595952930bc05a848704820000030002000003003210"
)

// hevcAccessUnit is the units given, in hexadecimal, and one IDR slice.
func hevcAccessUnit(t *testing.T, units ...string) (au []byte) {
	t.Helper()
	for _, unit := range append(units, "2601af15") {
		raw, err := hex.DecodeString(unit)
		if err != nil {
			t.Fatal(err)
		}
		au = append(append(au, 0, 0, 1), raw...)
	}
	return au
}
