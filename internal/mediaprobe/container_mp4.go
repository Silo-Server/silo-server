package mediaprobe

import (
	"bytes"
	"context"
	"io"
	"math"
	"strconv"
	"time"
	"unicode/utf8"
)

const (
	mp4EAC3           = "ec-3"
	maxMP4ProbeBoxes  = 64
	mp4ChapterTrack   = "chapter"
	mp4MacEpochOffset = 2082844800 // seconds between 1904-01-01 and 1970-01-01
	mp4MaxUnixTime    = 1 << 38
)

type mp4ProbeFile struct {
	reader io.ReaderAt
	media  byteSpan
	movie  []byte
	brand  map[string]string
}

type mp4ProbeTrack struct {
	first, latestPresentation byteSpan
	kind                      string
	id, chapterID             uint32
	tkhdWidth, tkhdHeight     uint64 // 16.16 fixed point in tkhd
	timescale                 uint32
	mediaTicks                uint64
	sampleCount               uint32
	sampleBytes               uint64
	start, end, duration      float64
	syncSeconds, peakRate     float64
	maxPTSJump                float64
	longCompositionOffset     bool
	language                  string
	entry                     []byte
	enabled                   bool
	forced, hearingImpaired   bool
	chapterSamples            []mp4ChapterSample
	hasCompositionTimes       bool
	skipsFirst                bool // FFmpeg may not decode the first sample.
	eac3Offsets               []int64
	firstEAC3                 []byte
}

func probeMP4Result(ctx context.Context, source io.ReaderAt, size int64, tailSeconds float64, tailSeek *float64) ContainerProbeResult {
	r := newProbeReader(source, size)
	defer r.release()
	file, ok := readMP4ProbeFile(r, size)
	if !ok {
		return ContainerProbeResult{}
	}
	tracks, udta, movieDuration, creationTime, ok := file.movieTracks(ctx)
	if !ok {
		return ContainerProbeResult{}
	}
	probe, hasVideo := mp4Timeline(tracks, file.brand)
	if probe == nil {
		return ContainerProbeResult{}
	}
	end := probe.Start + probe.Duration
	seek := max(probe.Start, end-tailSeconds)
	if tailSeek != nil {
		seek = *tailSeek
	}
	result := file.verifyTail(ctx, tracks, seek)
	if tailSeek != nil || !hasVideo || math.Abs(movieDuration-end) > 0.1 {
		return result
	}
	// A large MP4 may still need FFprobe for its stream metadata.
	// Offer the indexed seek only as a hint for that fallback. FFprobe
	// must confirm both the interval and a media packet within it.
	if file.media.size() > maxTailReadBytes && seek > 0 && boundedMP4Seek(tracks, seek) {
		result.PacketSeek = seek
	}
	if creationTime > 0 {
		if creationTime < mp4MacEpochOffset || creationTime-mp4MacEpochOffset > mp4MaxUnixTime {
			return result
		}
		probe.Tags["creation_time"] = time.Unix(int64(creationTime-mp4MacEpochOffset), 0).UTC().Format("2006-01-02T15:04:05.000000Z")
	}
	if udta != nil && !readMP4UserData(probe, udta) || !file.readChapterTrack(probe, tracks) ||
		file.audioNeedsFFprobe(tracks, probe.Start) {
		return result
	}
	for i, t := range tracks {
		stream, ok := file.stream(t)
		if !ok {
			return result
		}
		stream.Index = i
		probe.Streams = append(probe.Streams, stream)
	}
	result.PacketSeek = 0
	result.Probe = probe
	return result
}

