package ingest

import (
	"testing"

	"github.com/Silo-Server/silo-server/internal/livetv"
	"github.com/Silo-Server/silo-server/internal/livetv/internal/mpegts"
)

// The multiplexed AAC framing comes from the source: no input makes the
// scan panic, move its resume point back, or examine a byte more than once
// over, whether the audio arrives at once or a packet's worth at a time.
func FuzzLATMScan(f *testing.F) {
	f.Add(append(append(loas(lcStereoConfig()), loas([]byte{0x80, 0})...), 0x56, 0xE0))
	f.Add(append(loas([]byte{0x80, 0, 0, 0, 0, 0x56, 0xFF, 0xFF, 0, 0}), loas(lcStereoConfig())...))
	f.Add([]byte{0x56, 0xE0, 0x04, 0, 0, 0, 0, 0x56, 0xE0, 0x00})
	f.Fuzz(func(t *testing.T, b []byte) {
		var whole livetv.StreamInfo
		(&audioScanner{}).scan(codecAACLATM, b, &whole)
		_ = streamMuxConfig(mpegts.NewBitReader(b), &whole)
		s, info := &audioScanner{}, livetv.StreamInfo{}
		for end := 0; end < len(b); {
			end = min(end+184, len(b))
			from := s.from
			if s.scan(codecAACLATM, b[:end], &info) {
				break
			}
			if s.from < from {
				t.Fatalf("the resume point moved back from %d to %d", from, s.from)
			}
		}
		if s.examined > 2*len(b)+8 {
			t.Fatalf("examined %d for %d bytes", s.examined, len(b))
		}
	})
}
