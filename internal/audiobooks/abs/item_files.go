package abs

import (
	"context"
	"errors"
	"hash/fnv"
	"io/fs"
	"math"
	"os"
	"path"
	"path/filepath"
	"regexp"
	"slices"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/Silo-Server/silo-server/internal/catalog"
	"github.com/Silo-Server/silo-server/internal/fspath"
	"github.com/Silo-Server/silo-server/internal/models"
	"github.com/Silo-Server/silo-server/internal/scanner"
)

// inoForPath is the ABS "ino" of a file or folder: real ABS sends the
// filesystem inode, a decimal string. Silo derives a decimal of the same
// shape from the path (48 bits of its FNV-1a hash, exact in a JavaScript
// number), which is stable across rescans and the same on every node,
// unlike an inode on network storage.
func inoForPath(p string) string {
	h := fnv.New64a()
	_, _ = h.Write([]byte(p))
	return strconv.FormatUint(h.Sum64()>>16, 10)
}

// itemRootPath is the book's folder, or its file for a loose single-file
// book: the observed root the scanner recorded on the book's files.
func itemRootPath(files []*models.MediaFile) string {
	for _, f := range files {
		if f != nil && f.ObservedRootPath != "" {
			return f.ObservedRootPath
		}
	}
	if len(files) == 1 && files[0] != nil {
		return files[0].FilePath
	}
	return ""
}

// relToRoot is p relative to an item's root with forward slashes, as ABS
// reports relPath. A loose single-file book's file is its own root, so its
// relPath is its name.
func relToRoot(root, p string) string {
	if root == "" || root == p {
		return filepath.Base(p)
	}
	rel, err := filepath.Rel(root, p)
	if err != nil || strings.HasPrefix(rel, "..") {
		return filepath.Base(p)
	}
	return filepath.ToSlash(rel)
}

func fileMetadataFor(root, p string, size int64, mtime time.Time) FileMetadata {
	ms := int64(0)
	if !mtime.IsZero() {
		ms = mtime.UnixMilli()
	}
	return FileMetadata{
		Filename: filepath.Base(p),
		Ext:      filepath.Ext(p),
		Path:     filepath.ToSlash(p),
		RelPath:  relToRoot(root, p),
		Size:     size,
		// Silo records only the modification time; ctime and birthtime
		// carry it too so the keys keep ABS's number type.
		MtimeMs:     ms,
		CtimeMs:     ms,
		BirthtimeMs: ms,
	}
}

// fileDuration is a file's length in seconds: the probe's fractional length
// when recorded, else the whole seconds older rows carry.
func fileDuration(f *models.MediaFile) float64 {
	if f.PreciseDuration > 0 {
		return f.PreciseDuration
	}
	return float64(f.Duration)
}

const (
	mimeMPEG = "audio/mpeg"
	mimeMP4  = "audio/mp4"
	mimeOgg  = "audio/ogg"
	mimeWebM = "audio/webm"
	mimeAIFF = "audio/x-aiff"
)

// absAudioMimeTypes is ABS's AudioMimeType table (server/utils/constants.js),
// keyed by upper-case extension without the dot.
var absAudioMimeTypes = map[string]string{
	"MP3": mimeMPEG, "M4B": mimeMP4, "M4A": mimeMP4, "MP4": mimeMP4,
	"OGG": mimeOgg, "OGA": mimeOgg, "OPUS": mimeOgg, "AAC": "audio/aac",
	"FLAC": "audio/flac", "WMA": "audio/x-ms-wma", "AIFF": mimeAIFF, "AIF": mimeAIFF,
	"WEBM": mimeWebM, "WEBMA": mimeWebM, "MKA": "audio/x-matroska", "AWB": "audio/amr-wb",
	"CAF": "audio/x-caf", "MPEG": mimeMPEG, "MPG": mimeMPEG,
}

// absAudioMimeType is ABS AudioFile.mimeType: the table entry for the
// extension, else audio/mpeg.
func absAudioMimeType(ext string) string {
	if mt, ok := absAudioMimeTypes[strings.ToUpper(strings.TrimPrefix(ext, "."))]; ok {
		return mt
	}
	return mimeMPEG
}

// LibraryFile.fileType values, and the image formats covers are served in.
const (
	fileTypeAudio    = "audio"
	fileTypeMetadata = "metadata"
	fileTypeUnknown  = "unknown"
	imageJPEG        = "jpeg"
	imagePNG         = "png"
	imageWebP        = "webp"
)

