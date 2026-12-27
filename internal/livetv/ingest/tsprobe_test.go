package ingest

import (
	"bytes"
	"context"
	"encoding/hex"
	"errors"
	"io"
	"math"
	"math/rand/v2"
	"slices"
	"strings"
	"testing"
	"testing/iotest"
	"testing/synctest"
	"time"

	"github.com/Silo-Server/silo-server/internal/livetv"
	"github.com/Silo-Server/silo-server/internal/livetv/internal/mpegts"
)

func TestProbeReadsStreamInfo(t *testing.T) {
	ac3 := []byte{descAC3, 1, 0}
	for name, tc := range map[string]struct {
		spec tsStreamSpec
		want livetv.StreamInfo
	}{
		"h264 interlaced with captions": {
			tsStreamSpec{videoType: streamH264, audioType: streamADTS, sps: spsInterlaced1080(), captions: true, lead: []byte("junk before sync")},
			livetv.StreamInfo{VideoCodec: "h264", AudioCodec: "aac", Width: 1920, Height: 1080, Interlaced: true, FrameRate: 30000.0 / 1001, Captions: livetv.CaptionServices{CEA608: 1},
				BitDepth: 8, Chroma: livetv.Chroma420, VideoProfile: "main", VideoLevel: 40},
		},
		"h264 high progressive": {
			tsStreamSpec{videoType: streamH264, audioType: streamATSCAC3, sps: spsProgressive720()},
			livetv.StreamInfo{VideoCodec: "h264", AudioCodec: "ac3", Width: 1280, Height: 720, BitDepth: 8, Chroma: livetv.Chroma420,
				VideoProfile: "high", VideoLevel: 31},
		},
		"mpeg2 with private ac3": {
			tsStreamSpec{videoType: streamMPEG2Video, audioType: streamPrivate, audioDesc: ac3, mpeg2: true, captions: true},
			livetv.StreamInfo{VideoCodec: "mpeg2video", AudioCodec: "ac3", Width: 720, Height: 480, Interlaced: true, FrameRate: 30000.0 / 1001, Captions: livetv.CaptionServices{CEA608: 1},
				BitDepth: 8, Chroma: livetv.Chroma420},
		},
	} {
		t.Run(name, func(t *testing.T) {
			p, err := probeStream(t.Context(), bytes.NewReader(makeTS(tc.spec)))
			if err != nil {
				t.Fatal(err)
			}
			tc.want.ProgramNumber, tc.want.VideoPID, tc.want.AudioPID = 1, testVideoPID, testAudioPID
			tc.want.AudioType = tc.spec.audioType
			if p.info != tc.want {
				t.Errorf("info %+v, want %+v", p.info, tc.want)
			}
			if len(p.buffered) == 0 || p.buffered[0] != tsSync {
				t.Errorf("the bytes read are given back from the first sync byte")
			}
		})
	}
}

// A source that answers with a page or a message instead of a stream (a
// channel off the air, an account at its limit) is a source that cannot be
// reached for now, not a stream of a kind the server cannot play: nothing
// is marked, and the feeder tries again.
func TestProbeTakesADocumentForAnOutage(t *testing.T) {
	for name, body := range map[string][]byte{
		"html":  []byte("<html><body>Too many connections</body></html>"),
		"page":  []byte("\r\n  <!DOCTYPE html><html><head><title>Offline</title></head><body>" + strings.Repeat("This channel is off the air. ", 400) + "</body></html>"),
		"xml":   []byte(`<?xml version="1.0"?><error>stream not found</error>`),
		"json":  []byte(`{"error":"channel offline"}`),
		"text":  []byte("Channel offline\n"),
		"short": []byte("offline"),
	} {
		_, err := probeStream(t.Context(), bytes.NewReader(body))
		if !errors.Is(err, livetv.ErrUpstreamUnavailable) || errors.Is(err, livetv.ErrUnsupportedSource) || outageReason(err) != reasonDocument {
			t.Errorf("%s: %v (%s), want an outage", name, err, outageReason(err))
		}
	}
}

// scrambledStream is a stream whose video is scrambled for that many packets
// and in the clear from then on.
func scrambledStream(packets int) []byte {
	return scrambledFirst(tsStreamSpec{videoType: streamH264, sps: spsProgressive720()}, packets)
}

func scrambledFirst(spec tsStreamSpec, packets int) []byte {
	w := &packetWriter{cc: map[uint16]byte{}}
	w.packet(pidPAT, true, false, psi(0x00, 1, patBody()))
	w.packet(testPMTPID, true, false, psi(0x02, 1, pmtBody(spec)))
	for range packets {
		w.packet(testVideoPID, true, true, bytes.Repeat([]byte{0x5A}, 184))
	}
	for range 2 {
		w.packet(testVideoPID, true, false, pes(videoES(spec)))
	}
	return w.out
}