// A seek can land far before the requested interval. A long gap
// between keyframes or a video that ends before the audio can make
// FFprobe read more than the separate packet check would allow.
// Estimate the span from the validated tables. This is only a cost
// check, never evidence that the file reaches the requested time.
func boundedMP4Seek(tracks []mp4ProbeTrack, seek float64) bool {
	var gap float64
	for _, t := range tracks {
		if t.kind == streamVideo {
			// FFprobe stops at the first PTS past the interval. A
			// reordered picture can precede even continuous audio.
			if t.start > seek || t.end <= seek || t.longCompositionOffset {
				return false
			}
			gap = max(gap, t.syncSeconds)
		}
	}
	// Allow for two seconds of composition offsets and the one
	// second probe window. Stay well below the 4 MiB JSON limit.
	const maxPackets = 8192
	var packets float64
	var hasTimestamp bool
	for _, t := range tracks {
		packets += min(float64(t.sampleCount), math.Ceil((gap+3)*t.peakRate)+1)
		// The compact read needs a timestamp inside the one second
		// window. A long sample can span it without starting in it.
		if t.isMedia() && t.start <= seek && t.maxPTSJump < 1 && t.end > seek+t.maxPTSJump {
			hasTimestamp = true
		}
	}
	return hasTimestamp && packets <= maxPackets
}

func (file mp4ProbeFile) verifyTail(ctx context.Context, tracks []mp4ProbeTrack, seek float64) ContainerProbeResult {
	verifiedEnd := math.Inf(1)
	for _, t := range tracks {
		if t.isMedia() {
			verifiedEnd = min(verifiedEnd, t.end)
		}
	}
	// FFprobe can start at an earlier keyframe and seek other tracks from
	// that keyframe. Within the read budget, cover every indexed packet.
	// Larger files can still use native metadata and FFprobe's tail check.
	if !(seek < verifiedEnd) || math.IsInf(verifiedEnd, 1) ||
		file.media.size() > maxTailReadBytes || !file.readMedia(ctx, tracks) {
		return ContainerProbeResult{}
	}
	return ContainerProbeResult{
		Whole: true, VerifiedFrom: math.Inf(-1), VerifiedEnd: math.Nextafter(verifiedEnd, math.Inf(-1)),
	}
}

// A later sample can carry Atmos or a dependent substream. Check every
// header during the existing media read. Only handle the final media
// track here so a fallback never rereads later tracks' opening packets.
func (f mp4ProbeFile) readMedia(ctx context.Context, tracks []mp4ProbeTrack) bool {
	var last *mp4ProbeTrack
	var latestStart float64
	for i := range tracks {
		if tracks[i].isMedia() {
			last = &tracks[i]
			latestStart = max(latestStart, last.start)
		}
	}
	// Allow encoder delay within one syncframe. Later streams can
	// fall outside FFprobe's opening analysis window.
	if last == nil || last.eac3Offsets == nil || latestStart*float64(last.timescale) >= 1536 {
		return f.media.readAll(ctx, f.reader)
	}
	rest := f.media
	var buf [32 << 10]byte
	frame := buf[:last.first.size()]
	var first []byte
	for i, at := range last.eac3Offsets {
		gap := byteSpan{rest.start, at}
		if ctx.Err() != nil || !gap.readInto(ctx, f.reader, buf[:]) || !readAt(f.reader, frame, at) {
			return false
		}
		rest.start = at + last.first.size()
		if i == 0 {
			if !validEAC3CRC(frame) {
				return rest.readInto(ctx, f.reader, buf[:])
			}
			first = bytes.Clone(frame)
		}
		// Require identical sync, size, sample rate and channel mode,
		// bsid 16 and no compression, mixing, info or addbsi flags.
		if !bytes.Equal(frame[:6], first[:6]) || frame[5]>>3 != 16 || frame[6]&0x3c != 0 {
			return rest.readInto(ctx, f.reader, buf[:])
		}
	}
	if !rest.readInto(ctx, f.reader, buf[:]) {
		return false
	}
	last.firstEAC3 = first
	return true
}

