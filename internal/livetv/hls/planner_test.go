package hls

import (
	"errors"
	"fmt"
	"slices"
	"testing"
	"time"

	"github.com/Silo-Server/silo-server/internal/livetv"
	"github.com/Silo-Server/silo-server/internal/livetv/internal/mpegts"
)

func TestPlannerMakesOneRenditionEveryClientPlays(t *testing.T) {
	h264 := func(w, h int) livetv.StreamInfo {
		return livetv.StreamInfo{VideoCodec: "h264", Width: w, Height: h, BitDepth: 8, Chroma: livetv.Chroma420}
	}
	withAudio := func(info livetv.StreamInfo, codec, profile string, channels int) livetv.StreamInfo {
		info.AudioCodec, info.AudioProfile, info.AudioChannels = codec, profile, channels
		return info
	}
	withADTS := func(info livetv.StreamInfo, core string, channels, rate int) livetv.StreamInfo {
		info.AudioCodec, info.AudioCoreProfile, info.AudioChannels, info.AudioSampleRate = "aac", core, channels, rate
		return info
	}
	aacStereo := livetv.RenditionPlan{AudioCodec: "aac", AudioChannels: 2, AudioBitrate: AudioBitrate}
	plan := func(p livetv.RenditionPlan, audio livetv.RenditionPlan) livetv.RenditionPlan {
		p.AudioCodec, p.AudioChannels, p.AudioBitrate, p.AudioCopy = audio.AudioCodec, audio.AudioChannels, audio.AudioBitrate, audio.AudioCopy
		return p
	}
	for _, tc := range []struct {
		name string
		info livetv.StreamInfo
		want livetv.RenditionPlan
		// reasons are the codes Decide gives, code=value, video first: what
		// a viewer and the history are told.
		reasons []string
		err     error
	}{
		{
			name:    "8-bit 4:2:0 progressive H.264 is copied, and AAC-LC stereo made anew for its gaps",
			info:    withAudio(h264(1280, 720), "aac", livetv.AudioProfileLC, 2),
			want:    plan(livetv.RenditionPlan{VideoCopy: true, VideoCodec: "h264", Width: 1280, Height: 720}, aacStereo),
			reasons: []string{"audio_gaps"},
		},
		{
			name:    "AAC-LC mono is made anew for its gaps",
			info:    withAudio(h264(1280, 720), "aac", livetv.AudioProfileLC, 1),
			want:    plan(livetv.RenditionPlan{VideoCopy: true, VideoCodec: "h264", Width: 1280, Height: 720}, aacStereo),
			reasons: []string{"audio_gaps"},
		},
		{
			name:    "AAC that is HE is re-encoded",
			info:    withAudio(h264(1280, 720), "aac", livetv.AudioProfileHE, 2),
			want:    plan(livetv.RenditionPlan{VideoCopy: true, VideoCodec: "h264", Width: 1280, Height: 720}, aacStereo),
			reasons: []string{"audio_profile=he"},
		},
		{
			name:    "ADTS AAC with an LC core, stereo at 48 kHz, is made anew for its gaps",
			info:    withADTS(h264(1280, 720), "lc", 2, 48000),
			want:    plan(livetv.RenditionPlan{VideoCopy: true, VideoCodec: "h264", Width: 1280, Height: 720}, aacStereo),
			reasons: []string{"audio_gaps"},
		},
		{
			name:    "ADTS AAC with an LC core at 24 kHz may be HE-AAC and is re-encoded",
			info:    withADTS(h264(1280, 720), "lc", 2, 24000),
			want:    plan(livetv.RenditionPlan{VideoCopy: true, VideoCodec: "h264", Width: 1280, Height: 720}, aacStereo),
			reasons: []string{"audio_profile=may_be_he"},
		},
		{
			name:    "ADTS AAC Main is re-encoded",
			info:    withADTS(h264(1280, 720), "main", 2, 48000),
			want:    plan(livetv.RenditionPlan{VideoCopy: true, VideoCodec: "h264", Width: 1280, Height: 720}, aacStereo),
			reasons: []string{"audio_profile=main"},
		},
		{
			name: "AAC-LC in the multiplexed framing is re-encoded for its framing alone",
			info: func() livetv.StreamInfo {
				in := withADTS(h264(1280, 720), "lc", 2, 48000)
				in.AudioCodec = "aac_latm"
				return in
			}(),
			want:    plan(livetv.RenditionPlan{VideoCopy: true, VideoCodec: "h264", Width: 1280, Height: 720}, aacStereo),
			reasons: []string{"audio_codec=aac_latm"},
		},
		{
			name:    "ADTS AAC-LC 5.1 is downmixed",
			info:    withADTS(h264(1280, 720), "lc", 6, 48000),
			want:    plan(livetv.RenditionPlan{VideoCopy: true, VideoCodec: "h264", Width: 1280, Height: 720}, aacStereo),
			reasons: []string{"audio_channels=6"},
		},
		{
			name:    "AAC that says nothing of itself is re-encoded",
			info:    withAudio(h264(1280, 720), "aac", "", 0),
			want:    plan(livetv.RenditionPlan{VideoCopy: true, VideoCodec: "h264", Width: 1280, Height: 720}, aacStereo),
			reasons: []string{"audio_profile=unknown", "audio_channels=unknown"},
		},
		{
			name:    "MP2 is re-encoded and the video copied",
			info:    withAudio(h264(1280, 720), "mp2", "", 2),
			want:    plan(livetv.RenditionPlan{VideoCopy: true, VideoCodec: "h264", Width: 1280, Height: 720}, aacStereo),
			reasons: []string{"audio_codec=mp2"},
		},
		{
			name:    "AAC-LC 5.1 is downmixed",
			info:    withAudio(h264(1280, 720), "aac", livetv.AudioProfileLC, 6),
			want:    plan(livetv.RenditionPlan{VideoCopy: true, VideoCodec: "h264", Width: 1280, Height: 720}, aacStereo),
			reasons: []string{"audio_channels=6"},
		},
		{
			name:    "H.264 whose bit depth is not said is transcoded",
			info:    livetv.StreamInfo{VideoCodec: "h264", Width: 1280, Height: 720, Chroma: livetv.Chroma420},
			want:    livetv.RenditionPlan{VideoCodec: "h264", Width: 1280, Height: 720, VideoBitrate: 5_000_000},
			reasons: []string{"bit_depth=unknown"},
		},
		{
			name:    "High 10 H.264 is transcoded",
			info:    livetv.StreamInfo{VideoCodec: "h264", Width: 1920, Height: 1080, BitDepth: 10, Chroma: livetv.Chroma420},
			want:    livetv.RenditionPlan{VideoCodec: "h264", Width: 1920, Height: 1080, VideoBitrate: 8_000_000},
			reasons: []string{"bit_depth=10"},
		},
		{
			name:    "4:2:2 H.264 is transcoded",
			info:    livetv.StreamInfo{VideoCodec: "h264", Width: 1920, Height: 1080, BitDepth: 8, Chroma: livetv.Chroma422},
			want:    livetv.RenditionPlan{VideoCodec: "h264", Width: 1920, Height: 1080, VideoBitrate: 8_000_000},
			reasons: []string{"chroma=4:2:2"},
		},
		{
			name:    "interlaced 8-bit H.264 is transcoded and deinterlaced",
			info:    livetv.StreamInfo{VideoCodec: "h264", Width: 1920, Height: 1080, Interlaced: true, BitDepth: 8, Chroma: livetv.Chroma420},
			want:    livetv.RenditionPlan{VideoCodec: "h264", Width: 1920, Height: 1080, Deinterlace: true, VideoBitrate: 8_000_000},
			reasons: []string{"interlaced"},
		},
		{
			name: "interlaced MPEG-2 with AC-3 is transcoded and deinterlaced",
			info: livetv.StreamInfo{VideoCodec: "mpeg2video", AudioCodec: "ac3", Width: 1920, Height: 1080, Interlaced: true, FrameRate: 29.97},
			want: plan(livetv.RenditionPlan{VideoCodec: "h264", Width: 1920, Height: 1080, FrameRate: 29.97, Deinterlace: true,
				VideoBitrate: 8_000_000}, aacStereo),
			reasons: []string{"video_codec_not_h264=mpeg2video", "interlaced", "bit_depth=unknown", "chroma=unknown", "audio_codec=ac3"},
		},
		{
			name:    "H.264 above 1080p is scaled down",
			info:    h264(2560, 1440),
			want:    livetv.RenditionPlan{VideoCodec: "h264", Width: 1920, Height: 1080, VideoBitrate: 8_000_000},
			reasons: []string{"too_large=2560x1440"},
		},
		{
			name: "4K at 50 pictures a second is reduced to 720p at 25",
			info: livetv.StreamInfo{VideoCodec: "hevc", Width: 3840, Height: 2160, FrameRate: 50, BitDepth: 10, Chroma: livetv.Chroma420,
				DynamicRange: livetv.DynamicRangeHLG},
			want: livetv.RenditionPlan{VideoCodec: "h264", Width: 1280, Height: 720, FrameRate: 25, ToneMap: livetv.DynamicRangeHLG,
				Light: true, HalfRate: true, VideoBitrate: 5_000_000},
			reasons: []string{"video_codec_not_h264=hevc", "bit_depth=10", "too_large=3840x2160", "reduced", "hdr=hlg"},
		},
		{
			name:    "4K at 25 pictures a second keeps them all",
			info:    livetv.StreamInfo{VideoCodec: "hevc", Width: 3840, Height: 2160, FrameRate: 25, BitDepth: 8, Chroma: livetv.Chroma420},
			want:    livetv.RenditionPlan{VideoCodec: "h264", Width: 1280, Height: 720, FrameRate: 25, Light: true, VideoBitrate: 5_000_000},
			reasons: []string{"video_codec_not_h264=hevc", "too_large=3840x2160", "reduced"},
		},
		{
			name:    "4K that states no rate is taken for a fast one",
			info:    livetv.StreamInfo{VideoCodec: "hevc", Width: 3840, Height: 2160, BitDepth: 8, Chroma: livetv.Chroma420},
			want:    livetv.RenditionPlan{VideoCodec: "h264", Width: 1280, Height: 720, Light: true, HalfRate: true, VideoBitrate: 5_000_000},
			reasons: []string{"video_codec_not_h264=hevc", "too_large=3840x2160", "reduced"},
		},
		{
			name:    "4K in H.264 is converted as any large picture",
			info:    livetv.StreamInfo{VideoCodec: "h264", Width: 3840, Height: 2160, FrameRate: 50, BitDepth: 8, Chroma: livetv.Chroma420},
			want:    livetv.RenditionPlan{VideoCodec: "h264", Width: 1920, Height: 1080, FrameRate: 50, VideoBitrate: 8_000_000},
			reasons: []string{"too_large=3840x2160"},
		},
		{name: "no video", info: livetv.StreamInfo{AudioCodec: "aac"}, err: livetv.ErrUnsupportedSource},
		{
			name: "HDR10 H.265 is transcoded and tone mapped",
			info: livetv.StreamInfo{VideoCodec: "hevc", AudioCodec: "eac3", Width: 1920, Height: 1080, FrameRate: 50, BitDepth: 10,
				Chroma: livetv.Chroma420, DynamicRange: livetv.DynamicRangeHDR10},
			want: plan(livetv.RenditionPlan{VideoCodec: "h264", Width: 1920, Height: 1080, FrameRate: 50, ToneMap: livetv.DynamicRangeHDR10,
				VideoBitrate: 8_000_000}, aacStereo),
			reasons: []string{"video_codec_not_h264=hevc", "bit_depth=10", "hdr=hdr10", "audio_codec=eac3"},
		},
		{name: "AC-4", info: livetv.StreamInfo{VideoCodec: "h264", AudioCodec: "ac4"}, err: livetv.ErrUnsupportedSource},
		{name: "an audio codec never tried", info: livetv.StreamInfo{VideoCodec: "h264", AudioCodec: "truehd"}, err: livetv.ErrUnsupportedSource},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got, reasons, err := NewPlanner().Decide(tc.info)
			if !errors.Is(err, tc.err) {
				t.Fatalf("error %v, want %v", err, tc.err)
			}
			if got != tc.want {
				t.Fatalf("plan\n%+v\nwant\n%+v", got, tc.want)
			}
			if codes := reasonCodes(reasons); !slices.Equal(codes, tc.reasons) {
				t.Fatalf("reasons %q, want %q", codes, tc.reasons)
			}
		})
	}
}