// Only what the server has read of the channel itself is a stream it cannot
// play, which keeps the channel closed for a day. Anything else may pass.
func TestProbeRefusesWhatCannotBePlayed(t *testing.T) {
	// The window begins where the map was read, up to one read further on.
	throughout := (probeScrambledBytes + 64<<10) / tsBytes
	for name, c := range map[string]struct {
		body []byte
		want error
	}{
		"ac4":       {makeTS(tsStreamSpec{videoType: streamH264, audioType: streamPrivate, audioDesc: []byte{descExtension, 1, extensionAC4}, sps: spsProgressive720()}), livetv.ErrUnsupportedSource},
		"encrypted": {makeTS(tsStreamSpec{videoType: streamH264, programDesc: []byte{descCA, 4, 0, 1, 0xE0, 0x20}, sps: spsProgressive720()}), livetv.ErrUnsupportedSource},
		"scrambled": {scrambledStream(throughout), livetv.ErrUnsupportedSource},
		// Clear video is read further for its header.
		"scrambled hevc": {scrambledFirst(tsStreamSpec{videoType: streamHEVC}, throughout), livetv.ErrUnsupportedSource},
		"playlist":       {[]byte("#EXTM3U\n#EXT-X-VERSION:3\n"), livetv.ErrStreamUnreadable},
		"mp4":            {append([]byte{0, 0, 0, 0x18}, []byte("ftypisom0000000000000000")...), livetv.ErrStreamUnreadable},
		"radio":          {makeTS(tsStreamSpec{audioType: streamADTS}), livetv.ErrStreamUnreadable},
		"noise":          {bytes.Repeat([]byte{0x12, 0x34, 0x56}, probeSyncBytes), livetv.ErrStreamUnreadable},
	} {
		if _, err := probeStream(t.Context(), bytes.NewReader(c.body)); !errors.Is(err, c.want) {
			t.Errorf("%s: %v, want %v", name, err, c.want)
		}
	}
	// Packets scrambled for a moment, as when a provider changes over: the
	// picture that follows is read.
	for _, packets := range []int{1, throughout / 2} {
		if p, err := probeStream(t.Context(), bytes.NewReader(scrambledStream(packets))); err != nil || p.info.Width != 1280 {
			t.Errorf("%d scrambled packets, then clear ones: %+v, %v", packets, p.info, err)
		}
	}
	// A stream that ends while all of it was scrambled was not read through.
	cut := scrambledStream(100)[:90*tsBytes]
	if _, err := probeStream(t.Context(), bytes.NewReader(cut)); !errors.Is(err, livetv.ErrUpstreamUnavailable) {
		t.Errorf("a short scrambled stream: %v, want unavailable", err)
	}
	// Sync and no program map within the bound.
	w := &packetWriter{cc: map[uint16]byte{}}
	for range probeMapBytes/tsBytes + 10 {
		w.packet(0x1FFF, false, false, nil)
	}
	if _, err := probeStream(t.Context(), bytes.NewReader(w.out)); !errors.Is(err, livetv.ErrStreamUnreadable) {
		t.Errorf("no program map: %v, want unreadable", err)
	}
	// Sync, then bytes that never sync again: reading stops at the bound,
	// not at the body's end.
	w = &packetWriter{cc: map[uint16]byte{}}
	for range 3 {
		w.packet(0x1FFF, false, false, nil)
	}
	garbage := &countingReader{r: io.MultiReader(bytes.NewReader(w.out), bytes.NewReader(make([]byte, 8*probeMapBytes)))}
	if _, err := probeStream(t.Context(), garbage); !errors.Is(err, livetv.ErrStreamUnreadable) || garbage.n > probeMapBytes+(64<<10) {
		t.Errorf("sync lost for good: %v after %d bytes, want unreadable within the bound", err, garbage.n)
	}
	// A body that ends before its map is a source to try again.
	w = &packetWriter{cc: map[uint16]byte{}}
	for range 3 {
		w.packet(0x1FFF, false, false, nil)
	}
	w.packet(pidPAT, true, false, psi(0x00, 1, patBody()))
	if _, err := probeStream(t.Context(), bytes.NewReader(w.out)); !errors.Is(err, livetv.ErrUpstreamUnavailable) {
		t.Errorf("cut short: %v, want unavailable", err)
	}
}

// A stream gives whole packets from the first sync byte, the ones validation
// read first, and finds sync again when bytes are lost in the middle.
func TestStreamGivesWholePackets(t *testing.T) {
	body := h264Stream(40)
	cut := len(body) - 10*tsBytes
	broken := append(append(append([]byte("lead"), body[:cut]...), 0x00, 0x11, 0x22), body[cut:]...)
	// One byte a read, so validation stops early and the rest comes from
	// the body.
	r := iotest.OneByteReader(bytes.NewReader(broken))
	p, err := probeStream(t.Context(), r)
	if err != nil {
		t.Fatal(err)
	}
	s := newTSStream(io.NopCloser(r), func() {}, p)
	var got []byte
	buf := make([]byte, 7*tsBytes+50)
	for {
		n, err := s.Read(buf)
		if n%tsBytes != 0 || (n > 0 && buf[0] != tsSync) {
			t.Fatalf("a read of %d bytes starting %#x", n, buf[0])
		}
		got = append(got, buf[:n]...)
		if err != nil {
			if !errors.Is(err, io.EOF) {
				t.Fatalf("end: %v", err)
			}
			break
		}
	}
	if !bytes.Equal(got, body) {
		t.Errorf("read %d bytes, want the stream's %d without the lost bytes", len(got), len(body))
	}
	if _, err := s.Read(make([]byte, 10)); !errors.Is(err, io.ErrShortBuffer) {
		t.Errorf("a buffer smaller than a packet: %v", err)
	}
}

// hostileVideo is a valid program map for H.264 followed by video made of
// nothing but four-byte parameter-set units, which never parse.
func hostileVideo(size int) []byte {
	w := &packetWriter{cc: map[uint16]byte{}}
	spec := tsStreamSpec{videoType: streamH264, audioType: streamADTS}
	w.packet(pidPAT, true, false, psi(0x00, 1, patBody()))
	w.packet(testPMTPID, true, false, psi(0x02, 1, pmtBody(spec)))
	units := bytes.Repeat([]byte{0, 0, 1, 0x67}, size/4)
	w.packet(testVideoPID, true, false, pes(units))
	return w.out
}

// Validation reads each byte of the video once: a stream made to be costly
// to scan is as quick to probe as any other.
func TestProbeIsLinearOnHostileVideo(t *testing.T) {
	stream := hostileVideo(2 * probeHeaderBytes)
	start := time.Now()
	p, err := probeStream(t.Context(), bytes.NewReader(stream))
	if elapsed := time.Since(start); elapsed > 2*time.Second {
		t.Fatalf("probing a hostile stream took %v", elapsed)
	}
	if err != nil || p.info.VideoCodec != "h264" || p.info.Width != 0 {
		t.Errorf("a valid map with an unreadable header is a valid stream with partial info: %+v %v", p.info, err)
	}
}

