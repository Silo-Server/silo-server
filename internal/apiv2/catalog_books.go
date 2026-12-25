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
	Audiobook *BookCardAudiobook `json:"audiobook,omitempty" doc:"The audiobook to play and describe on a device that cannot open ebooks: the one the profile used last, else the one the book's text is from, else the first. Only when format is ebook, and absent when the viewer can play none"`
}

// BookCardAudiobook is an audiobook beside the ebook that a card describes.
type BookCardAudiobook struct {
	ContentID       string   `json:"content_id" doc:"The edition to play"`
	DurationSeconds int      `json:"duration_seconds,omitempty" doc:"Absent when unknown" example:"37440"`
	ProgressRatio   *float64 `json:"progress_ratio,omitempty" minimum:"0" maximum:"1" doc:"How far the profile is into it. Absent unless it is part way, and on a book finished in any edition" example:"0.42"`
}

// BookCardMembers are what the card and the page of a book both have.
type BookCardMembers struct {
	Formats         []string `json:"formats" enum:"audiobook,ebook" doc:"The formats of the editions the viewer may see, audiobook first" example:"[\"audiobook\",\"ebook\"]"`
	Format          string   `json:"format" enum:"audiobook,ebook" doc:"Format of the edition that play_content_id names: the one the profile used last, else an audiobook before an ebook. The members below describe it" example:"audiobook"`
	DurationSeconds int      `json:"duration_seconds,omitempty" doc:"An audiobook's length. Absent when unknown" example:"37440"`
	PageCount       int      `json:"page_count,omitempty" doc:"An ebook's pages. Absent when unknown" example:"307"`
	ProgressRatio   *float64 `json:"progress_ratio,omitempty" minimum:"0" maximum:"1" doc:"How far the profile is into that edition. Absent unless it is part way, and on a book finished in any edition" example:"0.42"`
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
	PlayContentIDs BookPlayContentIDs      `json:"play_content_ids" doc:"The edition that a button for each format opens. The one that is also play_content_id belongs to the main button"`
	Authors        []catalogpkg.BookPerson `json:"authors" doc:"In credit order; empty, never null"`
	Narrators      []catalogpkg.BookPerson `json:"narrators" doc:"Everyone who reads one of the editions; the narrators of one recording are on its edition. Empty, never null"`
	Series         *BookSeries             `json:"series,omitempty" doc:"Absent when the book is in no series"`
	Related        RelatedBooks            `json:"related" doc:"Rows of other books"`
	Editions       []BookEdition           `json:"editions" doc:"The audiobooks and ebooks of the book that the viewer may see: audiobooks first, and each format in the order the server found them. Name an audiobook by its narrators and an ebook by its publisher, else by title, else by its format"`
}

// BookPlayContentIDs names an edition for each format.
type BookPlayContentIDs struct {
	Audiobook string `json:"audiobook,omitempty" doc:"The audiobook the profile used last, else the one the book's text is from, else the first. Absent when the viewer can play none"`
	Ebook     string `json:"ebook,omitempty" doc:"The ebook, chosen likewise. Absent when the viewer can read none"`
}

// BookSeries is the series of a book.
type BookSeries struct {
	Name    string        `json:"name" example:"Sherlock Holmes"`
	Index   *float64      `json:"index,omitempty" doc:"The book's own place in the series, which can lie between two books. Absent when unknown" example:"3"`
	Entries []RelatedBook `json:"entries" doc:"Up to 30 books of the series in its order: this one and those around it. Empty, never null, when the viewer sees no other"`
}

// RelatedBooks are the rows of other books on the page of one.
type RelatedBooks struct {
	AlsoByAuthor []RelatedBook `json:"also_by_author" doc:"Up to 12 other books by its authors, newest first; empty, never null"`
	Similar      []RelatedBook `json:"similar" doc:"Up to 12 books by other authors that share genres with it; empty, never null"`
}

// RelatedBook is a tile for another book.
type RelatedBook struct {
	ContentID       string   `json:"content_id" doc:"A book, or an audiobook or ebook that is no edition of one"`
	Title           string   `json:"title"`
	Year            int      `json:"year,omitempty"`
	PosterURL       string   `json:"poster_url,omitempty" format:"uri-reference" doc:"Presigned, short-lived"`
	PosterThumbhash string   `json:"poster_thumbhash,omitempty"`
	SeriesIndex     *float64 `json:"series_index,omitempty" doc:"Its place in the series, which can lie between two books. Only on series.entries, and absent when unknown" example:"2.5"`
	DurationSeconds int      `json:"duration_seconds,omitempty" doc:"Length of its longest audiobook. Absent without one"`
	Played          bool     `json:"played" doc:"The profile finished one of its editions"`
	ProgressRatio   *float64 `json:"progress_ratio,omitempty" minimum:"0" maximum:"1" doc:"How far the profile is into the edition it used last. Absent unless that is part way, and on a finished book"`
}

// BookEdition is an audiobook or ebook on the page of its book.
type BookEdition struct {
	ContentID       string                  `json:"content_id" doc:"The edition's own catalog item, for getCatalogItem and to play, read or download it"`
	Format          string                  `json:"format" enum:"audiobook,ebook" example:"audiobook"`
	Title           string                  `json:"title,omitempty" doc:"Only when it is not the book's title"`
	Narrators       []catalogpkg.BookPerson `json:"narrators" doc:"An audiobook's narrators; empty, never null"`
	Publisher       string                  `json:"publisher,omitempty"`
	Year            int                     `json:"year,omitempty" doc:"The year this edition came out"`
	Language        string                  `json:"language,omitempty" doc:"The language it is read or written in, normally ISO 639-1" example:"en"`
	ISBN            string                  `json:"isbn,omitempty"`
	ASIN            string                  `json:"asin,omitempty"`
	PosterURL       string                  `json:"poster_url,omitempty" format:"uri-reference" doc:"Presigned, short-lived. The edition's own cover"`
	PosterThumbhash string                  `json:"poster_thumbhash,omitempty"`
	DurationSeconds int                     `json:"duration_seconds,omitempty" doc:"An audiobook's length over all its files. Absent when unknown" example:"37440"`
	PageCount       int                     `json:"page_count,omitempty" doc:"An ebook's pages. Absent when unknown" example:"307"`
	Files           []BookEditionFile       `json:"files" doc:"The files the viewer may have. An audiobook's play one after the other in this order; an ebook's are formats of one text. Empty, never null: such an edition cannot be opened"`
	Chapters        []BookChapter           `json:"chapters" doc:"An audiobook's chapters over all its files, in order; empty, never null, for an ebook or when the files name none"`
	Played          bool                    `json:"played" doc:"The profile finished this edition, also when it now plays it again"`
	ProgressRatio   *float64                `json:"progress_ratio,omitempty" minimum:"0" maximum:"1" doc:"How far the profile is into it. Absent unless it is part way, which it can be again after it finished" example:"0.42"`
	PositionSeconds *float64                `json:"position_seconds,omitempty" doc:"Where the profile is in an audiobook, on the timeline of chapters: resume here. Absent unless it is part way" example:"15660"`
	LastUsedAt      *Instant                `json:"last_used_at,omitempty" doc:"When the profile last played or read it. Absent when it never did"`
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
