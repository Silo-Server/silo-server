package ingest

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"time"
	"unicode/utf8"

	"github.com/Silo-Server/silo-server/internal/livetv"
	"github.com/Silo-Server/silo-server/internal/livetv/internal/mpegts"
)

// Bounds of validating a stream before it is passed on.
const (
	// probeSyncBytes is how far into a body sync is looked for: a transport
	// stream has a sync byte every 188 bytes from its first.
	probeSyncBytes = 64 << 10
	// probeMapBytes is how far the program map is looked for. Tables repeat
	// several times a second, so a stream that has none in this many bytes
	// is not one the server can use.
	probeMapBytes = 2 << 20
	// probeHeaderBytes is how much more is read, once the map is known, for
	// the video's sequence header (its size and scan type). The stream is
	// valid without it; the info is then partial.
	probeHeaderBytes = 1 << 20
	// probeKeyframeBytes is probeHeaderBytes for H.264 and H.265, whose
	// format decides whether the stream is passed on as it is. A stream is
	// joined anywhere, and its header comes with the next keyframe. At
	// broadcast rates this is more than a group of pictures. Nothing can be
	// shown before that picture, so nobody waits longer.
	probeKeyframeBytes = 16 << 20
	// probeH264Wait is how long H.264 is read for past probeHeaderBytes. A
	// copy whose keyframes are further apart is converted anyway, and a stream
	// that never sends the header must still be valid within the open's time.
	probeH264Wait = 6 * time.Second
	// probeReserve is what that leaves of the open's time, for a stream that
	// is slow to begin.
	probeReserve = 3 * time.Second
)

// Codec names, as FFmpeg gives them.
const (
	codecH264  = "h264"
	codecMPEG2 = "mpeg2video"
	codecHEVC  = "hevc"
	codecAAC   = "aac"
	// codecAACLATM is AAC in the multiplexed framing, as FFmpeg names it.
	codecAACLATM = "aac_latm"
	codecAC3     = "ac3"
	codecEAC3    = "eac3"
	codecAC4     = "ac4"
	codecMP2     = "mp2"
)

const (
	tsSync  = 0x47
	tsBytes = livetv.TSPacketBytes
)

// errOpenBudget is an open that ran out of its time before the stream was
// validated: a source too slow, or a stream made to be costly to read. The
// feeder waits slowDownMin at least before it tries again.
var errOpenBudget = fmt.Errorf("%w: the open ran out of time", livetv.ErrUpstreamUnavailable)

// UnsupportedStreamError is a channel the server cannot package, with the codecs
// validation found: livetv.ErrUnsupportedSource, which errors.Is matches.
// The codecs, empty when unknown, are what the channel is marked with so
// that no later start spends a connection on it. One refused for its scrambled
// video is errScrambled as well.
type UnsupportedStreamError struct {
	Video, Audio string
	scrambled    bool
}

func (e *UnsupportedStreamError) Error() string { return livetv.ErrUnsupportedSource.Error() }
func (e *UnsupportedStreamError) Is(target error) bool {
	return target == livetv.ErrUnsupportedSource || e.scrambled && target == errScrambled
}

// probe is what validating a stream found, and the bytes read from its first
// sync byte on, which the stream gives back before reading more.
type probe struct {
	info     livetv.StreamInfo
	buffered []byte
}

// probeStream reads r until it knows the stream is a transport stream the
// server can use: sync, a program association table, a program map with a
// video stream. It then reads on, a bounded amount, for the
// video's sequence header.
//
// Only what the stream says of its channel is livetv.ErrUnsupportedSource,
// for which the channel is marked: video or audio the server cannot take
// (AC-4), or video that is scrambled for as long as the probe reads. A map that
// names a conditional access system says nothing: a tuner can leave that in
// when it has descrambled the packets. Video that was all scrambled when the
// stream ended early is errScrambled. A body that is a page or a
// message (an HTML or XML page, a JSON answer, text) is errDocument. One
// that is not a transport stream otherwise (a playlist, another format's
// manifest, a media file), has no program map, or has one without video, is
// livetv.ErrStreamUnreadable: a source sends such in a channel's place, for a
// while. A body that ends or fails first is livetv.ErrUpstreamUnavailable.
// The caller bounds the time it takes.
//
// enough, when not nil, ends the wait for the audio's details
// (livetv.FeedTarget.Enough).
func probeStream(ctx context.Context, r io.Reader, enough func(livetv.StreamInfo) bool) (probe, error) {
	p := &prober{ctx: ctx, r: r, now: time.Now, enough: enough}
	return p.run()
}

