package mediaprobe

import (
	"context"
	"encoding/binary"
	"hash/crc32"
	"io"
	"math"
	"time"

	"github.com/Silo-Server/silo-server/internal/matroska"
)

type mkvProbeFile struct {
	r                        io.ReaderAt
	start                    int64
	clusterStart, clusterEnd int64
	openingCluster           byteSpan
	elements                 map[uint64]byteSpan
	tickSeconds              float64
	handOver                 bool // the seek is worth giving to FFprobe
	settled                  bool // everything but the tracks' ends
	tracks                   []mkvProbeTrack
	scratch                  [matroska.MaxHeaderLen]byte
}

type mkvProbeTrack struct {
	entry         matroska.TrackEntry
	video, audio  []byte
	dolby         []byte
	seekPreRoll   uint64
	tags          map[string]string
	start, end    float64
	first         byteSpan
	packets       int     // in the opening pass
	counted       float64 // the seconds FFprobe counts for them
	countedBefore float64 // on another track, before this one's first packet
	needPackets   int     // how many FFprobe may read of a video, when that affects a description
	ac3           Stream  // what every opening AC-3 or E-AC-3 frame agrees on
	hasTail       bool
}

type mkvCue struct {
	time uint64
	pos  matroska.CueTrackPosition
}

func probeMatroskaResult(ctx context.Context, source io.ReaderAt, size int64, tailSeconds float64, tailSeek *float64) ContainerProbeResult {
	r := newProbeReader(source, size)
	defer r.release()
	f, ok := readMKVProbeFile(r, size)
	if !ok {
		return ContainerProbeResult{}
	}
	p := ContainerProbe{Tags: make(map[string]string), Start: math.Inf(1)}
	if !f.readInfo(&p) || !f.readTracks() {
		return ContainerProbeResult{}
	}
	seek := p.Duration - tailSeconds
	if tailSeek != nil {
		seek = *tailSeek
	}
	var full *ContainerProbe
	if tailSeek == nil && f.canFullProbe() {
		full = &p
		f.expectOpening()
	}
	verifiedEnd, ok := f.confirmTail(ctx, seek, full)
	if f.handOver && seek > 0 {
		return ContainerProbeResult{PacketSeek: seek}
	}
	if !ok {
		return ContainerProbeResult{}
	}
	result := ContainerProbeResult{Whole: true, VerifiedFrom: seek, VerifiedEnd: verifiedEnd}
	if full != nil && f.fullProbe(ctx, full) {
		result.Probe = full
	}
	return result
}

// canFullProbe checks track headers upfront so files that require FFprobe
// (large attachments, unsupported codecs and encoded subtitles) skip the
// opening cluster while still verifying the tail.
func (f *mkvProbeFile) canFullProbe() bool {
	if f.elements[matroska.IDAttachments].size() > maxProbeIndex {
		return false
	}
	hasVideo := false
	for _, t := range f.tracks {
		switch t.entry.Type {
		case matroska.TrackTypeVideo:
			if t.entry.CodecID != "V_MPEG4/ISO/AVC" && t.entry.CodecID != "V_MPEGH/ISO/HEVC" {
				return false
			}
			hasVideo = true
		case matroska.TrackTypeAudio:
			switch t.entry.CodecID {
			case "A_AAC", codecAC3, codecEAC3, "A_OPUS", "A_FLAC":
			default:
				return false
			}
		case matroska.TrackTypeSubtitle:
			if mkvTextCodec(t.entry) == "" {
				return false
			}
		default:
			return false
		}
	}
	return hasVideo
}

// A compact seek reads through the interval even when the ordinary
// packet list would have already hit its 4 MiB output limit. Estimate
// packet volume from the track headers before offering that seek.
func (f *mkvProbeFile) boundedPacketSeek(distance float64) bool {
	if distance < 0 || distance > 30 {
		return false
	}
	var rate float64
	for _, t := range f.tracks {
		// Allow for high frame rates when no duration is recorded.
		// A TrueHD access unit covers 40 samples at 48 kHz.
		hz := 120.0
		if t.entry.DefaultDuration != 0 {
			hz = float64(time.Second) / float64(t.entry.DefaultDuration)
		}
		if t.entry.CodecID == "A_TRUEHD" {
			hz = max(hz, 1200)
		}
		rate += hz
	}
	// Leave space for variable packet sizes and the one second window.
	return (distance+1)*rate <= 24000
}

