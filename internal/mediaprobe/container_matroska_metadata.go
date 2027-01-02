package mediaprobe

import (
	"bytes"
	"context"
	"encoding/binary"
	"hash/crc32"
	"maps"
	"math"
	"strconv"
	"strings"

	"github.com/Silo-Server/silo-server/internal/matroska"
)

func (f *mkvProbeFile) readTags(p *ContainerProbe) bool {
	if f.elements[matroska.IDTags].end == 0 {
		return true
	}
	data, ok := f.metadata(matroska.IDTags, 1<<20)
	if !ok {
		return false
	}
	return walkMKVValues(data, func(id uint64, data []byte) bool {
		if id != matroska.IDTag {
			return id == matroska.IDVoid
		}
		var uid uint64
		var targetType string
		values := make(map[string]string)
		targets := false
		if !walkMKVValues(data, func(id uint64, d []byte) bool {
			switch id {
			case matroska.IDTargets:
				if targets {
					return false
				}
				targets = true
				return walkMKVValues(d, func(id uint64, v []byte) bool {
					switch id {
					case matroska.IDTagTrackUID:
						if uid != 0 || len(v) == 0 || len(v) > 8 {
							return false
						}
						uid = matroska.Uint(v)
						return uid != 0
					case 0x68CA: // TargetTypeValue
						return len(v) > 0 && len(v) <= 8
					case 0x63CA: // TargetType (e.g. "MOVIE", "TRACK")
						trimmed := bytes.TrimRight(v, "\x00")
						if targetType != "" || len(trimmed) == 0 || !validProbeText(trimmed) {
							return false
						}
						targetType = strings.ToLower(string(trimmed))
						return true
					default:
						return false
					}
				})
			case matroska.IDSimpleTag:
				return readMKVSimpleTag(values, d)
			default:
				return false
			}
		}) {
			return false
		}
		if uid == 0 {
			if targetType != "" {
				// FFmpeg's matroskadec prefixes segment-level tags with
				// "<TargetType>/" while leaving track-level tags unprefixed.
				for k, v := range values {
					p.Tags[targetType+"/"+k] = v
				}
				return true
			}
		}
		// FFmpeg matches aliases against whole keys, after adding any prefix.
		for raw, alias := range map[string]string{"lead_performer": "performer", "part_number": "track"} {
			if value, ok := values[raw]; ok {
				if _, duplicate := values[alias]; duplicate {
					return false
				}
				delete(values, raw)
				values[alias] = value
			}
		}
		if uid == 0 {
			maps.Copy(p.Tags, values)
			return true
		}
		for i := range f.tracks {
			t := &f.tracks[i]
			if t.entry.UID != uid {
				continue
			}
			if t.tags == nil {
				t.tags = values
				return true
			}
			for k := range values {
				if _, duplicate := t.tags[k]; duplicate {
					return false
				}
			}
			maps.Copy(t.tags, values)
			return true
		}
		return false
	})
}

func setMKVTag(tags map[string]string, key string, data []byte) bool {
	data = bytes.TrimRight(data, "\x00")
	if !validProbeText(data) {
		return false
	}
	tags[strings.ToLower(key)] = string(data)
	return true
}

func readMKVSimpleTag(tags map[string]string, data []byte) bool {
	var key, language string
	var value []byte
	var hasDefault, isDefault, hasBCP47 bool
	if !walkMKVValues(data, func(id uint64, d []byte) bool {
		switch id {
		case matroska.IDTagName:
			if key != "" || len(d) == 0 || !validProbeText(d) {
				return false
			}
			key = strings.ToLower(string(d))
		case matroska.IDTagString:
			if value != nil {
				return false
			}
			value = d
		case 0x447A: // TagLanguage
			d = bytes.TrimRight(d, "\x00")
			if language != "" || len(d) == 0 || !validProbeText(d) {
				return false
			}
			language = string(d)
		case 0x447B: // TagLanguageBCP47; FFmpeg uses TagLanguage for its dictionary keys.
			if hasBCP47 || len(d) == 0 || !validProbeText(d) {
				return false
			}
			hasBCP47 = true
		case 0x4484, 0x44B4: // TagDefault and the legacy Matroska ID.
			if hasDefault || len(d) > 8 || matroska.Uint(d) > 1 {
				return false
			}
			hasDefault, isDefault = true, matroska.Uint(d) == 1
		default:
			return false
		}
		return true
	}) || key == "" || value == nil {
		return false
	}
	add := func(key string) bool {
		key = strings.ToLower(key)
		_, duplicate := tags[key]
		return len(key) < 1024 && !duplicate && setMKVTag(tags, key, value)
	}
	if language != "" && language != "und" {
		if !add(key + "-" + language) {
			return false
		}
		if !isDefault {
			return true
		}
	}
	return add(key)
}

