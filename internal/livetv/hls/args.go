package hls

import (
	"fmt"
	"math"
	"path/filepath"
	"strconv"
	"strings"

	"github.com/Silo-Server/silo-server/internal/livetv"
	"github.com/Silo-Server/silo-server/internal/livetv/internal/mpegts"
	"github.com/Silo-Server/silo-server/internal/tonemap"
)

// Hardware video encoders, by the names playback.hw_accel resolves to.
const (
	BackendNone         = "none"
	BackendNVENC        = "nvenc"
	BackendQSV          = "qsv"
	BackendVAAPI        = "vaapi"
	BackendVideoToolbox = "videotoolbox"
)

// Encoder is the video encoder a transcoding rendition uses: the backend
// library playback resolved for this server, and its render device.
type Encoder struct {
	Backend string
	Device  string
}

func (e Encoder) hardware() bool {
	switch e.Backend {
	case BackendNVENC, BackendQSV, BackendVAAPI, BackendVideoToolbox:
		return true
	}
	return false
}

// File names FFmpeg writes in an epoch directory. The playlist is FFmpeg's
// own, read by the packager to learn of finished segments; viewers are
// served the packager's.
const (
	ffmpegPlaylist = "ffmpeg.m3u8"
	segmentPattern = "seg_%06d"
	ffmpegInit     = "init.mp4"
	// ffmpegOutput is where FFmpeg writes a transport stream: standard output,
	// which the packager cuts into segments itself (cutter).
	ffmpegOutput = "pipe:1"
	// ffmpegListSize is how many segments FFmpeg's playlist keeps: more than enough
	// that the packager, which reads it several times a second, sees each. It is
	// also how many of a run's first segments are cut by openingCut.
	ffmpegListSize = 30
	// x264 is library playback's software H.264 recipe for the least work.
	x264Preset = "superfast"
	x264CRF    = "23"
	// hwQuality is the constant quality NVENC aims for under the bitrate
	// ceiling.
	hwQuality = "23"
	// deinterlaceFilter is library playback's CPU deinterlacer: it touches
	// only frames flagged interlaced, so a stream that switches between
	// interlaced and progressive keeps both right.
	deinterlaceFilter = "bwdif=mode=send_frame:deint=interlaced"
	vaapiAlias        = "va"
	// copyCodec passes a stream through as it is.
	copyCodec = "copy"
	// A transcode's threads. Uncapped, FFmpeg sizes its decoder, filters
	// and encoder by the host's cores: a 1080i channel took 944 MiB on a
	// 56-thread host, against 297 MiB capped, and kept well ahead of real
	// time either way.
	encodeThreads = "4"
	decodeThreads = "2"
	filterThreads = "2"
	// A 4K picture takes more threads to decode in time. On four processors
	// a 2160p50 HDR10 channel was converted at 1.04 times its speed.
	lightDecodeThreads = "4"
	// lightProcessors is the least a server has to have for that, without a
	// hardware encoder.
	lightProcessors = 4
)

// A transcode chooses its keyframes and cuts every segment at
// MinSegmentSeconds, and its playlists declare that as their target
// duration: a player that starts three target durations from the end of a
// live playlist, as the HLS specification asks and hls.js does, then sits
// six seconds behind live, where four-second segments would put it twelve
// and the five seconds declared before fifteen.
const transcodeTarget = livetv.MinSegmentSeconds

// copyCut is how long a copy's segments are at least: a copy is cut at the
// first keyframe at or after each multiple of it, so with keyframes at least this far
// apart every segment is one gap between keyframes, and otherwise shorter
// than this plus the widest gap. Two seconds: a stream whose keyframes are
// up to copyTargetMax apart stays a copy, and one with closer keyframes is
// cut as often as a transcode is, no more (one second would double that
// and keep no other stream a copy).
const copyCut = livetv.MinSegmentSeconds

// openingCut is copyCut for the first segments of a run of an H.265 copy.
const openingCut = 1

// dtsDeltaThreshold is FFmpeg's -dts_delta_threshold, in seconds.
const dtsDeltaThreshold = 10

// An input's start is read until FFmpeg knows its streams. What the server has
// read of a stream already need not be found out again: FFmpeg then looks at
// quickAnalysis of it, in microseconds, and does not count pictures to learn how
// many come in a second. On a channel sent at the pace it is watched that is the
// time it takes, a second otherwise.
const (
	quickAnalysis = "200000"
	fullAnalysis  = "1000000"
)