// confirmTail also reads the opening packets for a full probe. Without one,
// full is nil.
func (f *mkvProbeFile) confirmTail(ctx context.Context, seek float64, full *ContainerProbe) (float64, bool) {
	var video uint64
	for _, t := range f.tracks {
		if t.entry.Type == matroska.TrackTypeVideo {
			video = t.entry.Number
			break
		}
	}
	if video == 0 {
		return 0, false
	}
	cues, ok := f.readCues(video, seek)
	if !ok {
		return 0, false
	}
	first := f.start + cues[0].pos.ClusterPosition
	// We read every block through the end. FFprobe only needs the keyframe
	// interval through one second past the seek point. Above 6 MiB (about
	// five seconds at 10 Mb/s), let it handle the file before reading any
	// clusters. Count the whole indexed span, including block headers.
	const maxMatroskaTailSpan = 6 << 20
	canSeek := f.boundedPacketSeek(seek - float64(cues[0].time)*f.tickSeconds)
	span := f.clusterEnd - first
	long := span > maxMatroskaTailSpan
	f.handOver = long && canSeek
	// Read up to twice that when FFprobe then has nothing left to do.
	if long && (span > 2*maxMatroskaTailSpan || full == nil || f.pictureNeedsFFprobe()) {
		return 0, false
	}
	// The caller drops everything at its deadline, the seek included. Slow
	// storage has to stop before that, and sooner when the read is long.
	reserve := 250 * time.Millisecond
	if long {
		reserve = time.Second
	}
	timed := &timedReader{ReaderAt: f.r}
	if deadline, ok := ctx.Deadline(); ok {
		timed.until = deadline.Add(-reserve)
	}
	f.r = timed
	if long {
		f.readOpeningClusters(ctx)
		if !f.settle(ctx, full) {
			return 0, false
		}
	}
	end, ok := f.readTail(ctx, first, cues, seek, full != nil)
	f.handOver = !ok && canSeek && (long || timed.expired)
	return end, ok
}

// pictureNeedsFFprobe tells from the track header, before any packet is read,
// whether the main picture has a format only FFprobe can settle, or HDR10
// details in its first frame.
func (f *mkvProbeFile) pictureNeedsFFprobe() bool {
	for _, t := range f.tracks {
		if t.entry.Type == matroska.TrackTypeVideo {
			v, ok := mkvVideo(t)
			return !ok || IsPQTransfer(v.stream.ColorTransfer)
		}
	}
	return true
}

func (f *mkvProbeFile) readTail(ctx context.Context, first int64, cues []mkvCue, seek float64, readOpening bool) (float64, bool) {
	// Collect stream starts and the opening codec packets. When the seek
	// starts here too, the tail walk can do both jobs in one pass.
	if readOpening && first != f.clusterStart {
		f.readOpeningClusters(ctx)
		readOpening = false
	}
	// A seek starts at the keyframe at or before its timestamp, which can
	// be several seconds before it. Check the actual blocks through the end.
	var tailBuf [32 << 10]byte
	for at, count := first, 0; at < f.clusterEnd; count++ {
		if count == 64 || len(cues) > 0 && f.start+cues[0].pos.ClusterPosition < at {
			return 0, false
		}
		id, body, ok := f.readSpan(at, f.clusterEnd)
		if !ok {
			return 0, false
		}
		switch id {
		case matroska.IDCluster:
			n := 0
			for n < len(cues) && f.start+cues[n].pos.ClusterPosition == at {
				n++
			}
			if !f.readCluster(ctx, body, cues[:n], readOpening, tailBuf[:]) {
				return 0, false
			}
			cues = cues[n:]
		case matroska.IDVoid:
		default:
			return 0, false
		}
		at = body.end
	}
	if len(cues) != 0 {
		return 0, false
	}
	verifiedEnd := math.Inf(1)
	for _, t := range f.tracks {
		if t.entry.Type != matroska.TrackTypeSubtitle {
			if !t.hasTail || t.end < seek {
				return 0, false
			}
			verifiedEnd = min(verifiedEnd, t.end)
		}
	}
	if math.IsInf(verifiedEnd, 1) {
		return 0, false
	}
	return verifiedEnd, true
}

