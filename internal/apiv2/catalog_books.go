package apiv2

import (
	"github.com/Silo-Server/silo-server/internal/api/handlers"
	catalogpkg "github.com/Silo-Server/silo-server/internal/catalog"
	"github.com/Silo-Server/silo-server/internal/librarykind"
)

// A book is a catalog item without files. Its audiobooks and ebooks are its
// editions, items of their own that a client plays, reads and downloads. The
// viewer's limits apply to editions, so everything here is of those the viewer may
// see.

// CatalogItemBook is what a book's card says about its editions.
type CatalogItemBook struct {
	BookCardMembers
	Audiobook *BookCardAudiobook `json:"audiobook,omitempty" doc:"The audiobook to play and describe on a device that cannot open ebooks: the one the profile used last, otherwise the edition that describes the book, otherwise the first. Present only when format is ebook; absent when the viewer cannot play any audiobook"`
}

// BookCardAudiobook is an audiobook beside the ebook that a card describes.
type BookCardAudiobook struct {
	ContentID       string   `json:"content_id" doc:"The edition to play"`
	DurationSeconds int      `json:"duration_seconds,omitempty" doc:"Absent when unknown" example:"37440"`
	ProgressRatio   *float64 `json:"progress_ratio,omitempty" minimum:"0" maximum:"1" doc:"How far the profile is into this audiobook. Absent unless it is in progress, and always absent when the book is finished in any edition" example:"0.42"`
}

// BookCardMembers are what the card and the page of a book both have.
type BookCardMembers struct {
	Formats         []string `json:"formats" enum:"audiobook,ebook" doc:"The formats of the editions the viewer may see, audiobook first" example:"[\"audiobook\",\"ebook\"]"`
	Format          string   `json:"format" enum:"audiobook,ebook" doc:"Format of the edition this card describes: the one the profile used last, otherwise an audiobook before an ebook. In a single-format list (type or format set to audiobook or ebook), this is an edition of that format. play_content_id names that edition when it has a file (and is omitted otherwise), and duration_seconds, page_count, and progress_ratio describe it" example:"audiobook"`
	DurationSeconds int      `json:"duration_seconds,omitempty" doc:"An audiobook's length. Absent when unknown" example:"37440"`
	PageCount       int      `json:"page_count,omitempty" doc:"An ebook's page count. Absent when unknown" example:"307"`
	ProgressRatio   *float64 `json:"progress_ratio,omitempty" minimum:"0" maximum:"1" doc:"How far the profile is into that edition. Absent unless it is in progress, and always absent when the book is finished in any edition" example:"0.42"`
}

func catalogItemBookOf(b *handlers.BookCardView) *CatalogItemBook {
	if b == nil {
		return nil
	}
	out := &CatalogItemBook{BookCardMembers: BookCardMembers{Formats: NonNil(b.Formats), Format: b.Format, DurationSeconds: b.DurationSeconds, PageCount: b.PageCount, ProgressRatio: b.ProgressRatio}}
	if a := b.Audiobook; a != nil {
		out.Audiobook = &BookCardAudiobook{ContentID: a.ContentID, DurationSeconds: a.DurationSeconds, ProgressRatio: a.ProgressRatio}
	}
	return out
}

// BookDetail is what the page of a book shows besides what every item has. It
// starts with the members of the book's card.
type BookDetail struct {
	BookCardMembers
	PlayContentIDs BookPlayContentIDs      `json:"play_content_ids" doc:"The edition each format button opens. The one matching play_content_id belongs to the main button"`
	Authors        []catalogpkg.BookPerson `json:"authors" doc:"In credit order; empty, never null"`
	Narrators      []catalogpkg.BookPerson `json:"narrators" doc:"All narrators across the book's audiobook editions; each recording's own narrators are on its edition. Empty, never null"`
	Series         *BookSeries             `json:"series,omitempty" doc:"Absent when the book is in no series"`
	Related        RelatedBooks            `json:"related" doc:"Rows of other books"`
	Editions       []BookEdition           `json:"editions" doc:"The book's audiobooks and ebooks that the viewer can see: audiobooks first, then ebooks, each in the order the server found them. Label an audiobook by its narrators and an ebook by its publisher, otherwise by title, otherwise by format"`
}

// BookPlayContentIDs names an edition for each format.
type BookPlayContentIDs struct {
	Audiobook string `json:"audiobook,omitempty" doc:"The audiobook the profile used last, otherwise the edition that describes the book, otherwise the first. Absent when the viewer cannot play any audiobook"`
	Ebook     string `json:"ebook,omitempty" doc:"The ebook, chosen by the same rule. Absent when the viewer cannot read any ebook"`
}

