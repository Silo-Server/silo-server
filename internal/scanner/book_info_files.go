package scanner

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"github.com/jackc/pgx/v5"

	"github.com/Silo-Server/silo-server/internal/bookid"
	"github.com/Silo-Server/silo-server/internal/catalog"
	"github.com/Silo-Server/silo-server/internal/fspath"
	"github.com/Silo-Server/silo-server/internal/models"
	"github.com/Silo-Server/silo-server/internal/titleutil"
)

// This file decides which info files describe a book, notices when they
// change, and stores what they gave (book_info_files).

const (
	// folderInfoJSON (Audiobookshelf) and folderInfoOPF (Calibre) describe the
	// one book in their folder.
	folderInfoJSON = "metadata.json"
	folderInfoOPF  = "metadata.opf"

	// bookInfoUnsettled is the fingerprint of info files that could not be
	// looked at. A readable file never has it, so the next scan reads them.
	bookInfoUnsettled = "unsettled"
)

// bookInfoListing maps a directory to the sorted names of the info files the
// walk saw in it, so finding a book's info files costs no directory read.
type bookInfoListing map[string][]string

// isBookInfoName reports whether a file name can be an info file's.
func isBookInfoName(name string) bool {
	return !SkippedFileName(name) &&
		(strings.EqualFold(filepath.Ext(name), ".opf") || strings.EqualFold(name, folderInfoJSON))
}

func (l bookInfoListing) add(dir string, names []string) {
	if len(names) > 0 {
		slices.Sort(names)
		l[dir] = names
	}
}

// bookInfoSource is where a book's info comes from: the info files that apply
// to it, most trusted first, and the work id tags in its folder or file name.
type bookInfoSource struct {
	paths  []string
	tagIDs map[string]string
	// unlisted: the folder could not be read, so its info files are unknown.
	unlisted bool
}

// newBookInfoSource finds the info files in dir, whose info file names are
// names, that apply to a book. ownNames are the names the book goes by there:
// a file "<own name>.opf" is about it alone and comes first. alone says the
// folder holds no other book, so its metadata.json and metadata.opf are about
// this one; the JSON wins, as in Audiobookshelf. tagged are the folder and file
// names whose tags count, most trusted first.
func newBookInfoSource(dir string, names, ownNames []string, alone bool, tagged ...string) bookInfoSource {
	var source bookInfoSource
	add := func(name string) {
		if path := filepath.Join(dir, name); name != "" && !slices.Contains(source.paths, path) {
			source.paths = append(source.paths, path)
		}
	}
	// Letter case counts where it can tell two books apart.
	find := func(want string) string {
		if _, ok := slices.BinarySearch(names, want); ok {
			return want
		}
		if alone {
			if i := slices.IndexFunc(names, func(name string) bool { return strings.EqualFold(name, want) }); i >= 0 {
				return names[i]
			}
		}
		return ""
	}
	if len(names) > 0 {
		for _, own := range ownNames {
			add(find(own + ".opf"))
		}
		if alone {
			add(find(folderInfoJSON))
			add(find(folderInfoOPF))
		}
	}
	for _, name := range tagged {
		_, ids := bookid.CutWorkTags(fspath.Display(name))
		source.tagIDs = fillWorkIDs(source.tagIDs, ids)
	}
	return source
}

// audiobookInfoSource is the info source of the audiobook rooted at root with
// the audio files parts. A book folder holds one book. A loose file in a
// library root shares its folder with other books, so only a file named after
// it counts.
func audiobookInfoSource(root string, parts []string, listing bookInfoListing) bookInfoSource {
	if len(parts) == 1 && parts[0] == root {
		dir, name := filepath.Dir(root), filepath.Base(root)
		return newBookInfoSource(dir, listing[dir], []string{strings.TrimSuffix(name, filepath.Ext(name))}, false, name)
	}
	ownNames, tagged := []string{filepath.Base(root)}, []string{filepath.Base(root)}
	if len(parts) == 1 {
		name := filepath.Base(parts[0])
		ownNames = []string{strings.TrimSuffix(name, filepath.Ext(name)), ownNames[0]}
		tagged = append(tagged, name)
	}
	return newBookInfoSource(root, listing[root], ownNames, true, tagged...)
}

// ebookInfoSource is the info source of an ebook file. alone says no other
// ebook shares its folder; a folder's tags then count too, below the file's.
func ebookInfoSource(filePath string, listing bookInfoListing, alone bool) bookInfoSource {
	dir := filepath.Dir(filePath)
	tagged := []string{filepath.Base(filePath)}
	if alone {
		tagged = append(tagged, filepath.Base(dir))
	}
	return newBookInfoSource(dir, listing[dir], []string{ebookTitleFromPath(filePath)}, alone, tagged...)
}