// File type lists from ABS utils/globals.js, which classify LibraryFile.fileType.
var (
	absImageTypes    = []string{imagePNG, "jpg", imageJPEG, imageWebP}
	absAudioTypes    = []string{"m4b", "mp3", "m4a", "flac", "opus", "ogg", "oga", "mp4", "aac", "wma", "aiff", "aif", "wav", "webm", "webma", "mka", "awb", "caf", "mpg", "mpeg"}
	absEbookTypes    = []string{"epub", "pdf", "mobi", "azw3", "cbr", "cbz"}
	absTextTypes     = []string{"txt", "nfo"}
	absMetadataTypes = []string{"opf", "abs", "xml", "json"}
)

// absFileType is ABS LibraryFile.fileType for a file name.
func absFileType(name string) string {
	ext := strings.ToLower(strings.TrimPrefix(filepath.Ext(name), "."))
	for _, c := range []struct {
		kind  string
		types []string
	}{
		{"image", absImageTypes}, {fileTypeAudio, absAudioTypes}, {"ebook", absEbookTypes},
		{"text", absTextTypes}, {fileTypeMetadata, absMetadataTypes},
	} {
		for _, t := range c.types {
			if ext == t {
				return c.kind
			}
		}
	}
	return fileTypeUnknown
}

// ffprobe format_long_name values.
const (
	formatQuickTime = "QuickTime / MOV"
	formatMatroska  = "Matroska / WebM"
	formatOgg       = "Ogg"
	formatUnknown   = "Unknown"
)

// ffprobe's format_long_name per container, for files probed before Silo
// stored it.
var containerFormatNames = map[string]string{
	"mp3":  "MP2/3 (MPEG audio layer 2/3)",
	"mp4":  formatQuickTime,
	"m4a":  formatQuickTime,
	"m4b":  formatQuickTime,
	"mov":  formatQuickTime,
	"flac": "raw FLAC",
	"ogg":  formatOgg,
	"opus": formatOgg,
	"wav":  "WAV / WAVE (Waveform Audio)",
	"aac":  "raw ADTS AAC (Advanced Audio Coding)",
	"mkv":  formatMatroska,
	"mka":  formatMatroska,
	"webm": formatMatroska,
}

// ffmpeg's default layout name per channel count, for files probed before
// Silo stored their audio details.
var defaultChannelLayouts = map[int]string{
	1: "mono", 2: "stereo", 3: "2.1", 4: "quad", 5: "5.0", 6: "5.1", 7: "6.1", 8: "7.1",
}

// fileFormatName is the ffprobe format name ABS reports for f.
func fileFormatName(f *models.MediaFile) string {
	if f.AudioDetails != nil && f.AudioDetails.Format != "" {
		return f.AudioDetails.Format
	}
	ext := strings.ToLower(strings.TrimPrefix(filepath.Ext(f.FilePath), "."))
	for _, key := range []string{strings.ToLower(f.Container), ext} {
		if name, ok := containerFormatNames[key]; ok {
			return name
		}
	}
	return formatUnknown
}

// fileTimeBase is the audio stream's time base. Files probed before Silo
// stored it fall back to what ffprobe reports for their format: MP3 streams
// carry 1/14112000, the rest their sample rate.
func fileTimeBase(f *models.MediaFile) string {
	if f.AudioDetails != nil && f.AudioDetails.TimeBase != "" {
		return f.AudioDetails.TimeBase
	}
	if strings.EqualFold(f.CodecAudio, "mp3") {
		return "1/14112000"
	}
	if len(f.AudioTracks) > 0 && f.AudioTracks[0].SampleRate > 0 {
		return "1/" + strconv.Itoa(f.AudioTracks[0].SampleRate)
	}
	return ""
}

// metaTagsFor maps the stored format tags onto ABS AudioMetaTags keys,
// taking each key's first source tag that has a value.
func metaTagsFor(d *models.AudioFileDetails) map[string]string {
	out := map[string]string{}
	if d == nil {
		return out
	}
	for _, tag := range models.AudioMetaTagSources {
		for _, src := range tag.Sources {
			if v := strings.TrimSpace(d.Tags[src]); v != "" {
				out[tag.Key] = v
				break
			}
		}
	}
	return out
}