// BookSeries is the series of a book.
type BookSeries struct {
	Name    string        `json:"name" example:"Sherlock Holmes"`
	Index   *float64      `json:"index,omitempty" doc:"The book's own place in the series, which can lie between two books. Absent when unknown" example:"3"`
	Entries []RelatedBook `json:"entries" doc:"Up to 30 books from the series in order: this book and those around it. Empty, never null, when the viewer can see no other book in the series"`
}

// RelatedBooks are the rows of other books on the page of one.
type RelatedBooks struct {
	AlsoByAuthor []RelatedBook `json:"also_by_author" doc:"Up to 12 other books by its authors, newest first; empty, never null"`
	Similar      []RelatedBook `json:"similar" doc:"Up to 12 books by other authors that share genres with it; empty, never null"`
}

// RelatedBook is a tile for another book.
type RelatedBook struct {
	ContentID       string   `json:"content_id" doc:"A book, or an audiobook or ebook that is not an edition of a book"`
	Title           string   `json:"title"`
	Year            int      `json:"year,omitempty"`
	PosterURL       string   `json:"poster_url,omitempty" format:"uri-reference" doc:"Presigned, short-lived"`
	PosterThumbhash string   `json:"poster_thumbhash,omitempty"`
	SeriesIndex     *float64 `json:"series_index,omitempty" doc:"Its place in the series, which can lie between two books. Only on series.entries, and absent when unknown" example:"2.5"`
	DurationSeconds int      `json:"duration_seconds,omitempty" doc:"Length of its longest audiobook. Absent without one"`
	Played          bool     `json:"played" doc:"Whether the profile has finished at least one of its editions"`
	ProgressRatio   *float64 `json:"progress_ratio,omitempty" minimum:"0" maximum:"1" doc:"How far the profile is into the edition it used last. Absent unless that edition is in progress, and always absent on a finished book"`
}

// BookEdition is an audiobook or ebook on the page of its book.
type BookEdition struct {
	ContentID       string                  `json:"content_id" doc:"The edition's own catalog item ID, for getCatalogItem and to play, read, or download it"`
	Format          string                  `json:"format" enum:"audiobook,ebook" example:"audiobook"`
	Title           string                  `json:"title,omitempty" doc:"Present only when it differs from the book's title"`
	Narrators       []catalogpkg.BookPerson `json:"narrators" doc:"An audiobook's narrators; empty, never null"`
	Publisher       string                  `json:"publisher,omitempty"`
	Year            int                     `json:"year,omitempty" doc:"The year this edition came out"`
	Language        string                  `json:"language,omitempty" doc:"The language the edition is spoken or written in, normally ISO 639-1" example:"en"`
	ISBN            string                  `json:"isbn,omitempty"`
	ASIN            string                  `json:"asin,omitempty"`
	PosterURL       string                  `json:"poster_url,omitempty" format:"uri-reference" doc:"Presigned, short-lived. The edition's own cover"`
	PosterThumbhash string                  `json:"poster_thumbhash,omitempty"`
	DurationSeconds int                     `json:"duration_seconds,omitempty" doc:"An audiobook's length over all its files. Absent when unknown" example:"37440"`
	PageCount       int                     `json:"page_count,omitempty" doc:"An ebook's page count. Absent when unknown" example:"307"`
	Files           []BookEditionFile       `json:"files" doc:"The files the viewer can access. An audiobook's files play one after the other in this order; an ebook's files are formats of the same text. Empty, never null; an edition with no accessible files cannot be opened"`
	Chapters        []BookChapter           `json:"chapters" doc:"An audiobook's chapters across all its files, in order; empty, never null, for an ebook or when the files have none"`
	Played          bool                    `json:"played" doc:"Whether the profile has finished this edition; remains true while playing it again"`
	ProgressRatio   *float64                `json:"progress_ratio,omitempty" minimum:"0" maximum:"1" doc:"How far the profile is into this edition. Absent unless it is in progress; can be present again during a replay after finishing" example:"0.42"`
	PositionSeconds *float64                `json:"position_seconds,omitempty" doc:"Playback position in an audiobook, on the same timeline as chapters (resume here). Absent unless it is in progress" example:"15660"`
	LastUsedAt      *Instant                `json:"last_used_at,omitempty" doc:"When the profile last played or read this edition. Absent if the profile never has"`
}

// BookEditionFile is a file of an edition. getCatalogItem of the edition has its
// tracks and the rest.
type BookEditionFile struct {
	FileID          ID     `json:"file_id" example:"120"`
	FileName        string `json:"file_name,omitempty"`
	FilePath        string `json:"file_path,omitempty" doc:"Absent for viewers without file-path visibility"`
	Container       string `json:"container" doc:"An ebook's format, or the container of an audiobook" example:"epub"`
	FileSize        int64  `json:"file_size" doc:"Bytes"`
	DurationSeconds int    `json:"duration_seconds,omitempty" doc:"An audiobook file's length"`
	LibraryID       ID     `json:"library_id" doc:"The library the file is in" example:"3"`
}