// farHeader is a stream that is dialed right after a keyframe, with so many bytes
// before the next.
func farHeader(before int) []byte {
	return farHeaderOf(tsStreamSpec{videoType: streamH264, sps: spsProgressive720()}, before, before)
}

// farHeaderOf is so many bytes long at least, and has its headers so far in.
func farHeaderOf(spec tsStreamSpec, before, length int) []byte {
	w := &packetWriter{cc: map[uint16]byte{}}
	w.packet(pidPAT, true, false, psi(0x00, 1, patBody()))
	w.packet(testPMTPID, true, false, psi(0x02, 1, pmtBody(spec)))
	picturesUntil := func(end int) {
		for len(w.out) < end {
			w.packet(testVideoPID, true, false, pes(append([]byte{0, 0, 0, 1, 0x41}, bytes.Repeat([]byte{0x9A}, 20_000)...)))
		}
	}
	picturesUntil(before)
	w.packet(testVideoPID, true, false, pes(videoES(spec)))
	w.packet(testVideoPID, true, false, pes(videoES(spec)))
	picturesUntil(length)
	return w.out
}

// pacedReader sends so many bytes a second.
type pacedReader struct {
	io.Reader
	rate int
}

func (p pacedReader) Read(b []byte) (int, error) {
	n, err := p.Reader.Read(b[:min(len(b), 8<<10)])
	time.Sleep(time.Duration(n) * time.Second / time.Duration(p.rate)) //nolint:forbidigo // in a made-up clock
	return n, err
}

// A channel is dialed at any moment, and the next picture that says its size can
// be a whole group of pictures away: at six megabits a second and two seconds that
// is more than a megabyte. Without the size a channel that could be passed on is
// converted. That is what a player that waits for two whole segments is better off
// with: a copy of a channel with four seconds between its keyframes has them after
// eight, and a conversion after four. That holds for one that begins with a burst
// too, for how long that goes on is not known. And nobody waits for it past the time
// an open has.
func TestProbeReadsOnToTheNextGroupOfPictures(t *testing.T) {
	const slowRate, liveRate, burstRate = 200_000, 750_000, 20_000_000
	target := livetv.FeedTarget{ChannelID: "ch-1"}
	quick := livetv.FeedTarget{ChannelID: "ch-1", Quick: true}
	for name, tc := range map[string]struct {
		run   *feedRun
		rate  int
		reads bool
	}{
		"a player that takes parts":                      {&feedRun{target: quick}, liveRate, true},
		"a player that takes parts, of a slow source":    {&feedRun{target: quick}, slowRate, false},
		"another player":                                 {&feedRun{target: target}, liveRate, false},
		"another player, of a source that sends at once": {&feedRun{target: target}, burstRate, false},
		"another player, when the source is back":        {&feedRun{target: target, ran: true}, liveRate, true},
	} {
		t.Run(name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				ctx := context.WithValue(t.Context(), hlsFeedKey{}, tc.run)
				p, err := probeStream(ctx, pacedReader{bytes.NewReader(farHeader(3 << 20)), tc.rate})
				if err != nil || p.info.VideoCodec != codecH264 {
					t.Fatalf("%+v, %v", p.info, err)
				}
				if read := p.info.Width == 1280 && p.info.BitDepth == 8; read != tc.reads {
					t.Errorf("the size three megabytes on was read: %v, want %v", read, tc.reads)
				}
			})
		})
	}
}

// A source that sends what it had and then nothing for a while is not waited for
// past the time a header has, and nothing it sends later is lost.
func TestProbeLeavesASourceThatGoesQuiet(t *testing.T) {
	const silence = 12 * time.Second
	anyone, quick := livetv.FeedTarget{ChannelID: "ch-1"}, livetv.FeedTarget{ChannelID: "ch-1", Quick: true}
	// Its video says what it is so far in, and its sound does not come.
	silent := func(before int) []byte {
		return farHeaderOf(tsStreamSpec{videoType: streamH264, audioType: streamADTS, sps: spsProgressive720()}, before, 3<<20)
	}
	for name, tc := range map[string]struct {
		target livetv.FeedTarget
		sent   []byte
		had    int
		after  time.Duration
	}{
		"a player that takes parts":           {quick, farHeader(3 << 20), 1_200_000, probeHeaderWait},
		"another player":                      {anyone, farHeader(3 << 20), 900_000, probeHeaderWait},
		"another player, after a megabyte":    {anyone, farHeader(3 << 20), 1_200_000, 0},
		"without its sound":                   {quick, silent(500_000), 600_000, probeHeaderWait},
		"without its sound, after a megabyte": {quick, silent(985_000), 1_200_000, 0},
	} {
		t.Run(name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				sent := tc.sent
				body := io.MultiReader(bytes.NewReader(sent[:tc.had]), quietReader(silence), bytes.NewReader(sent[tc.had:]))
				reader := &lateReader{ReadCloser: io.NopCloser(body)}
				from := time.Now()
				p, err := probeStream(context.WithValue(t.Context(), hlsFeedKey{}, &feedRun{target: tc.target}), reader)
				if took := time.Since(from); err != nil || p.info.VideoCodec != codecH264 || took != tc.after {
					t.Fatalf("%+v, %v after %v, want an answer after %v", p.info, err, took, tc.after)
				}
				rest, err := io.ReadAll(reader)
				if got := append(p.buffered, rest...); err != nil || !bytes.Equal(got, sent) {
					t.Errorf("%d bytes of %d came through, %v", len(got), len(sent), err)
				}
			})
		})
	}
}

// quietReader brings nothing, after so long.
type quietReader time.Duration

func (q quietReader) Read([]byte) (int, error) {
	time.Sleep(time.Duration(q)) //nolint:forbidigo // the bubble's clock
	return 0, io.EOF
}

// A probe whose context ends stops between packets with the open's budget
// error, which the feeder does not redial at once.
func TestProbeStopsWhenItsBudgetEnds(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	if _, err := probeStream(ctx, bytes.NewReader(hostileVideo(probeHeaderBytes))); !errors.Is(err, errOpenBudget) ||
		!errors.Is(err, livetv.ErrUpstreamUnavailable) {
		t.Errorf("a probe past its budget: %v", err)
	}
}