// tagNumber reads the number before any "/" in a track or disc tag ("3/10")
// as ABS AudioMetaTags.trackNumAndTotal does: JavaScript's Number truncated,
// so an empty number ("/10") reads 0. nil when the tag is absent or its
// number is not one.
func tagNumber(tag string) *int {
	if tag == "" {
		return nil
	}
	n := 0
	if first := strings.TrimSpace(strings.SplitN(tag, "/", 2)[0]); first != "" {
		f, err := strconv.ParseFloat(first, 64)
		if err != nil || math.IsNaN(f) || math.IsInf(f, 0) {
			return nil
		}
		n = int(f)
	}
	return &n
}

var (
	filenameDiscRE   = regexp.MustCompile(`(?i)\b(disc|cd) ?(\d\d?)\b`)
	discFolderRE     = regexp.MustCompile(`(?i)^(cd|dis[ck])\s*\d{1,3}$`)
	discFolderNameRE = regexp.MustCompile(`(?i)^(cd|dis[ck])\s*`)
	filenameNumberRE = regexp.MustCompile(`\d{1,4}`)
)

// trackAndDiscFromFilename is ABS AudioFileScanner.getTrackAndDiscNumberFromFilename.
// It removes the first occurrence of the title and of the year the book's
// path gives (scan metadata, not the book's tags) from the file's base name;
// ABS replaces the year with "undefined" (String.replace without a
// replacement) and leaves the author and series in, as it reads them under
// keys its scan metadata does not set. Then a "disc N"/"cd N" names the disc
// (a CD1/Disc 2 folder overrides it) and the first remaining number is the
// track.
func trackAndDiscFromFilename(p, title, year string) (track, disc *int) {
	base := filepath.Base(p)
	part := strings.TrimSuffix(base, filepath.Ext(base))
	if title != "" {
		part = strings.Replace(part, title, "", 1)
	}
	if year != "" {
		part = strings.Replace(part, year, "undefined", 1)
	}
	if m := filenameDiscRE.FindStringSubmatch(part); m != nil && m[2] != "" {
		if n, err := strconv.Atoi(m[2]); err == nil {
			disc = &n
		}
		part = filenameDiscRE.ReplaceAllStringFunc(part, onlyFirst())
	}
	if dir := filepath.Base(filepath.Dir(p)); discFolderRE.MatchString(dir) {
		if n, err := strconv.Atoi(discFolderNameRE.ReplaceAllString(dir, "")); err == nil {
			disc = &n
		}
	}
	if m := filenameNumberRE.FindString(part); m != "" {
		n, _ := strconv.Atoi(m)
		track = &n
	}
	return track, disc
}

// onlyFirst returns a replacer that removes the first match only, as a
// JavaScript String.replace with a non-global pattern does.
func onlyFirst() func(string) string {
	done := false
	return func(s string) string {
		if done {
			return s
		}
		done = true
		return ""
	}
}

// bookPathTitleYear is the title and published year ABS's scan reads from a
// book's path relative to its library folder: a loose file's name without
// its extension, else what scanner.AudiobookPathTitleYear reads from the
// folders.
func bookPathTitleYear(relPath string, isFile bool) (title, year string) {
	switch {
	case relPath == "":
		return "", ""
	case isFile:
		base := path.Base(relPath)
		return strings.TrimSuffix(base, path.Ext(base)), ""
	default:
		return scanner.AudiobookPathTitleYear(relPath)
	}
}

