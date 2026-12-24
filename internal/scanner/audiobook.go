package scanner

import (
	"cmp"
	"context"
	"fmt"
	"log/slog"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"time"

	"github.com/Silo-Server/silo-server/internal/bookid"
	"github.com/Silo-Server/silo-server/internal/fspath"
	"github.com/Silo-Server/silo-server/internal/models"
)

// narratorSuffixRE matches a trailing "read by X" / "(Read by X)" /
// "(UK Version: Read by X)" / "- read by X" pattern that some audiobook
// taggers put in the title field. The narrator is already captured as
// item_people kind=8 from the dedicated narrator tag, so removing this
// noise yields a clean human-readable title without losing any data.
//
// The narrator body deliberately excludes the dash so titles like
// "Series Name Read by Foo N - Book Title" don't get mistakenly
// truncated (the "Read by Foo" there is part of the series name, not a
// narrator credit). Real narrator suffixes never contain a `-` after the
// "read by".
var narratorSuffixRE = regexp.MustCompile(`(?i)\s*\(?\s*[-:,]?\s*(UK Version:?|US Version:?)?\s*read by [A-Za-z0-9., '&]+\)?\s*$`)

// unabridgedTokenRE matches a parenthesized "(unabridged)" anywhere in
// the title (sometimes mid-string between series and book). Stripped
// because it's a format marker, not part of the work's name.
var unabridgedTokenRE = regexp.MustCompile(`(?i)\s*\(unabridged\)\s*`)

// collapseSpacesRE squashes any runs of whitespace into a single space.
// Used after the strip passes since removing a mid-string token can
// leave double spaces behind.
var collapseSpacesRE = regexp.MustCompile(`\s+`)
var audiobookDedupeTitleTokenRE = regexp.MustCompile(`[^A-Za-z0-9]+`)

var audiobookFilesystemTitleNumericIDRE = regexp.MustCompile(`\s*[\[(]\d+[\])]\s*$`)
var audiobookFilesystemTitleNoiseSuffixRE = regexp.MustCompile(`(?i)(?:\s*[-_. ]+\s*)?(?:nmr|audio\s*book|audiobook|unabridged|abridged)\s*$`)

// stripNarratorSuffix removes the narrator-suffix noise and "(unabridged)"
// markers from a title. Returns the input unchanged when no match.
// Kept in sync with the SQL `regexp_replace` used by migration 146 so
// the scanner write path and one-shot backfill produce identical output.
func stripNarratorSuffix(title string) string {
	cleaned := narratorSuffixRE.ReplaceAllString(title, "")
	cleaned = unabridgedTokenRE.ReplaceAllString(cleaned, " ")
	cleaned = collapseSpacesRE.ReplaceAllString(cleaned, " ")
	return strings.TrimSpace(cleaned)
}

func normalizeAudiobookDedupeTitle(title string) string {
	title = stripNarratorSuffix(title)
	title = audiobookDedupeTitleTokenRE.ReplaceAllString(title, " ")
	title = collapseSpacesRE.ReplaceAllString(title, " ")
	return strings.ToLower(strings.TrimSpace(title))
}

func audiobookDedupeTitlesMatch(a, b string) bool {
	left := normalizeAudiobookDedupeTitle(a)
	right := normalizeAudiobookDedupeTitle(b)
	if left == "" || right == "" {
		return false
	}
	if left == right {
		return true
	}
	if len(left) < len(right) {
		return strings.HasPrefix(right, left+" ")
	}
	return strings.HasPrefix(left, right+" ")
}

