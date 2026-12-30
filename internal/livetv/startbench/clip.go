package startbench

import (
	"bytes"
	"errors"
	"fmt"
	"math"
	"os"
	"path/filepath"
	"sort"
)

const packetBytes = 188

// Clip is a clip in memory with where its media lies.
type Clip struct {
	data []byte
	// clock are the program clock's samples: what byte is sent when.
	clock []clockAt
	// keys are the pictures a decoder can begin at.
	keys []keyframe
}

type clockAt struct {
	offset  int
	seconds float64
}

type keyframe struct {
	// from is the picture's first byte, and to the first byte after it: a
	// player has the whole picture once that is sent.
	from, to int
	// seconds is when its first byte is sent.
	seconds float64
}

// LoadClip reads a format's clip from dir and finds its clock and keyframes.
func LoadClip(dir string, f Format) (*Clip, error) {
	path := filepath.Join(dir, f.Name+".ts")
	data, err := os.ReadFile(path) //nolint:gosec // a clip this tool made
	if err != nil {
		return nil, err
	}
	c := &Clip{data: data[:len(data)-len(data)%packetBytes]}
	videoPID, open := -1, -1
	var head []byte
	closeUnit := func(at int) {
		if open >= 0 && startsDecoding(f, head) {
			c.keys = append(c.keys, keyframe{from: open, to: at})
		}
		open = -1
	}
	for at := 0; at < len(c.data); at += packetBytes {
		p := c.data[at : at+packetBytes]
		if p[0] != 0x47 {
			return nil, &os.PathError{Op: "read", Path: path, Err: fmt.Errorf("packet at %d has no sync byte", at)}
		}
		pid := int(p[1]&0x1F)<<8 | int(p[2])
		body := 4
		if p[3]&0x20 != 0 {
			if n := int(p[4]); n >= 7 && p[5]&0x10 != 0 {
				ticks := int64(p[6])<<25 | int64(p[7])<<17 | int64(p[8])<<9 | int64(p[9])<<1 | int64(p[10]>>7)
				c.clock = append(c.clock, clockAt{at, float64(ticks) / 90000})
			}
			body = 5 + int(p[4])
		}
		if p[3]&0x10 == 0 || body >= packetBytes {
			continue
		}
		payload := p[body:]
		begins := p[1]&0x40 != 0
		if begins && videoPID < 0 && len(payload) > 9 && bytes.HasPrefix(payload, []byte{0, 0, 1}) && payload[3]&0xF0 == 0xE0 {
			videoPID = pid
		}
		if pid != videoPID {
			continue
		}
		if begins {
			closeUnit(at)
			open, head = at, nil
			if skip := 9 + int(payload[8]); skip < len(payload) {
				payload = payload[skip:]
			}
		}
		if len(head) < 1024 {
			head = append(head, payload...)
		}
	}
	if len(c.clock) < 2 || len(c.keys) < 2 {
		return nil, &os.PathError{Op: "read", Path: path, Err: errors.New("no clock or no keyframes")}
	}
	first := c.clock[0].seconds
	for i := range c.clock {
		c.clock[i].seconds -= first
	}
	for i := range c.keys {
		c.keys[i].seconds = c.secondsAt(c.keys[i].from)
	}
	return c, nil
}

// startsDecoding reports whether a picture that begins with es is one a
// decoder can begin at: it brings its sequence header.
func startsDecoding(f Format, es []byte) bool {
	for i := 0; i+3 < len(es); i++ {
		if es[i] != 0 || es[i+1] != 0 || es[i+2] != 1 {
			continue
		}
		switch unit := es[i+3]; {
		case f.HEVC != "":
			if unit>>1&0x3F == 33 {
				return true
			}
		case bytes.HasPrefix([]byte(f.Name), []byte("mpeg2")):
			if unit == 0xB3 {
				return true
			}
		default:
			if unit&0x1F == 7 {
				return true
			}
		}
	}
	return false
}

// secondsAt is when a byte is sent, and offsetAt what has been sent by then.
func (c *Clip) secondsAt(offset int) float64 {
	i := sort.Search(len(c.clock), func(i int) bool { return c.clock[i].offset > offset })
	return c.between(i, func(a, b clockAt) float64 {
		return a.seconds + (b.seconds-a.seconds)*float64(offset-a.offset)/float64(b.offset-a.offset)
	})
}

func (c *Clip) offsetAt(seconds float64) int {
	i := sort.Search(len(c.clock), func(i int) bool { return c.clock[i].seconds > seconds })
	at := c.between(i, func(a, b clockAt) float64 {
		return float64(a.offset) + float64(b.offset-a.offset)*(seconds-a.seconds)/(b.seconds-a.seconds)
	})
	at = math.Max(0, math.Min(at, float64(len(c.data))))
	return int(at) / packetBytes * packetBytes
}

func (c *Clip) between(i int, value func(a, b clockAt) float64) float64 {
	i = max(1, min(i, len(c.clock)-1))
	return value(c.clock[i-1], c.clock[i])
}

// keyAt is the first keyframe at or after a moment.
func (c *Clip) keyAt(seconds float64) int {
	i := sort.Search(len(c.keys), func(i int) bool { return c.keys[i].seconds >= seconds })
	return min(i, len(c.keys)-2)
}

// startAt is the moment a dial falls at: phase of the way from one keyframe
// to the next.
func (c *Clip) startAt(phase float64) float64 {
	i := c.keyAt(StartFrom)
	return c.keys[i].seconds + phase*(c.keys[i+1].seconds-c.keys[i].seconds)
}

// segments cuts the clip at keyframes into HLS segments of about length.
func (c *Clip) segments(length float64) []clipSegment {
	var out []clipSegment
	from := 0
	for i := 1; i < len(c.keys); i++ {
		if d := c.keys[i].seconds - c.keys[from].seconds; d >= length-0.05 {
			out = append(out, clipSegment{from: c.keys[from], until: c.keys[i], seconds: d})
			from = i
		}
	}
	return out
}

type clipSegment struct {
	from, until keyframe
	seconds     float64
}

// tables are the program tables the clip begins with, to put before a segment.
func (c *Clip) tables() []byte {
	var out []byte
	seen := map[int]bool{}
	for at := 0; at < len(c.data) && len(seen) < 2; at += packetBytes {
		p := c.data[at : at+packetBytes]
		pid := int(p[1]&0x1F)<<8 | int(p[2])
		if pid == 0 || pid == 0x1000 {
			if !seen[pid] {
				out = append(out, p...)
			}
			seen[pid] = true
		}
	}
	return out
}