// The packager plays a program's first audio track. Validation must
// recognize that track even when a familiar codec follows it.
func TestProbePicksAPlayableAudioTrack(t *testing.T) {
	for _, second := range []byte{0, streamADTS} {
		p, err := probeStream(t.Context(), bytes.NewReader(makeTS(tsStreamSpec{videoType: streamH264, audioType: streamPrivate,
			audioDesc: []byte{5, 4, 'O', 'p', 'u', 's'}, secondAudio: second, sps: spsProgressive720()})))
		if err != nil || p.info.AudioCodec != "opus" {
			t.Errorf("Opus with second stream type %x: %+v %v", second, p.info, err)
		}
	}
	ac4 := []byte{descExtension, 1, extensionAC4}
	p, err := probeStream(t.Context(), bytes.NewReader(makeTS(tsStreamSpec{videoType: streamH264, audioType: streamPrivate, audioDesc: ac4,
		secondAudio: streamATSCAC3, sps: spsProgressive720()})))
	var first *UnsupportedStreamError
	if !errors.As(err, &first) || first.Audio != "ac4" {
		t.Errorf("AC-4 then AC-3: %+v %v; want refused for the first track, which the packager plays", p.info, err)
	}
	_, err = probeStream(t.Context(), bytes.NewReader(makeTS(tsStreamSpec{videoType: streamH264, audioType: streamPrivate, audioDesc: ac4,
		sps: spsProgressive720()})))
	var refused *UnsupportedStreamError
	if !errors.As(err, &refused) || !errors.Is(err, livetv.ErrUnsupportedSource) || refused.Audio != "ac4" {
		t.Errorf("AC-4 alone: %v", err)
	}
}

// The size of an HEVC stream decides which players are given it as it is,
// and its dynamic range whether a conversion is tone mapped.
func TestProbeReadsHEVC(t *testing.T) {
	// A 3840 by 2160 HDR10 set at 50 pictures a second, from x265.
	sps, _ := hex.DecodeString("420101022000000300900000030000030099a001e020021c4d965654a4c2f016a122012080000003008000001904")
	asksForHLG := []byte{0, 0, 1, 39 << 1, 1, 147, 1, 18, 0x80}
	for want, sets := range map[string][]byte{
		livetv.DynamicRangeHDR10: sps,
		livetv.DynamicRangeHLG:   slices.Concat(sps, asksForHLG),
	} {
		p, err := probeStream(t.Context(), bytes.NewReader(makeTS(tsStreamSpec{videoType: streamHEVC, audioType: streamADTS, sps: sets, audioES: adtsFrame(1, 2)})))
		if err != nil {
			t.Fatal(err)
		}
		if i := p.info; i.VideoCodec != "hevc" || i.Width != 3840 || i.Height != 2160 || i.FrameRate != 50 || i.BitDepth != 10 ||
			i.Chroma != livetv.Chroma420 || i.DynamicRange != want || i.AudioChannels != 2 {
			t.Errorf("%s: read %+v", want, i)
		}
	}
}

// Validation reads the video's bit depth and chroma format and the audio's
// channels and profile, which decide whether a channel is copied or
// transcoded.
func TestProbeReadsFormats(t *testing.T) {
	for name, tc := range map[string]struct {
		spec     tsStreamSpec
		depth    int
		chroma   livetv.ChromaFormat
		channels int
		profile  string
	}{
		"8-bit 4:2:0, AAC stereo": {tsStreamSpec{videoType: streamH264, audioType: streamADTS, sps: spsProgressive720(), audioES: adtsFrame(1, 2)},
			8, livetv.Chroma420, 2, ""},
		"main profile, AAC mono": {tsStreamSpec{videoType: streamH264, audioType: streamADTS, sps: spsInterlaced1080(), audioES: adtsFrame(1, 1)},
			8, livetv.Chroma420, 1, ""},
		"High 10, AAC 5.1": {tsStreamSpec{videoType: streamH264, audioType: streamADTS, sps: spsWith(110, 1, 10), audioES: adtsFrame(1, 6)},
			10, livetv.Chroma420, 6, ""},
		"4:2:2, AC-3 5.1": {tsStreamSpec{videoType: streamH264, audioType: streamATSCAC3, sps: spsWith(122, 2, 8), audioES: ac3Frame(7, true)},
			8, livetv.Chroma422, 6, ""},
		"MPEG-2, AC-3 stereo": {tsStreamSpec{videoType: streamMPEG2Video, audioType: streamATSCAC3, mpeg2: true, audioES: ac3Frame(2, false)},
			8, livetv.Chroma420, 2, ""},
	} {
		t.Run(name, func(t *testing.T) {
			p, err := probeStream(t.Context(), bytes.NewReader(makeTS(tc.spec)))
			if err != nil {
				t.Fatal(err)
			}
			if i := p.info; i.BitDepth != tc.depth || i.Chroma != tc.chroma || i.AudioChannels != tc.channels || i.AudioProfile != tc.profile {
				t.Errorf("info %+v, want %d-bit %s, %d channels, profile %q", i, tc.depth, tc.chroma, tc.channels, tc.profile)
			}
		})
	}
}

// Audio in the multiplexed AAC framing (stream type 0x11) is named aac_latm
// and read only where a frame's length leads to the next frame's sync word:
// random bytes give no configuration, and its facts stay unknown.
func TestProbeConfirmsLATMFrames(t *testing.T) {
	rng := rand.New(rand.NewPCG(1, 2))
	for trial := range 20 {
		payload := make([]byte, 60<<10)
		for i := range payload {
			payload[i] = byte(rng.UintN(256))
		}
		stream := makeTS(tsStreamSpec{videoType: streamH264, audioType: streamLATM, sps: spsProgressive720(), audioES: payload})
		p, err := probeStream(t.Context(), bytes.NewReader(stream))
		if err != nil || p.info.AudioCodec != codecAACLATM || p.info.AudioChannels != 0 || p.info.AudioSampleRate != 0 ||
			p.info.AudioProfile != "" || p.info.AudioCoreProfile != "" {
			t.Fatalf("trial %d: %+v %v; want aac_latm with nothing read from random bytes", trial, p.info, err)
		}
	}
}