// parsedAudiobook is the structured output of parseAudiobookFolder.
// The scanner write path (Task 8) converts this into media_items +
// media_files + item_people rows.
type parsedAudiobook struct {
	Title string
	// Author and Narrator are the first of Authors and Narrators, the
	// people named by the author and narrator tags, or by the book's path
	// when the tags name none.
	Author         string
	Narrator       string
	Authors        []string
	Narrators      []string
	Series         string
	SeriesPosition string
	Year           int
	ASIN           string
	ISBN           string
	Overview       string
	Genres         []string
	Publisher      string
	ReleaseDate    string
	Language       string
	Files          []parsedAudiobookFile
	// UnreadableParts lists audio files ffprobe rejected as damaged. The
	// book is indexed from its other parts.
	UnreadableParts []string
	// WorkIDs are the work ids its info files or its folder name give.
	WorkIDs map[string]string
	// tags is what the audio tags alone say. read is the read of the info
	// source and info what its files say, already applied to the fields above;
	// last is the read applied before this one, if any.
	tags bookInfo
	read bookInfoRead
	info bookInfo
	last *storedBookInfo
	// pathASIN is the ASIN the folder name gives.
	pathASIN string
}

// parsedAudiobookFile is one audio file belonging to a parsed audiobook.
// For single-file .m4b audiobooks there is exactly one entry; for
// multi-file folders (Task 7) there is one per file.
type parsedAudiobookFile struct {
	Path            string
	Chapters        []ChapterInfo
	Duration        int                      // seconds
	PreciseDuration float64                  // fractional seconds, from the probe
	AudioDetails    *models.AudioFileDetails // per-file audio details, from the probe
	Bitrate         int                      // kbps
	CodecAudio      string                   // aac, mp3, opus, flac
	Container       string                   // m4b, mp3, mka, ...
	AudioChannels   int
	// Size and ModifiedAt are captured before probing so the persisted row
	// can be checked against them after the probe: a file replaced mid-scan
	// must not store old probe facts under the new file's identity.
	Size       int64
	ModifiedAt time.Time
}

// parseAudiobookFolder reads the book rooted at folderPath (a book folder, or
// the file of a loose single-file book; audiobookBookParts lists its parts in
// disc-folder then filename order) and returns its structured representation:
//   - one audio file, optionally with embedded chapters
//   - multiple audio files, including those in disc subfolders; each becomes its own
//     parsedAudiobookFile, ordered and read as parseAudiobookParts describes
//
// Returns an error wrapping errFolderHasNoMedia when the book has no audio
// files, so the caller can skip it. Every other error (including an
// ffprobe binary that cannot be executed) is a real failure and must be
// reported by the caller.
// libraryRoots are the library's configured roots, which place the book's
// path for the fallbacks applyFilesystemFallbacks reads from it.
// allowedPaths is the inventory accepted by discovery, including ignore rules.
// A nil inventory allows every audio file in the folder. walked, when set, is
// what the walk read of the folder (audiobookWalkedBook.partsOrRelist).
// infoFiles are the info files the walk saw, and stored what the last read of
// this book's stored, nil for none.
func parseAudiobookFolder(ctx context.Context, ffprobePath string, folderPath string, libraryRoots []string, allowedPaths map[string]bool, walked *audiobookWalkedBook, infoFiles bookInfoListing, stored *storedBookInfo) (*parsedAudiobook, error) {
	var book *parsedAudiobook
	err := walked.partsOrRelist(folderPath, allowedPaths, func(parts []string) (err error) {
		info := audiobookInfoSource(folderPath, parts, infoFiles).read(ctx, stored)
		book, err = parseAudiobookParts(ctx, ffprobePath, folderPath, libraryRoots, parts, info)
		return err
	})
	return book, err
}

// probedAudiobookPart is one readable part of a book with the format tags
// its probe reported.
type probedAudiobookPart struct {
	file parsedAudiobookFile
	tags map[string]string
}

