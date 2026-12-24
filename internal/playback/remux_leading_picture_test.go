package playback

import (
	"bytes"
	"context"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"
)

// hevcSliceNALTypes lists the NAL unit types of the slices in an Annex B
// HEVC stream, in order.
func hevcSliceNALTypes(annexB []byte) []int {
	var types []int
	for rest := annexB; ; {
		i := bytes.Index(rest, []byte{0, 0, 1})
		if i < 0 || i+3 >= len(rest) {
			return types
		}
		if nalType := int(rest[i+3]>>1) & 0x3f; nalType < 32 {
			types = append(types, nalType)
		}
		rest = rest[i+3:]
	}
}

// macOS Firefox shows nothing from a stream that starts on a CRA. A primed
// resume of an open-GOP encode must start on the source's IDR, go straight to
// the seek's CRA and decode cleanly; B-pyramid reordering is what lets extra
// frames, a keyframe among them, past the concat outpoint. The primer starts
// on the plan's origin keyframe, read from the Matroska Cues. A seek into the
// first GOP gets the plain copy. Either way an exact start (#3663) puts the
// requested picture at time zero, with the lead-in from the keyframe before it.
func TestPrimedRemuxStartsOnTheSourceIDRThenTheSeekKeyframe(t *testing.T) {
	if testing.Short() {
		t.Skip("real FFmpeg integration test")
	}
	ffmpeg, err := exec.LookPath("ffmpeg")
	if err != nil {
		t.Skip("ffmpeg is not installed")
	}
	ctx, cancel := context.WithTimeout(t.Context(), 2*time.Minute)
	defer cancel()
	run := func(t *testing.T, args ...string) []byte {
		t.Helper()
		output, err := exec.CommandContext(ctx, ffmpeg, args...).CombinedOutput()
		if err != nil {
			t.Fatalf("ffmpeg: %v\n%s", err, output)
		}
		return output
	}
	if !strings.Contains(string(run(t, "-hide_banner", "-encoders")), "libx265") {
		t.Skip("libx265 is unavailable")
	}
	if !supportsLeadingPictureDropFilter(ffmpeg) {
		t.Skip("ffmpeg's noise filter has no drop expression")
	}
	dir := t.TempDir()
	openGOP := filepath.Join(dir, "open-gop.mkv")
	run(t, "-v", "error", "-f", "lavfi", "-i", "testsrc2=size=128x72:rate=24",
		"-f", "lavfi", "-i", "sine=frequency=440:sample_rate=48000", "-t", "8",
		"-c:v", "libx265", "-preset", "ultrafast",
		"-x265-params", "log-level=error:keyint=48:bframes=8:b-pyramid=1:b-adapt=0:rc-lookahead=20:min-keyint=48:scenecut=0:open-gop=1",
		"-c:a", "ac3", openGOP)

	const idrNLP, cra = 20, 21
	for _, test := range []struct {
		name string
		seek float64
		want []int // the first two slices' NAL unit types
	}{
		// Matroska answers an exact keyframe seek with the keyframe before it (#839).
		{name: "requested on a keyframe", seek: 6, want: []int{idrNLP, cra}},
		{name: "inside the first GOP", seek: 1, want: []int{idrNLP, 1}},
	} {
		t.Run(test.name, func(t *testing.T) {
			// The plan resolves the origin its timeline starts at.
			origin, _, err := ResolveCopySeekAnchor(ctx, ffmpeg, openGOP, test.seek, 0)
			if err != nil {
				t.Fatal(err)
			}
			session, err := startRemuxWithOptions(ctx, openGOP, "mp4", test.seek, true, -1, 0, RemuxDVRejectP7V3, ffmpeg, false, 2, 2, 128, true, "", &origin, true)
			if err != nil {
				t.Fatal(err)
			}
			output := filepath.Join(dir, strings.ReplaceAll(test.name, " ", "-")+".mp4")
			media, err := io.ReadAll(session)
			_ = session.Close()
			if err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(output, media, 0o600); err != nil {
				t.Fatal(err)
			}
			annexB := run(t, "-v", "error", "-i", output, "-map", "0:v", "-c", "copy", "-frames:v", "2", "-f", "hevc", "-")
			slices := hevcSliceNALTypes(annexB)
			if len(slices) < 2 || slices[0] != test.want[0] || slices[1] != test.want[1] {
				t.Fatalf("first slice NAL types = %v, want %v", slices, test.want)
			}
			if decode := run(t, "-v", "error", "-i", output, "-f", "null", "-"); bytes.Contains(decode, []byte("[hevc @")) {
				t.Fatalf("decoding the primed stream failed:\n%s", decode)
			}
			frame := func(args ...string) string {
				return string(run(t, append(append([]string{"-v", "error"}, args...), "-frames:v", "1", "-f", "md5", "-")...))
			}
			if got, want := frame("-copyts", "-i", output, "-map", "0:v", "-vf", `select=gte(t\,-0.01)`),
				frame("-ss", strconv.FormatFloat(test.seek, 'f', 3, 64), "-i", openGOP, "-map", "0:V:0"); got != want {
				t.Fatalf("frame at time zero = %s, want the source frame at %gs = %s", got, test.seek, want)
			}
			if test.want[1] != cra {
				return
			}
			// The picture after the primer is the keyframe the plan's timeline starts at.
			got := run(t, "-v", "error", "-i", output, "-map", "0:v", "-vf", `select=eq(n\,1)`, "-frames:v", "1", "-f", "md5", "-")
			want := run(t, "-v", "error", "-ss", strconv.FormatFloat(origin, 'f', 6, 64), "-i", openGOP, "-map", "0:V:0", "-frames:v", "1", "-f", "md5", "-")
			if !bytes.Equal(got, want) {
				t.Fatalf("frame after the primer = %s, want the source frame at the %gs origin = %s", got, origin, want)
			}
		})
	}
}