type prober struct {
	// ctx is the open's: the probe stops between packets once it ends.
	ctx context.Context //nolint:containedctx // one probe's lifetime
	r   io.Reader
	buf []byte
	// start is the offset of the first packet in buf, once sync is found.
	start int

	tables mpegts.Tables
	mapped bool
	info   livetv.StreamInfo
	// video is what of the video was not read yet, of videoRead bytes.
	video     []byte
	videoRead int
	// videoDone is set once the video's header was read or given up on.
	videoDone bool
	// scrambled is set by a scrambled packet of the video, and clear by one
	// that is not.
	scrambled, clear bool
	// audio is the audio stream gathered for its first frame header, and
	// audioDone is set once that was read or given up on.
	audio     []byte
	audioDone bool
	audioScan audioScanner
	// videoDoneAt is how far past the first packet the video's header was
	// read; the audio is waited for a bounded distance past it.
	videoDoneAt int
	// scratch is the one read buffer; what is read is copied into buf.
	scratch []byte
	// es reads the video's headers as its bytes arrive.
	es       esScanner
	captions mpegts.CaptionReader
	// mapOffset is how far past the first packet the program map was read;
	// the header search is bounded from there.
	mapOffset int
	// waitsUntil is how long H.264 is read for past probeHeaderBytes, by now.
	waitsUntil time.Time
	now        func() time.Time
	enough     func(livetv.StreamInfo) bool
}

func (p *prober) fill(want int) error {
	if p.scratch == nil {
		p.scratch = make([]byte, 32<<10)
	}
	for len(p.buf) < want {
		n, err := p.r.Read(p.scratch)
		p.buf = append(p.buf, p.scratch[:n]...)
		if err != nil {
			if len(p.buf) >= want {
				return nil
			}
			if errors.Is(err, io.EOF) {
				return io.ErrUnexpectedEOF
			}
			return err
		}
	}
	return nil
}

func (p *prober) run() (probe, error) {
	if err := p.findSync(); err != nil {
		return probe{}, err
	}
	at := p.start
	for !p.mapped || !p.videoDone || !p.audioDone {
		if p.mapped && p.videoDone && p.enough != nil && p.enough(p.info) {
			break
		}
		if p.videoDone && p.videoDoneAt == 0 {
			p.videoDoneAt = max(len(p.buf)-p.start, 1)
		}
		if p.videoDone && len(p.buf)-p.start-p.videoDoneAt > probeAudioWaitBytes {
			// The audio's details are not coming soon; the stream is valid
			// with them unknown.
			break
		}
		limit := probeMapBytes
		if p.mapped {
			limit = p.mapOffset + p.headerBytes()
		}
		// Every whole packet inside the window is scanned, even when a read
		// brought in bytes past it; a stream that lost sync is bounded in
		// recover, by what it holds.
		if at-p.start >= limit {
			if !p.mapped {
				return probe{}, livetv.ErrStreamUnreadable
			}
			if p.scrambled && !p.clear {
				return probe{}, &UnsupportedStreamError{Video: p.info.VideoCodec, Audio: p.info.AudioCodec, scrambled: true}
			}
			break
		}
		if err := p.fill(at + tsBytes); err != nil {
			if p.mapped {
				// The map is known: the stream is valid, its info partial.
				break
			}
			return probe{}, livetv.ErrUpstreamUnavailable
		}
		pkt := p.buf[at : at+tsBytes]
		if pkt[0] != tsSync {
			next, stop, err := p.regain(at, p.start+limit)
			if err != nil {
				return probe{}, err
			}
			if stop {
				break
			}
			at = next
			continue
		}
		if p.ctx.Err() != nil {
			if p.scrambled && !p.clear {
				return probe{}, errScrambled
			}
			return probe{}, errOpenBudget
		}
		if err := p.packet(pkt); err != nil {
			return probe{}, err
		}
		at += tsBytes
	}
	if p.scrambled && !p.clear {
		// The stream ended or lost sync before the probe was through.
		return probe{}, errScrambled
	}
	return probe{info: p.info, buffered: p.buf[p.start:]}, nil
}