// probeAudiobookParts probes each of a book's audio files, in the order
// given. A file ffprobe rejects, or one rejected before, joins
// book.UnreadableParts instead.
func probeAudiobookParts(ctx context.Context, ffprobePath, folderPath string, audioFiles []string, book *parsedAudiobook) ([]probedAudiobookPart, error) {
	parts := make([]probedAudiobookPart, 0, len(audioFiles))
	for _, path := range audioFiles {
		info, err := fspath.Stat(path)
		if err != nil {
			return nil, fmt.Errorf("stat audiobook file %s: %w", path, err)
		}
		size, modTime := info.Size(), normalizeFileModifiedAt(info.ModTime())
		if audiobookPartRejected(path, size, modTime) {
			book.UnreadableParts = append(book.UnreadableParts, path)
			continue
		}
		probed, err := ProbeAudioFile(ctx, ffprobePath, path)
		if err != nil {
			if !IsProbeRejection(ctx, path, err) {
				return nil, fmt.Errorf("probe audiobook file %s: %w", path, err)
			}
			rememberRejectedAudiobookPart(path, size, modTime)
			slog.WarnContext(ctx, "audiobook scan: ffprobe rejected an audio file; leaving it out of the book",
				"component", "scanner", "folder", folderPath, "path", path, "error", err)
			book.UnreadableParts = append(book.UnreadableParts, path)
			continue
		}
		parts = append(parts, probedAudiobookPart{
			tags: probed.FormatTags,
			file: parsedAudiobookFile{
				Path:            path,
				Chapters:        probed.Chapters,
				Duration:        probed.Duration,
				PreciseDuration: probed.PreciseDuration,
				AudioDetails:    probed.AudioDetails,
				Bitrate:         probed.Bitrate,
				CodecAudio:      probed.CodecAudio,
				Container:       probed.Container,
				AudioChannels:   probed.AudioChannels,
				Size:            size,
				ModifiedAt:      modTime,
			},
		})
	}
	return parts, nil
}

// parseAudiobookParts probes a book's audio files (in audiobookBookParts order)
// and assembles the book:
//   - A part ffprobe rejects as damaged is left out with a warning; the book
//     is built from the readable parts, and fails only when none is readable.
//     Any other probe failure (ffprobe missing, unreadable storage) fails the
//     book so a transient problem cannot drop parts.
//   - Parts follow their disc and track tags when audiobookPartOrder trusts
//     them, a disc folder's number standing in for a missing disc tag;
//     otherwise the disc-folder then filename order they arrive in.
//   - Book tags come from the first part. In a multi-file book whose title
//     tags name the parts ("Chapter 01"), the album tag is the book title.
//     The info files (info) win over the tags, and the book's path fills what
//     both leave empty (describe).
//   - A part keeps its embedded chapters; a part of a multi-file book without
//     them gets one chapter named after its file, even when it is the only
//     readable part.
func parseAudiobookParts(ctx context.Context, ffprobePath, folderPath string, libraryRoots, audioFiles []string, info bookInfoRead) (*parsedAudiobook, error) {
	book := &parsedAudiobook{}
	parts, err := probeAudiobookParts(ctx, ffprobePath, folderPath, audioFiles, book)
	if err != nil {
		return nil, err
	}
	if len(parts) == 0 {
		return nil, &noReadableAudiobookPartError{folder: folderPath, paths: book.UnreadableParts}
	}

	tags := make([]map[string]string, len(parts))
	for i, p := range parts {
		tags[i] = p.tags
	}
	folderDiscs := make([]int, len(parts))
	for i, p := range parts {
		if dir := filepath.Dir(p.file.Path); p.file.Path != folderPath && dir != folderPath {
			folderDiscs[i] = audiobookDiscNumber(filepath.Base(dir))
		}
	}
	if order, ok := audiobookPartOrder(tags, folderDiscs); ok {
		ordered := make([]probedAudiobookPart, len(parts))
		for i, idx := range order {
			ordered[i] = parts[idx]
		}
		parts = ordered
	}

	bookTags := parts[0].tags
	if extra := readMP4BookAtomTags(parts[0].file.Path); len(extra) > 0 {
		merged := make(map[string]string, len(bookTags)+len(extra))
		for k, v := range extra {
			merged[k] = v
		}
		for k, v := range bookTags {
			if strings.TrimSpace(v) != "" {
				merged[k] = v
			}
		}
		bookTags = merged
	}
	book.populateFromTags(bookTags)
	if len(audioFiles) > 1 {
		titles := make([]string, len(parts))
		for i, p := range parts {
			titles[i] = p.tags["title"]
		}
		// A part title never names the book. Without an album tag the
		// filesystem fallback below supplies the title.
		if partTitlesNameParts(titles) {
			book.Title = strings.TrimSpace(bookTags["album"])
		}
	}
	book.describe(book.tagInfo(), info, folderPath, libraryRoots, audioFiles)

	book.Files = make([]parsedAudiobookFile, len(parts))
	for i, p := range parts {
		file := p.file
		if len(audioFiles) > 1 && len(file.Chapters) == 0 {
			stem := strings.TrimSuffix(filepath.Base(file.Path), filepath.Ext(file.Path))
			end := float64(file.Duration)
			if file.PreciseDuration > 0 {
				end = file.PreciseDuration
			}
			file.Chapters = []ChapterInfo{{
				Index:        i,
				Title:        fspath.Display(stem),
				StartSeconds: 0,
				EndSeconds:   end,
			}}
		}
		book.Files[i] = file
	}
	return book, nil
}

