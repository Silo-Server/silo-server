package abs

// ABS wire-format constants. ServerVersion must be ≥ 2.26.0 for the official
// ABS mobile app to take its JWT path; below that it falls into "old token"
// mode and rejects modern refresh-token semantics.
// Ref: /opt/audiobookshelf-app/components/connect/ServerConnectForm.vue:731
const (
	VirtualLibraryID   = "silo-audiobooks"
	VirtualLibraryName = "Audiobooks"
	VirtualFolderID    = "main"
	LibraryMediaType   = "book"
	ServerVersion      = "2.38.0"
	ServerSourceTag    = "silo"
)

// AuthorObj is the ABS-shaped author reference. ABS clients filter by id;
// some screens render only name.
type AuthorObj struct {
	ID   string `json:"id"`
	Name string `json:"name"`
}

// SeriesObj is the ABS-shaped series reference; Sequence is the per-book
// position string (e.g. "1", "1.5").
type SeriesObj struct {
	ID       string `json:"id"`
	Name     string `json:"name"`
	Sequence string `json:"sequence,omitempty"`
}

// ChapterABS is the ABS chapter shape (start/end in seconds, float).
type ChapterABS struct {
	ID    int     `json:"id"`
	Start float64 `json:"start"`
	End   float64 `json:"end"`
	Title string  `json:"title"`
}

// FileMetadata is ABS FileMetadata.toJSON: one file's name and stat facts.
// Path is the server path; RelPath is relative to the item's folder (it keeps
// disc subfolders such as "CD1/01.mp3", which downloaders use to tell
// same-named parts apart).
type FileMetadata struct {
	Filename    string `json:"filename"`
	Ext         string `json:"ext"`
	Path        string `json:"path"`
	RelPath     string `json:"relPath"`
	Size        int64  `json:"size"`
	MtimeMs     int64  `json:"mtimeMs"`
	CtimeMs     int64  `json:"ctimeMs"`
	BirthtimeMs int64  `json:"birthtimeMs"`
}

// AudioFile is ABS AudioFile.toJSON. Every key is always present: strict
// clients (Prologue, yaabsa) decode these into models with required fields.
// chapters and metaTags are [] and {} when empty, never null.
type AudioFile struct {
	Index                int               `json:"index"`
	Ino                  string            `json:"ino"`
	Metadata             FileMetadata      `json:"metadata"`
	AddedAt              int64             `json:"addedAt"`
	UpdatedAt            int64             `json:"updatedAt"`
	TrackNumFromMeta     *int              `json:"trackNumFromMeta"`
	DiscNumFromMeta      *int              `json:"discNumFromMeta"`
	TrackNumFromFilename *int              `json:"trackNumFromFilename"`
	DiscNumFromFilename  *int              `json:"discNumFromFilename"`
	ManuallyVerified     bool              `json:"manuallyVerified"`
	Exclude              bool              `json:"exclude"`
	Error                *string           `json:"error"`
	Format               string            `json:"format"`
	Duration             float64           `json:"duration"`
	BitRate              int64             `json:"bitRate"`
	Language             *string           `json:"language"`
	Codec                *string           `json:"codec"`
	TimeBase             string            `json:"timeBase"`
	Channels             int               `json:"channels"`
	ChannelLayout        *string           `json:"channelLayout"`
	Chapters             []ChapterABS      `json:"chapters"`
	EmbeddedCoverArt     *string           `json:"embeddedCoverArt"`
	MetaTags             map[string]string `json:"metaTags"`
	MimeType             string            `json:"mimeType"`
}

// AudioTrack is ABS's AudioTrack: an AudioFile plus its place in the book.
// contentUrl is relative (/api/items/{id}/file/{ino}) as real ABS sends it;
// clients prefix the server address, and since ABS 2.22 direct play uses the
// session track route instead.
type AudioTrack struct {
	AudioFile
	Title       string  `json:"title"`
	StartOffset float64 `json:"startOffset"`
	ContentURL  string  `json:"contentUrl"`
}

// LibraryFile is ABS LibraryFile.toJSON: one file in the item's folder.
// isSupplementary is null for files the scanner never classified, which is
// every file ABS lists for a book.
type LibraryFile struct {
	Ino             string       `json:"ino"`
	Metadata        FileMetadata `json:"metadata"`
	IsSupplementary *bool        `json:"isSupplementary"`
	AddedAt         int64        `json:"addedAt"`
	UpdatedAt       int64        `json:"updatedAt"`
	FileType        string       `json:"fileType"`
}

