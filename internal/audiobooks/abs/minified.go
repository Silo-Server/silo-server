package abs

import (
	"encoding/json"
	"strings"
)

// MinifiedLibraryItem is ABS LibraryItem.toOldJSONMinified, the shape every
// list and shelf endpoint sends. LibraryItem (the expanded shape) is a strict
// superset with the same values for every key here.
type MinifiedLibraryItem struct {
	ID               string             `json:"id"`
	Ino              string             `json:"ino"`
	OldLibraryItemID *string            `json:"oldLibraryItemId"`
	LibraryID        string             `json:"libraryId"`
	FolderID         string             `json:"folderId"`
	Path             string             `json:"path"`
	RelPath          string             `json:"relPath"`
	IsFile           bool               `json:"isFile"`
	MtimeMs          int64              `json:"mtimeMs"`
	CtimeMs          int64              `json:"ctimeMs"`
	BirthtimeMs      int64              `json:"birthtimeMs"`
	AddedAt          int64              `json:"addedAt"`
	UpdatedAt        int64              `json:"updatedAt"`
	IsMissing        bool               `json:"isMissing"`
	IsInvalid        bool               `json:"isInvalid"`
	MediaType        string             `json:"mediaType"`
	Media            minifiedMedia      `json:"media"`
	NumFiles         int                `json:"numFiles"`
	Size             int64              `json:"size"`
	CollapsedSeries  *CollapsedSeriesV1 `json:"collapsedSeries,omitempty"`
	// RSSFeed is the book's open feed for include=rssfeed, left out when it
	// has none; MediaItemShare its share (or null) for an administrator's
	// include=share (annotateListedItems).
	RSSFeed        *rssFeedMinifiedJSON `json:"rssFeed,omitempty"`
	MediaItemShare json.RawMessage      `json:"mediaItemShare,omitempty"`
}

// minifiedMedia is ABS Book.toOldJSONMinified.
type minifiedMedia struct {
	ID            string           `json:"id"`
	Metadata      minifiedMetadata `json:"metadata"`
	CoverPath     *string          `json:"coverPath"`
	Tags          []string         `json:"tags"`
	NumTracks     int              `json:"numTracks"`
	NumAudioFiles int              `json:"numAudioFiles"`
	NumChapters   int              `json:"numChapters"`
	Duration      float64          `json:"duration"`
	Size          int64            `json:"size"`
	EbookFormat   *string          `json:"ebookFormat,omitempty"`
}

// minifiedMetadata is ABS Book.oldMetadataToJSONMinified: flat author and
// series strings instead of authors[]/series[].
type minifiedMetadata struct {
	Title             string   `json:"title"`
	TitleIgnorePrefix string   `json:"titleIgnorePrefix"`
	Subtitle          *string  `json:"subtitle"`
	AuthorName        string   `json:"authorName"`
	AuthorNameLF      string   `json:"authorNameLF"`
	NarratorName      string   `json:"narratorName"`
	SeriesName        string   `json:"seriesName"`
	Genres            []string `json:"genres"`
	PublishedYear     *string  `json:"publishedYear"`
	PublishedDate     *string  `json:"publishedDate"`
	Publisher         *string  `json:"publisher"`
	Description       *string  `json:"description"`
	ISBN              *string  `json:"isbn"`
	ASIN              *string  `json:"asin"`
	Language          *string  `json:"language"`
	Explicit          bool     `json:"explicit"`
	Abridged          bool     `json:"abridged"`
	// Series is set only where ABS replaces the metadata's series with the
	// one a list is about: a series filter and the Continue Series shelf.
	Series *SeriesSequence `json:"series,omitempty"`
}

// SeriesSequence is a book's place in one series, {id, name, sequence} with
// a null sequence when it has none.
type SeriesSequence struct {
	ID       string  `json:"id"`
	Name     string  `json:"name"`
	Sequence *string `json:"sequence"`
}

// Minify projects a LibraryItem onto the minified shape. The original item
// is not mutated.
func Minify(item LibraryItem) MinifiedLibraryItem {
	m := item.Media.Metadata
	genres := m.Genres
	if genres == nil {
		genres = []string{}
	}
	tags := item.Media.Tags
	if tags == nil {
		tags = []string{}
	}
	return MinifiedLibraryItem{
		ID:               item.ID,
		Ino:              item.Ino,
		OldLibraryItemID: item.OldLibraryItemID,
		LibraryID:        item.LibraryID,
		FolderID:         item.FolderID,
		Path:             item.Path,
		RelPath:          item.RelPath,
		IsFile:           item.IsFile,
		MtimeMs:          item.MtimeMs,
		CtimeMs:          item.CtimeMs,
		BirthtimeMs:      item.BirthtimeMs,
		AddedAt:          item.AddedAt,
		UpdatedAt:        item.UpdatedAt,
		IsMissing:        item.IsMissing,
		IsInvalid:        item.IsInvalid,
		MediaType:        item.MediaType,
		Media: minifiedMedia{
			ID: item.Media.ID,
			Metadata: minifiedMetadata{
				Title:             m.Title,
				TitleIgnorePrefix: m.TitleIgnorePrefix,
				Subtitle:          m.Subtitle,
				AuthorName:        m.AuthorName,
				AuthorNameLF:      m.AuthorNameLF,
				NarratorName:      m.NarratorName,
				SeriesName:        m.SeriesName,
				Genres:            genres,
				PublishedYear:     m.PublishedYear,
				PublishedDate:     m.PublishedDate,
				Publisher:         m.Publisher,
				Description:       m.Description,
				ISBN:              m.ISBN,
				ASIN:              m.ASIN,
				Language:          m.Language,
				Explicit:          m.Explicit,
				Abridged:          m.Abridged,
			},
			CoverPath:     item.Media.CoverPath,
			Tags:          tags,
			NumTracks:     item.Media.NumTracks,
			NumAudioFiles: item.Media.NumAudioFiles,
			NumChapters:   item.Media.NumChapters,
			Duration:      item.Media.Duration,
			Size:          item.Media.Size,
			EbookFormat:   item.Media.EbookFormat,
		},
		NumFiles:        item.NumFiles,
		Size:            item.Size,
		CollapsedSeries: item.CollapsedSeries,
	}
}

// lastFirst flips a "First Middle Last" name into "Last, First Middle". For
// single-token names it returns them unchanged. Empty inputs return empty.
func lastFirst(name string) string {
	name = strings.TrimSpace(name)
	if name == "" {
		return ""
	}
	last := strings.LastIndexByte(name, ' ')
	if last <= 0 || last == len(name)-1 {
		return name
	}
	return name[last+1:] + ", " + name[:last]
}
