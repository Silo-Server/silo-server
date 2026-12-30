package hls

import (
	"cmp"
	"errors"
	"maps"
	"strconv"
	"sync"
	"time"

	"github.com/Silo-Server/silo-server/internal/livetv"
	"github.com/Silo-Server/silo-server/internal/livetv/internal/mpegts"
)

// The rendition every plan produces: H.264 8-bit 4:2:0 video, AAC-LC stereo
// audio, in transport stream segments.
const (
	codecH264 = "h264"
	codecHEVC = livetv.VideoHEVC
	codecAAC  = "aac"
	codecLATM = "aac_latm"
	codecAC3  = "ac3"
	codecEAC3 = "eac3"
	codecDTS  = "dts"

	// AudioBitrate is the AAC stereo bitrate, the one library playback uses
	// for stereo (playback.ResolveAACOutputV3).
	AudioBitrate = 192_000

	// maxWidth and maxHeight bound the rendition: a larger picture is scaled
	// down, and H.264 that is larger is transcoded rather than copied, since
	// not every client decodes above 1080p.
	maxWidth  = 1920
	maxHeight = 1088

	// lightWidth and lightHeight are what a 4K picture in H.265 is converted to, and
	// lightRate the most pictures a second. Decoding is most of the work
	// then, so half of the pictures are not decoded where the stream allows.
	lightWidth  = 1280
	lightHeight = 720
	lightRate   = 30.5

	// maxHEVCWidth and maxHEVCHeight bound an H.265 copy: 2160p, the largest
	// a broadcast sends. Who is given it is for each player's own limits.
	maxHEVCWidth  = 4096
	maxHEVCHeight = 2304
)

// Video codecs a transcode accepts. Anything else a transport stream can
// carry is too rare to have been tried.
var transcodableVideo = map[string]bool{
	codecH264:    true,
	codecHEVC:    true,
	"mpeg2video": true,
	"mpeg1video": true,
}

// Audio codecs the rendition's AAC is made from. AC-4 is refused by the
// contract; an audio codec not listed here has not been tried and is refused
// too, rather than failing in FFmpeg after viewers joined.
var decodableAudio = map[string]bool{
	codecAAC:     true,
	codecLATM:    true,
	codecAC3:     true,
	codecEAC3:    true,
	"mp1":        true,
	"mp2":        true,
	"mp3":        true,
	"opus":       true,
	codecDTS:     true,
	"s302m":      true,
	"pcm_bluray": true,
}

// copyUnsafeFor is how long the planner remembers a stream a copy of which
// proved unsafe (see Planner).
const copyUnsafeFor = time.Hour

// slowFor is how long the planner makes less of a stream this server could not
// convert in time. It is short, for the server may have less to do by then.
const slowFor = 10 * time.Minute

// maxUnsafe bounds how many streams the planner remembers as unsafe to copy;
// past it the oldest verdict goes.
const maxUnsafe = 512

// Planner is livetv.Planner. The plan depends on the stream alone:
//
//   - no video (a radio channel) is unsupported: the clients' live players
//     are video players;
//   - H.264 is copied only when it is progressive, no larger than 1080p, and
//     StreamInfo says it is 8-bit 4:2:0 (BitDepth 8, Chroma 4:2:0); what
//     the stream does not say is transcoded;
//   - other H.264, MPEG-2 and MPEG-1 video is transcoded to H.264, scaled
//     down to fit 1080p as needed;
//   - H.265 is transcoded to H.264 too, tone mapped when it is HDR, and 4K of
//     it to 720p at up to 30 pictures a second. It also
//     has a second output, a copy, for players that take it (PlanHEVC);
//   - what this server could not convert in time is made 720p for slowFor
//     (TooSlow);
//   - any other video codec is unsupported;
//   - audio is made AAC-LC stereo. The H.265 copy alone passes it on, when it
//     is AAC-LC with one or two channels: the stream says LC, or its ADTS
//     header names an LC core at 32 kHz or more (minCoreCopyRate). No audio
//     gives a rendition without audio; AC-4 and audio codecs not listed are
//     unsupported.
//
// A copy reads what StreamInfo cannot say: whether the video can code
// fields, and whether its groups of pictures are closed. A rendition that
// finds a copy unsafe ends with livetv.ErrStreamChanged, and the hub plans
// again from the same StreamInfo. So that this plan is a transcode, the
// packager tells its planner (UnsafeBecause), which then transcodes a stream with
// that StreamInfo for copyUnsafeFor. StreamInfo carries the channel (the hub
// sets ChannelID), so the verdict is that channel's: another channel whose
// stream looks the same is still copied.
type Planner struct {
	mu     sync.Mutex
	unsafe map[livetv.StreamInfo]unsafeMark
	audio  map[livetv.StreamInfo]audioMark
	slow   map[livetv.StreamInfo]time.Time
	now    func() time.Time
}