func (file mp4ProbeFile) movieTracks(ctx context.Context) ([]mp4ProbeTrack, []byte, float64, uint64, bool) {
	var movieScale uint32
	var movieLength, creationTime uint64
	var tracks []mp4ProbeTrack
	var udta []byte
	samplesLeft := uint32(maxMP4ProbeSamples)
	if !walkMP4Boxes(file.movie, func(kind string, body []byte) bool {
		switch kind {
		case "mvhd":
			if movieScale > 0 {
				return false
			}
			movieScale, movieLength, creationTime = mp4MovieHeaderTimes(body)
			return movieScale > 0 && validTimeline(float64(movieLength)/float64(movieScale))
		case "trak":
			if movieScale == 0 || len(tracks) == maxProbeTracks {
				return false
			}
			track, ok := file.readTrack(ctx, body, movieScale, &samplesLeft)
			if ok {
				tracks = append(tracks, track)
			}
			return ok
		case "udta":
			if udta != nil {
				return false
			}
			udta = body
		case "free":
		default: // Includes mvex, compressed movies and alternate metadata.
			return false
		}
		return true
	}) || len(tracks) == 0 {
		return nil, nil, 0, 0, false
	}
	return tracks, udta, float64(movieLength) / float64(movieScale), creationTime, true
}

func mp4Timeline(tracks []mp4ProbeTrack, brand map[string]string) (*ContainerProbe, bool) {
	probe := &ContainerProbe{Start: math.Inf(1), Tags: brand}
	var end, textEnd, textStart float64
	textStart = math.Inf(1)
	var hasVideo bool
	for i, track := range tracks {
		for _, prev := range tracks[:i] {
			if prev.id == track.id {
				return nil, false
			}
		}
		if !track.isMedia() {
			textStart, textEnd = min(textStart, track.start), max(textEnd, track.start+track.duration)
			continue
		}
		probe.Start = min(probe.Start, track.start)
		end = max(end, track.start+track.duration)
		hasVideo = hasVideo || track.kind == streamVideo
	}
	if math.IsInf(probe.Start, 1) {
		return nil, false
	}
	if textStart < probe.Start && probe.Start-textStart < 1 {
		probe.Start = textStart
	}
	if textEnd > end && textEnd-end < 1 {
		end = textEnd
	}
	probe.Duration = roundMicros(end - probe.Start)
	if !validTimeline(probe.Duration) {
		return nil, false
	}
	return probe, hasVideo
}

func roundMicros(seconds float64) float64 { return math.Round(seconds*1e6) / 1e6 }

func readMP4ProbeFile(r io.ReaderAt, size int64) (mp4ProbeFile, bool) {
	f := mp4ProbeFile{reader: r}
	for off, count := int64(0), 0; off < size; count++ {
		if count >= maxMP4ProbeBoxes {
			return f, false
		}
		kind, body, ok := readMP4Span(r, off, size)
		if !ok {
			return f, false
		}
		if count == 0 && kind != "ftyp" {
			return f, false
		}
		switch kind {
		case "ftyp":
			if count != 0 || body.size() < 8 || body.size() > 256 || body.size()%4 != 0 {
				return f, false
			}
			brand := make([]byte, body.size())
			if !readAt(r, brand, body.start) || !utf8.Valid(brand[:4]) || !utf8.Valid(brand[8:]) {
				return f, false
			}
			// MOV and unrecognized brands can change the sample description
			// and metadata interpretation.
			switch string(brand[:4]) {
			case "isom", "iso2", "mp41", "mp42", mp4AVC, "M4V ":
			default:
				return f, false
			}
			f.brand = map[string]string{"major_brand": string(brand[:4]), "minor_version": strconv.FormatUint(uint64(be.Uint32(brand[4:8])), 10),
				"compatible_brands": string(brand[8:])}
		case "moov":
			if f.movie != nil || body.size() <= 0 || body.size() > maxProbeIndex {
				return f, false
			}
			f.movie = make([]byte, body.size())
			if !readAt(r, f.movie, body.start) {
				return f, false
			}
		case "mdat":
			if f.media.end != 0 || body.size() <= 0 {
				return f, false
			}
			f.media = body
		case "free", "skip", "wide":
		default: // Includes moof and styp.
			return f, false
		}
		off = body.end
	}
	return f, f.movie != nil && f.media.end > 0
}