// buildAudioFiles converts an audiobook's files (in presentation order) into
// ABS AudioFile entries. title and year are what the book's path gives
// (bookPathTitleYear), which ABS removes from a file name before reading a
// track number from it.
func buildAudioFiles(root string, files []*models.MediaFile, title, year string) []AudioFile {
	out := make([]AudioFile, 0, len(files))
	for i, f := range files {
		if f == nil {
			continue
		}
		var mtime time.Time
		if f.FileModifiedAt != nil {
			mtime = *f.FileModifiedAt
		}
		meta := fileMetadataFor(root, f.FilePath, f.FileSize, mtime)
		af := AudioFile{
			Index:     i + 1,
			Ino:       inoForPath(f.FilePath),
			Metadata:  meta,
			AddedAt:   f.CreatedAt.UnixMilli(),
			UpdatedAt: f.UpdatedAt.UnixMilli(),
			Format:    fileFormatName(f),
			Duration:  fileDuration(f),
			BitRate:   int64(f.Bitrate) * 1000,
			Codec:     optString(f.CodecAudio),
			TimeBase:  fileTimeBase(f),
			Channels:  f.AudioChannels,
			Chapters:  embeddedChapters(f),
			MetaTags:  metaTagsFor(f.AudioDetails),
			MimeType:  absAudioMimeType(meta.Ext),
		}
		if d := f.AudioDetails; d != nil {
			if d.BitRate > 0 {
				af.BitRate = d.BitRate
			}
			// ABS sends ffprobe's layout as is: null when it names none.
			af.ChannelLayout = optString(d.ChannelLayout)
			af.Language = optString(d.Language)
			af.EmbeddedCoverArt = optString(d.EmbeddedCoverArt)
			af.TrackNumFromMeta = tagNumber(af.MetaTags["tagTrack"])
			af.DiscNumFromMeta = tagNumber(af.MetaTags["tagDisc"])
		} else if layout, ok := defaultChannelLayouts[f.AudioChannels]; ok {
			af.ChannelLayout = &layout
		}
		af.TrackNumFromFilename, af.DiscNumFromFilename = trackAndDiscFromFilename(f.FilePath, title, year)
		out = append(out, af)
	}
	return out
}

// embeddedChapters is a file's own chapters in file-relative seconds (ABS
// AudioFile.chapters). The chapter the scanner adds to each part of a
// multi-file book without chapters is not embedded and is left out.
func embeddedChapters(f *models.MediaFile) []ChapterABS {
	out := []ChapterABS{}
	for _, c := range f.Chapters {
		if c.Source != "embedded" {
			continue
		}
		out = append(out, ChapterABS{ID: len(out), Start: c.StartSeconds, End: c.EndSeconds, Title: c.Title})
	}
	return out
}

// buildTracks is ABS Book.getTracklist: each audio file with its title (the
// file name), its offset in the book, and its relative content URL.
func buildTracks(contentID string, audioFiles []AudioFile) []AudioTrack {
	tracks := make([]AudioTrack, 0, len(audioFiles))
	offset := 0.0
	for _, af := range audioFiles {
		if af.Exclude {
			continue
		}
		tracks = append(tracks, AudioTrack{
			AudioFile:   af,
			Title:       af.Metadata.Filename,
			StartOffset: offset,
			ContentURL:  "/api/items/" + contentID + "/file/" + af.Ino,
		})
		offset += af.Duration
	}
	return tracks
}

// buildChapters is ABS AudioFileScanner.getBookChaptersFromAudioFiles, the
// book's chapter list:
//   - when the first file has embedded chapters, a single file's chapters, or
//     every file's chapters (shorter than 0.1 s dropped) offset by the files
//     before it; a second file with the same chapters as the first means the
//     first file's chapters alone;
//   - otherwise, for several files, one chapter per file, titled by the
//     files' title tags when each has one, all differ, and none is the book
//     title, else by the file name without its extension;
//   - otherwise none.
func buildChapters(bookTitle string, audioFiles []AudioFile) []ChapterABS {
	chapters := []ChapterABS{}
	if len(audioFiles) == 0 {
		return chapters
	}
	first := audioFiles[0].Chapters
	if len(first) > 0 {
		if len(audioFiles) == 1 || sameChapters(first, audioFiles[1].Chapters) {
			return append(chapters, first...)
		}
		offset := 0.0
		for _, af := range audioFiles {
			if af.Duration <= 0 {
				continue
			}
			for _, c := range af.Chapters {
				if c.End-c.Start < 0.1 {
					continue
				}
				chapters = append(chapters, ChapterABS{ID: len(chapters), Start: c.Start + offset, End: c.End + offset, Title: c.Title})
			}
			offset += af.Duration
		}
		return chapters
	}
	if len(audioFiles) < 2 {
		return chapters
	}
	titles := map[string]bool{}
	for _, af := range audioFiles {
		if t := af.MetaTags["tagTitle"]; t != "" && t != bookTitle {
			titles[t] = true
		}
	}
	useTags := len(titles) == len(audioFiles)
	offset := 0.0
	for _, af := range audioFiles {
		if af.Duration <= 0 {
			continue
		}
		title := strings.TrimSuffix(af.Metadata.Filename, af.Metadata.Ext)
		if useTags {
			title = af.MetaTags["tagTitle"]
		}
		chapters = append(chapters, ChapterABS{ID: len(chapters), Start: offset, End: offset + af.Duration, Title: title})
		offset += af.Duration
	}
	return chapters
}