// ebookFolders tells which folders hold one ebook. The formats of one book
// ("Title.epub", "Title.mobi") share a name and count once.
type ebookFolders map[string]string

func newEbookFolders(files []string) ebookFolders {
	folders := make(ebookFolders)
	for _, file := range files {
		folders.add(file)
	}
	return folders
}

func (f ebookFolders) add(file string) {
	dir, name := filepath.Dir(file), strings.ToLower(ebookTitleFromPath(file))
	if known, ok := f[dir]; ok && known != name {
		name = "" // no file has an empty name, so no book is alone here
	}
	f[dir] = name
}

func (f ebookFolders) alone(file string) bool {
	return f[filepath.Dir(file)] == strings.ToLower(ebookTitleFromPath(file))
}

// listedEbookInfoSource is ebookInfoSource for a scan of one file, which
// walked nothing: it reads the file's folder once, under the ignore files a
// library walk obeys there, so both scans find the same info files.
func listedEbookInfoSource(ctx context.Context, filePath string, libraryRoots []string) bookInfoSource {
	dir := filepath.Dir(filePath)
	var rules []ignoreRules
	var entries []os.DirEntry
	listed := false
	_, _, err := ancestorIgnoreRules(filePath, libraryRoots, fspath.ReadDir, true, func(parent string, parentRules []ignoreRules, parentEntries []os.DirEntry) bool {
		if parent == dir {
			rules, entries, listed = parentRules, parentEntries, true
		}
		return false
	})
	if err == nil && !listed {
		entries, err = fspath.ReadDir(dir)
	}
	if err != nil {
		slog.WarnContext(ctx, "ebook scan: folder could not be listed; keeping what its info files last said", "component", "scanner",
			"path", filePath, "error", err)
		source := ebookInfoSource(filePath, nil, false)
		source.unlisted = true
		return source
	}
	folders := newEbookFolders([]string{filePath})
	var names []string
	for _, entry := range entries {
		path := filepath.Join(dir, entry.Name())
		if entry.IsDir() || ignoreRulesMatch(rules, path, false) {
			continue
		}
		if SupportsEbookFile(path) {
			folders.add(path)
		} else if isBookInfoName(entry.Name()) {
			names = append(names, entry.Name())
		}
	}
	listing := make(bookInfoListing)
	listing.add(dir, names)
	return ebookInfoSource(filePath, listing, folders.alone(filePath))
}

// fingerprint identifies the source as it is on disk: the names, sizes and
// modification times of its info files and the tags' ids. It is "" for a book
// that has neither. It costs one lstat per info file.
func (s bookInfoSource) fingerprint() string {
	digest := sha256.New()
	found := false
	for _, path := range s.paths {
		info, err := fspath.Lstat(path)
		if errors.Is(err, os.ErrNotExist) {
			continue
		}
		if err != nil {
			return bookInfoUnsettled
		}
		found = true
		_, _ = fmt.Fprintf(digest, "%q %d %d %s\n", filepath.Base(path), info.Size(),
			normalizeFileModifiedAt(info.ModTime()).UnixMicro(), info.Mode().Type())
	}
	for _, key := range []string{bookid.KeyOpenLibraryWork, bookid.KeyHardcover} {
		if id := s.tagIDs[key]; id != "" {
			found = true
			_, _ = fmt.Fprintf(digest, "%s=%s\n", key, id)
		}
	}
	if !found {
		return ""
	}
	return hex.EncodeToString(digest.Sum(nil))
}

// unchanged reports whether the source is as it was when stored, a stored
// fingerprint or "" for none, was recorded.
func (s bookInfoSource) unchanged(stored string) bool {
	return s.unlisted || s.fingerprint() == stored
}

// bookInfoRead is one read of a book's info source.
type bookInfoRead struct {
	info        bookInfo
	tagIDs      map[string]string
	fingerprint string
}