func (p *prober) unsupported() error {
	return &UnsupportedStreamError{Video: p.info.VideoCodec, Audio: p.info.AudioCodec}
}

// regain is recover as the probe answers it: the offset to go on from; or
// stop, when the map is known and the rest of the stream's info is left
// partial; or the probe's error when it is not.
func (p *prober) regain(at, end int) (next int, stop bool, err error) {
	next, err = p.recover(at, end)
	switch {
	case err == nil:
		return next, false, nil
	case p.mapped:
		return 0, true, nil
	case errors.Is(err, errLostSync):
		return 0, false, livetv.ErrStreamUnreadable
	default:
		return 0, false, livetv.ErrUpstreamUnavailable
	}
}

// errLostSync is a stream that lost sync and did not find it again within
// the probe's window.
var errLostSync = errors.New("ingest: sync lost")

// recover finds sync again after it was lost at at: an offset where three
// packets in a row start on the sync byte, reading on while the bytes held
// do not show one, each byte searched once, up to end (an offset of buf).
func (p *prober) recover(at, end int) (int, error) {
	for {
		if next := resync(p.buf[at:]); next >= 0 {
			return at + next, nil
		}
		// Every offset before the last two packets' worth was looked at.
		at = max(at, len(p.buf)-2*tsBytes)
		if len(p.buf) >= end {
			return at, errLostSync
		}
		if err := p.fill(len(p.buf) + 3*tsBytes); err != nil {
			return at, err
		}
	}
}

// findSync looks for three sync bytes a packet apart within probeSyncBytes,
// refusing at once what is plainly not a transport stream.
func (p *prober) findSync() error {
	for {
		want := len(p.buf) + 4096
		if want > probeSyncBytes {
			want = probeSyncBytes
		}
		err := p.fill(want)
		// A stream first, wherever its sync starts: after stuffing, or
		// joined in the middle of a packet.
		if i := resync(p.buf); i >= 0 {
			p.start = i
			return nil
		}
		// Then, with a window read whole (or the whole body), what else it
		// is: a message, or something that is not a stream.
		if len(p.buf) >= documentSniffBytes || err != nil {
			if isDocument(p.buf) {
				return errDocument
			}
			if len(p.buf) >= 16 && notTransportStream(p.buf) {
				return livetv.ErrStreamUnreadable
			}
		}
		if err != nil {
			if len(p.buf) > 0 && errors.Is(err, io.ErrUnexpectedEOF) && !plausiblePrefix(p.buf) {
				// A whole body without sync is not a transport stream.
				return livetv.ErrStreamUnreadable
			}
			return livetv.ErrUpstreamUnavailable
		}
		if len(p.buf) >= probeSyncBytes {
			return livetv.ErrStreamUnreadable
		}
	}
}

// errDocument is a source that answered a stream's address with a
// document: an HTML or XML page, a JSON answer, a line of text. It is what
// a provider sends for a channel off the air or an account at its limit,
// so it is a source that cannot be reached for now (ErrUpstreamUnavailable).
var errDocument = fmt.Errorf("%w: the source answered with a document", livetv.ErrUpstreamUnavailable)

// manifestRoots are found in the manifests of the segmented formats other
// than HLS: their root elements, a namespace's or none, and DASH's schema.
var manifestRoots = [][]byte{[]byte("<MPD"), []byte(":MPD"), []byte("urn:mpeg:dash:schema:mpd"), []byte("<SmoothStreamingMedia"),
	[]byte("<manifest")}

// documentSniffBytes is how much of a body isDocument reads as text.
const documentSniffBytes = 512