func sameChapters(a, b []ChapterABS) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if a[i].Title != b[i].Title || a[i].Start != b[i].Start {
			return false
		}
	}
	return true
}

// folderEntry is one regular file under an item's root.
type folderEntry struct {
	Path    string
	Size    int64
	ModTime time.Time
}

// maxItemFolderEntries bounds the files read from one item folder. A book
// folder holds its parts and a few extras; the bound only stops a
// misconfigured root (a whole library as one book) from being walked.
const maxItemFolderEntries = 2000

// absIgnoredExtensions are the partial-download extensions ABS skips.
var absIgnoredExtensions = map[string]bool{
	".part": true, ".tmp": true, ".crdownload": true, ".download": true, ".bak": true,
	".old": true, ".temp": true, ".tempfile": true, ".tempfile~": true,
}

// errItemFolderTooLarge reports that a book folder contains more than
// maxItemFolderEntries files. Detail responses tolerate truncation while ZIP
// downloads fail explicitly instead of streaming an incomplete archive.
var errItemFolderTooLarge = errors.New("item folder exceeds file limit")

// listBookFolder lists the regular files belonging to one indexed book under
// root: its indexed audio files plus its non-audio sidecars (covers, ebooks,
// metadata). It honors fspath encoding, skips dot files/folders, @eaDir,
// .siloignore subtrees, scanner extras folders, unindexed audio files, and
// separate subfolder books.
//
// The routes list through bookFolders, which applies the viewer's access.
func listBookFolder(root string, files []*models.MediaFile) ([]folderEntry, error) {
	if root == "" {
		return nil, nil
	}
	if len(files) == 1 && files[0] != nil && files[0].FilePath == root {
		info, err := fspath.Stat(root)
		if err != nil {
			return nil, err
		}
		return []folderEntry{{Path: root, Size: info.Size(), ModTime: info.ModTime()}}, nil
	}
	cleanRoot := filepath.Clean(root)
	authorizedAudio, audioDirs := collectBookAudioDirs(cleanRoot, files)
	out, seen, foreignDirs, truncated, err := walkBookFolder(root, cleanRoot, authorizedAudio, audioDirs)
	if err != nil {
		return nil, err
	}
	out = filterForeignBookEntries(out, authorizedAudio, foreignDirs)
	out, extraTruncated := appendMissingAuthorizedFiles(out, files, seen)
	sort.Slice(out, func(i, j int) bool { return out[i].Path < out[j].Path })
	if truncated || extraTruncated {
		return out, errItemFolderTooLarge
	}
	return out, nil
}

// folderEbookStore is the part of MediaStore that bookFolders reads.
type folderEbookStore interface {
	// HiddenEbooks returns which of the file paths are cataloged as ebooks
	// the viewer may not see.
	HiddenEbooks(ctx context.Context, paths []string, access catalog.AccessFilter) (map[string]bool, error)
}

// folderLister is listBookFolder for one viewer.
type folderLister func(root string, files []*models.MediaFile) ([]folderEntry, error)

// bookFolders lists book folders for a viewer. An ebook can share the folder
// and be cataloged as an item of its own; it is left out for a viewer who may
// not see that item, because its library does not show ebooks or the viewer's
// limits hide it. Companion PDFs belong to the audiobook and stay.
func (h *Handler) bookFolders(ctx context.Context, access catalog.AccessFilter) folderLister {
	return func(root string, files []*models.MediaFile) ([]folderEntry, error) {
		listing, err := listBookFolder(root, files)
		var ebooks []string
		for _, e := range listing {
			if scanner.SupportsEbookFile(e.Path) {
				ebooks = append(ebooks, e.Path)
			}
		}
		if len(ebooks) == 0 {
			return listing, err
		}
		hidden, hiddenErr := h.deps.MediaStore.HiddenEbooks(ctx, ebooks, access)
		if hiddenErr != nil {
			return nil, hiddenErr
		}
		return slices.DeleteFunc(listing, func(e folderEntry) bool { return hidden[e.Path] }), err
	}
}

