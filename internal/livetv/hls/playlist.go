package hls

import (
	"bufio"
	"bytes"
	"cmp"
	"fmt"
	"io"
	"math"
	"math/bits"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/Silo-Server/silo-server/internal/livetv"
	"github.com/Silo-Server/silo-server/internal/livetv/internal/mpegts"
)

// segment is one finished segment of an epoch. As FFmpeg's playlist lists
// it, seq and name are the run's own; take gives it the epoch's.
type segment struct {
	seq      int64
	name     string
	duration float64
	size     int64
	// splice is the discontinuity sequence number it has in the playlist.
	splice int64
	// run is the run that wrote it, file its name there, and start how many
	// seconds into the run's media it begins.
	run   *runDir
	file  string
	start float64
	// as is how the segment's tracks are served, in an H.265 copy.
	as servedTracks
	// parts are the pieces it came in, where a cutter made it: none when it is too short
	// for one. They begin with its lead, which size and duration are without.
	parts []part
	lead  lead
	// tail is what a run left of a segment that players had parts of, or its last one when
	// that is longer than the epoch's target duration. Only players that take parts are given it.
	tail bool
	// shorts is how many before it in the epoch were too short for a part, and tails how
	// many were a tail.
	shorts, tails int64
	// counts are where its packets leave off, for the next to go on from.
	counts packetCounts
}

// date is the wall clock at the segment's first picture.
func (s segment) date() time.Time {
	if s.run == nil || s.run.dated.IsZero() {
		return time.Time{}
	}
	return s.run.dated.Add(seconds(s.start))
}

// mp4 reports a segment that a player reads after its run's init file.
func (s segment) mp4() bool { return strings.HasSuffix(s.name, ".m4s") }

func (s segment) end() time.Time { return s.date().Add(seconds(s.duration)) }

// onDisk is how large its file is, with what that begins with for players of parts.
func (s segment) onDisk() int64 { return s.lead.bytes + s.size }

// rounded is the length a target duration must allow for (RFC 8216, 4.3.3.1).
func (s segment) rounded() int { return int(math.Round(s.duration)) }

func seconds(n float64) time.Duration { return time.Duration(n * float64(time.Second)) }

// segmentName is the only shape of name a segment may have: what FFmpeg
// writes with segmentFile's pattern. A name from FFmpeg's playlist that is
// not this is ignored, so nothing it writes can name another path.
var segmentName = regexp.MustCompile(`^seg_(\d{6,9})\.(?:ts|m4s)$`)

// initName is the name players know a run's init file by, and initNames its
// only shape. FFmpeg calls each run's ffmpegInit, in the run's directory.
func initName(run int64) string { return fmt.Sprintf("init_%06d.mp4", run) }

var initNames = regexp.MustCompile(`^init_(\d{6,9})\.mp4$`)

// parseFFmpegPlaylist reads the segments FFmpeg lists.
func parseFFmpegPlaylist(r io.Reader) []segment {
	var (
		out      []segment
		duration float64
	)
	scanner := bufio.NewScanner(r)
	for scanner.Scan() {
		line := strings.TrimSpace(scanner.Text())
		switch {
		case strings.HasPrefix(line, "#EXTINF:"):
			value, _, _ := strings.Cut(strings.TrimPrefix(line, "#EXTINF:"), ",")
			d, err := strconv.ParseFloat(value, 64)
			if err != nil || d < 0 || math.IsInf(d, 0) || math.IsNaN(d) {
				d = 0
			}
			duration = d
		case line == "" || strings.HasPrefix(line, "#"):
		default:
			if m := segmentName.FindStringSubmatch(line); m != nil && duration > 0 {
				seq, _ := strconv.ParseInt(m[1], 10, 64)
				out = append(out, segment{seq: seq, name: line, duration: duration})
			}
			duration = 0
		}
	}
	return out
}

const targetTag = "#EXT-X-TARGETDURATION:"