func (f *mkvProbeFile) readChapters(p *ContainerProbe) bool {
	if f.elements[matroska.IDChapters].end == 0 {
		return true
	}
	data, ok := f.metadata(matroska.IDChapters, 1<<20)
	if !ok {
		return false
	}
	edition := false
	uids := make(map[uint64]bool)
	if !walkMKVValues(data, func(id uint64, b []byte) bool {
		if id != 0x45B9 || edition { // EditionEntry
			return false
		}
		edition = true
		return walkMKVValues(b, func(id uint64, b []byte) bool {
			switch id {
			case 0x45BC, 0x45DB: // EditionUID, EditionFlagDefault
				return true
			case 0x45BD, 0x45DD: // EditionFlagHidden, EditionFlagOrdered
				return matroska.Uint(b) == 0
			case 0xB6: // ChapterAtom
				chapter, uid, ok := readMKVChapter(b)
				// FFmpeg drops a chapter that has no ID or doesn't start after
				// the one before it, and replaces one whose ID comes again.
				// Leave such a list to FFprobe.
				n := len(p.Chapters)
				if ok && n < 1024 && uid != 0 && !uids[uid] && (n == 0 || chapter.Start > p.Chapters[n-1].Start) {
					uids[uid] = true
					p.Chapters = append(p.Chapters, chapter)
					return true
				}
			}
			return false
		})
	}) || !edition {
		return false
	}
	// Like FFmpeg, end a chapter without an end time where the next one
	// starts, or with the file.
	for i := range p.Chapters {
		c := &p.Chapters[i]
		if !math.IsInf(c.End, 1) {
			continue
		}
		c.End = p.Start + p.Duration
		if i+1 < len(p.Chapters) {
			c.End = min(c.End, p.Chapters[i+1].Start)
		}
		c.End = max(c.End, c.Start)
	}
	return true
}

// readMKVChapter leaves End infinite for a chapter without an end time.
func readMKVChapter(data []byte) (Chapter, uint64, bool) {
	c := Chapter{End: math.Inf(1)}
	var uid uint64
	var hasStart bool
	ok := walkMKVValues(data, func(id uint64, b []byte) bool {
		switch id {
		case 0x73C4: // ChapterUID
			uid = matroska.Uint(b)
		case 0x91: // ChapterTimeStart; FFprobe multiplies too, which can round the other way.
			c.Start, hasStart = float64(matroska.Uint(b))*1e-9, len(b) > 0 && len(b) <= 8
		case 0x92: // ChapterTimeEnd
			c.End = float64(matroska.Uint(b)) * 1e-9
		case 0x98: // ChapterFlagHidden
			return matroska.Uint(b) == 0
		case 0x4598: // ChapterFlagEnabled
			return matroska.Uint(b) == 1
		case 0x80: // ChapterDisplay
			if c.Title != "" {
				return false
			}
			return walkMKVValues(b, func(id uint64, b []byte) bool {
				switch id {
				case 0x85: // ChapString
					if c.Title != "" || !validProbeText(b) {
						return false
					}
					c.Title = string(b)
				case 0x437C, 0x437D, 0x437E: // Language, LanguageBCP47, country
				default:
					return false
				}
				return true
			})
		default:
			return false
		}
		return true
	})
	last := c.End
	if math.IsInf(last, 1) {
		last = c.Start
	}
	// FFprobe prints a time below a microsecond as zero, and the scanner
	// then reads the chapter's raw tick count as seconds.
	tiny := func(t float64) bool { return t > 0 && t < 1e-6 }
	return c, uid, ok && hasStart && !tiny(c.Start) && !tiny(c.End) && c.End > c.Start && last <= 1_000_000
}