// noReadableAudiobookPartError reports a book folder in which ffprobe
// rejected every audio file. paths lists those files so the caller can
// retire rows indexed for them before they became unreadable.
type noReadableAudiobookPartError struct {
	folder string
	paths  []string
}

func (e *noReadableAudiobookPartError) Error() string {
	return fmt.Sprintf("audiobook folder %s: ffprobe rejected every audio file (%s)", e.folder, strings.Join(e.paths, ", "))
}

// populateFromTags fills the audiobook's header fields from the ffprobe
// format tags. Tags are lower-cased by normalizeFormatTags upstream.
func (b *parsedAudiobook) populateFromTags(tags map[string]string) {
	b.Authors = audiobookTagAuthors(tags)
	b.Narrators = audiobookTagNarrators(tags, b.Authors)
	b.Author, b.Narrator = "", ""
	if len(b.Authors) > 0 {
		b.Author = b.Authors[0]
	}
	if len(b.Narrators) > 0 {
		b.Narrator = b.Narrators[0]
	}
	// Note: do NOT fall back to tags["album"] for Series. In audiobook
	// tagging, `album` is the book title, not the series name — using it
	// as the fallback writes series_name = title for every book without
	// an explicit series tag, producing one fake singleton "series" per
	// title (~141k of them on this server before this fix).
	b.Series = firstNonEmpty(tags["series"], tags["mvnm"])
	b.SeriesPosition = firstNonEmpty(tags["series-part"], tags["mvin"], tags["movement"])
	if groupName, groupPosition := parseGroupingSeries(tags["grouping"]); groupName != "" {
		if b.Series == "" {
			b.Series = groupName
		}
		if b.SeriesPosition == "" && strings.EqualFold(b.Series, groupName) {
			b.SeriesPosition = groupPosition
		}
	}
	if b.Series == "" {
		b.Series = albumArtistGroupingSeries(tags, b.Authors)
	}
	b.Title = audiobookTagTitle(tags["title"], tags["album"], b.Series, b.SeriesPosition)
	b.ASIN = firstNonEmpty(tags["asin"], tags["audible_asin"], tags["com.audible.asin"])
	for _, key := range []string{"isbn", "isbn13", "isbn-13", "isbn_13", "isbn10", "isbn-10", "isbn_10"} {
		if b.ISBN = normalizeEbookISBN(tags[key]); b.ISBN != "" {
			break
		}
	}
	// ffprobe reports an M4B's long description (ldes) as "synopsis" and the
	// short one (desc, at most 255 characters) as "description".
	b.Overview = firstNonEmpty(tags["synopsis"], tags["description"], tags["summary"], tags["comment"], tags["©cmt"])
	b.Publisher = firstNonEmpty(tags["publisher"], tags["label"], tags["©pub"])
	b.ReleaseDate = firstNonEmpty(tags["releasedate"], tags["release_date"], tags["date"], tags["year"], tags["releasetime"])
	b.Language = firstNonEmpty(tags["language"], tags["lang"])
	if year := firstNonEmpty(tags["date"], tags["year"], tags["releasetime"]); year != "" {
		if y := parseTagYear(year); y > 0 {
			b.Year = y
		}
	}
	b.Genres = parseGenresFromTags(tags)
}