// ADTS is read only where a frame's length leads to the next frame's sync
// word: random bytes that happen to start like a header are not one.
func TestProbeConfirmsADTSFrames(t *testing.T) {
	rng := rand.New(rand.NewPCG(3, 4))
	for trial := range 20 {
		payload := make([]byte, 60<<10)
		for i := range payload {
			payload[i] = byte(rng.UintN(256))
		}
		p, err := probeStream(t.Context(), bytes.NewReader(makeTS(tsStreamSpec{videoType: streamH264, audioType: streamADTS,
			sps: spsProgressive720(), audioES: payload})))
		if err != nil || p.info.AudioChannels != 0 || p.info.AudioProfile != "" {
			t.Fatalf("trial %d: %+v %v; want no header read from random bytes", trial, p.info, err)
		}
	}
}

// ADTS cannot show that its audio is LC rather than HE-AAC without decoding
// it, so its profile is never reported, at any sampling rate, and the audio
// is re-encoded; its channels are still read.
func TestProbeLeavesTheADTSProfileUnknown(t *testing.T) {
	rates := map[byte]int{3: 48000, 4: 44100, 5: 32000, 6: 24000, 8: 16000}
	for sfi, rate := range rates {
		const want = ""
		p, err := probeStream(t.Context(), bytes.NewReader(makeTS(tsStreamSpec{videoType: streamH264, audioType: streamADTS,
			sps: spsProgressive720(), audioES: adtsFrames(1, sfi, 2)})))
		if err != nil || p.info.AudioProfile != want || p.info.AudioChannels != 2 {
			t.Errorf("sampling index %d: %+v %v; want profile %q", sfi, p.info, err, want)
		}
		// What the header does say: the LC core it names, and the rate.
		if p.info.AudioCoreProfile != livetv.AudioProfileLC || p.info.AudioSampleRate != rate {
			t.Errorf("sampling index %d: core %q at %d Hz, want lc at %d", sfi, p.info.AudioCoreProfile, p.info.AudioSampleRate, rate)
		}
	}
	for profile, want := range map[byte]string{0: "main", 2: "ssr", 3: "ltp"} {
		p, _ := probeStream(t.Context(), bytes.NewReader(makeTS(tsStreamSpec{videoType: streamH264, audioType: streamADTS,
			sps: spsProgressive720(), audioES: adtsFrames(profile, 3, 2)})))
		if p.info.AudioCoreProfile != want {
			t.Errorf("ADTS profile %d read as %q, want %q", profile, p.info.AudioCoreProfile, want)
		}
	}
}

// A silent audio stream does not hold the probe once the video is read.
func TestProbeDoesNotWaitOnSilentAudio(t *testing.T) {
	w := &packetWriter{cc: map[uint16]byte{}}
	w.out = makeTS(tsStreamSpec{videoType: streamH264, audioType: streamADTS, sps: spsProgressive720()})
	for range (4 << 20) / tsBytes {
		w.packet(0x1FFF, false, false, nil)
	}
	counted := &countingReader{r: bytes.NewReader(w.out)}
	p, err := probeStream(t.Context(), counted)
	if err != nil || p.info.Width != 1280 || counted.n > probeAudioWaitBytes+(256<<10) {
		t.Errorf("%+v %v after %d bytes; want the video's info within the audio wait", p.info, err, counted.n)
	}
}

// An audio packet unit whose first packet holds only its header keeps its
// frames, which arrive in the packets after it.
func TestProbeReadsAudioAfterAHeaderOnlyPacket(t *testing.T) {
	w := &packetWriter{cc: map[uint16]byte{}}
	spec := tsStreamSpec{videoType: streamH264, audioType: streamADTS, sps: spsProgressive720()}
	w.packet(pidPAT, true, false, psi(0x00, 1, patBody()))
	w.packet(testPMTPID, true, false, psi(0x02, 1, pmtBody(spec)))
	headerOnlyAudio(w, adtsFrame(1, 2))
	w.packet(testVideoPID, true, false, pes(videoES(spec)))
	w.packet(testVideoPID, true, false, pes(videoES(spec)))
	p, err := probeStream(t.Context(), bytes.NewReader(w.out))
	if err != nil || p.info.AudioChannels != 2 {
		t.Errorf("%+v %v", p.info, err)
	}
}

// The audio is scanned as it arrives, each byte once.
func TestAudioScanIsLinear(t *testing.T) {
	var s audioScanner
	var info livetv.StreamInfo
	buf := []byte{}
	for range 400 {
		buf = append(buf, make([]byte, tsBytes-4)...)
		s.scan(codecAAC, buf, &info)
	}
	if s.examined > 2*len(buf) {
		t.Errorf("examined %d bytes of %d", s.examined, len(buf))
	}
}

// What a sequence parameter set does not say stays unknown: the bit depth
// is the greater of luma and chroma, a profile without the fields that is
// not one of the three that define them away is not taken for 8-bit 4:2:0,
// and the frame rate never overflows.
func TestSPSKeepsUnknownsUnknown(t *testing.T) {
	var info livetv.StreamInfo
	if err := mpegts.ParseSPS(spsMixedDepth()[1:], &info); err != nil || info.BitDepth != 10 {
		t.Errorf("8-bit luma, 10-bit chroma: %+v %v", info, err)
	}
	info = livetv.StreamInfo{}
	if err := mpegts.ParseSPS(spsProfile(144)[1:], &info); err != nil || info.BitDepth != 0 || info.Chroma != "" {
		t.Errorf("an unknown profile: %+v %v", info, err)
	}
	info = livetv.StreamInfo{}
	if err := mpegts.ParseSPS(spsTiming(0x80000000, 60000)[1:], &info); err != nil || math.IsInf(info.FrameRate, 0) || info.FrameRate > 1000 {
		t.Errorf("a tick count that overflows: %+v %v", info, err)
	}
	// A set cut short says nothing, its profile and level included.
	info = livetv.StreamInfo{}
	if err := mpegts.ParseSPS(spsProgressive720()[1:6], &info); err == nil || info != (livetv.StreamInfo{}) {
		t.Errorf("a set cut short: %+v %v", info, err)
	}
}