func readMP4Span(r io.ReaderAt, off, size int64) (string, byteSpan, bool) {
	var header [16]byte
	if size-off < 8 || !readAt(r, header[:8], off) {
		return "", byteSpan{}, false
	}
	n, h := uint64(be.Uint32(header[:4])), int64(8)
	if n == 1 {
		if size-off < 16 || !readAt(r, header[8:], off+8) {
			return "", byteSpan{}, false
		}
		n, h = be.Uint64(header[8:]), 16
	}
	if n > math.MaxInt64 || int64(n) < h || int64(n) > size-off {
		return "", byteSpan{}, false
	}
	body := byteSpan{off + h, off + int64(n)}
	kind := string(header[4:8])
	return kind, body, true
}

func walkMP4Boxes(data []byte, visit func(string, []byte) bool) bool {
	for len(data) >= 8 {
		size, header := uint64(be.Uint32(data)), uint64(8)
		if size == 1 && len(data) >= 16 {
			size, header = be.Uint64(data[8:]), 16
		}
		if size < header || size > uint64(len(data)) || !visit(string(data[4:8]), data[header:size]) {
			return false
		}
		data = data[size:]
	}
	return len(data) == 0
}

func mp4MovieHeaderTimes(data []byte) (scale uint32, length uint64, creationTime uint64) {
	switch {
	case len(data) >= 20 && be.Uint32(data) == 0:
		scale, length, creationTime = be.Uint32(data[12:]), uint64(be.Uint32(data[16:])), uint64(be.Uint32(data[4:]))
	case len(data) >= 32 && be.Uint32(data) == 1<<24:
		scale, length, creationTime = be.Uint32(data[20:]), be.Uint64(data[24:]), be.Uint64(data[4:])
	}
	if scale == 0 || scale > math.MaxInt32 {
		return 0, 0, 0
	}
	return scale, length, creationTime
}

func mp4Times(data []byte) (uint32, uint64) {
	scale, length, _ := mp4MovieHeaderTimes(data)
	return scale, length
}

func (f mp4ProbeFile) readTrack(ctx context.Context, data []byte, movieScale uint32, samplesLeft *uint32) (mp4ProbeTrack, bool) {
	var t mp4ProbeTrack
	var edits, media []byte
	if !walkMP4Boxes(data, func(kind string, b []byte) bool {
		switch kind {
		case "tkhd":
			if t.id != 0 || len(b) != 84 || b[0] != 0 {
				return false
			}
			t.enabled = b[3]&1 != 0
			t.id = be.Uint32(b[12:])
			t.tkhdWidth, t.tkhdHeight = uint64(be.Uint32(b[76:])), uint64(be.Uint32(b[80:]))
			// The scanner's displayed geometry must be unambiguous.
			return bytes.Equal(b[40:76], []byte{0, 1, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 1, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0x40, 0, 0, 0})
		case "edts":
			if edits != nil {
				return false
			}
			return walkMP4Boxes(b, func(k string, v []byte) bool {
				if k != "elst" || edits != nil {
					return false
				}
				edits = v
				return true
			})
		case "tref":
			if t.chapterID != 0 || len(b) != 12 || be.Uint32(b) != 12 || string(b[4:8]) != "chap" {
				return false
			}
			t.chapterID = be.Uint32(b[8:])
			return t.chapterID != 0
		case "udta":
			return t.readTrackUserData(b)
		case "mdia":
			if media != nil {
				return false
			}
			media = b
		default:
			return false
		}
		return true
	}) || t.id == 0 || media == nil {
		return t, false
	}
	table, ok := t.sampleTable(media)
	if !ok {
		return t, false
	}
	tables, ok := readMP4SampleTables(table)
	ok = ok && tables.readSamples(ctx, &t, f.media, edits, movieScale, samplesLeft)
	return t, ok
}