// isDocument recognizes a document by what it holds, whatever its declared
// type: its first documentSniffBytes are text throughout (valid UTF-8, no
// control byte but blank space), and it is not a playlist or another
// format's manifest, which are a stream's own description, or a list of
// channels, not a message. Markup, JSON and a line of text all qualify. A
// stream never does: its packets hold bytes that are not text.
func isDocument(head []byte) bool {
	window := head[:min(len(head), documentSniffBytes)]
	if len(head) > documentSniffBytes {
		// A character cut at the window's end is not a fault.
		for i := 0; i < utf8.UTFMax-1 && len(window) > 0 && !utf8.Valid(window); i++ {
			window = window[:len(window)-1]
		}
	}
	trimmed := bytes.TrimLeft(window, " \t\r\n\xef\xbb\xbf")
	if len(trimmed) == 0 || bytes.HasPrefix(trimmed, []byte("#EXT")) || !utf8.Valid(trimmed) {
		return false
	}
	for _, b := range trimmed {
		if b < 0x20 && b != '\t' && b != '\r' && b != '\n' || b == 0x7F {
			return false
		}
	}
	if trimmed[0] == '<' {
		for _, root := range manifestRoots {
			if bytes.Contains(head, root) {
				return false
			}
		}
	}
	return true
}

// notTransportStream recognizes the bodies a source sends instead of a
// stream that are not documents (isDocument): a playlist, a media file.
func notTransportStream(head []byte) bool {
	trimmed := bytes.TrimLeft(head, " \t\r\n\xef\xbb\xbf")
	switch {
	case len(trimmed) == 0:
		return false
	case trimmed[0] == '<', trimmed[0] == '{', trimmed[0] == '[':
		return true
	case bytes.HasPrefix(trimmed, []byte("#EXT")):
		return true
	case len(head) >= 8 && (bytes.Equal(head[4:8], []byte("ftyp")) || bytes.Equal(head[4:8], []byte("moof")) || bytes.Equal(head[4:8], []byte("styp"))):
		return true
	}
	return false
}

// resync finds the first offset in b with a sync byte three packets running.
func resync(b []byte) int {
	for i := 0; i+2*tsBytes < len(b); i++ {
		if b[i] == tsSync && b[i+tsBytes] == tsSync && b[i+2*tsBytes] == tsSync {
			return i
		}
	}
	return -1
}

func (p *prober) packet(pkt []byte) error {
	pid := uint16(pkt[1]&0x1F)<<8 | uint16(pkt[2])
	pusi := pkt[1]&0x40 != 0
	if p.mapped && pkt[1]&0x80 != 0 {
		// A tuner's mark of a damaged packet. What it was the middle of is not to be
		// believed either: the next packet unit begins anew.
		switch pid {
		case p.info.VideoPID:
			p.video, p.es = nil, esScanner{}
		case p.info.AudioPID:
			p.audio, p.audioScan = nil, audioScanner{}
		}
		return nil
	}
	scrambled := pkt[3]&0xC0 != 0
	afc := (pkt[3] >> 4) & 0x3
	if afc&0x1 == 0 {
		return nil
	}
	payload := pkt[4:]
	if afc == 0x3 {
		n := int(pkt[4])
		if 1+n >= len(payload) {
			return nil
		}
		payload = payload[1+n:]
	}
	if scrambled {
		// It cannot be read. A few say nothing of the channel: run judges
		// the whole probe.
		p.scrambled = p.scrambled || p.mapped && pid == p.info.VideoPID
		return nil
	}
	switch {
	case !p.mapped:
		p.tables.Read(pid, pusi, pkt, payload)
		program := p.tables.Current
		if program.Number == 0 {
			return nil
		}
		p.info = program.Update(p.info)
		switch {
		case p.info.AudioCodec == codecAC4:
			return p.unsupported()
		case p.info.VideoCodec == "":
			return livetv.ErrStreamUnreadable
		}
		p.mapped = true
		// Private AAC framing is not read. Its unknown layout and profile
		// make the planner transcode it.
		p.audioDone = p.info.AudioCodec == "" || (p.info.AudioCodec == codecAAC && p.info.AudioType != mpegts.ADTS)
		p.mapOffset, p.waitsUntil = len(p.buf)-p.start, p.now().Add(probeH264Wait)
		if end, ok := p.ctx.Deadline(); ok && end.Add(-probeReserve).Before(p.waitsUntil) {
			p.waitsUntil = end.Add(-probeReserve)
		}
	case pid == p.info.VideoPID && !p.videoDone:
		p.clear = true
		p.videoPayload(pusi, payload)
	case pid == p.info.AudioPID && !p.audioDone:
		p.audioPayload(pusi, payload)
	}
	return nil
}

