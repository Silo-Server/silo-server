package matroska

import "context"

// SeekEntry is one Seek of a SeekHead: an element's ID and its position
// relative to the start of the segment's data.
type SeekEntry struct {
	ID       uint64
	Position int64
}

// maxPosition bounds positions read from the file, so offsets computed from
// them can't overflow.
const maxPosition = 1 << 62

// Bounds on in-memory SeekHead and Cues walks. Real files stay orders of
// magnitude below them; they keep a master element padded with tiny Void or
// empty entries from spinning the CPU.
const (
	maxSeekHeadEntries    = 16_384
	maxSeekHeadSkipped    = 256
	maxSeekEntryChildren  = 32
	maxCuePoints          = 1 << 20
	maxCuesSkipped        = 1024
	maxCuePointChildren   = 256
	maxCueTrackPosEntries = 64
	ctxCheckInterval      = 256
)

// WalkSeekEntries calls fn with each of a SeekHead's entries in file order,
// keeping no list a crafted SeekHead of tiny entries could expand. An entry
// missing its ID or position, or whose position doesn't fit, is left out.
func WalkSeekEntries(seekHead []byte, fn func(SeekEntry)) {
	Children(seekHead, func(id uint64, seek []byte) {
		if id != IDSeek {
			return
		}
		if e, ok, _, _ := parseSeekEntry(seek, 0); ok {
			fn(e)
		}
	})
}

// WalkSeekEntriesContext is WalkSeekEntries with context cancellation, early
// stop (when fn returns false), and bounds on entry and padding counts.
func WalkSeekEntriesContext(ctx context.Context, seekHead []byte, fn func(SeekEntry) bool) error {
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	var (
		entries int
		skipped int
		steps   int
		walkErr error
	)
	WalkChildren(seekHead, func(id uint64, seek []byte) bool {
		if steps++; steps&(ctxCheckInterval-1) == 0 {
			if err := ctx.Err(); err != nil {
				walkErr = err
				return false
			}
		}
		if id != IDSeek {
			skipped++
			if skipped > maxSeekHeadSkipped {
				walkErr = ErrTooManyElements
				return false
			}
			return true
		}
		entries++
		if entries > maxSeekHeadEntries {
			walkErr = ErrTooManyElements
			return false
		}
		e, ok, entrySkipped, err := parseSeekEntry(seek, maxSeekEntryChildren)
		if err != nil {
			walkErr = err
			return false
		}
		skipped += entrySkipped
		if !ok {
			skipped++
		}
		if skipped > maxSeekHeadSkipped {
			walkErr = ErrTooManyElements
			return false
		}
		if !ok {
			return true
		}
		return fn(e)
	})
	return walkErr
}

func parseSeekEntry(seek []byte, maxChildren int) (entry SeekEntry, ok bool, skipped int, err error) {
	var (
		seekID   uint64
		seekPos  int64 = -1
		children int
	)
	WalkChildren(seek, func(id uint64, v []byte) bool {
		children++
		if maxChildren > 0 && children > maxChildren {
			err = ErrTooManyElements
			return false
		}
		switch id {
		case IDSeekID:
			seekID = Uint(v)
		case IDSeekPosition:
			if p := Uint(v); p < maxPosition {
				seekPos = int64(p)
			}
		default:
			skipped++
		}
		return true
	})
	if err != nil {
		return SeekEntry{}, false, skipped, err
	}
	if seekID == 0 || seekPos < 0 {
		return SeekEntry{}, false, skipped, nil
	}
	return SeekEntry{ID: seekID, Position: seekPos}, true, skipped, nil
}

// SeekPosition returns the position, relative to the segment's data, of the
// first SeekHead entry for target.
func SeekPosition(seekHead []byte, target uint64) (int64, bool) {
	var (
		pos   int64
		found bool
	)
	WalkChildren(seekHead, func(id uint64, seek []byte) bool {
		if id != IDSeek {
			return true
		}
		if e, ok, _, _ := parseSeekEntry(seek, 0); ok && e.ID == target {
			pos, found = e.Position, true
			return false
		}
		return true
	})
	return pos, found
}

// CueTrackPosition is one CueTrackPositions entry of a CuePoint: where one
// track's block at the point's time is. Absent optional children are -1
// (positions and duration) or zero.
type CueTrackPosition struct {
	Track uint64
	// ClusterPosition is the cluster's position relative to the start of
	// the segment's data.
	ClusterPosition int64
	// RelativePosition is the block's position relative to the start of
	// the cluster's data.
	RelativePosition int64
	// Duration is the block's duration in ticks.
	Duration    int64
	BlockNumber uint64
	CodecState  uint64
	// HasReference reports a CueReference: the block needs other frames.
	HasReference bool
}