// unsafeMark is a remembered verdict: when, and what the copy found.
type unsafeMark struct {
	at  time.Time
	why string
}

var _ livetv.Planner = (*Planner)(nil)

// NewPlanner makes a planner.
func NewPlanner() *Planner {
	return &Planner{unsafe: map[livetv.StreamInfo]unsafeMark{}, audio: map[livetv.StreamInfo]audioMark{},
		slow: map[livetv.StreamInfo]time.Time{}, now: time.Now}
}

// UnsafeBecause records that a copy of a stream with this info proved
// unsafe, and why (livetv.CopyUnsafeOpenGOP and the rest).
func (p *Planner) UnsafeBecause(info livetv.StreamInfo, why string) {
	if p == nil {
		return
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	now := p.now()
	for k, mark := range p.unsafe {
		if now.Sub(mark.at) > copyUnsafeFor {
			delete(p.unsafe, k)
		}
	}
	p.unsafe[videoOf(info)] = unsafeMark{at: now, why: why}
	for len(p.unsafe) > maxUnsafe {
		var oldest livetv.StreamInfo
		var at time.Time
		for k, mark := range p.unsafe {
			if at.IsZero() || mark.at.Before(at) {
				oldest, at = k, mark.at
			}
		}
		delete(p.unsafe, oldest)
	}
}

// CopyUnsafeReason is livetv.Planner.CopyUnsafeReason. A worker asks it too, to
// tell the API that plans the next rendition.
func (p *Planner) CopyUnsafeReason(info livetv.StreamInfo) string {
	if mark, ok := p.copyUnsafe(info); ok {
		return mark.why
	}
	return ""
}

func (p *Planner) copyUnsafe(info livetv.StreamInfo) (unsafeMark, bool) {
	if p == nil {
		return unsafeMark{}, false
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	mark, ok := p.unsafe[videoOf(info)]
	return mark, ok && p.now().Sub(mark.at) <= copyUnsafeFor
}

// videoOf is info without the audio's details, which are not always waited for
// (livetv.FeedTarget.Enough): whether a copy is safe is about the video.
func videoOf(info livetv.StreamInfo) livetv.StreamInfo {
	info.AudioChannels, info.AudioSampleRate, info.AudioProfile, info.AudioCoreProfile = 0, 0, "", ""
	return info
}

// AudioSeen records what a copy found the audio of a stream with this info
// to be, so that the plan made again for it says so: it is remembered as an
// unsafe copy is, for copyUnsafeFor and maxUnsafe streams at most.
func (p *Planner) AudioSeen(info livetv.StreamInfo, profile string, rate, channels int) {
	if p == nil {
		return
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	now := p.now()
	for k, mark := range p.audio {
		if now.Sub(mark.at) > copyUnsafeFor {
			delete(p.audio, k)
		}
	}
	p.audio[info] = audioMark{at: now, facts: adtsFacts{profile: profile, rate: rate, channels: channels}}
	for len(p.audio) > maxUnsafe {
		var oldest livetv.StreamInfo
		var at time.Time
		for k, mark := range p.audio {
			if at.IsZero() || mark.at.Before(at) {
				oldest, at = k, mark.at
			}
		}
		delete(p.audio, oldest)
	}
}

// audioMark is audio a copy found to be other than its stream said.
type audioMark struct {
	at    time.Time
	facts adtsFacts
}

// audioAsSeen is info with its audio as a copy found it, when one did.
func (p *Planner) audioAsSeen(info livetv.StreamInfo) livetv.StreamInfo {
	if p == nil {
		return info
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	mark, ok := p.audio[info]
	if !ok || p.now().Sub(mark.at) > copyUnsafeFor {
		return info
	}
	info.AudioProfile, info.AudioCoreProfile = "", mark.facts.profile
	info.AudioSampleRate, info.AudioChannels = mark.facts.rate, mark.facts.channels
	return info
}

// TooSlow is livetv.Planner.TooSlow. The smaller picture is 720p at the same
// rate, with its captions. It is remembered for slowFor, and for maxUnsafe streams
// at most.
func (p *Planner) TooSlow(info livetv.StreamInfo, plan livetv.RenditionPlan) bool {
	if p == nil || !plan.Transcodes() || plan.Light || plan.Width <= lightWidth && plan.Height <= lightHeight {
		return false
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	now := p.now()
	maps.DeleteFunc(p.slow, func(_ livetv.StreamInfo, at time.Time) bool { return now.Sub(at) > slowFor })
	for len(p.slow) >= maxUnsafe {
		oldest, first := livetv.StreamInfo{}, true
		for k, at := range p.slow {
			if first || at.Before(p.slow[oldest]) {
				oldest, first = k, false
			}
		}
		delete(p.slow, oldest)
	}
	p.slow[slowKey(info)] = now
	return true
}

// slowKey is what the work of converting a channel's video depends on. The rest
// can differ each time the stream is opened: the captions the probe came across,
// the audio, the version of the address.
func slowKey(info livetv.StreamInfo) livetv.StreamInfo {
	return livetv.StreamInfo{ChannelID: info.ChannelID, VideoCodec: info.VideoCodec, Width: info.Width, Height: info.Height,
		Interlaced: info.Interlaced, FrameRate: info.FrameRate, BitDepth: info.BitDepth, Chroma: info.Chroma, DynamicRange: info.DynamicRange}
}

// wasTooSlow reports a stream this server lately could not convert in full size.
func (p *Planner) wasTooSlow(info livetv.StreamInfo) bool {
	if p == nil {
		return false
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	at, ok := p.slow[slowKey(info)]
	return ok && p.now().Sub(at) <= slowFor
}

// Plan is livetv.Planner.Plan.
func (p *Planner) Plan(info livetv.StreamInfo) (livetv.RenditionPlan, error) {
	plan, _, err := p.Decide(info)
	return plan, err
}

// PlanHEVC is livetv.Planner.PlanHEVC.
func (p *Planner) PlanHEVC(info livetv.StreamInfo) (livetv.RenditionPlan, bool) {
	plan, _, ok := p.DecideHEVC(info)
	return plan, ok
}

// DecideHEVC is Decide for the copy of an H.265 stream: false for one a copy
// cannot pass, or could not lately. Its audio is the common output's, with
// that one's reasons.
func (p *Planner) DecideHEVC(info livetv.StreamInfo) (livetv.RenditionPlan, []livetv.PlanReason, bool) {
	if info.VideoCodec != codecHEVC || !hevcCopyable(info) || (info.AudioCodec != "" && !decodableAudio[info.AudioCodec]) {
		return livetv.RenditionPlan{}, nil, false
	}
	if _, unsafe := p.copyUnsafe(info); unsafe {
		return livetv.RenditionPlan{}, nil, false
	}
	plan := livetv.RenditionPlan{VideoPID: info.VideoPID, AudioPID: info.AudioPID, VideoCopy: true, VideoCodec: codecHEVC,
		Width: info.Width, Height: info.Height, FrameRate: info.FrameRate}
	reasons := p.planAudio(info, &plan)
	return plan, reasons, true
}

// hevcCopyable reports H.265 every player that takes H.265 plays: Main or
// Main 10, 8 or 10-bit 4:2:0 frames, up to 2160p. A stream that does not say
// is not copied.
func hevcCopyable(info livetv.StreamInfo) bool {
	return (info.VideoProfile == mpegts.HEVCMain || info.VideoProfile == mpegts.HEVCMain10) &&
		(info.BitDepth == 8 || info.BitDepth == 10) && info.Chroma == livetv.Chroma420 && !info.Interlaced &&
		info.Width > 0 && info.Width <= maxHEVCWidth && info.Height > 0 && info.Height <= maxHEVCHeight
}

// planAudio sets the plan's audio, and answers why it is not passed through. The
// copy of an H.265 stream passes on AAC that every player takes, and its server
// fills the holes a source leaves in it (silence.go). In the common output's
// transport stream a hole of a few seconds stops hls.js for good, so there the
// audio is always made anew: the encoder fills it.
func (p *Planner) planAudio(info livetv.StreamInfo, plan *livetv.RenditionPlan) []livetv.PlanReason {
	if info.AudioCodec == "" {
		return nil
	}
	heard := p.audioAsSeen(info)
	reasons := audioReasons(heard)
	plan.AudioCodec, plan.AudioChannels, plan.AudioBitrate = codecAAC, 2, AudioBitrate
	switch {
	case len(reasons) > 0:
	case plan.Output() == livetv.OutputHEVC:
		plan.AudioCopy, plan.AudioChannels, plan.AudioBitrate = true, heard.AudioChannels, 0
	default:
		reasons = []livetv.PlanReason{{Code: livetv.ReasonAudioGaps}}
	}
	return reasons
}

// Decide is Plan with the reasons the plan changes the stream, video first:
// the plan copies what has no reason against it, and nothing else. It is
// the one place the rules are written, so the reasons a viewer is shown are
// the ones the plan followed.
func (p *Planner) Decide(info livetv.StreamInfo) (livetv.RenditionPlan, []livetv.PlanReason, error) {
	if info.VideoCodec == "" || !transcodableVideo[info.VideoCodec] {
		return livetv.RenditionPlan{}, nil, livetv.ErrUnsupportedSource
	}
	if info.AudioCodec != "" && !decodableAudio[info.AudioCodec] {
		return livetv.RenditionPlan{}, nil, livetv.ErrUnsupportedSource
	}
	plan := livetv.RenditionPlan{
		VideoPID: info.VideoPID, AudioPID: info.AudioPID,
		VideoCodec: codecH264,
		Width:      info.Width,
		Height:     info.Height,
		FrameRate:  info.FrameRate,
	}
	video, audio := p.videoReasons(info), p.planAudio(info, &plan)
	if len(video) == 0 {
		plan.VideoCopy = true
		return plan, audio, nil
	}
	plan.Deinterlace, plan.ToneMap = info.Interlaced, info.DynamicRange
	switch {
	case convertedLight(info):
		plan.Width, plan.Height = fitWithin(info.Width, info.Height, lightWidth, lightHeight)
		// 4K without a stated rate mostly has 50 pictures a second or more.
		plan.Light, plan.HalfRate = true, info.FrameRate > lightRate || info.FrameRate == 0
		if plan.HalfRate {
			plan.FrameRate /= 2
		}
	case p.wasTooSlow(info):
		plan.Width, plan.Height = fitWithin(info.Width, info.Height, lightWidth, lightHeight)
		video = append(video, livetv.PlanReason{Code: livetv.ReasonTooSlow})
	case info.Width > maxWidth || info.Height > maxHeight:
		plan.Width, plan.Height = fitWithin(info.Width, info.Height, maxWidth, 1080)
	}
	plan.VideoBitrate = videoBitrate(plan.Height)
	return plan, append(video, audio...), nil
}

// convertedLight reports a picture that is converted to less than others are:
// 4K in H.265, which most servers cannot decode and encode in time. In H.264 it
// is a third of the work.
func convertedLight(info livetv.StreamInfo) bool {
	return info.Is4K() && info.VideoCodec == codecHEVC
}

// videoReasons is why the video cannot be passed through; none when it can.
// A copy is H.264, progressive, no larger than 1080p, 8-bit 4:2:0 by what
// the stream says (what it does not say is transcoded), and not remembered
// as unsafe to copy.
func (p *Planner) videoReasons(info livetv.StreamInfo) []livetv.PlanReason {
	var out []livetv.PlanReason
	add := func(code livetv.PlanReasonCode, value string) {
		out = append(out, livetv.PlanReason{Code: code, Value: value})
	}
	if info.VideoCodec != codecH264 {
		add(livetv.ReasonVideoCodec, info.VideoCodec)
	}
	if info.Interlaced {
		add(livetv.ReasonInterlaced, "")
	}
	switch {
	case info.BitDepth == 0:
		add(livetv.ReasonBitDepth, livetv.Unknown)
	case info.BitDepth != 8:
		add(livetv.ReasonBitDepth, strconv.Itoa(info.BitDepth))
	}
	switch {
	case info.Chroma == "":
		add(livetv.ReasonChroma, livetv.Unknown)
	case info.Chroma != livetv.Chroma420:
		add(livetv.ReasonChroma, string(info.Chroma))
	}
	if info.Width > maxWidth || info.Height > maxHeight {
		add(livetv.ReasonTooLarge, strconv.Itoa(info.Width)+"x"+strconv.Itoa(info.Height))
	}
	if convertedLight(info) {
		add(livetv.ReasonReduced, "")
	}
	if info.DynamicRange != "" {
		add(livetv.ReasonHDR, info.DynamicRange)
	}
	if len(out) == 0 || info.VideoCodec == codecHEVC {
		// H.265 is converted here all the same. Its viewers may be here since
		// the copy they had proved unsafe.
		if mark, unsafe := p.copyUnsafe(info); unsafe {
			out = append(out, livetv.PlanReason{Code: livetv.ReasonCopyUnsafe, Value: cmp.Or(mark.why, livetv.Unknown), Since: mark.at})
		}
	}
	return out
}

// minCoreCopyRate is the lowest sample rate at which AAC whose ADTS header
// names an LC core is copied. HE-AAC signaled implicitly names its LC core
// too, at half the output rate: 24 kHz and below for the usual 48 or 44.1
// kHz HE-AAC. Until implicit HE-AAC has played on every client, only a rate
// HE-AAC's core does not use is taken for AAC-LC.
const minCoreCopyRate = 32_000

// audioReasons is why the audio cannot be passed through: only AAC-LC with
// one or two channels is. The stream says LC (AudioProfile), or its ADTS
// header names an LC core at minCoreCopyRate or more. No audio has none.
func audioReasons(info livetv.StreamInfo) []livetv.PlanReason {
	if info.AudioCodec == "" {
		return nil
	}
	if info.AudioCodec != codecAAC {
		return []livetv.PlanReason{{Code: livetv.ReasonAudioCodec, Value: info.AudioCodec}}
	}
	var out []livetv.PlanReason
	switch {
	case info.AudioProfile == livetv.AudioProfileLC:
	case info.AudioProfile != "":
		out = append(out, livetv.PlanReason{Code: livetv.ReasonAudioProfile, Value: info.AudioProfile})
	case info.AudioCoreProfile == livetv.AudioProfileLC && info.AudioSampleRate >= minCoreCopyRate:
	case info.AudioCoreProfile == livetv.AudioProfileLC:
		out = append(out, livetv.PlanReason{Code: livetv.ReasonAudioProfile, Value: livetv.AudioMayBeHE})
	default:
		out = append(out, livetv.PlanReason{Code: livetv.ReasonAudioProfile, Value: cmp.Or(info.AudioCoreProfile, livetv.Unknown)})
	}
	switch {
	case info.AudioChannels == 0:
		out = append(out, livetv.PlanReason{Code: livetv.ReasonAudioChannels, Value: livetv.Unknown})
	case info.AudioChannels > 2:
		out = append(out, livetv.PlanReason{Code: livetv.ReasonAudioChannels, Value: strconv.Itoa(info.AudioChannels)})
	}
	return out
}

// unsafeCode is the code of what the packager found a copy cannot pass:
// keyframes too far apart, or one of videoWatch's reasons.
func unsafeCode(err error) string {
	if errors.Is(err, errKeyframesTooFar) {
		return livetv.CopyUnsafeKeyframes
	}
	switch err.Error() {
	case reasonOpenGOP:
		return livetv.CopyUnsafeOpenGOP
	case reasonFields:
		return livetv.CopyUnsafeFields
	case reasonFormat:
		return livetv.CopyUnsafeFormat
	case reasonSets:
		return livetv.CopyUnsafeSets
	}
	return livetv.Unknown
}

// fitWithin scales w×h down to fit maxW×maxH, keeping its shape and even
// dimensions.
func fitWithin(w, h, maxW, maxH int) (int, int) {
	if w <= 0 || h <= 0 {
		return 0, 0
	}
	if w*maxH > h*maxW {
		return maxW, even(h * maxW / w)
	}
	return even(w * maxH / h), maxH
}

func even(n int) int { return n &^ 1 }

// videoBitrate is the transcode's bitrate ceiling, by picture height. The
// encode is constant quality under it; a broadcast rarely needs the cap.
func videoBitrate(height int) int64 {
	switch {
	case height <= 0:
		return 8_000_000
	case height <= 576:
		return 2_500_000
	case height <= 720:
		return 5_000_000
	default:
		return 8_000_000
	}
}