// unnamedSound reports a source whose program map does not tell FFmpeg what its sound
// is, so that it has to read some to know. It looks for itself what is in the LATM type,
// and does not know DVB's descriptor of AAC on a private stream.
func unnamedSound(info livetv.StreamInfo) bool {
	return info.AudioCodec == codecLATM || info.AudioCodec == codecAAC && info.AudioType != 0 && info.AudioType != mpegts.ADTS
}

// ffmpegArgs is the command line of one epoch. Its only input is standard
// input, which info describes. The numeric stream IDs come from the program map.
// A source supplies no path or address. toneMap is the filter an HDR plan is tone
// mapped with, "" for none, and run the epoch's number.
func ffmpegArgs(plan livetv.RenditionPlan, info livetv.StreamInfo, enc Encoder, toneMap string, run int64, dir string) []string {
	args := []string{"-hide_banner", "-nostats", "-loglevel", "error"}
	transcode := !plan.VideoCopy
	if transcode {
		args = appendHardwareInit(args, enc)
		args = appendDecode(args, plan)
	}
	args = append(args,
		// The input is the ring, on standard input, and nothing else: the
		// whitelist keeps the demuxer from opening anything a stream names.
		"-protocol_whitelist", "pipe",
		"-fflags", "+genpts+discardcorrupt",
		// Timestamps that jump back, or ahead by more than this many
		// seconds, are moved to run on: the packager rides through only
		// what this rebases (ridesThrough's rebasedAhead), so it is said
		// here rather than left to FFmpeg's default.
		"-dts_delta_threshold", strconv.Itoa(dtsDeltaThreshold),
	)
	// Enough to find the audio and video of a broadcast; subtitle and
	// data streams, which are dropped, are not waited for.
	if run == 1 && !plan.AudioCopy && !unnamedSound(info) && (plan.VideoCopy || plan.FrameRate > 0) {
		args = append(args, "-analyzeduration", quickAnalysis, "-fpsprobesize", "0")
	} else {
		// A conversion is made at the rate of the stream, which may have to be
		// counted. A copy of the sound fails unless some of it was seen, and so does
		// a sound that FFmpeg has to see to know its kind. And a later run can begin
		// anywhere, before any keyframe.
		args = append(args, "-analyzeduration", fullAnalysis)
	}
	args = append(args,
		"-probesize", "2000000",
		"-f", "mpegts",
		"-i", "pipe:0",
		"-map", inputStream(plan.VideoPID, "0:v:0"),
	)
	if plan.AudioCodec != "" {
		args = append(args, "-map", inputStream(plan.AudioPID, "0:a:0?"))
	}
	args = append(args, "-map_metadata", "-1", "-map_chapters", "-1", "-sn", "-dn")
	switch {
	case transcode:
		args = appendVideoEncode(args, plan, enc, toneMap)
	case plan.Output() == livetv.OutputHEVC:
		args = appendHEVCCopy(args, run)
	default:
		args = append(args, "-c:v", copyCodec)
	}
	args = appendAudio(args, plan)
	args = append(args, "-max_muxing_queue_size", "2048")
	if plan.Output() != livetv.OutputHEVC {
		if transcode {
			// As FFmpeg's HLS writer has it: a picture is repeated over a hole.
			args = append(args, "-fps_mode", "cfr")
		}
		// Each packet as it comes, and sound a frame at a time. Frames of silence
		// are so small that FFmpeg still gathers them, for half the -muxdelay: a part
		// of a segment would be without sound, and hls.js then loads nothing more.
		return append(args, "-f", "mpegts", "-flush_packets", "1", "-pes_payload_size", "0", "-muxdelay", "0.1", ffmpegOutput)
	}
	return append(args,
		"-f", "hls",
		// The first ffmpegListSize segments may be shorter, for a channel to be
		// on screen sooner. A player that began on one of a second needs one more
		// second in hand when they get longer, and plays that much slower until then.
		"-hls_init_time", strconv.Itoa(openingCut),
		"-hls_time", strconv.Itoa(copyCut),
		"-hls_list_size", strconv.Itoa(ffmpegListSize),
		"-hls_segment_type", "fmp4", "-hls_fmp4_init_filename", ffmpegInit, "-hls_segment_options", mp4Options,
		"-start_number", "1",
		"-hls_flags", "temp_file+omit_endlist",
		"-hls_segment_filename", filepath.Join(dir, segmentPattern+segmentExt(plan)),
		filepath.Join(dir, ffmpegPlaylist),
	)
}