func (f *mkvProbeFile) fullProbe(ctx context.Context, p *ContainerProbe) bool {
	if !f.settled && !f.settle(ctx, p) {
		return false
	}
	// A track may end early: confirmTail found it near the end, and
	// FFprobe reports the header's duration either way.
	for _, t := range f.tracks {
		if t.entry.Type != matroska.TrackTypeSubtitle && t.end > p.Duration+0.25 {
			return false
		}
	}
	return true
}

// settle fills p from the metadata and the opening packets.
func (f *mkvProbeFile) settle(ctx context.Context, p *ContainerProbe) bool {
	for _, t := range f.tracks {
		if t.entry.Type != matroska.TrackTypeSubtitle && t.first.end != 0 {
			p.Start = min(p.Start, t.start)
		}
	}
	if math.IsInf(p.Start, 1) || !f.openingRead() || !f.readTags(p) || !f.readChapters(p) {
		return false
	}
	for i, t := range f.tracks {
		if t.entry.Type != matroska.TrackTypeSubtitle && f.startsLate(t, p.Start) {
			return false
		}
		s, ok := f.stream(t)
		if !ok {
			return false
		}
		s.Index = i
		p.Streams = append(p.Streams, s)
		p.MatroskaTracks = append(p.MatroskaTracks, MatroskaTrack{
			Number: t.entry.Number, Type: t.entry.Type, CodecID: t.entry.CodecID, LanguageBCP47: t.entry.LanguageBCP47,
		})
	}
	f.settled = f.readFontAttachments(ctx, p)
	return f.settled
}

func readMKVProbeFile(r io.ReaderAt, size int64) (mkvProbeFile, bool) {
	f := mkvProbeFile{r: r, elements: make(map[uint64]byteSpan)}
	id, header, ok := f.readSpan(0, size)
	if !ok || id != matroska.IDEBML || header.size() > maxEBMLHeaderSize {
		return f, false
	}
	data, err := matroska.ReadElementData(r, header.start, header.size(), maxEBMLHeaderSize)
	// A recognizable DocType can still require a newer demuxer. Do
	// not bypass FFprobe when the EBML header exceeds its read limits.
	var docType string
	if err != nil || !walkMKVValues(data, func(id uint64, d []byte) bool {
		if id == matroska.IDDocType {
			if docType != "" {
				return false
			}
			docType = string(d)
			return true
		}
		switch id {
		case matroska.IDEBMLReadVersion:
			return len(d) <= 8 && matroska.Uint(d) <= 1
		case matroska.IDEBMLMaxIDLength:
			return len(d) <= 8 && matroska.Uint(d) <= 4
		case matroska.IDEBMLMaxSizeLength:
			return len(d) <= 8 && matroska.Uint(d) <= 8
		case matroska.IDDocTypeReadVersion:
			return len(d) <= 8 && matroska.Uint(d) <= 3
		case matroska.IDEBMLVersion, matroska.IDDocTypeVersion:
			return len(d) <= 8
		}
		return true
	}) || docType != "matroska" && docType != "webm" {
		return f, false
	}
	id, seg, ok := f.readSpan(header.end, size)
	if !ok || id != matroska.IDSegment || seg.end != size {
		return f, false
	}
	f.start = seg.start
	ok = f.indexElements(seg)
	return f, ok
}