// tagInfo is the book's description as populateFromTags left it.
func (b *parsedAudiobook) tagInfo() bookInfo {
	info := bookInfo{
		Title: b.Title, Authors: b.Authors, Narrators: b.Narrators, Description: b.Overview,
		Publisher: b.Publisher, Date: b.ReleaseDate, Year: b.Year, Language: b.Language,
		ISBN: b.ISBN, ASIN: b.ASIN, Series: b.Series, SeriesIndex: b.SeriesPosition, Genres: b.Genres,
	}
	info.normalize()
	return info
}

// said is what all the book's files say, once describe ran, with the title as
// the item shows it.
func (b *parsedAudiobook) said() bookInfo {
	info := b.tagInfo()
	info.Title, info.WorkIDs = b.cleanTitle(), b.WorkIDs
	return info
}

// cleanTitle is the title without a trailing narrator or edition, which the
// credits hold (`Foo (Read by Bar)`, `Foo - read by Bar`).
func (b *parsedAudiobook) cleanTitle() string {
	raw := strings.TrimSpace(b.Title)
	return cmp.Or(stripNarratorSuffix(raw), raw)
}

// describe sets the book's fields from its sources in order of trust: its info
// files, its tags, then its path.
func (b *parsedAudiobook) describe(tags bookInfo, read bookInfoRead, folderPath string, libraryRoots, audioFiles []string) {
	b.tags, b.read, b.info = tags, read, read.merged()
	merged := b.info
	merged.fill(tags)
	b.Title, b.Authors, b.Narrators, b.Overview = merged.Title, merged.Authors, merged.Narrators, merged.Description
	b.Publisher, b.ReleaseDate, b.Year, b.Language = merged.Publisher, merged.Date, merged.Year, merged.Language
	b.ISBN, b.ASIN, b.Series, b.SeriesPosition = merged.ISBN, merged.ASIN, merged.Series, merged.SeriesIndex
	b.Genres, b.WorkIDs = merged.Genres, fillWorkIDs(merged.WorkIDs, read.TagIDs)
	b.Author, b.Narrator = "", ""
	if len(b.Authors) > 0 {
		b.Author = b.Authors[0]
	}
	if len(b.Narrators) > 0 {
		b.Narrator = b.Narrators[0]
	}
	b.applyFilesystemFallbacks(folderPath, libraryRoots, audioFiles)
}

// redescribedAudiobook is a book whose info files changed and whose audio
// files did not: its parts and tags are what the last read stored, so nothing
// is probed.
func redescribedAudiobook(folderPath string, libraryRoots []string, unchanged *unchangedAudiobook) *parsedAudiobook {
	files := slices.Clone(unchanged.files)
	slices.SortStableFunc(files, func(a, b *models.MediaFile) int {
		return cmp.Compare(a.PresentationPartIndex, b.PresentationPartIndex)
	})
	book := &parsedAudiobook{UnreadableParts: unchanged.rejected}
	for _, file := range files {
		part := parsedAudiobookFile{
			Path: file.FilePath, Duration: file.Duration, PreciseDuration: file.PreciseDuration,
			AudioDetails: file.AudioDetails, Bitrate: file.Bitrate, CodecAudio: file.CodecAudio,
			Container: file.Container, AudioChannels: file.AudioChannels,
			Size: file.FileSize, ModifiedAt: *file.FileModifiedAt,
		}
		for _, ch := range file.Chapters {
			part.Chapters = append(part.Chapters, ChapterInfo{
				Index: ch.Index, Title: ch.Title, StartSeconds: ch.StartSeconds, EndSeconds: ch.EndSeconds, Source: ch.Source,
			})
		}
		book.Files = append(book.Files, part)
	}
	book.describe(*unchanged.stored.tags, *unchanged.info, folderPath, libraryRoots, unchanged.parts)
	return book
}