// appendDecode is how a transcode decodes. A light one leaves out the
// decoder's last filter, whose lack does not show in a picture a third of the
// size, and at half the rate the pictures no other needs, which are every
// second one in what most broadcasts send.
func appendDecode(args []string, plan livetv.RenditionPlan) []string {
	if !plan.Light {
		return append(args, "-threads", decodeThreads)
	}
	args = append(args, "-threads", lightDecodeThreads, "-skip_loop_filter", "all")
	if plan.HalfRate {
		args = append(args, "-skip_frame", "noref")
	}
	return args
}

// segmentExt is the extension of a plan's segments.
func segmentExt(plan livetv.RenditionPlan) string {
	if plan.Output() == livetv.OutputHEVC {
		return ".m4s"
	}
	return ".ts"
}

// segmentFile is the name of segment n of a plan.
func segmentFile(plan livetv.RenditionPlan, n int64) string {
	return fmt.Sprintf(segmentPattern, n) + segmentExt(plan)
}

// mp4Options keep the times in an H.265 copy's segments true, for players that
// go by the segments alone.
//
// frag_discont: a run's sound begins before its first picture, by as much as a
// source sends it late. FFmpeg would say so in the init file's edit list only
// and begin both at zero. The picture was then early by that much, and behind
// a drop it was laid over the pictures before the drop.
//
// skip_sidx: FFmpeg would write an index into each segment and move the
// segment's first picture to fit it. In an open group of pictures that is
// before its time, among the pictures shown ahead of it.
//
// separate_moof: a segment then holds its picture and its sound in a fragment
// each, which players are given apart (openTrack).
//
// negative_cts_offsets, use_editlist: FFmpeg would write each picture late by as
// long as pictures are reordered, and take it back in an edit list. Chrome
// follows the list. hls.js, which tells Chrome where a segment goes, does not,
// and after a rewind over a few drops one run came to lie over the next. Without
// a list all players agree, but for those that read the file with FFmpeg: it
// shows such pictures late.
const mp4Options = "movflags=+frag_discont+skip_sidx+separate_moof+negative_cts_offsets:use_editlist=0"

// appendHEVCCopy passes H.265 through as Apple's players require it: tagged
// hvc1, which keeps the parameter sets (unit types 32 to 34) in the init file
// and out of the pictures. A set that changes begins a new run, with a new
// init file (reasonSets).
//
// A run can begin at an open group of pictures (keyGate), whose first pictures
// in the stream's order are shown before it and refer to frames that are gone.
// They are dropped, by the one thing only they are: earlier than the picture
// that opens the group. A decoder skips them by itself when it is set up anew,
// which a player does not do for a run with the same parameter sets.
//
// Behind a drop the second group loses them too, because Chrome can lose the
// first. hls.js lays the runs end to end, and Chrome rounds to microseconds. So a
// run can begin one before the run in front of it ends. When a player goes back
// and fetches that end again, it replaces the picture the run begins with, and
// Chrome gives up the whole group. A picture that refers to it would then end
// playback for good.
func appendHEVCCopy(args []string, run int64) []string {
	early := `lt(pts\,startpts)`
	if run > 1 {
		// At a picture that opens a group, 0 is its time and 1 counts it. Neither
		// is ever below zero, so it stays.
		early = `if(key\,lt(st(0\,pts)\,0)*lt(st(1\,ld(1)+1)\,0)\,lt(pts\,ld(0))*lt(ld(1)\,3))`
	}
	return append(args, "-c:v", copyCodec, "-bsf:v", "noise=drop="+early+",filter_units=remove_types=32-34", "-tag:v", "hvc1")
}

// MPEG-TS stream IDs are PIDs. Selecting by PID also handles a multiplex
// whose other programs' elementary streams FFmpeg discovered first.
func inputStream(pid uint16, fallback string) string {
	if pid == 0 {
		return fallback
	}
	return "0:i:" + strconv.Itoa(int(pid))
}