func (f *mkvProbeFile) stream(t mkvProbeTrack) (Stream, bool) {
	// Track tags can override the name and language with keys whose
	// case FFmpeg preserves. The scanner reads these two keys literally.
	_, title := t.tags["title"]
	_, language := t.tags["language"]
	if title || language {
		return Stream{}, false
	}
	e := t.entry
	var s Stream
	switch e.Type {
	case matroska.TrackTypeVideo:
		v, ok := mkvVideo(t)
		if !ok || !v.firstSample(f.r, t.first) || e.DefaultDuration < 4_000_000 || e.DefaultDuration > 200_000_000 {
			return s, false
		}
		s = v.stream
		s.Width, s.Height = int(v.width), int(v.height) //nolint:gosec // SPS dimensions are at most 16384.
		s.DisplayAspectRatio = displayRatio(v.width*v.sarW, v.height*v.sarH)
		// FFmpeg caps the fraction's numerator and denominator at 30000.
		// Only take rates whose rounded value is within the error margin of
		// that approximation. normalizeFrameRate formats three decimals.
		fps := 1e9 / float64(e.DefaultDuration)
		rounded := math.Round(fps * 1000)
		if math.Abs(fps*1000-rounded) > 0.49 {
			return s, false
		}
		s.AvgFrameRate = rate(1e9, e.DefaultDuration)
	case matroska.TrackTypeAudio:
		var ok bool
		s, ok = f.audioStream(t)
		if !ok {
			return s, false
		}
	case matroska.TrackTypeSubtitle:
		codec := mkvTextCodec(e)
		if codec == "" {
			return s, false
		}
		s = Stream{CodecType: streamSubtitle, CodecName: codec}
	default:
		return s, false
	}
	if !validProbeText([]byte(e.Name)) || !validProbeText([]byte(e.Language)) || !validProbeText([]byte(e.LanguageBCP47)) {
		return Stream{}, false
	}
	s.Tags = t.tags
	if s.Tags == nil {
		s.Tags = make(map[string]string)
	}
	if e.Name != "" {
		if _, taggedTitle := s.Tags["title"]; !taggedTitle {
			s.Tags["title"] = e.Name
		}
	}
	if e.Language != "und" {
		if _, taggedLanguage := s.Tags["language"]; !taggedLanguage {
			s.Tags["language"] = e.Language
		}
	}
	s.StartTime = seconds(t.start)
	s.Disposition = Disposition{Default: flag(e.Default), Forced: flag(e.Forced), HearingImpaired: flag(e.HearingImpaired)}
	return s, true
}

// Only text formats with a known FFmpeg mapping have all the fields the
// scanner needs in the track entry. Bitmap subtitles can need a decoder
// for the canvas dimensions.
func mkvTextCodec(e matroska.TrackEntry) string {
	if len(e.Encodings) != 0 {
		return ""
	}
	switch e.CodecID {
	case "S_TEXT/UTF8", matroska.CodecIDWebMWebVTT:
		if len(e.CodecPrivate) != 0 {
			return ""
		}
	case "S_TEXT/ASS", "S_TEXT/SSA":
		// A style header is opaque to the scanner. The renderer reads the
		// original track and any embedded fonts at playback.
	default:
		return ""
	}
	return matroska.FFmpegSubtitleCodec(e.CodecID)
}