func (f *mkvProbeFile) indexElements(seg byteSpan) bool {
	// Bound the prefix and suffix walks independently of the number of
	// clusters. SeekHead supplies the metadata layout around the cluster run.
	const maxMetadataElements = 128
	for at, count := seg.start, 0; at < seg.end && count < maxMetadataElements; count++ {
		id, body, ok := f.readSpan(at, seg.end)
		if !ok {
			return false
		}
		if id == matroska.IDCluster {
			f.clusterStart, f.openingCluster = at, body
			break
		}
		if !f.indexElement(id, body) {
			return false
		}
		at = body.end
	}
	if f.openingCluster.size() <= 0 {
		return false
	}
	positions, ok := f.readSeekHead(seg)
	if !ok {
		return false
	}
	for id := range f.elements {
		if id != matroska.IDSeekHead && positions[id] == 0 {
			return false
		}
	}
	f.clusterEnd = seg.end
	var secondarySeekHead int64
	for wantID, at := range positions {
		if wantID == matroska.IDSeekHead {
			if at < f.openingCluster.end {
				return false
			}
			secondarySeekHead = at
			f.clusterEnd = min(f.clusterEnd, at)
			continue
		}
		if span := f.elements[wantID]; span.end != 0 {
			id, body, ok := f.readSpan(at, f.clusterStart)
			if !ok || id != wantID || body != span {
				return false
			}
			continue
		}
		if at < f.openingCluster.end {
			return false
		}
		f.clusterEnd = min(f.clusterEnd, at)
	}
	// Accept a single run of clusters with metadata before and after it.
	// Walk the suffix to verify element boundaries and catch unindexed
	// metadata there, including attachments.
	return f.indexSuffixElements(seg, positions, secondarySeekHead, maxMetadataElements)
}

func (f *mkvProbeFile) indexSuffixElements(seg byteSpan, positions map[uint64]int64, secondarySeekHead int64, maxElements int) bool {
	at := f.clusterEnd
	seenSecondarySeekHead := false
	for count := 0; at < seg.end && count < maxElements; count++ {
		id, body, ok := f.readSpan(at, seg.end)
		if !ok {
			return false
		}
		if id == matroska.IDSeekHead && secondarySeekHead == at && !seenSecondarySeekHead {
			seenSecondarySeekHead = true
			at = body.end
			continue
		}
		if id != matroska.IDVoid && positions[id] != at || !f.indexElement(id, body) {
			return false
		}
		at = body.end
	}
	if secondarySeekHead != 0 && !seenSecondarySeekHead {
		return false
	}
	for id := range positions {
		if id != matroska.IDSeekHead && f.elements[id].end == 0 {
			return false
		}
	}
	return at == seg.end && f.elements[matroska.IDCues].size() > 0
}

func (f *mkvProbeFile) indexElement(id uint64, body byteSpan) bool {
	switch id {
	case matroska.IDSeekHead, matroska.IDInfo, matroska.IDTracks, matroska.IDTags, matroska.IDChapters, matroska.IDCues, matroska.IDAttachments:
		if body.size() <= 0 || f.elements[id].end != 0 {
			return false
		}
		f.elements[id] = body
		return true
	default:
		return id == matroska.IDVoid
	}
}

func (f *mkvProbeFile) readSeekHead(seg byteSpan) (map[uint64]int64, bool) {
	data, ok := f.metadata(matroska.IDSeekHead, maxSeekHeadSize)
	if !ok {
		return nil, false
	}
	segmentSize := uint64(seg.size()) //nolint:gosec // The segment extent was validated by readSpan.
	positions := make(map[uint64]int64)
	ok = walkMKVValues(data, func(id uint64, d []byte) bool {
		if id != matroska.IDSeek {
			return id == matroska.IDVoid
		}
		var target uint64
		var position int64 = -1
		if !walkMKVValues(d, func(id uint64, v []byte) bool {
			switch id {
			case matroska.IDSeekID:
				if target != 0 || len(v) != 4 {
					return false
				}
				target = matroska.Uint(v)
				return target != 0
			case matroska.IDSeekPosition:
				value := matroska.Uint(v)
				if position >= 0 || len(v) == 0 || len(v) > 8 || value >= segmentSize {
					return false
				}
				position = seg.start + int64(value) //nolint:gosec // value fits within the segment.
				return true
			default:
				return false
			}
		}) || position < 0 || positions[target] != 0 {
			return false
		}
		switch target {
		case matroska.IDSeekHead, matroska.IDInfo, matroska.IDTracks, matroska.IDTags, matroska.IDChapters, matroska.IDCues, matroska.IDAttachments:
			positions[target] = position
			return true
		default:
			return false
		}
	})
	return positions, ok
}