// Only H.265 that every player of it plays is offered as a copy, and not one
// whose copy failed within the hour.
func TestPlannerCopiesHEVC(t *testing.T) {
	uhd := livetv.StreamInfo{VideoCodec: "hevc", VideoProfile: "main10", AudioCodec: "eac3", Width: 3840, Height: 2160, BitDepth: 10, Chroma: livetv.Chroma420}
	with := func(change func(*livetv.StreamInfo)) livetv.StreamInfo {
		info := uhd
		change(&info)
		return info
	}
	p := NewPlanner()
	plan, reasons, ok := p.DecideHEVC(uhd)
	if !ok || !plan.VideoCopy || plan.Transcodes() || plan.Output() != livetv.OutputHEVC || plan.AudioCopy || plan.AudioCodec != "aac" {
		t.Fatalf("a 2160p 10-bit stream: %+v, %v", plan, ok)
	}
	if codes := reasonCodes(reasons); !slices.Equal(codes, []string{"audio_codec=eac3"}) {
		t.Errorf("reasons %q", codes)
	}
	for name, info := range map[string]livetv.StreamInfo{
		"H.264":            with(func(i *livetv.StreamInfo) { i.VideoCodec = "h264" }),
		"range extensions": with(func(i *livetv.StreamInfo) { i.VideoProfile = "4" }),
		"4:2:2":            with(func(i *livetv.StreamInfo) { i.Chroma = livetv.Chroma422 }),
		"12-bit":           with(func(i *livetv.StreamInfo) { i.BitDepth = 12 }),
		"interlaced":       with(func(i *livetv.StreamInfo) { i.Interlaced = true }),
		"4320p":            with(func(i *livetv.StreamInfo) { i.Width, i.Height = 7680, 4320 }),
		"size not known":   with(func(i *livetv.StreamInfo) { i.Width, i.Height = 0, 0 }),
		"AC-4":             with(func(i *livetv.StreamInfo) { i.AudioCodec = "ac4" }),
	} {
		if _, ok := p.PlanHEVC(info); ok {
			t.Errorf("%s is offered as a copy", name)
		}
	}
	p.UnsafeBecause(uhd, livetv.CopyUnsafeSets)
	if _, ok := p.PlanHEVC(uhd); ok {
		t.Error("offered again right after the copy failed")
	}
}

