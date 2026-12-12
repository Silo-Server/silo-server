package mediaprobe

import (
	"bytes"
	"io"
	"math"
)

type mp4ChapterSample struct {
	span byteSpan
	pts  uint64
}

func (t *mp4ProbeTrack) readTrackUserData(data []byte) bool {
	return walkMP4Boxes(data, func(kind string, b []byte) bool {
		switch kind {
		case "name":
			// QuickTime track names from this box are not stream title tags.
			return validProbeText(b)
		case "kind":
			const role = "\x00\x00\x00\x00urn:mpeg:dash:role:2011\x00"
			suffix, ok := bytes.CutPrefix(b, []byte(role))
			if !ok {
				return false
			}
			switch string(suffix) {
			case "forced-subtitle\x00":
				t.forced = true
			case "caption\x00":
				t.hearingImpaired = true
			case "commentary\x00", "description\x00", "dub\x00":
			default:
				return false
			}
			return true
		default:
			return false
		}
	})
}

func (f mp4ProbeFile) readChapterTrack(p *ContainerProbe, tracks []mp4ProbeTrack) bool {
	var id uint32
	var chapter *mp4ProbeTrack
	for i := range tracks {
		t := &tracks[i]
		if t.chapterID != 0 {
			if id != 0 && id != t.chapterID {
				return false
			}
			id = t.chapterID
		}
		if t.kind == mp4ChapterTrack {
			if chapter != nil {
				return false
			}
			chapter = t
		}
	}
	if chapter == nil {
		return id == 0
	}
	if id == 0 || id != chapter.id || chapter.enabled || chapter.chapterID != 0 || string(chapter.entry[:4]) != "text" {
		return false
	}
	chapters, ok := readMP4ChapterSamples(f.reader, *chapter)
	if !ok {
		return false
	}
	if len(p.Chapters) != 0 {
		if len(p.Chapters) != len(chapters) {
			return false
		}
		for i, c := range p.Chapters {
			if c.Title != chapters[i].Title || math.Abs(c.Start-chapters[i].Start) > 0.000001 {
				return false
			}
		}
	}
	p.Chapters = chapters
	return true
}

func readMP4ChapterSamples(r io.ReaderAt, track mp4ProbeTrack) ([]Chapter, bool) {
	chapters := make([]Chapter, 0, len(track.chapterSamples))
	var data [1024]byte
	for _, s := range track.chapterSamples {
		if s.span.size() < 2 || s.span.size() > int64(len(data)) || !readAt(r, data[:s.span.size()], s.span.start) {
			return nil, false
		}
		n := int64(be.Uint16(data[:2]))
		if n > s.span.size()-2 || !validProbeText(data[2:2+n]) {
			return nil, false
		}
		start := float64(s.pts) / float64(track.timescale)
		if len(chapters) > 0 {
			prev := &chapters[len(chapters)-1]
			if start <= prev.Start {
				return nil, false
			}
			prev.End = start
		}
		chapters = append(chapters, Chapter{Start: start, End: track.duration, Title: string(data[2 : 2+n])})
	}
	return chapters, len(chapters) > 0 && chapters[len(chapters)-1].Start < track.duration
}