func (t *mp4ProbeTrack) sampleTable(media []byte) ([]byte, bool) {
	var table []byte
	if !walkMP4Boxes(media, func(kind string, b []byte) bool {
		switch kind {
		case "mdhd":
			return t.readMediaHeader(b)
		case "hdlr":
			if t.kind != "" || len(b) < 24 || be.Uint32(b) != 0 || be.Uint32(b[4:]) != 0 {
				return false
			}
			switch string(b[8:12]) {
			case "vide":
				t.kind = streamVideo
			case "soun":
				t.kind = streamAudio
			case "sbtl", "subt":
				t.kind = streamSubtitle
			case "text":
				t.kind = mp4ChapterTrack
			default:
				return false
			}
		case "minf":
			if table != nil {
				return false
			}
			table = localMP4SampleTable(b)
			return table != nil
		default:
			return false
		}
		return true
	}) || t.kind == "" || t.timescale == 0 {
		return nil, false
	}
	return table, true
}

func (t *mp4ProbeTrack) readMediaHeader(b []byte) bool {
	if t.timescale != 0 || len(b) != 24 && len(b) != 36 {
		return false
	}
	t.timescale, t.mediaTicks = mp4Times(b)
	packed := be.Uint16(b[len(b)-4:])
	if packed == 0 {
		t.language = "eng" // QuickTime's language code zero.
		return t.timescale > 0 && validTimeline(float64(t.mediaTicks)/float64(t.timescale))
	}
	var language [3]byte
	for i := range language {
		code := (packed >> (10 - 5*i)) & 31
		if code < 1 || code > 26 {
			return false
		}
		language[i] = byte(code + 0x60)
	}
	t.language = string(language[:])
	return t.timescale > 0 && validTimeline(float64(t.mediaTicks)/float64(t.timescale))
}

func localMP4SampleTable(b []byte) []byte {
	var table []byte
	var local bool
	if !walkMP4Boxes(b, func(k string, v []byte) bool {
		switch k {
		case "dinf":
			local = bytes.Equal(v, []byte{0, 0, 0, 28, 'd', 'r', 'e', 'f', 0, 0, 0, 0, 0, 0, 0, 1, 0, 0, 0, 12, 'u', 'r', 'l', ' ', 0, 0, 0, 1})
		case "stbl":
			if table != nil {
				return false
			}
			table = v
		case "vmhd", "smhd", "nmhd", "gmhd":
		default:
			return false
		}
		return true
	}) || !local {
		return nil
	}
	return table
}

// audioNeedsFFprobe reports audio that FFprobe describes differently because of
// where the tracks start. It may not reach a late track, like in Matroska. It
// also counts video at the average frame rate and reads tracks up to a second
// apart, so its five seconds can pass early. Until the video starts it keeps
// reading AC-3 and describes that from the last packet. Tracks normally start
// within a quarter of a second of each other.
func (f mp4ProbeFile) audioNeedsFFprobe(tracks []mp4ProbeTrack, start float64) bool {
	var hasAC3, lateVideo bool
	for _, t := range tracks {
		late := t.start-start > 0.5
		switch entry := string(t.entry[:4]); {
		case t.kind == streamVideo:
			lateVideo = lateVideo || late
		case t.kind != streamAudio || entry == mp4Opus || entry == mp4FLAC:
		case late || t.first.start-f.media.start > 4_500_000:
			return true
		default:
			hasAC3 = hasAC3 || entry == mp4AC3 || entry == mp4EAC3
		}
	}
	return hasAC3 && lateVideo
}

func (t *mp4ProbeTrack) isMedia() bool { return t.kind == streamAudio || t.kind == streamVideo }