// videoPayload gathers the video's elementary stream from its first packet
// unit on and looks in it for the sequence header and caption data.
func (p *prober) videoPayload(pusi bool, payload []byte) {
	if pusi {
		payload = skipPESHeader(payload)
	} else if p.video == nil {
		return
	}
	if p.video == nil {
		p.video = []byte{}
	}
	p.captions.Push(payload)
	p.info.Captions = p.captions.Services
	p.video = append(p.video, payload...)
	switch p.info.VideoCodec {
	case codecH264:
		p.videoDone = p.es.scan(p.video, p.es.h264Unit(&p.info))
	case codecHEVC:
		p.videoDone = p.es.scan(p.video, p.es.h265Unit(&p.info))
	case codecMPEG2, "mpeg1video":
		p.videoDone = p.es.scan(p.video, p.es.mpeg2Unit(&p.info))
	default:
		p.videoDone = true
	}
	if p.videoRead += len(payload); p.videoRead > p.headerBytes() {
		p.videoDone = true
	}
	if p.es.from > probeSyncBytes {
		p.video = p.es.forget(p.video)
	}
}

// headerBytes is how much is read for the video's header. Video that is all
// scrambled so far has none to wait for.
func (p *prober) headerBytes() int {
	switch {
	case p.info.VideoCodec == codecHEVC && (p.clear || !p.scrambled),
		p.info.VideoCodec == codecH264 && p.clear && p.now().Before(p.waitsUntil):
		return probeKeyframeBytes
	}
	return probeHeaderBytes
}

// skipPESHeader skips a packet unit's header to its elementary stream.
func skipPESHeader(payload []byte) []byte {
	if len(payload) < 9 || payload[0] != 0 || payload[1] != 0 || payload[2] != 1 {
		return payload
	}
	if end := 9 + int(payload[8]); end <= len(payload) {
		return payload[end:]
	}
	return payload
}

// audioPayload gathers the audio from its first packet unit on and reads
// its first frame header.
func (p *prober) audioPayload(pusi bool, payload []byte) {
	if pusi {
		payload = skipPESHeader(payload)
		if p.audio == nil {
			p.audio = []byte{}
		}
	} else if p.audio == nil {
		return
	}
	p.audio = append(p.audio, payload...)
	p.audioDone = p.audioScan.scan(p.info.AudioCodec, p.audio, &p.info) || len(p.audio) > maxProbeAudioBytes
}

// plausiblePrefix reports a body too short to show sync three packets
// running whose packets so far each start on the sync byte: a stream cut
// short, which is a source to try again, not a body that is no stream.
func plausiblePrefix(b []byte) bool {
	// Cut before three packets: from the first byte, any part of a stream.
	if len(b) < 3*tsBytes && framedFrom(b, 0) {
		return true
	}
	// After leading junk (passed over within the sync search, as a whole
	// stream after it would be): at least one whole packet whose header
	// reads as one, so a short body that only holds the sync byte is not
	// taken for a stream.
	for first := 1; first < min(len(b), probeSyncBytes); first++ {
		tail := len(b) - first
		if tail < tsBytes {
			break
		}
		if tail < 3*tsBytes && framedFrom(b, first) && plausibleHeader(b[first:first+4]) {
			return true
		}
	}
	return false
}

// framedFrom reports whether every packet start from first to the end of b
// holds the sync byte.
func framedFrom(b []byte, first int) bool {
	for i := first; i < len(b); i += tsBytes {
		if b[i] != tsSync {
			return false
		}
	}
	return true
}

// plausibleHeader reports whether h, a packet's first four bytes, reads as
// a header: the sync byte, no transport error, and a payload or an
// adaptation field.
func plausibleHeader(h []byte) bool {
	return h[0] == tsSync && h[1]&0x80 == 0 && h[3]&0x30 != 0
}