// renderPlaylist writes a live media playlist of segs, which are in order.
// targetSeconds is the epoch's target duration: it never shrinks within an
// epoch, so a player never sees it change downwards. start is how far from
// the end a player should begin, 0 to leave it to the player. The hold-back,
// which is where live is for a player that seeks to it, is delivery's to say:
// it may not change for a player, and this does (livetv.HoldBackAt).
//
// The segments carry no dates. ExoPlayer places a playlist by the date of
// its first segment, so dates that jump over an outage move everything it
// holds once the segments from before the outage leave the window, and it
// stops loading. A session says its window's times itself.
func renderPlaylist(segs []segment, targetSeconds int, start time.Duration) []byte {
	var b bytes.Buffer
	version, decimals := 3, 3
	if len(segs) > 0 && segs[0].mp4() {
		// hls.js puts a segment where the lengths before it add up to, and an
		// H.265 copy's must not come to lie over one that is there.
		version, decimals = 7, 6
	}
	fmt.Fprintf(&b, "#EXTM3U\n#EXT-X-VERSION:%d\n", version)
	fmt.Fprintf(&b, "%s%d\n", targetTag, targetSeconds)
	if start > 0 {
		fmt.Fprintf(&b, "#EXT-X-START:TIME-OFFSET=-%.1f\n", start.Seconds())
	}
	var splice int64
	if len(segs) > 0 {
		fmt.Fprintf(&b, "#EXT-X-MEDIA-SEQUENCE:%d\n", segs[0].seq-segs[0].tails)
		if splice = segs[0].splice; splice > 0 {
			// The discontinuities that left the playlist, the first
			// segment's own among them.
			fmt.Fprintf(&b, "#EXT-X-DISCONTINUITY-SEQUENCE:%d\n", splice)
		}
	}
	for i, s := range segs {
		writeSplices(&b, splice, s.splice)
		splice = s.splice
		if s.mp4() && (i == 0 || s.run != segs[i-1].run) {
			fmt.Fprintf(&b, "#EXT-X-MAP:URI=%q\n", initName(s.run.number))
		}
		fmt.Fprintf(&b, "#EXTINF:%.*f,\n%s\n", decimals, s.duration, s.name)
	}
	return b.Bytes()
}

// writeSplices writes the discontinuities between two segments: more than one when all of
// a run's is left out between them.
func writeSplices(b *bytes.Buffer, from, to int64) {
	for ; from < to; from++ {
		b.WriteString("#EXT-X-DISCONTINUITY\n")
	}
}

// startOffset is the start position of a playlist of segs whose epoch holds
// back hold seconds: that, or all there is while it holds less. A hold-back
// is three target durations at least, so a playlist shorter than that gives
// none, as does an even source.
func startOffset(segs []segment, hold, target int) time.Duration {
	from := min(time.Duration(hold)*time.Second, durationOf(segs).Truncate(time.Second))
	if hold == 0 || from < time.Duration(3*target)*time.Second {
		return 0
	}
	return from
}

// liveEdge is what a session with no timeshift is given: the newest
// LiveEdgeSegments segments of SegmentSeconds, whatever the segment length.
const liveEdge = livetv.LiveEdgeSegments * livetv.SegmentSeconds * time.Second

// edgeOf is the live edge of an epoch whose target duration is target
// seconds: liveEdge, or for a long target four of them, so the playlist
// holds three target durations after it lets its oldest segment go, as a
// live playlist must (RFC 8216, 6.2.2).
func edgeOf(target int) time.Duration {
	return max(liveEdge, time.Duration(4*target)*time.Second)
}

// windowOf is the newest segments of segs covering window, never less than
// the live edge of an epoch of that target duration, and never fewer than
// livetv.ReadySegments segments, so a stream of long segments still holds
// what a player begins on. A window of 0 is the live edge.
func windowOf(segs []segment, window time.Duration, target int) []segment {
	window = max(window, edgeOf(target))
	var total float64
	n := 0
	for i := len(segs) - 1; i >= 0; i-- {
		if n >= livetv.ReadySegments && total+segs[i].duration > window.Seconds()+0.5 {
			break
		}
		total += segs[i].duration
		n++
	}
	return segs[len(segs)-n:]
}

func durationOf(segs []segment) time.Duration {
	var total float64
	for _, s := range segs {
		total += s.duration
	}
	return time.Duration(total * float64(time.Second))
}