func (f mp4ProbeFile) stream(t mp4ProbeTrack) (Stream, bool) {
	entry, b := string(t.entry[:4]), t.entry[4:]
	var s Stream
	switch t.kind {
	case streamVideo:
		video, ok := mp4Video(entry, b)
		// A fractional display size still permits a complete index check.
		// Leave its aspect ratio and other stream facts to FFprobe.
		if !ok || video.width<<16 != t.tkhdWidth || video.height<<16 != t.tkhdHeight || !video.firstSample(f.reader, t.first) {
			return s, false
		}
		s = video.stream
		s.Width, s.Height = int(video.width), int(video.height) //nolint:gosec // SPS dimensions are at most 16384.
		// When neither the codec nor pasp declares a pixel aspect ratio,
		// FFprobe leaves the display ratio unknown.
		if video.sarW != 0 {
			s.DisplayAspectRatio = displayRatio(video.width*video.sarW, video.height*video.sarH)
		}
		s.AvgFrameRate = rate(uint64(t.sampleCount)*uint64(t.timescale), t.mediaTicks)
	case streamAudio:
		var ok bool
		s, ok = f.audioStream(entry, b, t)
		if !ok || t.hasCompositionTimes || t.firstEAC3 == nil && !t.first.readable(f.reader) {
			return s, false
		}
	case streamSubtitle:
		if entry != "tx3g" {
			return s, false
		}
		s = Stream{CodecType: streamSubtitle, CodecName: "mov_text"}
	case mp4ChapterTrack:
		s = Stream{CodecType: "data", CodecName: "bin_data"}
	}
	s.ID = ScalarString(strconv.FormatUint(uint64(t.id), 10))
	s.Disposition = Disposition{Default: flag(t.enabled), Forced: flag(t.forced), HearingImpaired: flag(t.hearingImpaired)}
	s.Tags = map[string]string{"language": t.language}
	s.StartTime = seconds(t.start)
	s.Duration = seconds(t.duration)
	// libavformat uses the total bytes and the original media length.
	if t.sampleBytes > math.MaxInt64/8/uint64(t.timescale) {
		return s, false
	}
	if s.BitRate == "" {
		s.BitRate = strconv.FormatUint(t.sampleBytes*8*uint64(t.timescale)/t.mediaTicks, 10)
	}
	return s, true
}

func mp4Video(entry string, b []byte) (videoConfig, bool) {
	var v videoConfig
	if len(b) < 78 || be.Uint16(b[40:]) != 1 {
		return v, false
	}
	boxes, ok := readMP4VideoBoxes(entry, b[78:])
	if !ok {
		return v, false
	}
	switch entry {
	case mp4AVC:
		v, ok = avcConfig(boxes.config)
	case "hvc1", "hev1", "dvh1", "dvhe":
		v, ok = hevcConfig(boxes.config)
	}
	if !ok || v.width != uint64(be.Uint16(b[24:])) || v.height != uint64(be.Uint16(b[26:])) {
		return v, false
	}
	if boxes.dolby != nil {
		d, ok := readDolbyVisionConfig(boxes.dolby)
		if !ok || v.h264 {
			return v, false
		}
		v.stream.SideDataList = append(v.stream.SideDataList, d)
	} else if entry == "dvh1" || entry == "dvhe" {
		return v, false
	}
	if boxes.sar != nil {
		if len(boxes.sar) != 8 || !v.setSAR(uint64(be.Uint32(boxes.sar)), uint64(be.Uint32(boxes.sar[4:]))) {
			return v, false
		}
	}
	if boxes.color != nil {
		if len(boxes.color) != 11 || string(boxes.color[:4]) != "nclx" || boxes.color[10]&0x7f != 0 ||
			!v.setContainerColors(uint64(be.Uint16(boxes.color[4:])), uint64(be.Uint16(boxes.color[6:])), uint64(be.Uint16(boxes.color[8:])), boxes.color[10]>>7) {
			return v, false
		}
	}
	return v, true
}

type mp4VideoBoxes struct {
	config, color, sar, dolby []byte
}

func readMP4VideoBoxes(entry string, b []byte) (mp4VideoBoxes, bool) {
	var boxes mp4VideoBoxes
	if !walkMP4Boxes(b, func(k string, d []byte) bool {
		switch k {
		case "avcC", "hvcC":
			if boxes.config != nil || (entry == mp4AVC) != (k == "avcC") {
				return false
			}
			boxes.config = d
		case dolbyVisionAVCConfig, dolbyVisionHEVCConfig:
			if boxes.dolby != nil {
				return false
			}
			boxes.dolby = d
		case "pasp":
			if boxes.sar != nil {
				return false
			}
			boxes.sar = d
		case "colr":
			if boxes.color != nil {
				return false
			}
			boxes.color = d
		case "btrt":
			return len(d) == 12
		case "fiel":
			return bytes.Equal(d, []byte{1, 0}) // Progressive
		default:
			return false
		}
		return true
	}) {
		return boxes, false
	}
	return boxes, true
}