// A stream a copy proved unsafe for is planned as a transcode when the hub
// plans it again, for an hour.
func TestPlannerTranscodesAStreamACopyFailedOn(t *testing.T) {
	p := NewPlanner()
	now := time.Now()
	p.now = func() time.Time { return now }
	info := livetv.StreamInfo{VideoCodec: "h264", Width: 1920, Height: 1080, BitDepth: 8, Chroma: livetv.Chroma420}
	if plan, _ := p.Plan(info); !plan.VideoCopy {
		t.Fatal("not copied before")
	}
	p.UnsafeBecause(info, unsafeCode(errors.New(reasonOpenGOP)))
	plan, reasons, _ := p.Decide(info)
	if plan.VideoCopy {
		t.Fatal("copied after the copy failed")
	}
	// The viewer is told what the copy found, and since when.
	if len(reasons) != 1 || reasons[0].Code != livetv.ReasonCopyUnsafe || reasons[0].Value != livetv.CopyUnsafeOpenGOP || !reasons[0].Since.Equal(now) {
		t.Fatalf("reasons %+v, want copy_unsafe=open_gop since the verdict", reasons)
	}
	now = now.Add(copyUnsafeFor + time.Minute)
	if plan, _ := p.Plan(info); !plan.VideoCopy {
		t.Fatal("the verdict never lapses")
	}
}