func walkBookFolder(root, cleanRoot string, authorizedAudio, audioDirs map[string]bool) (out []folderEntry, seen, foreignDirs map[string]bool, truncated bool, err error) {
	fsRoot := fspath.Decode(root)
	seen = make(map[string]bool, len(authorizedAudio))
	foreignDirs = map[string]bool{}
	// fsRoot is decoded from the item's indexed folder in the catalog, not request input.
	err = filepath.WalkDir(fsRoot, func(p string, d fs.DirEntry, walkErr error) error { //nolint:gosec // G703: catalog path
		if walkErr != nil {
			if p == fsRoot {
				return walkErr
			}
			return nil
		}
		catPath := fspath.Encode(p)
		cleanCat := filepath.Clean(catPath)
		name := d.Name()
		if p != fsRoot && (strings.HasPrefix(name, ".") || strings.Contains(name, "@eaDir")) {
			if d.IsDir() {
				return filepath.SkipDir
			}
			return nil
		}
		if d.IsDir() {
			if p != fsRoot && shouldSkipBookSubdir(p, cleanRoot, cleanCat, name, audioDirs, foreignDirs) {
				return filepath.SkipDir
			}
			return nil
		}
		if !d.Type().IsRegular() || absIgnoredExtensions[strings.ToLower(filepath.Ext(name))] {
			return nil
		}
		if absFileType(catPath) == fileTypeAudio && !authorizedAudio[cleanCat] {
			markForeignBookDir(cleanRoot, filepath.Clean(filepath.Dir(catPath)), audioDirs, foreignDirs)
			return nil
		}
		if info, infoErr := d.Info(); infoErr == nil {
			if len(out) >= maxItemFolderEntries {
				truncated = true
				return fs.SkipAll
			}
			out = append(out, folderEntry{Path: catPath, Size: info.Size(), ModTime: info.ModTime()})
			seen[cleanCat] = true
		}
		return nil
	})
	return out, seen, foreignDirs, truncated, err
}

func filterForeignBookEntries(out []folderEntry, authorizedAudio, foreignDirs map[string]bool) []folderEntry {
	if len(foreignDirs) == 0 {
		return out
	}
	filtered := out[:0]
	for _, e := range out {
		cleanPath := filepath.Clean(e.Path)
		if authorizedAudio[cleanPath] || !withinAnyDir(filepath.Clean(filepath.Dir(cleanPath)), foreignDirs) {
			filtered = append(filtered, e)
		}
	}
	return filtered
}

func appendMissingAuthorizedFiles(out []folderEntry, files []*models.MediaFile, seen map[string]bool) ([]folderEntry, bool) {
	truncated := false
	for _, f := range files {
		if f == nil || f.FilePath == "" {
			continue
		}
		cleanFile := filepath.Clean(f.FilePath)
		if seen[cleanFile] {
			continue
		}
		info, statErr := fspath.Stat(f.FilePath)
		if statErr != nil || !info.Mode().IsRegular() {
			continue
		}
		if len(out) >= maxItemFolderEntries {
			truncated = true
			break
		}
		out = append(out, folderEntry{Path: f.FilePath, Size: info.Size(), ModTime: info.ModTime()})
		seen[cleanFile] = true
	}
	return out, truncated
}

func collectBookAudioDirs(cleanRoot string, files []*models.MediaFile) (authorizedAudio, audioDirs map[string]bool) {
	authorizedAudio = make(map[string]bool, len(files))
	audioDirs = map[string]bool{cleanRoot: true}
	prefix := cleanRoot + string(filepath.Separator)
	for _, f := range files {
		if f == nil || f.FilePath == "" {
			continue
		}
		cleanFile := filepath.Clean(f.FilePath)
		authorizedAudio[cleanFile] = true
		for dir := filepath.Dir(cleanFile); dir != cleanRoot && strings.HasPrefix(dir, prefix); dir = filepath.Dir(dir) {
			audioDirs[dir] = true
			parent := filepath.Dir(dir)
			if parent == dir {
				break
			}
		}
	}
	return authorizedAudio, audioDirs
}

func shouldSkipBookSubdir(fsDir, cleanRoot, cleanCat, name string, audioDirs, foreignDirs map[string]bool) bool {
	if _, err := os.Stat(filepath.Join(fsDir, ".siloignore")); err == nil {
		return true
	}
	if audioDirs[cleanCat] {
		return false
	}
	if scanner.IsAudiobookExtrasDirName(name) {
		return true
	}
	entries, err := os.ReadDir(fsDir)
	if err != nil {
		return false
	}
	for _, entry := range entries {
		if entry.IsDir() || strings.HasPrefix(entry.Name(), ".") {
			continue
		}
		if absFileType(entry.Name()) == fileTypeAudio {
			markForeignBookDir(cleanRoot, cleanCat, audioDirs, foreignDirs)
			return true
		}
	}
	return false
}

