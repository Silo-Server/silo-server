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

// spansItem reports whether a row's position is on the whole item.
func (t Timeline) spansItem(row userstore.WatchProgress) bool {
	return row.FilePositionSeconds != nil || math.Abs(row.DurationSeconds-t.Total()) <= clockSlack
}

// SavedPoint resolves a progress row to a part of anchor's presentation.
//
// The file the row names and the position inside it come first: they still hold
// when an earlier part's duration has changed or another part is missing. A row
// whose file is gone, or belongs to another cut, falls back to the whole-item
// position. A row without a position inside a file has one of two clocks. Its
// duration tells them apart: imports and offline sync save the whole item, and
// Jellyfin plays from before this field saved the position inside one file.
func SavedPoint(files []*models.MediaFile, anchor *models.MediaFile, row userstore.WatchProgress) (Point, error) {
	if !IsVideoPart(anchor) {
		// The client that stitches an audiobook saves the whole item itself.
		timeline, err := New(files, anchor)
		if err != nil {
			return Point{}, err
		}
		return timeline.At(row.PositionSeconds), nil
	}
	var last *models.MediaFile
	if row.LastFileID != nil {
		if i := slices.IndexFunc(files, func(file *models.MediaFile) bool { return file != nil && file.ID == *row.LastFileID }); i >= 0 {
			last = files[i]
		}
	}
	if row.FilePositionSeconds != nil && SamePresentation(last, anchor) {
		return afterEnd(files, last, *row.FilePositionSeconds), nil
	}
	timeline, err := New(files, anchor)
	if err == nil && timeline.spansItem(row) {
		return timeline.At(row.PositionSeconds), nil
	}
	if last == nil {
		last = anchor
	}
	if SamePresentation(last, anchor) && row.FilePositionSeconds == nil && (last.Duration <= 0 || row.PositionSeconds <= float64(last.Duration)) {
		return afterEnd(files, last, row.PositionSeconds), nil
	}
	if err != nil {
		return Point{}, err
	}
	return timeline.At(row.PositionSeconds), nil
}

// HoldFor is the whole-item position a play must pass before it may replace row,
// whose point its start could not open.
func HoldFor(files []*models.MediaFile, anchor *models.MediaFile, row userstore.WatchProgress) float64 {
	if row.FilePositionSeconds != nil {
		return row.PositionSeconds
	}
	timeline, err := New(files, anchor)
	if err != nil {
		// Nothing says which clock the row is on. Keep it for the whole play.
		return math.MaxFloat64
	}
	point, err := SavedPoint(files, anchor, row)
	if err != nil {
		return math.MaxFloat64
	}
	return timeline.Offset(point.Index) + point.Local
}

// afterEnd is local inside file's part, or the start of the next part when no
// present copy goes on past local: the play stopped as its part ended.
func afterEnd(files []*models.MediaFile, file *models.MediaFile, local float64) Point {
	var longest float64
	for _, other := range files {
		if other != nil && other.MissingSince == nil && SamePart(other, file) {
			longest = max(longest, float64(other.Duration))
		}
	}
	if longest > 0 && local >= longest && file.PresentationPartIndex < file.PresentationPartTotal {
		return Point{Index: file.PresentationPartIndex + 1}
	}
	return Point{Index: file.PresentationPartIndex, Local: local}
}

// StartPoint resolves the position a client without the whole-item feature sent
// with requested. Those clients send the saved position back as a position
// inside one file, sometimes a few seconds earlier. ok is false when position
// is a position inside requested and should stand.
func StartPoint(files []*models.MediaFile, requested *models.MediaFile, row *userstore.WatchProgress, position float64) (point Point, ok bool, err error) {
	if position <= 0 {
		return Point{}, false, nil
	}
	past := requested.Duration > 0 && position > float64(requested.Duration)
	timeline, err := New(files, requested)
	if err != nil {
		if past {
			return Point{}, false, err
		}
		return Point{}, false, nil
	}
	if row != nil && row.PositionSeconds > 0 && timeline.spansItem(*row) {
		if behind := row.PositionSeconds - position; behind >= -1 && behind <= resumeRewind {
			saved, err := SavedPoint(files, requested, *row)
			if err != nil {
				return Point{}, false, err
			}
			saved.Local = max(saved.Local-max(behind, 0), 0)
			return saved, true, nil
		}
	}
	if past {
		return timeline.At(position), true, nil
	}
	return Point{}, false, nil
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
