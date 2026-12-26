package mpegts

import (
	"bytes"

	"github.com/Silo-Server/silo-server/internal/livetv"
)

// CaptionReader follows ATSC A/53 cc_data in H.264 SEI or MPEG-2 user data.
// Keep a split header or payload (at most 31 triplets), and one digital
// caption packet (at most 64 pairs), across transport packets.
type CaptionReader struct {
	Services   livetv.CaptionServices
	buf        [livetv.TSPacketBytes + 104]byte
	held       int
	dtvcc      [128]byte
	have, want int
}

var captionMarker = []byte("GA94\x03")

// Push scans bytes of the selected video elementary stream in order.
func (c *CaptionReader) Push(video []byte) {
	for len(video) > 0 {
		n := copy(c.buf[c.held:], video)
		video = video[n:]
		b := c.buf[:c.held+n]
		for {
			at := bytes.Index(b, captionMarker)
			if at < 0 {
				b = b[max(0, len(b)-len(captionMarker)+1):]
				break
			}
			b = b[at:]
			if len(b) < 7 {
				break
			}
			end := 7 + 3*int(b[5]&31)
			if len(b) <= end {
				break
			}
			if b[5]&0x40 != 0 && b[end] == 0xff {
				for i := 7; i < end; i += 3 {
					c.triplet(b[i], b[i+1], b[i+2])
				}
			}
			b = b[end+1:]
		}
		c.held = copy(c.buf[:], b)
	}
}

func (c *CaptionReader) triplet(tag, a, b byte) {
	if tag&0xfc != 0xfc { // marker bits and cc_valid
		return
	}
	switch kind := tag & 3; kind {
	case 0, 1:
		// A CEA-608 command identifies the caption channel on this
		// field. Printable text and padding alone cannot name it.
		if a&0x70 == 0x10 && b&0x7f >= 0x20 {
			c.Services.CEA608 |= 1 << (2*kind + (a>>3)&1)
		}
		return
	case 3: // DTVCC packet start, size in pairs including its header
		c.want = 2 * int(a&63)
		if c.want == 0 {
			c.want = len(c.dtvcc)
		}
		c.dtvcc[1], c.have = b, 2
	case 2:
		if c.have >= c.want {
			return
		}
		c.dtvcc[c.have], c.dtvcc[c.have+1] = a, b
		c.have += 2
	}
	if c.have == c.want {
		c.serviceBlocks(c.dtvcc[1:c.want])
	}
}

func (c *CaptionReader) serviceBlocks(b []byte) {
	for len(b) > 0 {
		service, size := b[0]>>5, int(b[0]&31)
		b = b[1:]
		if service == 7 {
			if len(b) == 0 || b[0]&63 < 7 {
				return
			}
			service, b = b[0]&63, b[1:]
		}
		if size > len(b) {
			return
		}
		if service != 0 && size != 0 {
			c.Services.CEA708 |= 1 << (service - 1)
		}
		b = b[size:]
	}
}
