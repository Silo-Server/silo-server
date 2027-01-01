package startbench

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/Silo-Server/silo-server/internal/fspath"
)

// ClipSeconds is how long a clip lasts: a start somewhere past StartFrom, what
// a source sends ahead before it, and the longest watch after it. A dial can be
// 9 s past StartFrom, and the picture 10 s after that: a source that ended in
// the watch would count as the server's stall.
const (
	ClipSeconds = 90
	StartFrom   = 30
	MaxWatch    = 40 * time.Second
)

// Format is one kind of stream a source sends.
type Format struct {
	Name string
	// HEVC is a stream a player that takes H.265 is given as it came.
	HEVC string // "", "sdr", "hdr10" or "hlg"
	size string
	rate string
	// gop is the seconds between keyframes.
	gop   float64
	video []string
	audio []string
	// woven makes interlaced pictures of twice the rate.
	woven bool
	// tenBit encodes ten bits a sample.
	tenBit bool
	mux    []string
}

func x264(kbps int, extra string) []string {
	k := strconv.Itoa(kbps) + "k"
	params := "scenecut=0:nal-hrd=cbr:force-cfr=1"
	if extra != "" {
		params += ":" + extra
	}
	return []string{"-c:v", "libx264", "-preset", "veryfast", "-profile:v", "high", "-b:v", k, "-minrate", k, "-maxrate", k, "-bufsize", k, "-x264-params", params}
}

func x265(kbps int, extra string) []string {
	k := strconv.Itoa(kbps) + "k"
	params := "log-level=none:scenecut=0:repeat-headers=1"
	if extra != "" {
		params += ":" + extra
	}
	return []string{"-c:v", "libx265", "-preset", "ultrafast", "-b:v", k, "-maxrate", k, "-bufsize", k, "-x265-params", params}
}

func mpeg2(kbps int, extra ...string) []string {
	k := strconv.Itoa(kbps) + "k"
	return append([]string{"-c:v", "mpeg2video", "-b:v", k, "-minrate", k, "-maxrate", k, "-bufsize", "3M", "-bf", "2"}, extra...)
}

func sound(codec, bitrate string, channels int) []string {
	return []string{"-c:a", codec, "-b:a", bitrate, "-ac", strconv.Itoa(channels)}
}

var woven = []string{"-flags", "+ilme+ildct"}

const (
	pq  = "hdr10=1:colorprim=bt2020:transfer=smpte2084:colormatrix=bt2020nc"
	hlg = "colorprim=bt2020:transfer=arib-std-b67:colormatrix=bt2020nc"
)