func mkvVideo(t mkvProbeTrack) (videoConfig, bool) {
	var v videoConfig
	var ok bool
	switch t.entry.CodecID {
	case "V_MPEG4/ISO/AVC":
		v, ok = avcConfig(t.entry.CodecPrivate)
	case "V_MPEGH/ISO/HEVC":
		v, ok = hevcConfig(t.entry.CodecPrivate)
	}
	if !ok {
		return v, false
	}
	if t.dolby != nil {
		d, ok := readMKVDolbyMapping(t.dolby)
		if !ok || v.h264 {
			return v, false
		}
		v.stream.SideDataList = append(v.stream.SideDataList, d)
	}
	var width, height, displayWidth, displayHeight uint64
	ok = walkMKVValues(t.video, func(id uint64, b []byte) bool {
		switch id {
		case 0xB0:
			width = matroska.Uint(b)
		case 0xBA:
			height = matroska.Uint(b)
		case 0x54B0:
			displayWidth = matroska.Uint(b)
		case 0x54BA:
			displayHeight = matroska.Uint(b)
		case 0x9A:
			return matroska.Uint(b) == 0 || matroska.Uint(b) == 2 // Interlacing unspecified or progressive.
		case 0x54B2, 0x53B8: // DisplayUnit (pixels), StereoMode (mono)
			return matroska.Uint(b) == 0
		case 0x55B0:
			return mkvColour(&v, b)
		default:
			return false
		}
		return true
	})
	if !ok || width != v.width || height != v.height {
		return v, false
	}
	if displayWidth != 0 || displayHeight != 0 {
		if displayWidth > 65535 || displayHeight > 65535 || !v.setSAR(displayWidth*height, displayHeight*width) {
			return v, false
		}
	}
	if v.sarW == 0 {
		v.sarW, v.sarH = 1, 1
	}
	return v, true
}

func readMKVDolbyMapping(data []byte) (SideData, bool) {
	var kind string
	var config []byte
	if !walkMKVValues(data, func(id uint64, b []byte) bool {
		switch id {
		case 0x41F0, 0x41A4: // BlockAddIDValue and BlockAddIDName
		case 0x41E7: // BlockAddIDType
			kind = string(b)
		case 0x41ED: // BlockAddIDExtraData
			if config != nil {
				return false
			}
			config = b
		default:
			return false
		}
		return true
	}) || kind != dolbyVisionAVCConfig && kind != dolbyVisionHEVCConfig {
		return SideData{}, false
	}
	return readDolbyVisionConfig(config)
}

func mkvColour(v *videoConfig, data []byte) bool {
	var p, t, m uint64 = 2, 2, 2
	var rng uint64
	if !walkMKVValues(data, func(id uint64, b []byte) bool {
		val := matroska.Uint(b)
		switch id {
		case 0x55B1:
			m = val
		case 0x55B2:
			return strconv.FormatUint(val, 10) == string(v.stream.BitsPerRawSample)
		case 0x55B9:
			rng = val
			return rng <= 2
		case 0x55BA:
			t = val
		case 0x55BB:
			p = val
		case 0x55B7, 0x55B8, 0x55BC, 0x55BD, 0x55D0: // Static HDR metadata; scanner stores color and range.
		default:
			return false
		}
		return true
	}) {
		return false
	}
	colors := Stream{}
	if !setVideoColors(&colors, p, t, m) {
		return false
	}
	provided := [...]string{colors.ColorPrimaries, colors.ColorTransfer, colors.ColorSpace}
	targets := [...]*string{&v.stream.ColorPrimaries, &v.stream.ColorTransfer, &v.stream.ColorSpace}
	for i, value := range provided {
		if value == "" {
			continue
		}
		if *targets[i] != "" && *targets[i] != value {
			return false
		}
		*targets[i] = value
	}
	switch rng {
	case 1:
		if v.stream.ColorRange == "pc" {
			return false
		}
		v.stream.ColorRange = "tv"
	case 2:
		return v.stream.ColorRange == "pc"
	}
	return true
}