func (v *videoConfig) setSAR(w, h uint64) bool {
	if w == 0 || h == 0 || w > 1<<24 || h > 1<<24 ||
		v.sarW != 0 && v.sarW*h != v.sarH*w {
		return false
	}
	v.sarW, v.sarH = w, h
	return true
}

func (v *videoConfig) setContainerColors(primaries, transfer, matrix uint64, full byte) bool {
	s := v.stream
	if !setVideoColors(&s, primaries, transfer, matrix) {
		return false
	}
	s.ColorRange = "tv"
	if full == 1 {
		s.ColorRange = "pc"
	}
	// FFprobe 6.1 can ignore MP4 colors absent from the HEVC
	// bitstream. Let the configured FFprobe settle such files.
	for _, pair := range [][2]string{{v.stream.ColorPrimaries, s.ColorPrimaries}, {v.stream.ColorTransfer, s.ColorTransfer},
		{v.stream.ColorSpace, s.ColorSpace}, {v.stream.ColorRange, s.ColorRange}} {
		if (!v.h264 || pair[0] != "") && pair[0] != pair[1] {
			return false
		}
	}
	// AVC full-range YUV takes its pixel format from SPS, not colr.
	if v.h264 && full == 1 && v.stream.ColorRange == "" {
		return false
	}
	v.stream = s
	return true
}

func (f mp4ProbeFile) audioStream(entry string, b []byte, t mp4ProbeTrack) (Stream, bool) {
	if len(b) < 28 || be.Uint16(b[8:]) != 0 {
		return Stream{}, false
	}
	config := readMP4AudioConfig(entry, b[28:])
	if config == nil {
		return Stream{}, false
	}
	var s Stream
	var ok bool
	switch entry {
	case mp4EAC3:
		if t.firstEAC3 == nil {
			return Stream{}, false
		}
		s, ok = eac3Sample(bytes.NewReader(t.firstEAC3), byteSpan{end: int64(len(t.firstEAC3))})
		ok = ok && t.timescale == uint32(be.Uint16(b[24:])) && s.Channels == int(be.Uint16(b[16:])) &&
			be.Uint16(b[18:]) == 16 && be.Uint32(b[20:]) == 0 && matchesEAC3Box(config, s)
	case mp4AC3:
		s, ok = ac3Sample(f.reader, t.first)
		ok = ok && matchesAC3Box(config, s)
	case mp4AAC:
		first := t.first
		if t.skipsFirst {
			first = byteSpan{}
		}
		s, ok = aacStream(f.reader, first, config)
	case mp4Opus:
		s, ok = mp4OpusStream(config)
	case mp4FLAC:
		if len(config) < 4 || be.Uint32(config) != 0 {
			return Stream{}, false
		}
		s, ok = flacStream(f.reader, t.first, config[4:])
	}
	return s, ok && s.SampleRate == strconv.Itoa(int(be.Uint16(b[24:]))) && be.Uint16(b[26:]) == 0
}

func readMP4AudioConfig(entry string, data []byte) []byte {
	var box string
	switch entry {
	case mp4AAC:
		box = "esds"
	case mp4AC3:
		box = "dac3"
	case mp4EAC3:
		box = "dec3"
	case mp4Opus:
		box = "dOps"
	case mp4FLAC:
		box = "dfLa"
	default:
		return nil
	}
	var config []byte
	if !walkMP4Boxes(data, func(k string, d []byte) bool {
		switch k {
		case box:
			if config != nil || len(d) == 0 {
				return false
			}
			config = d
			if entry == mp4AAC {
				config = aacESDS(d)
			}
			return config != nil
		case "btrt":
			return len(d) == 12
		default:
			return false
		}
	}) {
		return nil
	}
	return config
}