// Formats are the kinds of stream tuners and playlist sources send.
var Formats = []Format{
	// A US antenna.
	{Name: "mpeg2-1080i-ac3", size: "1920x1080", rate: "60000/1001", gop: 0.5, woven: true, video: mpeg2(14000, woven...), audio: sound("ac3", "384k", 6)},
	{Name: "mpeg2-720p60-ac3", size: "1280x720", rate: "60000/1001", gop: 0.5, video: mpeg2(12000), audio: sound("ac3", "384k", 6)},
	// DVB in SD.
	{Name: "mpeg2-576i-mp2", size: "720x576", rate: "50", gop: 0.48, woven: true, video: mpeg2(4000, woven...), audio: sound("mp2", "192k", 2)},
	// Playlists: SD, HD and full HD, some with keyframes 4 s and 8 s apart.
	{Name: "h264-576p-aac", size: "720x576", rate: "25", gop: 2, video: x264(1500, ""), audio: sound("aac", "96k", 2)},
	{Name: "h264-720p60-aac", size: "1280x720", rate: "60", gop: 2, video: x264(4500, ""), audio: sound("aac", "128k", 2)},
	{Name: "h264-1080p30-aac", size: "1920x1080", rate: "30", gop: 2, video: x264(6000, ""), audio: sound("aac", "128k", 2)},
	{Name: "h264-1080p60-eac3", size: "1920x1080", rate: "60000/1001", gop: 4, video: x264(6500, ""), audio: sound("eac3", "192k", 2)},
	{Name: "h264-1080p25-g8", size: "1920x1080", rate: "25", gop: 8, video: x264(4000, ""), audio: sound("aac", "128k", 2)},
	// Cable and DVB in HD: interlaced, open groups, LATM sound.
	{Name: "h264-1080i-ac3", size: "1920x1080", rate: "50", gop: 1, woven: true, video: append(x264(9000, "interlaced=1:tff=1"), woven...), audio: sound("ac3", "384k", 6)},
	{Name: "h264-1080p25-opengop", size: "1920x1080", rate: "25", gop: 1, video: append(x264(8000, "open-gop=1"), "-bf", "3"), audio: sound("mp2", "192k", 2)},
	{Name: "h264-1080p25-latm", size: "1920x1080", rate: "25", gop: 1, video: x264(8000, ""), audio: sound("aac", "128k", 2), mux: []string{"-mpegts_flags", "+latm"}},
	// 4K in H.264.
	{Name: "h264-2160p30-aac", size: "3840x2160", rate: "30", gop: 2, video: x264(16000, ""), audio: sound("aac", "128k", 2)},
	// DVB-T2 and playlists in H.265: full HD, then 4K in SDR, HDR10 and HLG.
	{Name: "hevc-1080p50-aac", HEVC: "sdr", size: "1920x1080", rate: "50", gop: 2, video: x265(5000, "open-gop=0"), audio: sound("aac", "128k", 2)},
	{Name: "hevc-2160p50-aac", HEVC: "sdr", size: "3840x2160", rate: "50", gop: 2, video: x265(16000, "open-gop=0"), audio: sound("aac", "128k", 2)},
	{Name: "hevc-2160p50-hdr10", HEVC: "hdr10", size: "3840x2160", rate: "50", gop: 1, tenBit: true, video: x265(20000, "open-gop=1:"+pq), audio: sound("eac3", "384k", 6)},
	{Name: "hevc-2160p50-hlg", HEVC: "hlg", size: "3840x2160", rate: "50", gop: 1, tenBit: true, video: x265(20000, "open-gop=1:"+hlg), audio: sound("eac3", "384k", 6)},
}

// FormatOf finds a format by name.
func FormatOf(name string) (Format, bool) {
	for _, f := range Formats {
		if f.Name == name {
			return f, true
		}
	}
	return Format{}, false
}

func rateOf(s string) float64 {
	n, d, ok := strings.Cut(s, "/")
	num, _ := strconv.ParseFloat(n, 64)
	if !ok {
		return num
	}
	den, _ := strconv.ParseFloat(d, 64)
	return num / den
}

// args make the format's clip: a moving pattern under noise, so a picture is
// as large as one of a real channel and keyframes stand out as much.
func (f Format) args(out string) []string {
	pictures := rateOf(f.rate)
	filters := []string{"noise=alls=14:allf=t"}
	if f.woven {
		filters = append(filters, "interlace=scan=tff")
		pictures /= 2
	}
	format := "yuv420p"
	if f.tenBit {
		format = "yuv420p10le"
	}
	filters = append(filters, "format="+format)
	gop := strconv.Itoa(int(pictures*f.gop + 0.5))
	args := []string{"-hide_banner", "-loglevel", "error", "-nostdin", "-y",
		"-f", "lavfi", "-i", "testsrc2=size=" + f.size + ":rate=" + f.rate, "-f", "lavfi", "-i", "sine=frequency=440:sample_rate=48000",
		"-t", strconv.Itoa(ClipSeconds), "-vf", strings.Join(filters, ",")}
	args = append(args, f.video...)
	args = append(args, "-g", gop, "-keyint_min", gop)
	args = append(args, f.audio...)
	args = append(args, f.mux...)
	return append(args, "-pat_period", "0.1", "-f", "mpegts", out)
}

// MakeClip makes the format's clip in dir unless it is there.
func MakeClip(ctx context.Context, ffmpeg, dir string, f Format) error {
	path := filepath.Join(dir, f.Name+".ts")
	if _, err := os.Stat(path); err == nil {
		return nil
	}
	part := path + ".part"
	cmd := fspath.CommandContext(ctx, ffmpeg, f.args(part)...)
	if out, err := cmd.CombinedOutput(); err != nil {
		_ = os.Remove(part)
		return fmt.Errorf("making %s: %w: %s", f.Name, err, strings.TrimSpace(string(out)))
	}
	return os.Rename(part, path)
}
