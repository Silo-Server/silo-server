package livetv

import (
	"context"
	"net/url"
	"strconv"
	"time"
)

// A player that begins on a fraction of a second.
//
// A channel sent at the pace it is watched has nothing to show for two whole
// segments, four seconds or more, unless the player takes less than a segment.
// One that does (ClientCapabilities.QuickStart) begins on a first segment of a
// third of a second, and gets what follows in parts of a segment as they are
// made (EXT-X-PART), each playlist answered when there is more to say
// (CAN-BLOCK-RELOAD). The H.265 output is made in whole segments, and is begun on
// with the first. Every other player is given the playlist it always was, and so
// is every player of a rendition that is packaged elsewhere.

// QuickRendition is a rendition that can be begun on before it is Ready. The
// methods answer as Rendition's do, for a player that takes parts.
type QuickRendition interface {
	Rendition
	// Opened is closed once a player that takes parts can begin, and with Ready
	// at the latest.
	Opened() <-chan struct{}
	// QuickMaster is Master, from Opened on.
	QuickMaster() []byte
	// QuickPlaylist is Playlist with the parts. It waits for what at asks for,
	// QuickWait at most, and answers what there is then.
	QuickPlaylist(ctx context.Context, epoch int64, window time.Duration, at Await) (Playlist, error)
	// AwaitPart waits for a part that a playlist hinted at, QuickWait at most,
	// and reports whether it came.
	AwaitPart(ctx context.Context, epoch int64, name string) bool
}

// InParts reports whether a rendition lists parts for a player that takes them.
func InParts(r Rendition) bool {
	_, quick := r.(QuickRendition)
	return quick && r.Plan().Output() != OutputHEVC
}

// BeginsOn is closed once the session's player can begin on a rendition.
func (s Session) BeginsOn(r Rendition) <-chan struct{} {
	if quick, ok := r.(QuickRendition); ok && s.Quick {
		return quick.Opened()
	}
	return r.Ready()
}

// Master is a rendition's master playlist as this session is given it.
func (s Session) Master(r Rendition) []byte {
	if quick, ok := r.(QuickRendition); ok && s.Quick {
		return quick.QuickMaster()
	}
	return r.Master()
}

// QuickWait is how long a playlist is held for more of the channel: longer than
// any segment, and shorter than players give up after.
const QuickWait = 6 * time.Second

// Await is the segment, or the part of one, that a player asks to be answered
// with. The zero value waits for nothing.
type Await struct {
	Set     bool
	Segment int64
	// Part counts from 0; -1 for the whole segment.
	Part int64
}

// The delivery directives of a playlist request (RFC 8216bis, 6.2.5).
const (
	AwaitSegmentParam = "_HLS_msn"
	AwaitPartParam    = "_HLS_part"
)

// AwaitOf reads what a playlist request asks to wait for. A request that asks
// for something else than numbers waits for nothing.
func AwaitOf(query url.Values) Await {
	segment, err := strconv.ParseInt(query.Get(AwaitSegmentParam), 10, 64)
	if err != nil || segment < 0 {
		return Await{}
	}
	out := Await{Set: true, Segment: segment, Part: -1}
	if query.Has(AwaitPartParam) {
		if out.Part, err = strconv.ParseInt(query.Get(AwaitPartParam), 10, 64); err != nil || out.Part < 0 {
			return Await{}
		}
	}
	return out
}