// applyFilesystemFallbacks fills the fields the info files and tags left empty from the
// book's path, as Audiobookshelf's default metadata precedence does (folder
// structure first, audio tags over it): parseAudiobookPath reads the authors,
// narrators, series and its position, year, ASIN, and title. A series
// position fills a series the tags name only when the folder names the same
// series. A loose file in a library root says nothing but its title, its file
// name.
func (b *parsedAudiobook) applyFilesystemFallbacks(folderPath string, libraryRoots, audioFiles []string) {
	if b == nil {
		return
	}
	var folder audiobookPathMetadata
	if len(audioFiles) != 1 || audioFiles[0] != folderPath {
		folder = parseAudiobookPath(audiobookBookPath(folderPath, libraryRoots))
	}
	if strings.TrimSpace(b.Title) == "" {
		b.Title = deriveAudiobookTitleFromFilesystem(folderPath, folder.Title, audioFiles)
	}
	if len(b.Authors) == 0 && len(folder.Authors) > 0 {
		b.Authors, b.Author = folder.Authors, folder.Authors[0]
	}
	if len(b.Narrators) == 0 && len(folder.Narrators) > 0 {
		b.Narrators, b.Narrator = folder.Narrators, folder.Narrators[0]
	}
	if folder.Series != "" {
		switch {
		case strings.TrimSpace(b.Series) == "":
			b.Series, b.SeriesPosition = folder.Series, folder.SeriesSequence
		case strings.TrimSpace(b.SeriesPosition) == "" && strings.EqualFold(strings.TrimSpace(b.Series), strings.TrimSpace(folder.Series)):
			b.SeriesPosition = folder.SeriesSequence
		}
	}
	if b.Year == 0 {
		b.Year = folder.Year
	}
	b.pathASIN = folder.ASIN
	if b.ASIN == "" {
		b.ASIN = folder.ASIN
	}
}

// deriveAudiobookTitleFromFilesystem names a book whose tags give no title:
// by the title its path gives (folderTitle), else by its only file's name,
// else by its folder's name. A loose single-file book is named by its file.
func deriveAudiobookTitleFromFilesystem(folderPath, folderTitle string, audioFiles []string) string {
	looseFile := len(audioFiles) == 1 && audioFiles[0] == folderPath
	var candidates []string
	if !looseFile {
		candidates = append(candidates, folderTitle)
	}
	if len(audioFiles) == 1 {
		file := audioFiles[0]
		candidates = append(candidates, strings.TrimSuffix(filepath.Base(file), filepath.Ext(file)))
	}
	if !looseFile {
		candidates = append(candidates, filepath.Base(folderPath))
	}
	for _, candidate := range candidates {
		if cleaned := cleanAudiobookFilesystemTitle(fspath.Display(candidate)); cleaned != "" {
			return cleaned
		}
	}
	return ""
}

func cleanAudiobookFilesystemTitle(title string) string {
	cleaned, _ := bookid.CutWorkTags(title)
	cleaned = audiobookFilesystemTitleNumericIDRE.ReplaceAllString(cleaned, "")
	cleaned = strings.NewReplacer(".", " ", "_", " ").Replace(cleaned)
	for {
		next := audiobookFilesystemTitleNoiseSuffixRE.ReplaceAllString(cleaned, "")
		if next == cleaned {
			break
		}
		cleaned = next
	}
	cleaned = collapseSpacesRE.ReplaceAllString(cleaned, " ")
	return strings.Trim(cleaned, " -_.")
}

// parseTagYear extracts a 4-digit year (e.g. 1900-9999) from a tag value
// that may be a bare year ("2024"), an ISO date ("2024-05-23"), or a
// padded form ("(2024)"). Returns 0 if no plausible year is found.
func parseTagYear(s string) int {
	s = strings.TrimSpace(s)
	for i := 0; i+4 <= len(s); i++ {
		candidate := s[i : i+4]
		if isAllDigits(candidate) {
			year := 0
			for _, c := range candidate {
				year = year*10 + int(c-'0')
			}
			if year >= 1900 && year <= 9999 {
				return year
			}
		}
	}
	return 0
}

func isAllDigits(s string) bool {
	if s == "" {
		return false
	}
	for _, c := range s {
		if c < '0' || c > '9' {
			return false
		}
	}
	return true
}