// What this server could not convert in time is made 720p at the same rate for a
// while, once. What is no larger already has nothing left to give.
func TestPlannerMakesLessOfWhatWasTooSlow(t *testing.T) {
	p := NewPlanner()
	now := time.Now()
	p.now = func() time.Time { return now }
	info := livetv.StreamInfo{ChannelID: "a", VideoCodec: "mpeg2video", Width: 1920, Height: 1080, FrameRate: 59.94, BitDepth: 8, Chroma: livetv.Chroma420, AudioCodec: "ac3"}
	full, _ := p.Plan(info)
	if !p.TooSlow(info, full) {
		t.Fatal("nothing less than 1080p is offered")
	}
	less, reasons, _ := p.Decide(info)
	want := full
	want.Width, want.Height, want.VideoBitrate = 1280, 720, 5_000_000
	if codes := reasonCodes(reasons); less != want || !slices.Equal(codes, []string{"video_codec_not_h264=mpeg2video", "too_slow", "audio_codec=ac3"}) {
		t.Fatalf("planned %+v for %v, want %+v", less, codes, want)
	}
	if p.TooSlow(info, less) {
		t.Error("720p that is too slow is offered again")
	}
	again := info
	again.Captions.CEA608, again.AudioChannels, again.LocatorVersion = 1, 6, now
	if plan, _ := p.Plan(again); plan.Height != 720 {
		t.Errorf("the same picture is planned %+v once the stream was opened again", plan)
	}
	other := info
	other.ChannelID = "b"
	if plan, _ := p.Plan(other); plan != full {
		t.Errorf("another channel is planned %+v", plan)
	}
	now = now.Add(slowFor + time.Minute)
	if plan, _ := p.Plan(info); plan != full {
		t.Errorf("planned %+v long after, want the full picture", plan)
	}
	for name, info := range map[string]livetv.StreamInfo{
		"720p":    {VideoCodec: "mpeg2video", Width: 1280, Height: 720, FrameRate: 59.94, BitDepth: 8, Chroma: livetv.Chroma420},
		"4K HEVC": {VideoCodec: "hevc", Width: 3840, Height: 2160, FrameRate: 50, BitDepth: 10, Chroma: livetv.Chroma420},
		"no size": {VideoCodec: "mpeg2video"},
		"a copy":  {VideoCodec: "h264", Width: 1920, Height: 1080, BitDepth: 8, Chroma: livetv.Chroma420},
	} {
		plan, _ := p.Plan(info)
		if p.TooSlow(info, plan) {
			t.Errorf("%s: less is offered", name)
		}
		if again, _ := p.Plan(info); again != plan {
			t.Errorf("%s: planned %+v after, %+v before", name, again, plan)
		}
	}
}