// An MPEG-2 stream's chroma comes from its sequence extension, and an MPEG-1
// stream, which has none, is 4:2:0; a stream cut before the extension does
// not say.
func TestMPEG2ChromaWaitsForTheExtension(t *testing.T) {
	var s esScanner
	var info livetv.StreamInfo
	header := []byte{0, 0, 1, 0xB3, 0x2D, 0x01, 0xE0, 0x24, 0xFF, 0xFF, 0xE0, 0x18, 0, 0, 1, 0xB5}
	s.scan(header, s.mpeg2Unit(&info))
	if info.Chroma != "" {
		t.Errorf("chroma %q before the extension was read", info.Chroma)
	}
	full := append(header[:len(header)-4:len(header)-4], 0, 0, 1, 0xB5, 0x14, 0x84, 0, 1, 0, 0, 0, 0, 1, 0x00, 0, 0x0F, 0, 0, 1, 0x01, 1, 0, 0, 1)
	info, s = livetv.StreamInfo{}, esScanner{}
	s.scan(full, s.mpeg2Unit(&info))
	if info.Chroma != livetv.Chroma422 {
		t.Errorf("a 4:2:2 extension: %q", info.Chroma)
	}
	mpeg1 := append(header[:len(header)-4:len(header)-4], 0, 0, 1, 0x00, 0, 0x0F, 0, 0, 1, 0x01, 1, 0, 0, 1)
	info, s = livetv.StreamInfo{}, esScanner{}
	s.scan(mpeg1, s.mpeg2Unit(&info))
	if info.Chroma != livetv.Chroma420 {
		t.Errorf("no extension before the first slice: %q", info.Chroma)
	}
}

// A stream cut after a packet or two is a source to try again, not a body
// that is no stream: it would otherwise mark its channel for a day.
func TestProbeTreatsACutPrefixAsRetryable(t *testing.T) {
	stream := makeTS(tsStreamSpec{videoType: streamH264, sps: spsProgressive720()})
	for _, n := range []int{tsBytes, 2 * tsBytes} {
		if _, err := probeStream(t.Context(), bytes.NewReader(stream[:n])); !errors.Is(err, livetv.ErrUpstreamUnavailable) {
			t.Errorf("a stream cut at %d bytes: %v, want unavailable", n, err)
		}
	}
}

// One long video unit arriving packet by packet is searched once, not once
// a packet from its start.
func TestESScanSearchesEachByteOnce(t *testing.T) {
	var s esScanner
	unit := append([]byte{0, 0, 1, 0x65}, bytes.Repeat([]byte{0x11}, 512<<10)...)
	for end := 184; end < len(unit); end += 184 {
		s.scan(unit[:end], func([]byte) bool { return false })
	}
	if s.searched > 2*len(unit) {
		t.Errorf("searched %d bytes of %d", s.searched, len(unit))
	}
}

// A program map announced for later (current_next_indicator clear) does not
// apply yet: an HEVC one announced before the current H.264 one does not
// refuse the stream.
func TestProbeIgnoresTablesNotYetCurrent(t *testing.T) {
	w := &packetWriter{cc: map[uint16]byte{}}
	current := tsStreamSpec{videoType: streamH264, audioType: streamADTS, sps: spsProgressive720()}
	next := tsStreamSpec{videoType: streamHEVC, audioType: streamADTS}
	w.packet(pidPAT, true, false, psi(0x00, 1, patBody()))
	w.packet(testPMTPID, true, false, psiNext(0x02, 1, pmtBody(next)))
	w.out = append(w.out, makeTS(current)...)
	p, err := probeStream(t.Context(), bytes.NewReader(w.out))
	if err != nil || p.info.VideoCodec != "h264" {
		t.Errorf("%+v %v; want the current H.264 map", p.info, err)
	}
}

// A stream is interlaced when its sequence allows field coding, whatever
// its first pictures were: an H.264 sequence parameter set whose
// frame_mbs_only_flag is 0 (field or adaptive frame-field pictures may
// follow), an MPEG-2 sequence extension that is not progressive. A planner
// that copies progressive H.264 then never starts a copy that turns out to
// carry fields.
func TestInterlacedFollowsTheSequence(t *testing.T) {
	for name, tc := range map[string]struct {
		sps  []byte
		want bool
	}{
		"field coding allowed":    {spsInterlaced1080(), true},
		"frames only":             {spsProgressive720(), false},
		"frames only, high 4:2:2": {spsWith(122, 2, 8), false},
	} {
		var info livetv.StreamInfo
		if err := mpegts.ParseSPS(tc.sps[1:], &info); err != nil || info.Interlaced != tc.want {
			t.Errorf("%s: interlaced %v, %v; want %v", name, info.Interlaced, err, tc.want)
		}
	}
	for name, tc := range map[string]struct {
		extension byte
		want      bool
	}{"interlaced sequence": {0x82, true}, "progressive sequence": {0x8A, false}} {
		var s esScanner
		var info livetv.StreamInfo
		es := []byte{0, 0, 1, 0xB3, 0x2D, 0x01, 0xE0, 0x24, 0xFF, 0xFF, 0xE0, 0x18, 0, 0, 1, 0xB5, 0x14, tc.extension, 0, 1, 0, 0,
			0, 0, 1, 0x00, 0, 0x0F, 0, 0, 1, 0x01, 1, 0, 0, 1}
		s.scan(es, s.mpeg2Unit(&info))
		if info.Interlaced != tc.want {
			t.Errorf("MPEG-2 %s: interlaced %v", name, info.Interlaced)
		}
	}
}