func (f *mkvProbeFile) readSpan(at, end int64) (uint64, byteSpan, bool) {
	n := min(end-at, int64(len(f.scratch)))
	if n <= 0 || !readAt(f.r, f.scratch[:n], at) {
		return 0, byteSpan{}, false
	}
	id, size, header, ok := matroska.ParseElementHeader(f.scratch[:n])
	if !ok || size < 0 || size > end-at-int64(header) {
		return 0, byteSpan{}, false
	}
	body := at + int64(header)
	return id, byteSpan{body, body + size}, true
}

func (f *mkvProbeFile) metadata(id uint64, limit int64) ([]byte, bool) {
	span := f.elements[id]
	if span.end == 0 {
		return nil, false
	}
	data, err := matroska.ReadElementData(f.r, span.start, span.size(), limit)
	if err != nil {
		return nil, false
	}
	// Tag editors can leave a stale checksum after changing Tags in place.
	// Check the framing and parse the tag data itself, as FFprobe does.
	if len(data) > 0 && data[0] == matroska.IDCRC32 {
		if len(data) < 6 || data[1] != 0x84 ||
			id != matroska.IDTags && binary.LittleEndian.Uint32(data[2:6]) != crc32.ChecksumIEEE(data[6:]) {
			return nil, false
		}
		data = data[6:]
	}
	return data, true
}

func (f *mkvProbeFile) readInfo(p *ContainerProbe) bool {
	data, ok := f.metadata(matroska.IDInfo, 64<<10)
	if !ok {
		return false
	}
	scale := uint64(matroska.DefaultTimestampScale)
	var duration float64
	ok = walkMKVValues(data, func(id uint64, data []byte) bool {
		switch id {
		case matroska.IDTimestampScale:
			scale = matroska.Uint(data)
			return scale >= 1000 && scale <= 1e9
		case matroska.IDDuration:
			duration = matroska.Float(data)
		case 0x7BA9: // Title
			return setMKVTag(p.Tags, "title", data)
		case matroska.IDMuxingApp:
			return setMKVTag(p.Tags, "encoder", data)
		case 0x4461: // DateUTC, nanoseconds since 2001-01-01
			if len(data) != 8 {
				return false
			}
			us := matroska.Int(data)/1000 + 978307200000000
			p.Tags["creation_time"] = time.UnixMicro(us).UTC().Format("2006-01-02T15:04:05.000000Z")
		case matroska.IDWritingApp, 0x73A4, matroska.IDVoid:
		default:
			return false
		}
		return true
	})
	f.tickSeconds = float64(scale) / 1e9
	p.Duration = math.Trunc(duration*float64(scale)*1000/1e6) / 1e6
	return ok && validTimeline(p.Duration)
}

func walkMKVValues(data []byte, visit func(uint64, []byte) bool) bool {
	ok := true
	return matroska.ChildrenComplete(data, func(id uint64, b []byte) {
		if ok {
			ok = visit(id, b)
		}
	}) && ok
}

