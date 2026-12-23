package embeddedsub

import "encoding/binary"

const (
	dvbCodecID         = "S_DVBSUB"
	dvbSegmentSync     = 0x0f
	dvbSegmentHeader   = 6 // sync, type, page ID and size
	dvbSegmentPage     = 0x10
	dvbPageHeader      = 2 // timeout, then version and state
	dvbPageAcquisition = 1
	dvbPageModeChange  = 2
)

// BitmapPage reports whether a decoder can start at p, a packet of bitmap
// track t, and whether p puts anything on screen. A PGS or DVB page may build
// on what earlier packets defined; a VobSub packet is always whole.
func (t *Track) BitmapPage(p Packet) (reset, shows bool) {
	switch t.CodecID {
	case pgsCodecID:
		pcs := p.pgsComposition()
		return PGSDecoderReset(pcs), pcs != nil && pcs[pgsObjectsOffset] > 0
	case dvbCodecID:
		return dvbPage(p.Data)
	}
	return true, true
}

// dvbPage reads the page composition segment of a DVB subtitle packet
// (ETSI EN 300 743, 7.2.2).
func dvbPage(data []byte) (reset, shows bool) {
	for len(data) >= dvbSegmentHeader && data[0] == dvbSegmentSync {
		end := dvbSegmentHeader + int(binary.BigEndian.Uint16(data[4:]))
		if end > len(data) {
			break
		}
		if body := data[dvbSegmentHeader:end]; data[1] == dvbSegmentPage && len(body) >= dvbPageHeader {
			state := body[1] >> 2 & 3
			return state == dvbPageAcquisition || state == dvbPageModeChange, len(body) > dvbPageHeader
		}
		data = data[end:]
	}
	return false, false
}