// A packet that finishes the program map before its pointer and starts
// another section after it gives the map whole.
func TestProbeCompletesASectionBeforeThePointer(t *testing.T) {
	spec := tsStreamSpec{videoType: streamH264, audioType: streamADTS, sps: spsProgressive720()}
	pmt := psi(0x02, 1, pmtBody(spec))[1:] // the section, without its pointer field
	private := []byte{0x80, 0xB0, 0x05, 0, 1, 0xC1, 0, 0}
	w := &packetWriter{cc: map[uint16]byte{}}
	w.packet(pidPAT, true, false, psi(0x00, 1, patBody()))
	half := len(pmt) / 2
	w.packet(testPMTPID, true, false, append([]byte{0}, pmt[:half]...))
	second := append([]byte{byte(len(pmt) - half)}, pmt[half:]...)
	w.packet(testPMTPID, true, false, append(second, private...))
	w.packet(testVideoPID, true, false, pes(videoES(spec)))
	w.packet(testVideoPID, true, false, pes(videoES(spec)))
	if p, err := probeStream(t.Context(), bytes.NewReader(w.out)); err != nil || p.info.VideoCodec != "h264" {
		t.Errorf("%+v %v", p.info, err)
	}
}

// A stream cut short after leading junk is still a stream to try again.
func TestProbeTreatsACutPrefixAfterJunkAsRetryable(t *testing.T) {
	stream := makeTS(tsStreamSpec{videoType: streamH264, sps: spsProgressive720()})
	body := append([]byte("lead"), stream[:2*tsBytes]...)
	if _, err := probeStream(t.Context(), bytes.NewReader(body)); !errors.Is(err, livetv.ErrUpstreamUnavailable) {
		t.Errorf("junk, then two packets: %v, want unavailable", err)
	}
}

// A program map inside the search window is read even when the read that
// brought it in also crossed the window's end.
func TestProbeReadsAMapAtTheWindowsEnd(t *testing.T) {
	spec := tsStreamSpec{videoType: streamH264, audioType: streamADTS, sps: spsProgressive720()}
	w := &packetWriter{cc: map[uint16]byte{}}
	w.out = append(w.out, bytes.Repeat([]byte("x"), 100)...)
	for range probeMapBytes/tsBytes - 2 {
		w.packet(0x1FFF, false, false, nil)
	}
	w.packet(pidPAT, true, false, psi(0x00, 1, patBody()))
	w.packet(testPMTPID, true, false, psi(0x02, 1, pmtBody(spec)))
	w.packet(testVideoPID, true, false, pes(videoES(spec)))
	w.packet(testVideoPID, true, false, pes(videoES(spec)))
	if p, err := probeStream(t.Context(), bytes.NewReader(w.out)); err != nil || p.info.VideoCodec != "h264" {
		t.Errorf("%+v %v", p.info, err)
	}
}

// AAC carried as a private stream with the DVB AAC descriptor is audio, as
// the packager reads it.
func TestProbeKnowsTheDVBAACDescriptor(t *testing.T) {
	p, err := probeStream(t.Context(), bytes.NewReader(makeTS(tsStreamSpec{videoType: streamH264, audioType: streamPrivate,
		audioDesc: []byte{0x7C, 1, 0x50}, sps: spsProgressive720()})))
	if err != nil || p.info.AudioCodec != "aac" {
		t.Errorf("%+v %v", p.info, err)
	}
}

// After sync is lost, probing goes on only from an offset where three
// packets in a row start on the sync byte: a lone sync byte in the junk,
// here one that opens a program map naming HEVC, is not read as a packet.
func TestProbeGoesOnOnlyFromAVerifiedOffset(t *testing.T) {
	good := tsStreamSpec{videoType: streamH264, audioType: streamADTS, sps: spsProgressive720()}
	w := &packetWriter{cc: map[uint16]byte{}}
	w.packet(pidPAT, true, false, psi(0x00, 1, patBody()))
	for range 3 {
		w.packet(0x1FFF, false, false, nil)
	}
	// Junk to where a search that read the first 32 KiB without finding
	// sync would go on from, a lone packet there, and junk after it.
	const lone = 32<<10 - 2*tsBytes
	w.out = append(w.out, make([]byte, lone-len(w.out))...)
	w.packet(testPMTPID, true, false, psi(0x02, 1, pmtBody(tsStreamSpec{videoType: streamHEVC, audioType: streamADTS})))
	w.out = append(w.out, make([]byte, 1000)...)
	w.packet(pidPAT, true, false, psi(0x00, 1, patBody()))
	w.packet(testPMTPID, true, false, psi(0x02, 1, pmtBody(good)))
	for range 4 {
		w.packet(testVideoPID, true, false, pes(videoES(good)))
		w.packet(testAudioPID, true, false, audioPES(adtsFrame(2, 2)))
	}
	if p, err := probeStream(t.Context(), bytes.NewReader(w.out)); err != nil || p.info.VideoCodec != "h264" {
		t.Errorf("%+v %v: the stream after the junk is H.264", p.info, err)
	}
}

// Sections follow one another in a packet: a program map after a private
// section in the same packet is read, and the stuffing after it is not a
// section.
func TestProbeReadsAMapAfterAnotherSection(t *testing.T) {
	spec := tsStreamSpec{videoType: streamH264, audioType: streamADTS, sps: spsProgressive720()}
	pmt := psi(0x02, 1, pmtBody(spec))[1:] // the section, without its pointer field
	private := []byte{0x80, 0xB0, 0x05, 0, 1, 0xC1, 0, 0}
	payload := append(append([]byte{0}, private...), pmt...)
	payload = append(payload, 0xFF, 0xFF, 0xFF)
	w := &packetWriter{cc: map[uint16]byte{}}
	w.packet(pidPAT, true, false, psi(0x00, 1, patBody()))
	w.packet(testPMTPID, true, false, payload)
	w.packet(testVideoPID, true, false, pes(videoES(spec)))
	w.packet(testVideoPID, true, false, pes(videoES(spec)))
	if p, err := probeStream(t.Context(), bytes.NewReader(w.out)); err != nil || p.info.VideoCodec != "h264" {
		t.Errorf("%+v %v", p.info, err)
	}
}