// read reads the info files. One that is broken, too large or a symlink is
// logged and ignored. One that cannot be read now is no evidence that its
// values are gone: what stored holds from the last read stands, and the next
// scan reads the files again.
func (s bookInfoSource) read(ctx context.Context, stored *storedBookInfo) bookInfoRead {
	// Taken first, so a file edited during the read counts as changed.
	read := bookInfoRead{tagIDs: s.tagIDs, fingerprint: s.fingerprint()}
	if s.unlisted {
		read.fingerprint = bookInfoUnsettled
		if stored != nil {
			read.info, read.tagIDs = stored.info, stored.workIDs
		}
		return read
	}
	for _, path := range s.paths {
		info, err := readBookInfoFile(path)
		switch {
		case err == nil:
			read.info.fill(info)
		case isBookInfoUnreadable(err):
			slog.WarnContext(ctx, "book scan: info file could not be read; keeping what it last said", "component", "scanner",
				"path", path, "error", err)
			read.fingerprint = bookInfoUnsettled
			if stored != nil {
				read.info = stored.info
			}
			return read
		case errors.Is(err, errBookInfoRejected):
			slog.WarnContext(ctx, "book scan: info file ignored", "component", "scanner", "path", path, "error", err)
		}
	}
	return read
}

// storedBookInfo is a book's book_info_files row.
type storedBookInfo struct {
	fingerprint string
	info        bookInfo
	tags        *bookInfo // what an audiobook's tags said; nil for an ebook
	workIDs     map[string]string
}

// loadBookInfo returns what the last read of the book rooted at root stored,
// or nil for a book without info files or tags. A nil repository stores none.
func (r *FileRepository) loadBookInfo(ctx context.Context, folderID int, root string) (*storedBookInfo, error) {
	if r == nil {
		return nil, nil
	}
	var stored storedBookInfo
	var info, tags, workIDs []byte
	err := r.pool.QueryRow(ctx, `
		SELECT fingerprint, info, tags, work_ids FROM book_info_files
		WHERE media_folder_id = $1 AND root_path = $2
	`, folderID, root).Scan(&stored.fingerprint, &info, &tags, &workIDs)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("load book info: %w", err)
	}
	if err := errors.Join(json.Unmarshal(info, &stored.info), json.Unmarshal(workIDs, &stored.workIDs)); err != nil {
		return nil, fmt.Errorf("decode book info: %w", err)
	}
	if tags != nil {
		if err := json.Unmarshal(tags, &stored.tags); err != nil {
			return nil, fmt.Errorf("decode audiobook tags: %w", err)
		}
	}
	return &stored, nil
}

// storeBookInfoTx records a read of the book rooted at root and sets the work
// id claims of contentID to what its files now name. workIDs are the ids of
// this book's files, tags what an audiobook's tags said and isbn the
// ISBN its files give. The caller has
// written the book's file rows and holds the item's row lock.
func storeBookInfoTx(ctx context.Context, tx pgx.Tx, folderID int, root, contentID string, read bookInfoRead, workIDs map[string]string, tags *bookInfo, isbn string) error {
	if read.fingerprint == "" && len(workIDs) == 0 && isbn == "" {
		if _, err := tx.Exec(ctx, `DELETE FROM book_info_files WHERE media_folder_id = $1 AND root_path = $2`, folderID, root); err != nil {
			return fmt.Errorf("clear book info: %w", err)
		}
		return catalog.SyncFileWorkClaimsTx(ctx, tx, contentID)
	}
	if workIDs == nil {
		workIDs = map[string]string{}
	}
	if _, err := tx.Exec(ctx, `
		INSERT INTO book_info_files (media_folder_id, root_path, content_id, fingerprint, info, tags, work_ids, isbn, updated_at)
		VALUES ($1, $2, $3, $4, $5, $6, $7, NULLIF($8, ''), clock_timestamp())
		ON CONFLICT (media_folder_id, root_path) DO UPDATE SET
			content_id = EXCLUDED.content_id, fingerprint = EXCLUDED.fingerprint, info = EXCLUDED.info,
			tags = EXCLUDED.tags, work_ids = EXCLUDED.work_ids, isbn = EXCLUDED.isbn, updated_at = EXCLUDED.updated_at
	`, folderID, root, contentID, read.fingerprint, read.info, tags, workIDs, isbn); err != nil {
		return fmt.Errorf("store book info: %w", err)
	}
	return catalog.SyncFileWorkClaimsTx(ctx, tx, contentID)
}