func appendAudio(args []string, plan livetv.RenditionPlan) []string {
	switch {
	case plan.AudioCodec == "":
		return args
	case plan.AudioCopy:
		// Only the H.265 copy passes audio on. MP4 has no place for the header
		// ADTS puts before each frame.
		return append(args, "-c:a", copyCodec, "-bsf:a", "aac_adtstoasc")
	}
	channels := max(plan.AudioChannels, 2)
	bitrate := plan.AudioBitrate
	if bitrate <= 0 {
		bitrate = AudioBitrate
	}
	args = append(args,
		"-c:a", "aac",
		"-b:a", strconv.FormatInt(bitrate/1000, 10)+"k",
		"-ac", strconv.Itoa(channels),
		// A continuous sample clock, as library playback's AAC encodes.
		"-af", "aresample=async=1",
	)
	if plan.VideoCopy {
		// Audio is all the filtering a copy does; FFmpeg would otherwise
		// start a filter thread per core for it.
		args = append(args, "-threads", "1", "-filter_threads", "1")
	}
	return args
}

// appendHardwareInit declares the device a hardware encoder uploads to, as
// library playback declares it. Decoding stays on the CPU for every backend:
// broadcast MPEG-2 and H.264 decode cheaply, and the deinterlacer and
// scaler are then the same filters on every server.
func appendHardwareInit(args []string, enc Encoder) []string {
	switch enc.Backend {
	case BackendQSV:
		// A VAAPI device and the QSV device derived from it; frames are
		// uploaded through the VAAPI one and mapped, as playback does.
		args = append(args, tonemap.QSVInitDeviceArgs(renderDevice(enc.Device))...)
		args = append(args, "-filter_hw_device", vaapiAlias)
	case BackendVAAPI:
		args = append(args, tonemap.VAAPIInitDeviceArgs(vaapiAlias, renderDevice(enc.Device))...)
		args = append(args, "-filter_hw_device", vaapiAlias)
	}
	return args
}

func renderDevice(device string) string {
	if device = strings.TrimSpace(device); device != "" {
		return device
	}
	return "/dev/dri/renderD128"
}

// forcedKeyframes puts a keyframe at every segment boundary.
func forcedKeyframes() string {
	return "expr:gte(t,n_forced*" + strconv.Itoa(transcodeTarget) + ")"
}