func (f *mkvProbeFile) readTracks() bool {
	data, ok := f.metadata(matroska.IDTracks, 1<<20)
	if !ok {
		return false
	}
	numbers := make(map[uint64]bool)
	uids := make(map[uint64]bool)
	return walkMKVValues(data, func(id uint64, data []byte) bool {
		if id == matroska.IDVoid {
			return true
		}
		if id != matroska.IDTrackEntry || len(f.tracks) == maxProbeTracks {
			return false
		}
		e := matroska.ParseTrackEntry(data)
		// Subtitle tracks commonly carry zlib ContentEncodings (PGS/VobSub/ASS);
		// tail verification ignores subtitles and fullProbe rejects encoded subtitles.
		if e.UID == 0 || e.Number == 0 || e.Number >= 1<<28 || uids[e.UID] || numbers[e.Number] ||
			!e.Enabled || e.TimestampScale != 1 || e.CodecDelay > 1e9 ||
			(e.Type != matroska.TrackTypeSubtitle && len(e.Encodings) != 0) {
			return false
		}
		t := mkvProbeTrack{entry: e}
		if !walkMKVValues(data, func(id uint64, d []byte) bool {
			switch id {
			case 0xE0:
				t.video = d
				return e.Type == matroska.TrackTypeVideo
			case 0xE1:
				t.audio = d
				return e.Type == matroska.TrackTypeAudio
			case 0x41E4: // BlockAdditionMapping
				if e.Type != matroska.TrackTypeVideo || t.dolby != nil {
					return false
				}
				t.dolby = d
				return true
			case 0x56BB: // SeekPreRoll
				t.seekPreRoll = matroska.Uint(d)
				return len(d) > 0 && len(d) <= 8
			case matroska.IDTrackNumber, matroska.IDTrackUID, matroska.IDTrackType,
				matroska.IDDefaultDuration, matroska.IDCodecDelay, 0x55EE, // MaxBlockAdditionID
				0x6DE7, 0x6DF8: // MinCache, MaxCache
				return len(d) > 0 && len(d) <= 8
			case matroska.IDContentEncodings:
				// A malformed child can leave the parsed encoding list empty.
				return e.Type == matroska.TrackTypeSubtitle && len(e.Encodings) > 0
			case matroska.IDFlagEnabled, matroska.IDFlagDefault, matroska.IDFlagForced,
				matroska.IDFlagHearingImpaired, matroska.IDFlagLacing,
				0x55AC, 0x55AD, 0x55AE, 0x55AF: // Visual impaired, descriptions, original, commentary
				return len(d) > 0 && len(d) <= 8 && matroska.Uint(d) <= 1
			case matroska.IDLanguage:
				// FFmpeg restores its default for an empty element.
				return len(d) > 0
			case matroska.IDTrackTimestampScale:
				return len(d) == 4 || len(d) == 8
			case matroska.IDName, matroska.IDCodecID, matroska.IDCodecPrivate, matroska.IDLanguageBCP47, matroska.IDVoid:
				return true
			default:
				return false
			}
		}) {
			return false
		}
		switch e.Type {
		case matroska.TrackTypeVideo, matroska.TrackTypeAudio, matroska.TrackTypeSubtitle:
		default:
			return false
		}
		uids[e.UID], numbers[e.Number] = true, true
		f.tracks = append(f.tracks, t)
		return true
	}) && len(f.tracks) > 0
}

func (f *mkvProbeFile) readCues(video uint64, seek float64) ([]mkvCue, bool) {
	data, ok := f.metadata(matroska.IDCues, maxProbeIndex)
	if !ok {
		return nil, false
	}
	var last mkvCue
	var tail []mkvCue
	valid := true
	ok = matroska.WalkCuePoints(data, func(t uint64, hasTime bool, p matroska.CueTrackPosition) {
		if !valid || p.Track != video {
			return
		}
		timestamp := float64(t) * f.tickSeconds
		if !hasTime || p.ClusterPosition < f.clusterStart-f.start || p.ClusterPosition >= f.clusterEnd-f.start ||
			p.ClusterPosition > f.clusterStart-f.start && p.ClusterPosition < f.openingCluster.end-f.start ||
			p.RelativePosition < 0 || p.CodecState != 0 || p.HasReference || timestamp > 1_000_000 ||
			last.pos.Track != 0 && (t <= last.time || p.ClusterPosition < last.pos.ClusterPosition ||
				p.ClusterPosition == last.pos.ClusterPosition && p.RelativePosition <= last.pos.RelativePosition) {
			valid = false
			return
		}
		last = mkvCue{t, p}
		if timestamp <= seek {
			tail = tail[:0]
		}
		if len(tail) == 8192 {
			valid = false
			return
		}
		tail = append(tail, last)
	})
	return tail, ok && valid && len(tail) > 0
}
