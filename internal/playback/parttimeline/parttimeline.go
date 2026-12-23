// Package parttimeline places the files of a multipart item on one timeline. A
// multipart movie (CD1/CD2) or split episode (part1/part2) is one item whose
// files each play on their own clock, while its progress row holds the position
// on the whole item: the earlier parts' durations plus the position inside this
// part. Native playback and the Jellyfin layer both convert through here.
package parttimeline

import (
	"errors"
	"math"
	"slices"

	"github.com/Silo-Server/silo-server/internal/models"
	"github.com/Silo-Server/silo-server/internal/userstore"
)

var (
	// ErrIncomplete means a part has no present file, so nothing can be placed.
	ErrIncomplete = errors.New("multipart sequence incomplete")
	// ErrDuration means a part's duration is unknown.
	ErrDuration = errors.New("part duration unavailable")
	// ErrUnplaced means a position belongs to no place the viewer can play.
	ErrUnplaced = errors.New("position is outside the playable parts")
)

const (
	// clockSlack is how far a player's clock may pass a file's stored duration,
	// which is whole seconds, and still be at that file's end.
	clockSlack = 2.0
	// resumeRewind is the most a client steps back from a saved position before
	// it resumes.
	resumeRewind = 30.0
)

// IsError reports whether err says a position cannot be placed, rather than
// that reading the files failed.
func IsError(err error) bool {
	return errors.Is(err, ErrIncomplete) || errors.Is(err, ErrDuration) || errors.Is(err, ErrUnplaced)
}

// IsVideoPart reports whether file is one part of a multipart movie or a split
// episode. Other multipart kinds (audiobooks) are stitched by their client.
func IsVideoPart(file *models.MediaFile) bool {
	return file != nil && file.PresentationPartTotal > 1 &&
		(file.PresentationKind == "multipart_movie" || file.PresentationKind == "split_episode")
}

// SamePresentation reports whether a and b belong to one cut split the same
// way. Copies in different libraries can.
func SamePresentation(a, b *models.MediaFile) bool {
	return a != nil && b != nil && a.PresentationKind == b.PresentationKind && a.PresentationGroupKey == b.PresentationGroupKey &&
		a.PresentationPartTotal == b.PresentationPartTotal && a.EditionKey == b.EditionKey
}

// SamePart reports whether a and b are copies of one part, so a position inside
// one is the same point inside the other.
func SamePart(a, b *models.MediaFile) bool {
	return SamePresentation(a, b) && a.PresentationPartIndex == b.PresentationPartIndex
}

// ContinuesVersion reports whether a is another part of the version b is a part
// of: what a viewer who picked b expects to keep watching.
func ContinuesVersion(a, b *models.MediaFile) bool {
	return SamePresentation(a, b) && a.PresentationPartIndex != b.PresentationPartIndex && a.MediaFolderID == b.MediaFolderID &&
		a.Resolution == b.Resolution && a.HDR == b.HDR && a.CodecVideo == b.CodecVideo
}

// Timeline is the ordered parts of one presentation in one library.
type Timeline struct {
	durations []float64
}

// New orders the parts of anchor's presentation among files, an item's files
// from every library. A part lasts as long as its longest present copy in
// anchor's library, whatever the viewer may play, so every reader places it at
// the same offset.
func New(files []*models.MediaFile, anchor *models.MediaFile) (Timeline, error) {
	if anchor == nil || anchor.PresentationPartTotal <= 1 ||
		anchor.PresentationPartIndex < 1 || anchor.PresentationPartIndex > anchor.PresentationPartTotal {
		return Timeline{}, ErrIncomplete
	}
	durations := make([]float64, anchor.PresentationPartTotal)
	present := make([]bool, anchor.PresentationPartTotal)
	for _, file := range files {
		if file == nil || file.MissingSince != nil || file.MediaFolderID != anchor.MediaFolderID || !SamePresentation(file, anchor) ||
			file.PresentationPartIndex < 1 || file.PresentationPartIndex > len(durations) {
			continue
		}
		i := file.PresentationPartIndex - 1
		present[i] = true
		durations[i] = max(durations[i], float64(file.Duration))
	}
	if slices.Contains(present, false) {
		return Timeline{}, ErrIncomplete
	}
	if slices.Contains(durations, 0) {
		return Timeline{}, ErrDuration
	}
	return Timeline{durations: durations}, nil
}

// Total is the whole item's duration.
func (t Timeline) Total() float64 {
	return t.Offset(len(t.durations) + 1)
}

// Offset is where the part with index (from 1) starts.
func (t Timeline) Offset(index int) float64 {
	var offset float64
	for _, duration := range t.durations[:index-1] {
		offset += duration
	}
	return offset
}

// Saved is what a play of one part saves for its item.
type Saved struct {
	// Position and Duration are on the whole item, Local inside the part.
	Position, Duration, Local float64
	// Offset is where the playing part starts, and Last whether it is the only
	// part that can finish the item.
	Offset float64
	Last   bool
}

