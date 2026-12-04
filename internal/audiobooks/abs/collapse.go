package abs

import (
	"strings"

	"github.com/Silo-Server/silo-server/internal/models"
)

// CollapsedAudiobook is one entry of a collapsed library page: a book, and
// when it stands for its series, that series.
type CollapsedAudiobook struct {
	Item   *models.MediaItem
	Series *CollapsedSeriesInfo
}

// CollapsedSeriesInfo is the series a collapsed entry stands for. ID and Name
// are the series' key and the name the series list shows for it; Sequence is
// the entry book's place in it ("" for none). NumBooks counts the series'
// books the viewer may see, whatever the filter; BookIDs are the books that
// match the filter, in sequence order.
type CollapsedSeriesInfo struct {
	ID, Name, Sequence string
	NumBooks           int
	BookIDs            []string
}

// collapsedLibraryItem marks it as the entry standing for its series on a
// collapseseries=1 page, as real ABS getFilteredLibraryItems does. A book
// outside any series passes through.
func collapsedLibraryItem(it MinifiedLibraryItem, e CollapsedAudiobook) MinifiedLibraryItem {
	if e.Series == nil {
		return it
	}
	var sequence *string
	if e.Series.Sequence != "" {
		sequence = &e.Series.Sequence
	}
	it.CollapsedSeries = &CollapsedSeriesV1{
		ID:               e.Series.ID,
		Name:             e.Series.Name,
		NameIgnorePrefix: titleWithoutPrefix(e.Series.Name),
		Sequence:         sequence,
		NumBooks:         e.Series.NumBooks,
		LibraryItemIDs:   e.Series.BookIDs,
	}
	return it
}

// absSortingPrefixes are the leading words ABS sorts past, the
// serverSettings.sortingPrefixes Silo reports.
var absSortingPrefixes = []string{"the", "a"}

// titleParts splits a leading sorting prefix off a title, as ABS
// getTitleParts does: "The Good Book" is ("Good Book", "The").
func titleParts(title string) (rest, prefix string) {
	lower := strings.ToLower(title)
	for _, p := range absSortingPrefixes {
		if strings.HasPrefix(lower, p+" ") {
			return title[len(p)+1:], strings.ToUpper(p[:1]) + p[1:]
		}
	}
	return title, ""
}

// titleWithoutPrefix is ABS getTitleIgnorePrefix: "The Good Book" is
// "Good Book". ABS stores it as a series' nameIgnorePrefix.
func titleWithoutPrefix(title string) string {
	rest, _ := titleParts(title)
	return rest
}

// titleIgnorePrefix is ABS getTitlePrefixAtEnd, the titleIgnorePrefix and
// series nameIgnorePrefix ABS sends: "The Good Book" is "Good Book, The".
func titleIgnorePrefix(title string) string {
	rest, prefix := titleParts(title)
	if prefix == "" {
		return title
	}
	return rest + ", " + prefix
}