func captionNames(services livetv.CaptionServices) []string {
	var names []string
	add := func(prefix string, mask uint64) {
		for ; mask != 0; mask &= mask - 1 {
			names = append(names, prefix+strconv.Itoa(1+bits.TrailingZeros64(mask)))
		}
	}
	add("CC", uint64(services.CEA608))
	add("SERVICE", services.CEA708)
	return names
}

// masterPlaylist is the one-variant master: the epoch's media playlist,
// with the captions the stream carries declared in band. Only a transcode
// says its segments are independent: it forces an IDR frame at each one. A
// copied broadcast often has open groups of pictures, whose first frames in
// a segment refer to the segment before.
func masterPlaylist(epoch int64, format segmentFormat, bandwidth int64, plan livetv.RenditionPlan, captions []string) []byte {
	var b bytes.Buffer
	version := 3
	if plan.Output() == livetv.OutputHEVC {
		version = 7
	}
	for _, service := range captions {
		if strings.HasPrefix(service, "SERVICE") {
			version = 7 // RFC 8216 section 7, CEA-708 INSTREAM-ID
		}
	}
	fmt.Fprintf(&b, "#EXTM3U\n#EXT-X-VERSION:%d\n", version)
	if !plan.VideoCopy {
		b.WriteString("#EXT-X-INDEPENDENT-SEGMENTS\n")
	}
	for i, service := range captions {
		fmt.Fprintf(&b, "#EXT-X-MEDIA:TYPE=CLOSED-CAPTIONS,GROUP-ID=\"cc\",NAME=%q,INSTREAM-ID=%q,AUTOSELECT=YES,DEFAULT=%s\n",
			service, service, yesNo(i == 0))
	}
	sound := plan.Output() == livetv.OutputHEVC && strings.HasSuffix(format.codecs, audioCodecs)
	if sound {
		fmt.Fprintf(&b, "#EXT-X-MEDIA:TYPE=AUDIO,GROUP-ID=\"sound\",NAME=\"sound\",AUTOSELECT=YES,DEFAULT=YES,CHANNELS=\"%d\",URI=%q\n",
			cmp.Or(plan.AudioChannels, 2), livetv.SoundPath(epoch))
	}
	fmt.Fprintf(&b, "#EXT-X-STREAM-INF:BANDWIDTH=%d,CODECS=%q", bandwidth, format.codecs)
	if format.width > 0 && format.height > 0 {
		fmt.Fprintf(&b, ",RESOLUTION=%dx%d", format.width, format.height)
	}
	if format.rate > 0 {
		fmt.Fprintf(&b, ",FRAME-RATE=%.3f", format.rate)
	}
	if format.videoRange != "" {
		b.WriteString(",VIDEO-RANGE=" + format.videoRange)
	}
	if sound {
		b.WriteString(",AUDIO=\"sound\"")
	}
	if len(captions) > 0 {
		b.WriteString(",CLOSED-CAPTIONS=\"cc\"")
	}
	// Leave the attribute absent until a caption service appears.
	// CLOSED-CAPTIONS=NONE tells hls.js to skip all later caption data.
	b.WriteString("\n" + livetv.MediaPath(epoch) + "\n")
	return b.Bytes()
}

func yesNo(v bool) string {
	if v {
		return "YES"
	}
	return "NO"
}

// defaultVideoCodecs is High profile level 4.0, used when a segment's
// sequence parameters cannot be read.
const defaultVideoCodecs = "avc1.640028"

// audioCodecs is what a program with audio adds to a variant's codecs: AAC-LC.
const audioCodecs = ",mp4a.40.2"

// defaultHEVCCodecs is Main 10 level 5.1, used when an init file cannot be
// read.
const defaultHEVCCodecs = "hvc1.2.4.L153.B0"

// Values of a variant's VIDEO-RANGE.
const (
	rangeSDR = "SDR"
	rangePQ  = "PQ"
	rangeHLG = "HLG"
)

func videoRangeOf(dynamicRange string) string {
	switch dynamicRange {
	case livetv.DynamicRangeHDR10:
		return rangePQ
	case livetv.DynamicRangeHLG:
		return rangeHLG
	}
	return rangeSDR
}