func reasonCodes(reasons []livetv.PlanReason) []string {
	var out []string
	for _, r := range reasons {
		code := string(r.Code)
		if r.Value != "" {
			code += "=" + r.Value
		}
		out = append(out, code)
	}
	return out
}

// TestPlannerRemembersABoundedNumberOfUnsafeStreams: a source whose streams
// keep changing cannot grow the memory without bound within the hour; the
// newest verdicts are the ones kept.
func TestPlannerRemembersABoundedNumberOfUnsafeStreams(t *testing.T) {
	p := NewPlanner()
	now := time.Now()
	p.now = func() time.Time { now = now.Add(time.Millisecond); return now }
	info := func(i int) livetv.StreamInfo {
		return livetv.StreamInfo{VideoCodec: "h264", Width: 1280, Height: 720 + 2*i, BitDepth: 8, Chroma: livetv.Chroma420}
	}
	for i := range maxUnsafe + 100 {
		p.UnsafeBecause(info(i), livetv.CopyUnsafeOpenGOP)
	}
	if n := len(p.unsafe); n > maxUnsafe {
		t.Fatalf("%d streams remembered, want at most %d", n, maxUnsafe)
	}
	if plan, _ := p.Plan(info(maxUnsafe + 99)); plan.VideoCopy {
		t.Fatal("the newest verdict was dropped")
	}
	if plan, _ := p.Plan(info(0)); !plan.VideoCopy {
		t.Fatal("the oldest verdict is still kept past the bound")
	}
}