// markForeignBookDir records the highest ancestor of dir below cleanRoot that
// does not hold any of the authorized book's audio files, so a nested multi-disc
// book (e.g. SubBook/cover.jpg + SubBook/Disc 1/ch01.mp3) excludes its root
// sidecars as well as its disc folder.
func markForeignBookDir(cleanRoot, dir string, audioDirs, foreignDirs map[string]bool) {
	if dir == cleanRoot || audioDirs[dir] {
		return
	}
	top := dir
	for {
		parent := filepath.Dir(top)
		if parent == top || parent == cleanRoot || audioDirs[parent] {
			break
		}
		top = parent
	}
	foreignDirs[top] = true
}

func withinAnyDir(dir string, parents map[string]bool) bool {
	for p := range parents {
		if dir == p || strings.HasPrefix(dir, p+string(filepath.Separator)) {
			return true
		}
	}
	return false
}

// buildLibraryFiles is the item's ABS libraryFiles: its audio files, then the
// folder's other files (cover images, ebooks, metadata) from listing, all in
// path order. Audio files not indexed as the book's parts are left out, so
// every audio library file is one of the book's audio files.
func buildLibraryFiles(root string, audioFiles []AudioFile, listing []folderEntry, addedAt int64) []LibraryFile {
	out := make([]LibraryFile, 0, len(audioFiles)+len(listing))
	for _, af := range audioFiles {
		out = append(out, LibraryFile{
			Ino: af.Ino, Metadata: af.Metadata, AddedAt: af.AddedAt, UpdatedAt: af.UpdatedAt, FileType: fileTypeAudio,
		})
	}
	for _, e := range listing {
		kind := absFileType(e.Path)
		if kind == fileTypeAudio {
			continue
		}
		out = append(out, LibraryFile{
			Ino: inoForPath(e.Path), Metadata: fileMetadataFor(root, e.Path, e.Size, e.ModTime),
			AddedAt: addedAt, UpdatedAt: addedAt, FileType: kind,
		})
	}
	sort.SliceStable(out, func(i, j int) bool { return out[i].Metadata.RelPath < out[j].Metadata.RelPath })
	return out
}

// sidecarCoverNames is the order in which the scanner picks a cover image
// from a book folder (findSidecarAudiobookCover).
var (
	sidecarCoverNames      = []string{"cover", "folder", "front", "poster", "thumbnail"}
	sidecarCoverExtensions = []string{".jpg", ".jpeg", ".png", ".webp", ".avif", ".gif", ".bmp"}
)

// sidecarCoverPath is the path of the image in the book folder the scanner
// would have taken as the cover, or "".
func sidecarCoverPath(root string, listing []folderEntry) string {
	byName := make(map[string]string, len(listing))
	for _, e := range listing {
		if filepath.Dir(e.Path) == filepath.Clean(root) {
			byName[strings.ToLower(filepath.Base(e.Path))] = e.Path
		}
	}
	for _, name := range sidecarCoverNames {
		for _, ext := range sidecarCoverExtensions {
			if p := byName[name+ext]; p != "" {
				return filepath.ToSlash(p)
			}
		}
	}
	return ""
}

// libraryRelPath is an item root's path relative to the library folder that
// holds it, and that folder; ok is false when no folder holds it.
func libraryRelPath(lib AudiobookLibrary, root string) (rel string, folder AudiobookLibraryFolder, ok bool) {
	clean := filepath.Clean(root)
	for _, f := range lib.Folders {
		base := filepath.Clean(f.Path)
		if clean == base || !strings.HasPrefix(clean, base+string(filepath.Separator)) {
			continue
		}
		if ok && len(base) <= len(filepath.Clean(folder.Path)) {
			continue
		}
		folder, ok = f, true
		rel = filepath.ToSlash(strings.TrimPrefix(clean, base+string(filepath.Separator)))
	}
	if !ok && root != "" {
		rel = path.Base(filepath.ToSlash(clean))
	}
	return rel, folder, ok
}