// WalkCuePoints calls fn for each CueTrackPositions of each CuePoint in a
// Cues element's data, with the point's CueTime; hasTime is false when the
// point has none. It reports false when malformed data stopped the walk of
// the Cues, a CuePoint or a CueTrackPositions early. Entries read before the
// malformed data are still passed to fn.
func WalkCuePoints(cues []byte, fn func(time uint64, hasTime bool, pos CueTrackPosition)) bool {
	complete := true
	complete = ChildrenComplete(cues, func(id uint64, point []byte) {
		if id != IDCuePoint {
			return
		}
		var (
			t       uint64
			hasTime bool
		)
		// CueTime may follow the positions, so find it first.
		if !ChildrenComplete(point, func(id uint64, v []byte) {
			if id == IDCueTime {
				t, hasTime = Uint(v), true
			}
		}) {
			complete = false
		}
		Children(point, func(id uint64, v []byte) {
			if id != IDCueTrackPositions {
				return
			}
			pos, posOK, _, _ := parseCueTrackPosition(v, 0)
			if !posOK {
				complete = false
			}
			fn(t, hasTime, pos)
		})
	}) && complete
	return complete
}

// WalkCuePointsContext is WalkCuePoints with context cancellation, early stop
// (when fn returns false), and bounds on cue point and padding counts.
func WalkCuePointsContext(ctx context.Context, cues []byte, fn func(time uint64, hasTime bool, pos CueTrackPosition) bool) (bool, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return false, err
	}
	var (
		points  int
		skipped int
		steps   int
		walkErr error
	)
	complete := true
	topOK := WalkChildren(cues, func(id uint64, point []byte) bool {
		if steps++; steps&(ctxCheckInterval-1) == 0 {
			if err := ctx.Err(); err != nil {
				walkErr = err
				return false
			}
		}
		if id != IDCuePoint {
			skipped++
			if skipped > maxCuesSkipped {
				walkErr = ErrTooManyElements
				return false
			}
			return true
		}
		points++
		if points > maxCuePoints {
			walkErr = ErrTooManyElements
			return false
		}
		pointOK, keepGoing, pointSkipped, err := walkCuePoint(point, fn)
		if !pointOK {
			complete = false
		}
		if err != nil {
			walkErr = err
			return false
		}
		skipped += pointSkipped
		if skipped > maxCuesSkipped {
			walkErr = ErrTooManyElements
			return false
		}
		return keepGoing
	})
	if walkErr != nil {
		return false, walkErr
	}
	return topOK && complete, nil
}

func walkCuePoint(point []byte, fn func(time uint64, hasTime bool, pos CueTrackPosition) bool) (complete, keepGoing bool, skipped int, err error) {
	var (
		t        uint64
		hasTime  bool
		children int
	)
	complete = true
	// CueTime may follow the positions, so find it first.
	if !WalkChildren(point, func(id uint64, v []byte) bool {
		children++
		if children > maxCuePointChildren {
			err = ErrTooManyElements
			return false
		}
		switch id {
		case IDCueTime:
			t, hasTime = Uint(v), true
		case IDCueTrackPositions:
		default:
			skipped++
		}
		return true
	}) {
		complete = false
	}
	if err != nil {
		return false, false, 0, err
	}
	keepGoing = true
	positions := 0
	WalkChildren(point, func(id uint64, v []byte) bool {
		if id != IDCueTrackPositions {
			return true
		}
		positions++
		pos, posOK, posSkipped, posErr := parseCueTrackPosition(v, maxCueTrackPosEntries)
		if !posOK {
			complete = false
		}
		if posErr != nil {
			err = posErr
			return false
		}
		skipped += posSkipped
		if pos.Track == 0 {
			skipped++
		}
		if !fn(t, hasTime, pos) {
			keepGoing = false
			return false
		}
		return true
	})
	if err != nil {
		return false, false, 0, err
	}
	if positions == 0 && keepGoing {
		skipped++
	}
	return complete, keepGoing, skipped, nil
}

func parseCueTrackPosition(data []byte, maxChildren int) (pos CueTrackPosition, complete bool, skipped int, err error) {
	pos = CueTrackPosition{ClusterPosition: -1, RelativePosition: -1, Duration: -1}
	children := 0
	complete = WalkChildren(data, func(id uint64, v []byte) bool {
		children++
		if maxChildren > 0 && children > maxChildren {
			err = ErrTooManyElements
			return false
		}
		switch id {
		case IDCueTrack:
			pos.Track = Uint(v)
		case IDCueClusterPosition:
			if p := Uint(v); p < maxPosition {
				pos.ClusterPosition = int64(p)
			}
		case IDCueRelativePosition:
			if p := Uint(v); p < maxPosition {
				pos.RelativePosition = int64(p)
			}
		case IDCueDuration:
			if d := Uint(v); d < maxPosition {
				pos.Duration = int64(d)
			}
		case IDCueBlockNumber:
			pos.BlockNumber = Uint(v)
		case IDCueCodecState:
			pos.CodecState = Uint(v)
		case IDCueReference:
			pos.HasReference = true
		default:
			skipped++
		}
		return true
	})
	return pos, complete, skipped, err
}