// Metadata is ABS Book.oldMetadataToJSONExpanded. Optional strings are null,
// never "", when the book has no value: AudioBooth renders "" as a blank row.
type Metadata struct {
	Title             string      `json:"title"`
	Subtitle          *string     `json:"subtitle"`
	Authors           []AuthorObj `json:"authors"`
	Narrators         []string    `json:"narrators"`
	Series            []SeriesObj `json:"series"`
	Genres            []string    `json:"genres"`
	PublishedYear     *string     `json:"publishedYear"`
	PublishedDate     *string     `json:"publishedDate"`
	Publisher         *string     `json:"publisher"`
	Description       *string     `json:"description"`
	ISBN              *string     `json:"isbn"`
	ASIN              *string     `json:"asin"`
	Language          *string     `json:"language"`
	Explicit          bool        `json:"explicit"`
	Abridged          bool        `json:"abridged"`
	TitleIgnorePrefix string      `json:"titleIgnorePrefix"`
	AuthorName        string      `json:"authorName"`
	AuthorNameLF      string      `json:"authorNameLF"`
	NarratorName      string      `json:"narratorName"`
	SeriesName        string      `json:"seriesName"`
	DescriptionPlain  *string     `json:"descriptionPlain"`
}

// LibraryItemMedia is ABS Book.toOldJSONExpanded: the minified summary keys
// followed by the full file lists. Tags is never null: the ABS Android
// client's Kotlin Book.tags is a non-nullable list.
type LibraryItemMedia struct {
	ID            string   `json:"id"`
	Metadata      Metadata `json:"metadata"`
	CoverPath     *string  `json:"coverPath"`
	Tags          []string `json:"tags"`
	NumTracks     int      `json:"numTracks"`
	NumAudioFiles int      `json:"numAudioFiles"`
	NumChapters   int      `json:"numChapters"`
	Duration      float64  `json:"duration"`
	Size          int64    `json:"size"`
	// EbookFormat is present only when the book has an ebook file, as in
	// ABS, where an undefined value drops the key.
	EbookFormat   *string      `json:"ebookFormat,omitempty"`
	LibraryItemID string       `json:"libraryItemId"`
	AudioFiles    []AudioFile  `json:"audioFiles"`
	Chapters      []ChapterABS `json:"chapters"`
	EbookFile     *EbookFile   `json:"ebookFile"`
	Tracks        []AudioTrack `json:"tracks"`
}

// EbookFile is the ABS-shape ebook reference (Book.ebookFile). Silo's
// audiobooks carry none yet, so it is always null on the wire.
type EbookFile struct {
	Ino          string       `json:"ino"`
	Metadata     FileMetadata `json:"metadata"`
	EbookFormat  string       `json:"ebookFormat"`
	AddedAt      int64        `json:"addedAt"`
	UpdatedAt    int64        `json:"updatedAt"`
	MetadataPath string       `json:"metadataPath,omitempty"`
}

// CollapsedSeriesV1 is the per-item annotation real ABS attaches when
// collapseseries=1 (libraryItemsBookFilters.getFilteredLibraryItems).
type CollapsedSeriesV1 struct {
	ID               string   `json:"id"`
	Name             string   `json:"name"`
	NameIgnorePrefix string   `json:"nameIgnorePrefix"`
	Sequence         *string  `json:"sequence"`
	NumBooks         int      `json:"numBooks"`
	LibraryItemIDs   []string `json:"libraryItemIds"`
}

// LibraryItem is ABS LibraryItem.toOldJSONExpanded: the minified keys
// (through size), then lastScan, scanVersion, and libraryFiles. Times are
// Unix milliseconds. Built without files (list contexts) it carries the
// SQL-derived counts and empty file lists.
//
// CollapsedSeries is non-nil only on items returned with collapseseries=1.
type LibraryItem struct {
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
	Media            LibraryItemMedia   `json:"media"`
	NumFiles         int                `json:"numFiles"`
	Size             int64              `json:"size"`
	LastScan         int64              `json:"lastScan"`
	ScanVersion      string             `json:"scanVersion"`
	LibraryFiles     []LibraryFile      `json:"libraryFiles"`
	CollapsedSeries  *CollapsedSeriesV1 `json:"collapsedSeries,omitempty"`
}