// segmentFormat describes what FFmpeg actually wrote. A bounded input
// probe may have missed the size, or a later epoch may carry a new one.
type segmentFormat struct {
	codecs        string
	width, height int
	rate          float64
	// videoRange is said of an H.265 copy, "" for the common output, which is
	// always SDR.
	videoRange string
}

// plays reports whether a player set up for other plays f too: the codecs,
// with or without audio, the picture size and the dynamic range are the same.
func (f segmentFormat) plays(other segmentFormat) bool {
	return f.codecs == other.codecs && f.width == other.width && f.height == other.height && f.videoRange == other.videoRange
}

func formatOf(seg []byte, duration float64) segmentFormat {
	out := segmentFormat{codecs: defaultVideoCodecs, rate: frameRateOf(seg, duration)}
	sps, audio := firstSPS(seg)
	if len(sps) >= 3 {
		out.codecs = fmt.Sprintf("avc1.%02x%02x%02x", sps[0], sps[1], sps[2])
		var info livetv.StreamInfo
		if mpegts.ParseSPS(sps, &info) == nil {
			out.width, out.height = info.Width, info.Height
		}
	}
	if audio {
		out.codecs += audioCodecs
	}
	return out
}

// firstSPS finds the first H.264 sequence parameter set in a transport
// stream segment, after its NAL header, and whether the program has audio.
func firstSPS(seg []byte) (sps []byte, audio bool) {
	w := newTSWatcher()
	var es []byte
	videoPID := -1
	for off := 0; off+188 <= len(seg) && len(es) < 1<<16; off += 188 {
		pkt := seg[off : off+188]
		if pkt[0] != tsSync {
			continue
		}
		pid := int(pkt[1]&0x1F)<<8 | int(pkt[2])
		if videoPID < 0 {
			w.packet(pkt)
			if v := w.current.Video; v.Codec != "" && w.baseline {
				videoPID = int(v.PID)
				audio = w.current.Audio.Codec != ""
			}
			continue
		}
		if pid != videoPID || pkt[3]&0x10 == 0 {
			continue
		}
		payload := 4
		if pkt[3]&0x20 != 0 {
			payload = 5 + int(pkt[4])
		}
		if payload < 188 {
			es = append(es, pkt[payload:]...)
		}
	}
	for i := 0; i+7 < len(es); i++ {
		if es[i] == 0 && es[i+1] == 0 && es[i+2] == 1 && es[i+3]&0x9F == 7 {
			sps, _, _ := bytes.Cut(es[i+4:], []byte{0, 0, 1})
			return sps, audio
		}
	}
	return nil, audio
}

// Frame rates a measured rate is taken to be.
var knownRates = []float64{24000.0 / 1001, 24, 25, 30000.0 / 1001, 30, 50, 60000.0 / 1001, 60}

// frameRateOf is a segment's frame rate: its video PES packets, one a
// frame as FFmpeg writes them, over its duration, taken to the nearest
// common rate. 0 when it cannot be told.
func frameRateOf(seg []byte, duration float64) float64 {
	if duration < 1 {
		return 0
	}
	w := newTSWatcher()
	videoPID := -1
	frames := 0
	for off := 0; off+188 <= len(seg); off += 188 {
		pkt := seg[off : off+188]
		if pkt[0] != tsSync {
			continue
		}
		pid := int(pkt[1]&0x1F)<<8 | int(pkt[2])
		if videoPID < 0 {
			w.packet(pkt)
			if v := w.current.Video; v.Codec != "" && w.baseline {
				videoPID = int(v.PID)
			}
			continue
		}
		if pid == videoPID && pkt[1]&0x40 != 0 {
			frames++
		}
	}
	if frames == 0 {
		return 0
	}
	return nearestRate(float64(frames) / duration)
}

// nearestRate is the common frame rate a measured one is taken for, 0 for
// one that is none.
func nearestRate(rate float64) float64 {
	best := 0.0
	for _, r := range knownRates {
		if best == 0 || math.Abs(r-rate) < math.Abs(best-rate) {
			best = r
		}
	}
	if math.Abs(best-rate) > 2 {
		return 0
	}
	return best
}