func aacESDS(data []byte) []byte {
	if len(data) < 4 || be.Uint32(data) != 0 {
		return nil
	}
	es, rest := mp4Descriptor(data[4:], 3)
	if len(es) < 3 || len(rest) != 0 || es[2] != 0 {
		return nil
	}
	decoder, sl := mp4Descriptor(es[3:], 4)
	if len(decoder) < 13 || decoder[0] != 0x40 || decoder[1] != 0x15 {
		return nil
	}
	setup, left := mp4Descriptor(sl, 6)
	if !bytes.Equal(setup, []byte{2}) || len(left) != 0 {
		return nil
	}
	config, trailing := mp4Descriptor(decoder[13:], 5)
	if len(trailing) != 0 {
		return nil
	}
	return config
}

func mp4Descriptor(data []byte, tag byte) ([]byte, []byte) {
	if len(data) < 2 || data[0] != tag {
		return nil, nil
	}
	data = data[1:]
	var n int
	for range 4 {
		if len(data) == 0 {
			break
		}
		size := data[0]
		data = data[1:]
		n = n<<7 | int(size&127)
		if size&128 == 0 {
			if n <= len(data) {
				return data[:n], data[n:]
			}
			break
		}
	}
	return nil, nil
}

func readMP4UserData(p *ContainerProbe, data []byte) bool {
	return walkMP4Boxes(data, func(kind string, b []byte) bool {
		switch kind {
		case "meta":
			if len(b) < 4 || be.Uint32(b) != 0 {
				return false
			}
			return walkMP4Boxes(b[4:], func(kind string, b []byte) bool {
				switch kind {
				case "hdlr":
					return len(b) >= 24 && string(b[8:12]) == "mdir"
				case "ilst":
					return mp4MetadataItems(p.Tags, b)
				default:
					return false
				}
			})
		case "chpl":
			return readMP4Chapters(p, b)
		default:
			return false
		}
	})
}

var mp4TagNames = map[string]string{
	"\xa9nam": "title", "\xa9ART": "artist", "aART": "album_artist", "\xa9alb": "album", "\xa9day": "date",
	"\xa9cmt": "comment", "\xa9too": "encoder", "\xa9gen": "genre", "\xa9wrt": "composer", "\xa9grp": "grouping",
	"desc": "description", "ldes": "synopsis", "cprt": "copyright", "\xa9lyr": "lyrics",
}

func mp4MetadataItems(tags map[string]string, data []byte) bool {
	return walkMP4Boxes(data, func(kind string, b []byte) bool {
		name, ok := mp4TagNames[kind]
		if !ok {
			return false
		}
		return walkMP4Boxes(b, func(k string, b []byte) bool {
			if _, dup := tags[name]; dup || k != "data" || len(b) < 8 || be.Uint64(b) != 1<<32 ||
				!utf8.Valid(b[8:]) || bytes.Contains(b[8:], []byte{0}) {
				return false
			}
			tags[name] = string(b[8:])
			return true
		})
	})
}

func readMP4Chapters(p *ContainerProbe, data []byte) bool {
	if len(data) < 9 || be.Uint32(data) != 1<<24 || be.Uint32(data[4:]) != 0 || p.Chapters != nil {
		return false
	}
	count := int(data[8])
	data = data[9:]
	end := p.Start + p.Duration
	for range count {
		if len(data) < 9 || int(data[8]) > len(data)-9 {
			return false
		}
		start := float64(be.Uint64(data)) / 1e7
		n := int(data[8])
		label := data[9 : 9+n]
		if start >= end || !utf8.Valid(label) || bytes.Contains(label, []byte{0}) {
			return false
		}
		if len(p.Chapters) > 0 {
			last := &p.Chapters[len(p.Chapters)-1]
			if start <= last.Start {
				return false
			}
			last.End = start
		}
		p.Chapters = append(p.Chapters, Chapter{Start: start, End: end, Title: string(label)})
		data = data[9+n:]
	}
	return len(data) == 0
}

func validProbeText(data []byte) bool {
	return len(data) <= 4096 && utf8.Valid(data) && !bytes.ContainsRune(data, 0)
}
