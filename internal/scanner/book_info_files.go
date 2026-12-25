package scanner

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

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
)

// bookInfoListing maps a directory to the sorted names of the info files the
// walk saw in it, so finding a book's info files costs no directory read.
type bookInfoListing map[string][]string

// IsBookInfoFile reports whether path names a file that describes a book
// beside it: an OPF document (<book name>.opf or Calibre's metadata.opf) or
// Audiobookshelf's metadata.json. No other JSON file is one.
func IsBookInfoFile(path string) bool {
	return !SkippedFileName(path) &&
		(strings.EqualFold(filepath.Ext(path), ".opf") || strings.EqualFold(filepath.Base(path), folderInfoJSON))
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
	paths []string
	// own is the one of paths named after the book, "" for none. The others
	// describe the folder.
	own    string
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
	add := func(name string) (path string) {
		if name == "" {
			return ""
		}
		if path = filepath.Join(dir, name); !slices.Contains(source.paths, path) {
			source.paths = append(source.paths, path)
		}
		return path
	}
	find := func(want string) string {
		if _, ok := slices.BinarySearch(names, want); ok {
			return want
		}
		if !alone {
			return ""
		}
		// Another letter case will do when only one book and one file can be meant.
		found := ""
		for _, name := range names {
			if !strings.EqualFold(name, want) {
				continue
			}
			if found != "" {
				return ""
			}
			found = name
		}
		return found
	}
	for _, own := range ownNames {
		if path := add(find(own + ".opf")); source.own == "" {
			source.own = path
		}
	}
	if alone {
		add(find(folderInfoJSON))
		add(find(folderInfoOPF))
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

// ebookFolders maps each folder to the name of the one ebook in it, "" when it
// holds several. The formats of one book ("Title.epub", "Title.mobi") share a
// name, letter case included: names that differ in case are two books. A companion
// (markCompanionPDFs) is none of them until the library has it at that path.
type ebookFolders map[string]string

func newEbookFolders(files []string, companions map[string]bool) ebookFolders {
	folders := make(ebookFolders)
	for _, file := range files {
		if _, companion := companions[file]; companion {
			continue
		}
		dir, name := filepath.Dir(file), ebookTitleFromPath(file)
		if known, ok := folders[dir]; ok && known != name {
			name = ""
		}
		folders[dir] = name
	}
	return folders
}

func (f ebookFolders) alone(file string) bool {
	name := ebookTitleFromPath(file)
	known, ok := f[filepath.Dir(file)]
	return name != "" && (!ok || known == name)
}

// listedEbookInfoSources is ebookInfoSource for a scan of one file, which walked
// nothing: it reads the file's folder once, under the ignore files a library walk
// obeys there, so both scans find the same info files. When one other book is in
// the folder, it returns the source of that book's files too: that book may have
// been alone until now, with the folder's info files taken to be about it.
// companions is markCompanionPDFs.
func listedEbookInfoSources(ctx context.Context, filePath string, libraryRoots []string, companions func(files []string) (map[string]bool, error)) map[string]bookInfoSource {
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
		slog.WarnContext(ctx, "ebook scan: folder could not be listed, so its info files are unknown", "component", "scanner",
			"path", filePath, "error", err)
		source := ebookInfoSource(filePath, nil, false)
		source.unlisted = true
		return map[string]bookInfoSource{filePath: source}
	}
	var files, names []string
	for _, entry := range entries {
		path := filepath.Join(dir, entry.Name())
		if entry.IsDir() || path == filePath || ignoreRulesMatch(rules, path, false) {
			continue
		}
		if SupportsEbookFile(path) {
			files = append(files, path)
		} else if IsBookInfoFile(entry.Name()) {
			names = append(names, entry.Name())
		}
	}
	listing := make(bookInfoListing)
	listing.add(dir, names)
	files = append(files, filePath)
	marked, err := companions(files)
	if err != nil {
		slog.WarnContext(ctx, "ebook scan: could not tell the books in a folder apart", "component", "scanner", "path", filePath, "error", err)
	}
	sources := map[string]bookInfoSource{filePath: ebookInfoSource(filePath, listing, newEbookFolders(files, marked).alone(filePath))}
	books := slices.DeleteFunc(files, func(file string) bool {
		_, companion := marked[file]
		return companion
	})
	titles := make(map[string]bool)
	for _, book := range books {
		titles[ebookTitleFromPath(book)] = true
	}
	if len(titles) == 2 && slices.Contains(books, filePath) {
		for _, book := range books {
			sources[book] = ebookInfoSource(book, listing, false)
		}
	}
	return sources
}

// unreadableMark separates a fingerprint from the names of the info files that
// could not be read. No file name holds it.
const unreadableMark = "/"

// digest identifies the source as it is on disk: the names, sizes and
// modification times of its info files and the tags' ids. It is "" for a book
// that has neither. It costs one lstat per info file.
func (s bookInfoSource) digest() string {
	digest := sha256.New()
	found := false
	for _, path := range s.paths {
		info, err := fspath.Lstat(path)
		if errors.Is(err, os.ErrNotExist) {
			continue
		}
		found = true
		if err != nil {
			_, _ = fmt.Fprintf(digest, "%q\n", filepath.Base(path))
			continue
		}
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

// unchanged reports whether the source is as it was when fingerprint, "" for
// none, was stored. Info files that could not be read then are tried again.
func (s bookInfoSource) unchanged(fingerprint string) bool {
	if s.unlisted {
		return true
	}
	digest, unreadable, retry := strings.Cut(fingerprint, unreadableMark)
	if s.digest() != digest {
		return false
	}
	if !retry {
		return true
	}
	var still []string
	for _, path := range s.paths {
		file, err := openBookInfoFile(path)
		if err == nil {
			_ = file.Close()
		} else if isBookInfoUnreadable(err) {
			still = append(still, filepath.Base(path))
		}
	}
	return strings.Join(still, unreadableMark) == unreadable
}

// bookInfoRead is what a book's info source said at one read. The last one
// applied to the item is stored as book_info_files.info, its fingerprint beside it.
type bookInfoRead struct {
	Files       []readInfoFile    `json:"files,omitempty"` // most trusted first
	TagIDs      map[string]string `json:"tag_ids,omitempty"`
	fingerprint string
}

type readInfoFile struct {
	Name string   `json:"name"`
	Info bookInfo `json:"info"`
	// NeverRead is set while the file was not usable at any read of the book.
	NeverRead  bool `json:"never_read,omitempty"`
	unreadable bool // could not be read now, so it is tried again
}

// ownInfoName stands for the name of the OPF file named after the book, which
// changes with the book's. No file has it.
const ownInfoName = "/own"

// read reads the info files. One that cannot be read now, or is broken, too large
// or a symlink, is logged and is no evidence that its values are gone: what it
// said at last, the last read of the book, stands, and without that it says nothing.
// Another program may be halfway through writing it. When the folder could not be
// listed, all of last stands.
func (s bookInfoSource) read(ctx context.Context, last *storedBookInfo) bookInfoRead {
	if s.unlisted && last != nil {
		return last.bookInfoRead
	}
	read := bookInfoRead{TagIDs: s.tagIDs}
	// Taken first, so a file edited during the read counts as changed.
	read.fingerprint = s.digest()
	for _, path := range s.paths {
		file := readInfoFile{Name: filepath.Base(path)}
		if path == s.own {
			file.Name = ownInfoName
		}
		var err error
		file.Info, err = readBookInfoFile(path)
		if err != nil {
			var before readInfoFile
			known := false
			if last != nil {
				before, known = last.file(file.Name)
			}
			file.Info, file.NeverRead = before.Info, !known || before.NeverRead
		}
		switch {
		case errors.Is(err, os.ErrNotExist): // gone since the folder was listed
			continue
		case isBookInfoUnreadable(err):
			slog.WarnContext(ctx, "book scan: info file could not be read; keeping what it last said", "component", "scanner",
				"path", path, "error", err)
			file.unreadable = true
			read.fingerprint += unreadableMark + filepath.Base(path)
		case err != nil:
			slog.WarnContext(ctx, "book scan: info file not usable; keeping what it last said, if anything", "component", "scanner",
				"path", path, "error", err)
		}
		read.Files = append(read.Files, file)
	}
	return read
}

// file returns the read of the info file name.
func (r bookInfoRead) file(name string) (file readInfoFile, ok bool) {
	if i := slices.IndexFunc(r.Files, func(file readInfoFile) bool { return file.Name == name }); i >= 0 {
		return r.Files[i], true
	}
	return readInfoFile{}, false
}

// merged is what the info files say together. A field comes from the most
// trusted file that gives it.
func (r bookInfoRead) merged() bookInfo {
	var info bookInfo
	for _, file := range r.Files {
		info.fill(file.Info)
	}
	return info
}

// storedBookInfo is the last read of a book that was applied to its item.
type storedBookInfo struct {
	bookInfoRead
	root      string // where the book was
	updatedAt time.Time
	tags      *bookInfo // what an audiobook's tags said; nil for an ebook
	applied   bookInfo  // what all its files said: info files over tags over path
}

// before is what the last read gave the item, or nil without one.
func (s *storedBookInfo) before() *bookInfo {
	if s == nil {
		return nil
	}
	return &s.applied
}

// loadBookInfo returns the last applied read of the book rooted at root that wrote
// to the item contentID, or nil when this table has none, as for a book an earlier
// build indexed.
func loadBookInfo(ctx context.Context, q fileQueryer, folderID int, contentID, root string) (*storedBookInfo, error) {
	var stored storedBookInfo
	err := q.QueryRow(ctx, `
		SELECT root_path, updated_at, fingerprint, info, tags, applied FROM book_info_files
		WHERE media_folder_id = $1 AND content_id = $2 AND root_path = $3 AND info IS NOT NULL
	`, folderID, contentID, root).Scan(&stored.root, &stored.updatedAt, &stored.fingerprint, &stored.bookInfoRead, &stored.tags, &stored.applied)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("load book info: %w", err)
	}
	return &stored, nil
}

// lockBookInfoTx makes reads of the book rooted at root, on any server, publish
// one after another. Each publishes its item, files and book_info_files row in
// one transaction, so the row always describes what is stored: when it does not
// match the disk, the next scan reads the book again.
//
// A transaction that publishes a book takes its locks in this order: this one,
// the file rows (lockBookFilesTx), the item. An admin's edit or merge takes file
// rows and then items too.
func lockBookInfoTx(ctx context.Context, tx pgx.Tx, folderID int, root string) error {
	if _, err := tx.Exec(ctx, `SELECT pg_advisory_xact_lock(hashtextextended($1, 0))`, fmt.Sprintf("book-info:%d:%s", folderID, root)); err != nil {
		return fmt.Errorf("lock book info: %w", err)
	}
	return nil
}

// lockBookFilesTx locks the file rows of the item contentID, "" for none, and
// those at paths, in id order.
func lockBookFilesTx(ctx context.Context, tx pgx.Tx, contentID string, paths ...string) error {
	if _, err := tx.Exec(ctx, `SELECT 1 FROM media_files WHERE content_id = NULLIF($1, '') OR file_path = ANY($2) ORDER BY id FOR NO KEY UPDATE`,
		contentID, paths); err != nil {
		return fmt.Errorf("lock book files: %w", err)
	}
	return nil
}

// storeBookInfoTx records a read of the book rooted at root as applied to
// contentID in the place of last, the one before, sets the item's work id claims
// to what its files now name, and records that its book has to follow. applied is what this book's files say together, tags
// what an audiobook's tags said. The caller holds the locks lockBookInfoTx names and
// has written the file rows.
func storeBookInfoTx(ctx context.Context, tx pgx.Tx, folderID int, root, contentID string, last *storedBookInfo, read bookInfoRead, applied bookInfo, tags *bookInfo) error {
	if last != nil && last.root != root {
		if _, err := tx.Exec(ctx, `DELETE FROM book_info_files WHERE media_folder_id = $1 AND root_path = $2 AND content_id = $3`, folderID, last.root, contentID); err != nil {
			return fmt.Errorf("replace book info of %s: %w", last.root, err)
		}
	}
	workIDs := applied.WorkIDs
	if workIDs == nil {
		workIDs = map[string]string{}
	}
	if _, err := tx.Exec(ctx, `
		INSERT INTO book_info_files (media_folder_id, root_path, content_id, fingerprint, info, tags, applied, isbn, work_ids, updated_at)
		VALUES ($1, $2, $3, $4, $5, $6, $7, NULLIF($8, ''), $9, clock_timestamp())
		ON CONFLICT (media_folder_id, root_path) DO UPDATE SET
			content_id = EXCLUDED.content_id, fingerprint = EXCLUDED.fingerprint, info = EXCLUDED.info, tags = EXCLUDED.tags,
			applied = EXCLUDED.applied, isbn = EXCLUDED.isbn, work_ids = EXCLUDED.work_ids, updated_at = EXCLUDED.updated_at
	`, folderID, root, contentID, read.fingerprint, read, tags, applied, applied.ISBN, workIDs); err != nil {
		return fmt.Errorf("store book info: %w", err)
	}
	if err := catalog.SyncFileWorkClaimsTx(ctx, tx, contentID); err != nil {
		return err
	}
	return catalog.ExpectBookLinkTx(ctx, tx, contentID)
}

// bookInfoUnread reports whether a book that has an item, but no applied read, has an
// info file that cannot be used, or that nobody could list. What the item shows may
// come from that file, so reading the book without it would lose that, and nothing is
// written to the item. The try is recorded: later scans only look at the file again.
func (r *FileRepository) bookInfoUnread(ctx context.Context, folderID int, root, contentID string, source bookInfoSource) (bool, error) {
	read := source.read(ctx, nil)
	if source.unlisted || !slices.ContainsFunc(read.Files, func(file readInfoFile) bool { return file.NeverRead }) {
		return source.unlisted, nil
	}
	if _, err := r.pool.Exec(ctx, `
		INSERT INTO book_info_files (media_folder_id, root_path, content_id, fingerprint) VALUES ($1, $2, $3, $4)
		ON CONFLICT (media_folder_id, root_path) DO UPDATE SET content_id = EXCLUDED.content_id, fingerprint = EXCLUDED.fingerprint
		WHERE book_info_files.info IS NULL
		  AND (book_info_files.content_id, book_info_files.fingerprint) IS DISTINCT FROM (EXCLUDED.content_id, EXCLUDED.fingerprint)
	`, folderID, root, contentID, read.fingerprint); err != nil {
		return true, fmt.Errorf("record book info try: %w", err)
	}
	return true, nil
}

// bookFilesOfSizeSQL names the book files of the size $1 mf. A lookup by size runs
// once per new book, so its plan must not depend on statistics: when they do not
// know the library yet, PostgreSQL prefers an index on media_folder_id and reads the
// whole library each time. With the library named outside, only
// idx_media_files_book_size serves.
const bookFilesOfSizeSQL = `
	WITH mf AS MATERIALIZED (
		SELECT id, content_id, media_folder_id, file_path, file_modified_at, container, base_type,
			content_group_key, group_key_version, created_at, updated_at, missing_since
		FROM media_files
		WHERE base_type IN ('audiobook', 'ebook') AND file_size = $1
	)`

// otherWorkWhere is true when the files of the item contentIDExpr name another
// work than idsExpr, a JSON object of work ids by key, does. Such an item is
// another book, however alike the details are.
func otherWorkWhere(contentIDExpr, idsExpr string) string {
	return `EXISTS (SELECT 1 FROM media_item_work_ids other_work
		WHERE other_work.content_id = ` + contentIDExpr + ` AND other_work.source = '` + bookid.SourceFile + `'
		  AND other_work.provider_id <> ` + idsExpr + `::jsonb ->> other_work.provider)`
}

// dropMissingBookInfo takes back the work ids and the ISBN that only files now
// gone gave the library's books, while a book has another file. The files may be
// missing, as the old path of a renamed folder is once the new one was read. The rest
// of their last read stays for when they turn up. After
// a full scan it also looks for work ids no file backs, as those of a library
// deleted since. Failures are logged: the next scan tries again.
func (s *Scanner) dropMissingBookInfo(ctx context.Context, folderID int, scope *catalog.BookCleanupScope) {
	pool := s.fileRepo.Pool()
	query := `
		SELECT mf.content_id FROM media_files mf
		JOIN book_info_files b ON b.media_folder_id = mf.media_folder_id AND b.root_path = mf.observed_root_path AND b.content_id = mf.content_id
		WHERE mf.media_folder_id = $1 AND mf.missing_since IS NOT NULL AND ($2 = '' OR mf.file_path = $2)
		  AND (b.isbn IS NOT NULL OR b.work_ids <> '{}') AND NOT ` + presentBookInfoWhere + `
		  AND EXISTS (SELECT 1 FROM media_files other WHERE other.content_id = mf.content_id AND other.missing_since IS NULL)`
	if scope.Full {
		query += `
		UNION
		SELECT w.content_id FROM media_item_work_ids w
		WHERE w.source = 'file'
		  AND EXISTS (SELECT 1 FROM media_files mf WHERE mf.content_id = w.content_id AND mf.media_folder_id = $1 AND mf.missing_since IS NULL)
		  AND NOT EXISTS (SELECT 1 FROM book_info_files b
			WHERE b.content_id = w.content_id AND b.work_ids ->> w.provider = w.provider_id AND ` + presentBookInfoWhere + `)`
	}
	rows, err := pool.Query(ctx, query, folderID, scope.ExactPath)
	var contentIDs []string
	if err == nil {
		contentIDs, err = pgx.CollectRows(rows, pgx.RowTo[string])
	}
	for _, contentID := range contentIDs {
		dropErr := pgx.BeginFunc(ctx, pool, func(tx pgx.Tx) error {
			var ebook, matched bool
			if err := tx.QueryRow(ctx, `SELECT type = 'ebook', lower(btrim(COALESCE(status, ''))) = 'matched' FROM media_items WHERE content_id = $1 FOR UPDATE`,
				contentID).Scan(&ebook, &matched); err != nil {
				return err
			}
			rows, err := tx.Query(ctx, `
				WITH gone AS (SELECT media_folder_id, root_path, isbn FROM book_info_files b
					WHERE b.content_id = $1 AND (b.isbn IS NOT NULL OR b.work_ids <> '{}') AND NOT `+presentBookInfoWhere+`)
				UPDATE book_info_files b SET isbn = NULL, work_ids = '{}' FROM gone
				WHERE b.media_folder_id = gone.media_folder_id AND b.root_path = gone.root_path
				  AND b.content_id = $1 -- another book may have taken the place meanwhile
				RETURNING COALESCE(gone.isbn, '')`, contentID)
			if err != nil {
				return err
			}
			gone, err := pgx.CollectRows(rows, pgx.RowTo[string])
			if err != nil {
				return err
			}
			if ebook {
				if err := syncEbookISBNTx(ctx, tx, contentID, matched, gone...); err != nil {
					return err
				}
			}
			if err := catalog.SyncFileWorkClaimsTx(ctx, tx, contentID); err != nil {
				return err
			}
			return catalog.ExpectBookLinkTx(ctx, tx, contentID)
		})
		if dropErr == nil {
			// The dropped ids may be what tied it to its book.
			s.autoLinkLiteraryWork(ctx, contentID)
		}
		err = errors.Join(err, dropErr)
	}
	if err != nil {
		slog.WarnContext(ctx, "book scan: clearing ids of missing files failed", "component", "scanner",
			"folder_id", folderID, "error", err)
	}
}

// presentBookInfoWhere is true when the files that gave the book_info_files row
// b are present.
const presentBookInfoWhere = `EXISTS (SELECT 1 FROM media_files present
	WHERE present.media_folder_id = b.media_folder_id AND present.observed_root_path = b.root_path
	  AND present.content_id = b.content_id AND present.missing_since IS NULL)`

// syncEbookISBNTx sets an ebook's ISBN to the one its present files give, the one
// read last when they differ. gave are ISBNs its files gave before. The caller
// holds the item's row lock.
func syncEbookISBNTx(ctx context.Context, tx pgx.Tx, contentID string, matched bool, gave ...string) error {
	var isbn string
	// A file an earlier build indexed has its ISBN only in its group key.
	err := tx.QueryRow(ctx, `
		SELECT isbn FROM (
			SELECT b.isbn, b.updated_at FROM book_info_files b WHERE b.content_id = $1 AND b.isbn IS NOT NULL AND `+presentBookInfoWhere+`
			UNION ALL
			SELECT substr(mf.content_group_key, length($2) + 1), '-infinity' FROM media_files mf
			WHERE mf.content_id = $1 AND mf.missing_since IS NULL AND starts_with(mf.content_group_key, $2)
		) given ORDER BY updated_at DESC LIMIT 1
	`, contentID, ebookISBNKeyPrefix).Scan(&isbn)
	if err != nil && !errors.Is(err, pgx.ErrNoRows) {
		return fmt.Errorf("read ISBN of the files of %s: %w", contentID, err)
	}
	return setBookFileIDTx(ctx, tx, contentID, "ebook", bookid.ISBNProvider, isbn, matched, gave...)
}

// setBookFileIDTx stores the ASIN or ISBN a book's files give now, "" for none.
// On a matched book it only fills a missing one. On an unmatched book it takes the
// place of the ones the files gave before, and of any ISBN of an ebook. The
// superseded ID goes even when another item of the type holds value and this
// book ends without: it would go on steering the match. An ID the files never
// gave is someone else's and stays.
func setBookFileIDTx(ctx context.Context, tx pgx.Tx, contentID, itemType, provider, value string, matched bool, gave ...string) error {
	if !matched {
		if _, err := tx.Exec(ctx, `
			DELETE FROM media_item_provider_ids
			WHERE content_id = $1 AND provider = $2 AND provider_id <> $3 AND (provider_id = ANY($4) OR $5)
		`, contentID, provider, value, gave, itemType == "ebook" && value != ""); err != nil {
			return fmt.Errorf("withdraw %s of %s: %w", provider, contentID, err)
		}
	}
	if value == "" {
		return nil
	}
	if _, err := tx.Exec(ctx, `
		INSERT INTO media_item_provider_ids (content_id, provider, provider_id, item_type) VALUES ($1, $2, $3, $4)
		ON CONFLICT DO NOTHING
	`, contentID, provider, value, itemType); err != nil {
		return fmt.Errorf("store %s of %s: %w", provider, contentID, err)
	}
	return nil
}

// resolveBookPeople finds or creates the person behind each credit. A person row
// nobody is credited with is harmless, so callers do it before their transaction.
func (s *Scanner) resolveBookPeople(ctx context.Context, credits []audiobookCredit) ([]models.ItemPerson, error) {
	people := make([]models.ItemPerson, 0, len(credits))
	for i, c := range credits {
		id, err := s.personRepo.FindOrCreate(ctx, models.Person{Name: c.Name})
		if err != nil {
			return nil, fmt.Errorf("find-or-create person %q: %w", c.Name, err)
		}
		people = append(people, models.ItemPerson{Person: models.Person{ID: id, Name: c.Name}, Kind: c.Kind, SortOrder: i})
	}
	return people, nil
}

// writeBookCreditsTx stores the authors and narrators a book's files credit. On a
// book without a match each kind follows filesChange; before is what the files
// said at the last read, or nil, and then people that differ from the stored
// credits replace them, and files that credit nobody leave them, but for a
// placeholder an earlier build took for an author. On a matched book people only
// add a kind it has no credit for. A lock in locks on the item keeps its credits.
// The caller holds the item's row lock.
func (s *Scanner) writeBookCreditsTx(ctx context.Context, tx pgx.Tx, contentID string, people []models.ItemPerson, before *bookInfo, matched bool, locks ...int) error {
	var locked bool
	if err := tx.QueryRow(ctx, `SELECT COALESCE(locked_fields, '{}'::integer[]) && $2::integer[] FROM media_items WHERE content_id = $1`,
		contentID, locks).Scan(&locked); err != nil {
		return fmt.Errorf("read field locks of %s: %w", contentID, err)
	}
	if locked {
		return nil
	}
	credits, err := bookCredits(ctx, tx, []string{contentID})
	if err != nil {
		return fmt.Errorf("read credits of %s: %w", contentID, err)
	}
	stored := credits[contentID]
	// Names compare without regard to case or order.
	key := func(names []string) string {
		names = strings.Split(strings.ToLower(strings.Join(names, "\x00")), "\x00")
		slices.Sort(names)
		return strings.Join(names, "\x00")
	}
	named := func(people []models.ItemPerson, kind models.PersonKind) string {
		var names []string
		for _, p := range people {
			if p.Kind == kind {
				names = append(names, p.Name)
			}
		}
		return key(names)
	}
	if before == nil && len(people) == 0 && slices.ContainsFunc(stored, func(p models.ItemPerson) bool { return !isCalibreUnknown(p.Name) }) {
		return nil
	}
	var kinds []models.PersonKind
	for _, kind := range []models.PersonKind{models.PersonKindAuthor, models.PersonKindNarrator} {
		now, shown := named(people, kind), named(stored, kind)
		write := now != shown
		switch {
		case matched:
			write = now != "" && shown == ""
		case before != nil:
			said := before.Authors
			if kind == models.PersonKindNarrator {
				said = before.Narrators
			}
			write = filesChange(now, key(said), shown)
		}
		if write {
			kinds = append(kinds, kind)
		}
	}
	people = slices.DeleteFunc(slices.Clone(people), func(p models.ItemPerson) bool { return !slices.Contains(kinds, p.Kind) })
	return s.itemRepo.ReplacePeopleKindsTx(ctx, tx, contentID, kinds, people)
}

// writeBookSeriesTx stores the series a book's files put it in, in audiobook_series
// or ebook_series. before is what they said at the last read, or nil, and then the
// files' series, or none, takes the place of any other. fillOnly keeps a series the
// book has. The series lock keeps the row, or its absence. The caller holds the
// item's row lock.
func writeBookSeriesTx(ctx context.Context, tx pgx.Tx, table, contentID string, now bookInfo, before *bookInfo, fillOnly bool) error {
	type series struct {
		name     string
		numbered bool
		index    float64
	}
	seriesOf := func(name string, index *float64) series {
		if name = strings.TrimSpace(name); name == "" || index == nil {
			return series{name: name}
		}
		return series{name, true, *index}
	}
	var locked bool
	var name string
	var index *float64
	if err := tx.QueryRow(ctx, `
		SELECT $2 = ANY(COALESCE(mi.locked_fields, '{}'::integer[])), COALESCE(s.series_name, ''), s.series_index
		FROM media_items mi LEFT JOIN `+table+` s ON s.content_id = mi.content_id
		WHERE mi.content_id = $1
	`, contentID, lockedFieldSeries).Scan(&locked, &name, &index); err != nil {
		return fmt.Errorf("read series of %s: %w", contentID, err)
	}
	stored, desired := seriesOf(name, index), seriesOf(now.Series, parseSeriesIndex(now.SeriesIndex))
	write := desired != stored
	switch {
	case locked:
		return nil
	case fillOnly:
		write = desired.name != "" && stored.name == ""
	case before != nil:
		write = filesChange(desired, seriesOf(before.Series, parseSeriesIndex(before.SeriesIndex)), stored)
	}
	if !write {
		return nil
	}
	query, args := `DELETE FROM `+table+` WHERE content_id = $1`, []any{contentID}
	if desired.name != "" {
		query = `INSERT INTO ` + table + ` (content_id, series_name, series_index, updated_at) VALUES ($1, $2, $3, NOW())
			ON CONFLICT (content_id) DO UPDATE SET
				series_name = EXCLUDED.series_name, series_index = EXCLUDED.series_index, updated_at = NOW()`
		args = append(args, desired.name, parseSeriesIndex(now.SeriesIndex))
	}
	if _, err := tx.Exec(ctx, query, args...); err != nil {
		return fmt.Errorf("write series of %s: %w", contentID, err)
	}
	return nil
}

// filesChange is the one rule for what a book's files do to a field of an item
// they were read into before. now and before are what they say and said at that
// read, info files over tags over path; shown is what the item has. The files
// change the field only when what they say changed, so a value someone set in Silo
// survives a read that says nothing new. When they stop giving a value, only that
// value goes.
func filesChange[T comparable](now, before, shown T) bool {
	var none T
	return now != before && (now != none || shown == before)
}

// applyBookInfoToItem puts what a book's files say now on its item, field by
// field after filesChange. before is what they said at the last read. A field an
// admin locked stays as it is.
func applyBookInfoToItem(item *models.MediaItem, now, before bookInfo) {
	locked := func(field int) bool { return slices.Contains(item.LockedFields, field) }
	set := func(lock int, field *string, now, before string) bool {
		if locked(lock) || !filesChange(now, before, *field) {
			return false
		}
		*field = now
		return true
	}
	setList := func(lock int, field *[]string, now, before []string) {
		now = mergeUniqueStrings(nil, now)
		key := func(values []string) string { return strings.Join(mergeUniqueStrings(nil, values), "\x00") }
		if !locked(lock) && filesChange(key(now), key(before), key(*field)) {
			*field = now
		}
	}
	// A default sort title follows the title it was derived from. Any other is
	// someone's own.
	if now.Title != "" && set(lockedFieldName, &item.Title, now.Title, before.Title) &&
		(item.SortTitle == "" || titleutil.IsDefaultSortTitle(item.SortTitle)) {
		item.SortTitle = titleutil.DeriveDefaultSortTitle(item.Title)
	}
	set(lockedFieldOverview, &item.Overview, now.Description, before.Description)
	set(lockedFieldLanguage, &item.OriginalLanguage, now.Language, before.Language)
	setList(lockedFieldGenres, &item.Genres, now.Genres, before.Genres)
	setList(lockedFieldStudios, &item.Studios, []string{now.Publisher}, []string{before.Publisher})
	if locked(lockedFieldReleaseDates) {
		return
	}
	if filesChange(now.Year, before.Year, item.Year) {
		item.Year = now.Year
	}
	var released string
	if item.ReleaseDate != nil {
		released, _, _ = strings.Cut(*item.ReleaseDate, "T")
	}
	if set(lockedFieldReleaseDates, &released, normalizeReleaseDateForSQL(now.Date), normalizeReleaseDateForSQL(before.Date)) {
		item.ReleaseDate = nil
		if released != "" {
			item.ReleaseDate = &released
		}
	}
}