// oldLibraryItem is ABS LibraryItem.toOldJSON, what GET /api/items/{id}
// sends without expanded=1: no counts or sizes, the unexpanded book, and no
// tracks.
type oldLibraryItem struct {
	ID               string        `json:"id"`
	Ino              string        `json:"ino"`
	OldLibraryItemID *string       `json:"oldLibraryItemId"`
	LibraryID        string        `json:"libraryId"`
	FolderID         string        `json:"folderId"`
	Path             string        `json:"path"`
	RelPath          string        `json:"relPath"`
	IsFile           bool          `json:"isFile"`
	MtimeMs          int64         `json:"mtimeMs"`
	CtimeMs          int64         `json:"ctimeMs"`
	BirthtimeMs      int64         `json:"birthtimeMs"`
	AddedAt          int64         `json:"addedAt"`
	UpdatedAt        int64         `json:"updatedAt"`
	LastScan         int64         `json:"lastScan"`
	ScanVersion      string        `json:"scanVersion"`
	IsMissing        bool          `json:"isMissing"`
	IsInvalid        bool          `json:"isInvalid"`
	MediaType        string        `json:"mediaType"`
	Media            oldBook       `json:"media"`
	LibraryFiles     []LibraryFile `json:"libraryFiles"`
}

// oldBook is ABS Book.toOldJSON.
type oldBook struct {
	ID            string       `json:"id"`
	LibraryItemID string       `json:"libraryItemId"`
	Metadata      oldMetadata  `json:"metadata"`
	CoverPath     *string      `json:"coverPath"`
	Tags          []string     `json:"tags"`
	AudioFiles    []AudioFile  `json:"audioFiles"`
	Chapters      []ChapterABS `json:"chapters"`
	EbookFile     *EbookFile   `json:"ebookFile"`
}

// oldMetadata is ABS Book.oldMetadataToJSON, without the derived names.
type oldMetadata struct {
	Title         string      `json:"title"`
	Subtitle      *string     `json:"subtitle"`
	Authors       []AuthorObj `json:"authors"`
	Narrators     []string    `json:"narrators"`
	Series        []SeriesObj `json:"series"`
	Genres        []string    `json:"genres"`
	PublishedYear *string     `json:"publishedYear"`
	PublishedDate *string     `json:"publishedDate"`
	Publisher     *string     `json:"publisher"`
	Description   *string     `json:"description"`
	ISBN          *string     `json:"isbn"`
	ASIN          *string     `json:"asin"`
	Language      *string     `json:"language"`
	Explicit      bool        `json:"explicit"`
	Abridged      bool        `json:"abridged"`
}

func oldLibraryItemJSON(li LibraryItem) oldLibraryItem {
	m := li.Media.Metadata
	return oldLibraryItem{
		ID: li.ID, Ino: li.Ino, OldLibraryItemID: li.OldLibraryItemID, LibraryID: li.LibraryID,
		FolderID: li.FolderID, Path: li.Path, RelPath: li.RelPath, IsFile: li.IsFile,
		MtimeMs: li.MtimeMs, CtimeMs: li.CtimeMs, BirthtimeMs: li.BirthtimeMs,
		AddedAt: li.AddedAt, UpdatedAt: li.UpdatedAt, LastScan: li.LastScan, ScanVersion: li.ScanVersion,
		IsMissing: li.IsMissing, IsInvalid: li.IsInvalid, MediaType: li.MediaType,
		Media: oldBook{
			ID: li.Media.ID, LibraryItemID: li.Media.LibraryItemID,
			Metadata: oldMetadata{
				Title: m.Title, Subtitle: m.Subtitle, Authors: m.Authors, Narrators: m.Narrators,
				Series: m.Series, Genres: m.Genres, PublishedYear: m.PublishedYear,
				PublishedDate: m.PublishedDate, Publisher: m.Publisher, Description: m.Description,
				ISBN: m.ISBN, ASIN: m.ASIN, Language: m.Language, Explicit: m.Explicit, Abridged: m.Abridged,
			},
			CoverPath: li.Media.CoverPath, Tags: li.Media.Tags, AudioFiles: li.Media.AudioFiles,
			Chapters: li.Media.Chapters, EbookFile: li.Media.EbookFile,
		},
		LibraryFiles: li.LibraryFiles,
	}
}