// Leading junk of any length within the sync search, then a stream cut
// after a packet or two, is a stream to try again. A short body that only
// happens to hold the sync byte is not one.
func TestProbeTreatsACutStreamAfterLongJunkAsRetryable(t *testing.T) {
	stream := makeTS(tsStreamSpec{videoType: streamH264, sps: spsProgressive720()})
	for _, junk := range []int{tsBytes, 1000, 10_000} {
		body := append(make([]byte, junk), stream[:2*tsBytes]...)
		if _, err := probeStream(t.Context(), bytes.NewReader(body)); !errors.Is(err, livetv.ErrUpstreamUnavailable) {
			t.Errorf("%d bytes of junk, then two packets: %v, want unavailable", junk, err)
		}
	}
	// Bytes that are not text: text is a message, an outage.
	junk := bytes.Repeat([]byte{0x01}, 300)
	junk[150] = tsSync
	if _, err := probeStream(t.Context(), bytes.NewReader(junk)); !errors.Is(err, livetv.ErrStreamUnreadable) {
		t.Errorf("a short body holding one sync byte: %v, want unreadable", err)
	}
}

// A manifest of a segmented format the server does not read is not taken for
// a message.
func TestProbeRefusesOtherManifests(t *testing.T) {
	for _, body := range []string{
		`<?xml version="1.0"?><MPD xmlns="urn:mpeg:dash:schema:mpd:2011" type="dynamic"></MPD>`,
		`<?xml version="1.0"?><SmoothStreamingMedia MajorVersion="2"></SmoothStreamingMedia>`,
		`<manifest xmlns="http://ns.adobe.com/f4m/1.0"></manifest>`,
		"<?xml version=\"1.0\"?>\n<!-- " + strings.Repeat("generated ", 60) + "-->\n<MPD type=\"dynamic\"></MPD>",
		`<?xml version="1.0"?><mpd:MPD xmlns:mpd="urn:mpeg:dash:schema:mpd:2011" type="dynamic"></mpd:MPD>`,
	} {
		if _, err := probeStream(t.Context(), strings.NewReader(body)); !errors.Is(err, livetv.ErrStreamUnreadable) {
			t.Errorf("%.40s: %v, want unreadable", body, err)
		}
	}
}

// A stream is a stream however it opens: after stuffing, after packets that
// carry only stuffing, or joined in the middle of a packet whose bytes at
// the join look like the start of markup. Only a window that is text
// throughout is a document.
func TestProbeNeverTakesAStreamForADocument(t *testing.T) {
	stream := makeTS(tsStreamSpec{videoType: streamH264, audioType: streamADTS, sps: spsInterlaced1080(), audioES: adtsFrame(1, 2), padding: 40})
	stuffingPacket := append([]byte{tsSync, 0x20, 0x20, 0x20, 0xB7, 0x20}, bytes.Repeat([]byte{0xFF}, tsBytes-6)...)
	for name, lead := range map[string][]byte{
		"stuffing":         bytes.Repeat([]byte{0xFF}, 600),
		"stuffing packets": bytes.Repeat(stuffingPacket, 3),
		"join on <":        {'<', 0x00, 0x01, 0x02, 0x03},
		"join on {":        {'{', 0x00, 0x01, 0x02, 0x03},
		"join on [":        {'[', 0x00, 0x01, 0x02, 0x03},
	} {
		if p, err := probeStream(t.Context(), bytes.NewReader(append(slices.Clone(lead), stream...))); err != nil || p.info.VideoCodec != codecH264 {
			t.Errorf("%s, then a stream: %+v, %v", name, p.info, err)
		}
	}
	// Markup whose window holds bytes that are not text is not a message.
	if _, err := probeStream(t.Context(), bytes.NewReader(append([]byte("<html>"), bytes.Repeat([]byte{0x01, 0xFF}, 400)...))); errors.Is(err, errDocument) {
		t.Errorf("markup followed by binary: %v", err)
	}
}

// An ADTS header with a CRC is nine bytes, so a frame that claims fewer is
// not a frame, whatever follows it.
func TestADTSFrameWithACRCIsAtLeastNineBytes(t *testing.T) {
	short := []byte{0xFF, 0xF0, 1<<6 | 3<<2, 2 << 6, 0x01, 0x1F, 0xFC, 0, 0} // CRC present, length 8
	next := []byte{0xFF, 0xF1, 1<<6 | 3<<2, 2 << 6, 0x00, 0xFF, 0xFC}
	b := append(append(short[:8:8], next...), make([]byte, 16)...)
	var info livetv.StreamInfo
	var s audioScanner
	if s.scan(codecAAC, b, &info) {
		t.Fatalf("a frame with a CRC shorter than its header was read: %+v", info)
	}
}

// What the probe read is passed on whole and in order, then what follows it,
// and the probe's buffer, megabytes for some streams, is not kept beside it.
func TestStreamLetsGoOfWhatTheProbeRead(t *testing.T) {
	var whole []byte
	for n := range 8000 {
		whole = append(whole, markerPacket(int64(n))...)
	}
	probed := 7000*tsBytes + 100
	s := newTSStream(io.NopCloser(bytes.NewReader(whole[probed:])), func() {}, probe{buffered: slices.Clone(whole[:probed])})
	var got []byte
	block := make([]byte, 100*tsBytes)
	for {
		n, err := s.Read(block)
		got = append(got, block[:n]...)
		if err != nil {
			break
		}
	}
	if !bytes.Equal(got, whole) {
		t.Fatalf("read %d bytes; want the %d sent", len(got), len(whole))
	}
	if cap(s.buf) > maxHeldBytes {
		t.Errorf("%d bytes kept after the probe's were passed on", cap(s.buf))
	}
}