func (f *mkvProbeFile) audioStream(t mkvProbeTrack) (Stream, bool) {
	var rate, outputRate float64
	var channels uint64
	if !walkMKVValues(t.audio, func(id uint64, b []byte) bool {
		switch id {
		case 0xB5:
			rate = matroska.Float(b)
		case 0x78B5:
			outputRate = matroska.Float(b)
		case 0x9F:
			channels = matroska.Uint(b)
		case 0x6264: // Bits coded in the track header; AAC still reports no depth.
		default:
			return false
		}
		return true
	}) || rate <= 0 || rate > 384000 || outputRate != 0 && outputRate != rate && (t.entry.CodecID != codecAAC || outputRate != 2*rate) || !t.first.readable(f.r) {
		return Stream{}, false
	}
	var s Stream
	var ok bool
	switch t.entry.CodecID {
	case codecAAC:
		s, ok = aacStream(f.r, t.first, t.entry.CodecPrivate)
	case "A_AC3":
		s, ok = t.ac3, !t.ac3Changes
	case "A_EAC3":
		s, ok = eac3Sample(f.r, t.first)
	case "A_OPUS":
		s, ok = mkvOpus(t.entry.CodecPrivate, t.entry.CodecDelay, t.seekPreRoll)
	case "A_FLAC":
		config, found := bytes.CutPrefix(t.entry.CodecPrivate, []byte(mp4FLAC))
		if !found {
			return Stream{}, false
		}
		s, ok = flacStream(f.r, t.first, config)
	}
	if s.Profile == heAACProfile && s.SampleRate == strconv.FormatFloat(2*rate, 'f', 0, 64) {
		rate *= 2 // HE-AAC plays at twice the rate of its core.
	} else if outputRate != 0 && outputRate != rate {
		return Stream{}, false
	}
	return s, ok && channels <= 8 && s.Channels == int(channels) && s.SampleRate == strconv.FormatFloat(rate, 'f', 0, 64)
}

// FFmpeg appends font attachments after the media tracks. Their sizes
// count toward file size but not streaming bitrate. Keep other types
// on FFprobe, which can expose images as video streams.
func (f *mkvProbeFile) readFontAttachments(ctx context.Context, p *ContainerProbe) bool {
	span := f.elements[matroska.IDAttachments]
	if span.end == 0 {
		return true
	}
	// Check the headers before reading payloads. A poster or another
	// unsupported attachment should only be read once, by FFprobe.
	var expected uint32
	var hasCRC bool
	first := len(p.Streams)
	for at := span.start; at < span.end; {
		id, body, ok := f.readSpan(at, span.end)
		if !ok || ctx.Err() != nil {
			return false
		}
		switch id {
		case matroska.IDCRC32:
			if at != span.start || hasCRC || body.size() != 4 || !readAt(f.r, f.scratch[:4], body.start) {
				return false
			}
			expected, hasCRC = binary.LittleEndian.Uint32(f.scratch[:4]), true
			span.start = body.end
		case 0x61A7: // AttachedFile
			if len(p.Streams) >= maxProbeTracks {
				return false
			}
			size := f.fontSize(body)
			if size == 0 {
				return false
			}
			p.Streams = append(p.Streams, Stream{Index: len(p.Streams), CodecType: "attachment", ExtradataSize: size})
		default:
			return false
		}
		at = body.end
	}
	// Check for I/O errors and a bad checksum without allocating the
	// entire attachment section for each concurrent scan.
	var buf [32 << 10]byte
	var sum uint32
	for at := span.start; at < span.end; {
		n := min(span.end-at, int64(len(buf)))
		if ctx.Err() != nil || !readAt(f.r, buf[:n], at) {
			return false
		}
		if hasCRC {
			sum = crc32.Update(sum, crc32.IEEETable, buf[:n])
		}
		at += n
	}
	return len(p.Streams) > first && (!hasCRC || expected == sum)
}

func (f *mkvProbeFile) fontSize(file byteSpan) int64 {
	var size int64
	var name, font, uid bool
	for at := file.start; at < file.end; {
		id, body, ok := f.readSpan(at, file.end)
		if !ok || body.size() == 0 {
			return 0
		}
		switch id {
		case 0x466E: // FileName
			b, err := matroska.ReadElementData(f.r, body.start, body.size(), 4096)
			if name || err != nil || !validProbeText(b) {
				return 0
			}
			name = true
		case 0x4660: // FileMediaType
			b, err := matroska.ReadElementData(f.r, body.start, body.size(), 64)
			if font || err != nil {
				return 0
			}
			switch string(b) {
			case "application/x-truetype-font", "application/vnd.ms-opentype", "font/ttf", "font/otf":
				font = true
			default:
				return 0
			}
		case 0x465C: // FileData
			if size != 0 {
				return 0
			}
			size = body.size()
		case 0x46AE: // FileUID
			v, ok := f.readUint(body)
			if uid || !ok || v == 0 {
				return 0
			}
			uid = true
		default:
			return 0
		}
		at = body.end
	}
	if !name || !font || !uid {
		return 0
	}
	return size
}