// appendVideoEncode is the transcode: at half the rate, drop pictures and the
// scraps of captions on the ones that stay; deinterlace what is interlaced,
// tone map what is HDR, scale to the planned picture, and encode H.264 8-bit
// 4:2:0 with a keyframe at every segment boundary. In-band captions ride along
// as frame side data, which every encoder used here writes back out (a53cc is
// on by default).
func appendVideoEncode(args []string, plan livetv.RenditionPlan, enc Encoder, toneMap string) []string {
	var filters []string
	if plan.HalfRate {
		filters = append(filters, "sidedata=mode=delete:type=A53_CC", "fps="+halfRate(plan))
	}
	filters = append(filters, deinterlaceFilter)
	switch {
	case plan.ToneMap == "":
	case toneMap == "":
		// An FFmpeg without such a filter: the picture is dull, and players
		// must not take it for HDR as well.
		filters = append(filters, "setparams=color_primaries=bt709:color_trc=bt709:colorspace=bt709")
	default:
		// It scales as well, ahead of the costly part. The scaler after it
		// has nothing left to do then.
		filters = append(filters, tonemap.SoftwareFilterScaled(toneMapSource(plan.ToneMap), toneMap, plan.Height))
	}
	if plan.Width > 0 && plan.Height > 0 {
		filters = append(filters, "scale="+strconv.Itoa(plan.Width)+":"+strconv.Itoa(plan.Height))
	} else {
		// A late join can miss every sequence header in the bounded
		// probe. Size the decoded frames before uploading to a device.
		filters = append(filters, "scale='min(iw,1920)':'min(ih,1080)':force_original_aspect_ratio=decrease:force_divisible_by=2")
	}
	switch enc.Backend {
	case BackendQSV:
		filters = append(filters, "format=nv12", "hwupload", "hwmap=derive_device=qsv:mode=read+write", "format=qsv")
	case BackendVAAPI:
		filters = append(filters, "format=nv12", "hwupload")
	default:
		filters = append(filters, "format=yuv420p")
	}
	args = append(args, "-vf", strings.Join(filters, ","), "-filter_threads", filterThreads)
	if enc.Backend == BackendQSV || enc.Backend == BackendVAAPI {
		// When the source's picture size changes mid-stream, FFmpeg rebuilds
		// the graph and appends a software scaler to keep the first output
		// size. After hwupload that scaler cannot take the hardware frames
		// and the rendition dies. The graph scales before the upload.
		args = append(args, "-noautoscale")
	}

	ceiling := plan.VideoBitrate
	if ceiling <= 0 {
		ceiling = videoBitrate(plan.Height)
	}
	maxrate := strconv.FormatInt(ceiling/1000, 10) + "k"
	bufsize := strconv.FormatInt(2*ceiling/1000, 10) + "k"
	// Hardware encoders average below the ceiling so they stay in VBR, as
	// library playback's capped hardware encodes do.
	average := strconv.FormatInt(ceiling*9/10/1000, 10) + "k"
	switch enc.Backend {
	case BackendNVENC:
		args = append(args, "-c:v", "h264_nvenc", "-preset", "p4", "-profile:v", "high",
			"-rc:v", "vbr", "-cq:v", hwQuality, "-b:v", average, "-maxrate", maxrate, "-bufsize", bufsize, "-forced-idr", "1")
		// NVENC takes a GPU by its index; a device named otherwise (a UUID)
		// leaves the choice to the driver.
		if gpu, err := strconv.Atoi(strings.TrimSpace(enc.Device)); err == nil && gpu >= 0 {
			args = append(args, "-gpu", strconv.Itoa(gpu))
		}
	case BackendQSV:
		args = append(args, "-c:v", "h264_qsv", "-preset", "veryfast", "-profile:v", "high",
			"-b:v", average, "-maxrate", maxrate, "-bufsize", bufsize, "-forced_idr", "1")
	case BackendVAAPI:
		// No rate control mode. With a buffer size, the FFmpeg that ships with
		// the server chooses one that honors the ceiling. Library playback
		// probes the device for one, since some FFmpeg 7 builds do not.
		args = append(args, "-c:v", "h264_vaapi", "-profile:v", "high",
			"-b:v", average, "-maxrate", maxrate, "-bufsize", bufsize)
	case BackendVideoToolbox:
		args = append(args, "-c:v", "h264_videotoolbox", "-pix_fmt", "yuv420p", "-profile:v", "high",
			"-b:v", average, "-maxrate", maxrate, "-bufsize", bufsize)
	default:
		args = append(args, "-c:v", "libx264", "-preset", x264Preset, "-crf", x264CRF,
			"-profile:v", "high", "-maxrate", maxrate, "-bufsize", bufsize, "-sc_threshold", "0")
	}
	args = append(args, "-threads", encodeThreads, "-force_key_frames", forcedKeyframes())
	if enc.hardware() {
		// Hardware encoders do not all honor forced keyframes; a fixed group
		// of pictures no longer than the shortest segment does.
		gop := gopFrames(plan.FrameRate)
		longest := gop
		if enc.Backend == BackendNVENC {
			// NVENC makes them IDR pictures (-forced-idr), at which segments are
			// cut whatever the frame rate. With room past them it makes none of
			// its own just before, as in library playback.
			longest += 12
		}
		args = append(args, "-g", strconv.Itoa(longest), "-keyint_min", strconv.Itoa(gop))
	}
	return args
}

// halfRate is the rate a plan at half the rate converts to. Where the stream
// states none, it is half of what FFmpeg makes of its times.
func halfRate(plan livetv.RenditionPlan) string {
	if plan.FrameRate == 0 {
		return "source_fps/2"
	}
	return strconv.FormatFloat(plan.FrameRate, 'f', -1, 64)
}

// gopFrames is MinSegmentSeconds' worth of frames. A declared rate above 30
// may be a field rate whose frames the deinterlacer halves, so it is halved:
// a keyframe twice as often as needed costs a little, one half as often
// makes a segment too long.
func gopFrames(rate float64) int {
	if rate <= 0 || rate > 120 {
		rate = 30
	}
	if rate > 30.5 {
		rate /= 2
	}
	return int(math.Round(rate * livetv.MinSegmentSeconds))
}