// dropWorkClaimsOfMissingFiles takes back the work ids that only a file now
// missing named, on items that still have another file. Renaming a tagged
// folder leaves its old path's id on the item until the old path is marked
// missing, which happens after the new one was read. It also deletes the info
// rows of paths that hold no file row any more. Failures are logged: the next
// scan tries again.
func (s *Scanner) dropWorkClaimsOfMissingFiles(ctx context.Context, folderID int) {
	pool := s.fileRepo.Pool()
	_, orphanErr := pool.Exec(ctx, `
		DELETE FROM book_info_files b
		WHERE b.media_folder_id = $1 AND b.work_ids = '{}'::jsonb AND NOT EXISTS (
			SELECT 1 FROM media_files mf
			WHERE mf.media_folder_id = b.media_folder_id AND mf.observed_root_path = b.root_path)
	`, folderID)
	rows, err := pool.Query(ctx, `
		SELECT DISTINCT b.content_id
		FROM book_info_files b
		WHERE b.media_folder_id = $1 AND b.work_ids <> '{}'::jsonb
		  AND NOT EXISTS (
			SELECT 1 FROM media_files mf
			WHERE mf.media_folder_id = b.media_folder_id AND mf.observed_root_path = b.root_path
			  AND mf.content_id = b.content_id AND mf.missing_since IS NULL)
		  AND EXISTS (SELECT 1 FROM media_files mf WHERE mf.content_id = b.content_id AND mf.missing_since IS NULL)
	`, folderID)
	var contentIDs []string
	if err == nil {
		contentIDs, err = pgx.CollectRows(rows, pgx.RowTo[string])
	}
	for _, contentID := range contentIDs {
		err = errors.Join(err, pgx.BeginFunc(ctx, pool, func(tx pgx.Tx) error {
			if _, err := tx.Exec(ctx, `SELECT 1 FROM media_items WHERE content_id = $1 FOR UPDATE`, contentID); err != nil {
				return err
			}
			// A row whose files are gone for good has nothing left to say.
			if _, err := tx.Exec(ctx, `
				DELETE FROM book_info_files b
				WHERE b.content_id = $1 AND NOT EXISTS (
					SELECT 1 FROM media_files mf
					WHERE mf.media_folder_id = b.media_folder_id AND mf.observed_root_path = b.root_path)
			`, contentID); err != nil {
				return err
			}
			return catalog.SyncFileWorkClaimsTx(ctx, tx, contentID)
		}))
	}
	if err = errors.Join(orphanErr, err); err != nil {
		slog.WarnContext(ctx, "book scan: clearing work ids of missing files failed", "component", "scanner",
			"folder_id", folderID, "error", err)
	}
}

// applyBookInfoToItem gives an item without a provider match the values its
// info files supply, over what an earlier read stored, and takes back the ones
// they supplied at the last read (previous) and no longer do, so the caller
// fills them from the tags again. A field an admin locked stays as it is.
func applyBookInfoToItem(item *models.MediaItem, info, previous *bookInfo) {
	locked := func(field int) bool { return slices.Contains(item.LockedFields, field) }
	replace := func(field *string, value, before string) {
		if value != "" {
			*field = value
		} else if before != "" && *field == before {
			*field = ""
		}
	}
	replaceList := func(field *[]string, values, before []string) {
		if len(values) > 0 {
			*field = slices.Clone(values)
			return
		}
		*field = slices.DeleteFunc(slices.Clone(*field), func(value string) bool { return slices.Contains(before, value) })
	}
	single := func(value string) []string {
		if value == "" {
			return nil
		}
		return []string{value}
	}
	// A default sort title follows the title it was derived from.
	if !locked(lockedFieldName) && info.Title+previous.Title != "" && titleutil.IsDefaultSortTitle(item.SortTitle) {
		item.SortTitle = ""
	}
	if !locked(lockedFieldOverview) {
		replace(&item.Overview, info.Description, previous.Description)
	}
	if !locked(lockedFieldLanguage) {
		replace(&item.OriginalLanguage, info.Language, previous.Language)
	}
	if !locked(lockedFieldGenres) && len(info.Genres)+len(previous.Genres) > 0 {
		replaceList(&item.Genres, info.Genres, previous.Genres)
	}
	if !locked(lockedFieldStudios) && info.Publisher+previous.Publisher != "" {
		replaceList(&item.Studios, single(info.Publisher), single(previous.Publisher))
	}
	if !locked(lockedFieldReleaseDates) {
		stored := ""
		if item.ReleaseDate != nil {
			stored, _, _ = strings.Cut(*item.ReleaseDate, "T")
		}
		if info.Date != "" || previous.Date != "" && stored == normalizeReleaseDateForSQL(previous.Date) {
			item.ReleaseDate = nil
		}
		if info.Year != 0 || previous.Year != 0 && item.Year == previous.Year {
			item.Year = info.Year
		}
	}
}