// Thresholds moves the thresholds of the playing file onto the whole item. Only
// the last part can finish it, and that part's credits count from its start.
func (s Saved) Thresholds(t userstore.ProgressThresholds) userstore.ProgressThresholds {
	if !s.Last {
		t.WatchedFromSeconds, t.CreditsStartSeconds = s.Duration, 0
		return t
	}
	t.WatchedFromSeconds = s.Offset
	if t.CreditsStartSeconds > 0 {
		t.CreditsStartSeconds += s.Offset
	}
	return t
}

// Save places local, a position inside playing.
func (t Timeline) Save(playing *models.MediaFile, local float64) (Saved, error) {
	index := playing.PresentationPartIndex
	length := t.durations[index-1]
	saved := Saved{Offset: t.Offset(index), Duration: t.Total(), Last: index == len(t.durations)}
	own := float64(playing.Duration)
	if own > length {
		if playing.MissingSince != nil {
			// The item's timeline shrank under this play when its copy went
			// missing, so the sample could finish the item too early.
			return Saved{}, ErrIncomplete
		}
		// A longer copy from another library is playing.
		saved.Duration += own - length
		length = own
	}
	local = max(local, 0)
	switch {
	case own > 0 && local >= own && local <= own+clockSlack:
		// A shorter copy still reaches the end of its part at its own end.
		local = length
	case local > length+clockSlack:
		return Saved{}, ErrUnplaced
	}
	// A position well past this copy's end was reported on a longer one, before
	// a quality change. It keeps its place and does not end the part.
	saved.Local = min(local, length)
	saved.Position = saved.Offset + saved.Local
	return saved, nil
}

// Point is a place inside one part.
type Point struct {
	Index int // from 1
	Local float64
}

// At is the part position falls in, and the place inside it. A position past
// the end is the end of the last part.
func (t Timeline) At(position float64) Point {
	var offset float64
	for i, duration := range t.durations {
		if position < offset+duration || i == len(t.durations)-1 {
			return Point{Index: i + 1, Local: min(max(position-offset, 0), duration)}
		}
		offset += duration
	}
	return Point{Index: 1}
}

// insideFile returns the file row's position counts inside, and the position
// there. ok is false when it counts on the whole item. A row that saved the
// position inside its file says so. Any other saved a single clock, and its
// duration tells which. Jellyfin plays from before that field and sync uploads of
// a part played offline saved the duration of the file they played. Everything
// else that saves a row (imports, watch providers) means the whole title, whose
// length can differ from Silo's.
func insideFile(files []*models.MediaFile, anchor *models.MediaFile, row userstore.WatchProgress) (file *models.MediaFile, local float64, ok bool) {
	if row.LastFileID != nil {
		if i := slices.IndexFunc(files, func(file *models.MediaFile) bool { return file != nil && file.ID == *row.LastFileID }); i >= 0 {
			file = files[i]
		}
	}
	if row.FilePositionSeconds != nil {
		return file, *row.FilePositionSeconds, SamePresentation(file, anchor)
	}
	if file == nil {
		file = anchor
	}
	return file, row.PositionSeconds, SamePresentation(file, anchor) && math.Abs(row.DurationSeconds-float64(file.Duration)) <= clockSlack
}

// countsWholeItem reports whether row's position_seconds is on the whole item.
func countsWholeItem(files []*models.MediaFile, anchor *models.MediaFile, row userstore.WatchProgress) bool {
	_, _, inside := insideFile(files, anchor, row)
	return row.FilePositionSeconds != nil || !inside
}

// SavedPoint resolves a progress row to a part of anchor's presentation. The
// file the row names and the position inside it come first: they still hold when
// an earlier part's duration has changed or another part is missing. A row
// whose file is gone, or belongs to another cut, uses the whole-item position.
func SavedPoint(files []*models.MediaFile, anchor *models.MediaFile, row userstore.WatchProgress) (Point, error) {
	// The client that stitches an audiobook always saves the whole item.
	if IsVideoPart(anchor) {
		if file, local, ok := insideFile(files, anchor, row); ok {
			return afterEnd(files, file, local), nil
		}
	}
	timeline, err := New(files, anchor)
	if err != nil {
		return Point{}, err
	}
	return timeline.At(row.PositionSeconds), nil
}

// HoldFor is the whole-item position a play must pass before it may replace row,
// whose point its start could not open. It counts on today's timeline, which a
// rescan can have changed since row was saved.
func HoldFor(files []*models.MediaFile, anchor *models.MediaFile, row userstore.WatchProgress) float64 {
	if timeline, err := New(files, anchor); err == nil {
		if point, err := SavedPoint(files, anchor, row); err == nil {
			return timeline.Offset(point.Index) + point.Local
		}
	}
	if row.FilePositionSeconds != nil {
		return row.PositionSeconds
	}
	// Nothing says which clock the row is on. Keep it for the whole play.
	return math.MaxFloat64
}