// TestAnUnsafeCopyIsRememberedForItsChannel: a copy found unsafe on one
// channel does not make another channel whose stream looks the same
// transcode.
func TestAnUnsafeCopyIsRememberedForItsChannel(t *testing.T) {
	p := NewPlanner()
	info := func(channel string) livetv.StreamInfo {
		return livetv.StreamInfo{ChannelID: channel, VideoCodec: "h264", Width: 1280, Height: 720, BitDepth: 8, Chroma: livetv.Chroma420}
	}
	p.UnsafeBecause(info("a"), livetv.CopyUnsafeOpenGOP)
	if plan, _ := p.Plan(info("a")); plan.VideoCopy {
		t.Fatal("the channel found unsafe is copied")
	}
	fuller := info("a") // the audio's details are not always waited for
	fuller.AudioChannels, fuller.AudioSampleRate, fuller.AudioCoreProfile = 2, 48000, "lc"
	if plan, _ := p.Plan(fuller); plan.VideoCopy {
		t.Error("it is copied once more is known of its audio")
	}
	if plan, _ := p.Plan(info("b")); !plan.VideoCopy {
		t.Fatal("another channel that looks the same is transcoded")
	}
}

// TestPlannerTakesWhatTheAudioTurnedOutToBe: audio the copy of an H.265 stream
// found to be more than its stream said (5.1 where the probe read stereo) is
// transcoded when the stream is planned again, with that as the reason; the
// video stays copied.
func TestPlannerTakesWhatTheAudioTurnedOutToBe(t *testing.T) {
	p := NewPlanner()
	info := livetv.StreamInfo{ChannelID: "a", VideoCodec: "hevc", VideoProfile: mpegts.HEVCMain, Width: 1280, Height: 720, BitDepth: 8, Chroma: livetv.Chroma420,
		AudioCodec: "aac", AudioCoreProfile: "lc", AudioChannels: 2, AudioSampleRate: 48000}
	if plan, _ := p.PlanHEVC(info); !plan.AudioCopy {
		t.Fatal("not copied before")
	}
	p.AudioSeen(info, "lc", 48000, 6)
	plan, reasons, _ := p.DecideHEVC(info)
	if plan.AudioCopy || !plan.VideoCopy || len(reasons) != 1 || reasons[0].Code != livetv.ReasonAudioChannels || reasons[0].Value != "6" {
		t.Fatalf("plan %+v, reasons %+v", plan, reasons)
	}
}

// TestEveryUnsafeCopyIsNamed: what the packager finds a copy cannot pass is
// remembered by its own value, the packager's keyframe bound included.
func TestEveryUnsafeCopyIsNamed(t *testing.T) {
	for err, want := range map[error]string{
		errors.New(reasonOpenGOP): livetv.CopyUnsafeOpenGOP,
		errors.New(reasonFields):  livetv.CopyUnsafeFields,
		errors.New(reasonFormat):  livetv.CopyUnsafeFormat,
		// As the packager ends a copy: the bound, with how far apart.
		fmt.Errorf("%w: a segment of 31.000 s needs a target of 32 s, over 30 s", errKeyframesTooFar): livetv.CopyUnsafeKeyframes,
		errors.New("something else found"): livetv.Unknown,
	} {
		if got := unsafeCode(err); got != want {
			t.Errorf("%q named %q, want %q", err, got, want)
		}
	}
}