// BookChapter is a chapter of an audiobook. Its times count from the start of the
// first file.
type BookChapter struct {
	Index        int     `json:"index" doc:"Zero-based, over all files" example:"11"`
	Title        string  `json:"title,omitempty" doc:"Absent when the file does not name it: show its number, index + 1"`
	StartSeconds float64 `json:"start_seconds" example:"15521"`
	EndSeconds   float64 `json:"end_seconds" example:"16461"`
	FileID       ID      `json:"file_id" doc:"The file it is in" example:"120"`
}

// bookDetailOf renders the book of d, nil for other items.
func bookDetailOf(d *catalogpkg.ItemDetail) *BookDetail {
	book := d.Book
	if book == nil {
		return nil
	}
	out := &BookDetail{
		Authors: NonNil(book.Authors), Narrators: NonNil(book.Narrators),
		Related:  RelatedBooks{AlsoByAuthor: relatedBooksOf(book.Related.AlsoByAuthor), Similar: relatedBooksOf(book.Related.Similar)},
		Editions: make([]BookEdition, 0, len(book.Editions)),
	}
	out.Formats = []string{}
	for _, edition := range book.Editions {
		out.Editions = append(out.Editions, bookEditionOf(edition))
		if n := len(out.Formats); n == 0 || out.Formats[n-1] != edition.Format {
			out.Formats = append(out.Formats, edition.Format)
		}
	}
	out.PlayContentIDs = BookPlayContentIDs{Audiobook: book.PlayContentIDs[librarykind.FormatAudiobook], Ebook: book.PlayContentIDs[librarykind.FormatEbook]}
	if of := book.Described; of != nil {
		out.Format, out.DurationSeconds, out.PageCount = of.Format, of.DurationSeconds, of.PageCount
		if d.UserState == nil || !d.UserState.Played {
			out.ProgressRatio = of.ProgressRatio
		}
	}
	if book.SeriesName != "" {
		out.Series = &BookSeries{Name: book.SeriesName, Index: book.SeriesIndex, Entries: []RelatedBook{}}
		if book.Series != nil {
			out.Series.Entries = relatedBooksOf(book.Series.Entries)
		}
	}
	return out
}

func bookEditionOf(e catalogpkg.BookEditionDetail) BookEdition {
	out := BookEdition{
		ContentID: e.ContentID, Format: e.Format, Title: e.Title, Narrators: NonNil(e.Narrators), Publisher: e.Publisher, Year: e.Year, Language: e.Language,
		ISBN: e.ISBN, ASIN: e.ASIN, PosterURL: e.PosterURL, PosterThumbhash: e.PosterThumbhash, DurationSeconds: e.DurationSeconds, PageCount: e.PageCount,
		Files: make([]BookEditionFile, 0, len(e.Versions)), Chapters: make([]BookChapter, 0, len(e.Chapters)),
		Played: e.Played, ProgressRatio: e.ProgressRatio, LastUsedAt: instantPtr(e.LastUsedAt),
	}
	audio := e.Format == librarykind.FormatAudiobook
	if audio && e.ProgressRatio != nil {
		out.PositionSeconds = &e.PositionSeconds
	}
	for _, v := range e.Versions {
		file := BookEditionFile{FileID: IDFromInt(int64(v.FileID)), FileName: v.FileName, FilePath: v.FilePath, Container: v.Container, FileSize: v.FileSize, LibraryID: IDFromInt(int64(v.LibraryID))}
		if audio {
			file.DurationSeconds = v.Duration
		}
		out.Files = append(out.Files, file)
	}
	for i, c := range e.Chapters {
		out.Chapters = append(out.Chapters, BookChapter{Index: i, Title: c.Title, StartSeconds: c.StartSeconds, EndSeconds: c.EndSeconds, FileID: IDFromInt(int64(c.FileID))})
	}
	return out
}

func relatedBooksOf(items []catalogpkg.AudiobookRelatedItem) []RelatedBook {
	out := make([]RelatedBook, 0, len(items))
	for _, i := range items {
		out = append(out, RelatedBook{ContentID: i.ContentID, Title: i.Title, Year: i.Year, PosterURL: i.PosterURL, PosterThumbhash: i.PosterThumbhash,
			SeriesIndex: i.SeriesPosition, DurationSeconds: i.DurationSeconds, Played: i.Played, ProgressRatio: i.ProgressRatio})
	}
	return out
}