// afterEnd is local inside file's part, or the start of the next part when the
// play stopped as its part ended. A part ends with its longest present copy in
// file's library, which Save placed it by. Without one there, any library's do.
func afterEnd(files []*models.MediaFile, file *models.MediaFile, local float64) Point {
	var longest, elsewhere float64
	for _, other := range files {
		if other == nil || other.MissingSince != nil || !SamePart(other, file) {
			continue
		}
		if other.MediaFolderID == file.MediaFolderID {
			longest = max(longest, float64(other.Duration))
		} else {
			elsewhere = max(elsewhere, float64(other.Duration))
		}
	}
	if longest == 0 {
		longest = elsewhere
	}
	if longest > 0 && local >= longest && file.PresentationPartIndex < file.PresentationPartTotal {
		return Point{Index: file.PresentationPartIndex + 1}
	}
	return Point{Index: file.PresentationPartIndex, Local: local}
}

// SavedFile is the file a play of playing saves with local, the position inside
// it. The requested copy keeps the viewer's choice of version when it is a copy
// of the same part that resumes at the same point.
func SavedFile(files []*models.MediaFile, requested, playing *models.MediaFile, local float64) *models.MediaFile {
	if SamePart(requested, playing) && afterEnd(files, requested, local) == afterEnd(files, playing, local) {
		return requested
	}
	return playing
}

// StartPoint resolves the position a client without the whole-item feature sent
// with requested. Those clients send the saved position back as a position
// inside one file, sometimes a few seconds earlier. ok is false when position
// is a position inside requested and should stand.
func StartPoint(files []*models.MediaFile, requested *models.MediaFile, row *userstore.WatchProgress, position float64) (point Point, ok bool, err error) {
	if position <= 0 {
		return Point{}, false, nil
	}
	if row != nil && countsWholeItem(files, requested, *row) {
		if behind, ok := behindSaved(*row, position); ok {
			if saved, err := SavedPoint(files, requested, *row); err == nil {
				saved.Local = max(saved.Local-behind, 0)
				return saved, true, nil
			}
		}
	}
	if requested.Duration <= 0 || position <= float64(requested.Duration) {
		return Point{}, false, nil
	}
	timeline, err := New(files, requested)
	if err != nil {
		return Point{}, false, err
	}
	return timeline.At(position), true, nil
}

// LoneStart is where a start of file begins, the only file of its version. row
// can be from when there were more parts: a scan that finds one part left makes
// it a whole file again, and one file can replace them all. sent is the position
// the client named, or nil when it left the place to the server. hold is the
// whole-item position to protect when file doesn't reach the saved point.
func LoneStart(file *models.MediaFile, row userstore.WatchProgress, sent *float64) (position, hold float64) {
	if row.FilePositionSeconds == nil {
		// Nothing says row was in a part.
		if sent != nil {
			return *sent, 0
		}
		return row.PositionSeconds, 0
	}
	var behind float64
	if sent != nil {
		var saved bool
		behind, saved = behindSaved(row, *sent)
		if !saved && !PastEnd(file, *sent) {
			return *sent, 0 // a place in this file
		}
	}
	position = row.PositionSeconds
	if row.LastFileID != nil && *row.LastFileID == file.ID {
		position = *row.FilePositionSeconds
	}
	if PastEnd(file, position) {
		return 0, row.PositionSeconds
	}
	return max(position-behind, 0), 0
}

// behindSaved is how far position is behind row's whole-item position. ok is
// false when it can't be that position sent back.
func behindSaved(row userstore.WatchProgress, position float64) (behind float64, ok bool) {
	behind = row.PositionSeconds - position
	if row.PositionSeconds <= 0 || behind < -1 || behind > resumeRewind {
		return 0, false
	}
	return max(behind, 0), true
}

// PastEnd reports whether file ends before position.
func PastEnd(file *models.MediaFile, position float64) bool {
	return file.Duration > 0 && position >= float64(file.Duration)
}

// Copy picks the file that plays point: requested, else the file row last
// played, else a copy in requested's library, else one in another library the
// viewer may use. Every candidate must reach the point. row may be nil.
func Copy(files []*models.MediaFile, requested *models.MediaFile, row *userstore.WatchProgress, point Point, allowed func(*models.MediaFile) bool) (*models.MediaFile, error) {
	rank := func(file *models.MediaFile) int {
		switch {
		case file.ID == requested.ID:
			return 0
		case row != nil && row.LastFileID != nil && file.ID == *row.LastFileID:
			return 1
		case file.MediaFolderID == requested.MediaFolderID:
			return 2
		}
		return 3
	}
	var best *models.MediaFile
	for _, file := range append(slices.Clone(files), requested) {
		if file == nil || file.MissingSince != nil || !SamePresentation(file, requested) || file.PresentationPartIndex != point.Index ||
			file.ID != requested.ID && !allowed(file) || point.Local > 0 && point.Local >= float64(file.Duration) {
			continue
		}
		if best == nil || rank(file) < rank(best) || rank(file) == rank(best) && file.ID < best.ID {
			best = file
		}
	}
	if best == nil {
		return nil, ErrUnplaced
	}
	return best, nil
}
