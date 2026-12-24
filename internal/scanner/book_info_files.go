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
		// Another letter case will do when only one book and one file can be meant.
		found := ""
		for _, name := range names {
			if !alone || !strings.EqualFold(name, want) {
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
// name, letter case included: names that differ in case are two books.
type ebookFolders map[string]string

func newEbookFolders(files []string) ebookFolders {
	folders := make(ebookFolders)
	for _, file := range files {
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
	return name != "" && f[filepath.Dir(file)] == name
}

// listedEbookInfoSources is ebookInfoSource for a scan of one file, which walked
// nothing: it reads the file's folder once, under the ignore files a library walk
// obeys there, so both scans find the same info files. When one other book is in
// the folder, it returns the source of that book's files too: that book may have
// been alone until now, with the folder's info files taken to be about it.
func listedEbookInfoSources(ctx context.Context, filePath string, libraryRoots []string) map[string]bookInfoSource {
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
	files, titles := []string{filePath}, map[string]bool{ebookTitleFromPath(filePath): true}
	var names []string
	for _, entry := range entries {
		path := filepath.Join(dir, entry.Name())
		if entry.IsDir() || path == filePath || ignoreRulesMatch(rules, path, false) {
			continue
		}
		if SupportsEbookFile(path) {
			files = append(files, path)
			titles[ebookTitleFromPath(path)] = true
		} else if isBookInfoName(entry.Name()) {
			names = append(names, entry.Name())
		}
	}
	listing := make(bookInfoListing)
	listing.add(dir, names)
	if len(titles) != 2 {
		files = files[:1]
	}
	sources := make(map[string]bookInfoSource, len(files))
	for _, file := range files {
		sources[file] = ebookInfoSource(file, listing, len(titles) == 1)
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

// bookInfoRead is what a book's info source said at one read. It is stored as
// book_info_files.info, its fingerprint beside it.
type bookInfoRead struct {
	Files       []readInfoFile    `json:"files,omitempty"` // most trusted first
	TagIDs      map[string]string `json:"tag_ids,omitempty"`
	fingerprint string
}

type readInfoFile struct {
	Name string `json:"name"`
	// Info is what the file said when it was last readable, nil when Silo has
	// never read it.
	Info       *bookInfo `json:"info,omitempty"`
	Unreadable bool      `json:"unreadable,omitempty"`
}

// read reads the info files. One that is broken, too large or a symlink is
// logged and says nothing. One that cannot be read now is no evidence that its
// values are gone: what stored holds from the last read stands.
func (s bookInfoSource) read(ctx context.Context, stored *storedBookInfo) bookInfoRead {
	read := bookInfoRead{TagIDs: s.tagIDs}
	// Taken first, so a file edited during the read counts as changed.
	read.fingerprint = s.digest()
	for _, path := range s.paths {
		file := readInfoFile{Name: filepath.Base(path), Info: new(bookInfo)}
		info, err := readBookInfoFile(path)
		switch {
		case err == nil:
			file.Info = &info
		case errors.Is(err, errBookInfoRejected):
			slog.WarnContext(ctx, "book scan: info file ignored", "component", "scanner", "path", path, "error", err)
		case isBookInfoUnreadable(err):
			last := stored.file(file.Name)
			if !last.Unreadable {
				slog.WarnContext(ctx, "book scan: info file could not be read; keeping what it last said", "component", "scanner",
					"path", path, "error", err)
			}
			file.Info, file.Unreadable = last.Info, true
			read.fingerprint += unreadableMark + file.Name
		default: // gone since the folder was listed
			continue
		}
		read.Files = append(read.Files, file)
	}
	return read
}

// own is what the info file named after the book says.
func (r bookInfoRead) own(source bookInfoSource) bookInfo {
	if file := r.file(filepath.Base(source.own)); file.Info != nil {
		return *file.Info
	}
	return bookInfo{}
}

// file returns the read of the info file name, or an empty one.
func (r bookInfoRead) file(name string) readInfoFile {
	for _, file := range r.Files {
		if file.Name == name {
			return file
		}
	}
	return readInfoFile{}
}

func (r bookInfoRead) unreadable() bool {
	return slices.ContainsFunc(r.Files, func(file readInfoFile) bool { return file.Unreadable })
}

// merged is what the info files say together. A field comes from the most
// trusted file that gives it.
func (r bookInfoRead) merged() bookInfo {
	var info bookInfo
	for _, file := range r.Files {
		if file.Info != nil {
			info.fill(*file.Info)
		}
	}
	return info
}

// saysSame reports whether nothing the source says changed since stored, though
// a file was touched, broken or became unreadable.
func (r bookInfoRead) saysSame(stored *storedBookInfo) bool {
	encode := func(read bookInfoRead) string {
		encoded, _ := json.Marshal(struct {
			Info   bookInfo
			TagIDs map[string]string
		}{read.merged(), read.TagIDs})
		return string(encoded)
	}
	if stored == nil {
		stored = new(storedBookInfo)
	}
	return encode(r) == encode(stored.bookInfoRead)
}

// storedBookInfo is a book's book_info_files row.
type storedBookInfo struct {
	bookInfoRead
	tags      *bookInfo // what an audiobook's tags said; nil when not known
	updatedAt time.Time
}

func (b *storedBookInfo) file(name string) readInfoFile {
	if b == nil {
		return readInfoFile{}
	}
	return b.bookInfoRead.file(name)
}

// previous is what the book's info files said at its last read.
func (b *storedBookInfo) previous() bookInfo {
	if b == nil {
		return bookInfo{}
	}
	return b.merged()
}

// loadBookInfo returns what the last read of the book rooted at root stored, or
// nil.
func loadBookInfo(ctx context.Context, q fileQueryer, folderID int, root string) (*storedBookInfo, error) {
	var stored storedBookInfo
	err := q.QueryRow(ctx, `
		SELECT fingerprint, info, tags, updated_at FROM book_info_files
		WHERE media_folder_id = $1 AND root_path = $2
	`, folderID, root).Scan(&stored.fingerprint, &stored.bookInfoRead, &stored.tags, &stored.updatedAt)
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
func lockBookInfoTx(ctx context.Context, tx pgx.Tx, folderID int, root string) error {
	if _, err := tx.Exec(ctx, `SELECT pg_advisory_xact_lock(hashtextextended($1, 0))`, fmt.Sprintf("book-info:%d:%s", folderID, root)); err != nil {
		return fmt.Errorf("lock book info: %w", err)
	}
	return nil
}

// carryBookInfoTx moves the row of an item's book to newRoot, where the book
// was moved from oldRoot, or from a path now gone when oldRoot is "".
func carryBookInfoTx(ctx context.Context, tx pgx.Tx, folderID int, contentID, oldRoot, newRoot string) error {
	if _, err := tx.Exec(ctx, `
		UPDATE book_info_files SET root_path = $4
		WHERE media_folder_id = $1 AND root_path = (
			SELECT root_path FROM book_info_files
			WHERE media_folder_id = $1 AND content_id = $2 AND ($3 = '' OR root_path = $3)
			ORDER BY updated_at DESC LIMIT 1)
		  AND NOT EXISTS (SELECT 1 FROM book_info_files WHERE media_folder_id = $1 AND root_path = $4)
	`, folderID, contentID, oldRoot, newRoot); err != nil {
		return fmt.Errorf("carry book info to %s: %w", newRoot, err)
	}
	return nil
}

// audiobookFileInfo is what book_info_files keeps of an audiobook's own files.
type audiobookFileInfo struct {
	tags bookInfo
	isbn string // merged from the info files and the tags
}

// storeBookInfoTx records a read of the book rooted at root and sets the work id
// claims of contentID to what its files now name. workIDs are the ids of this
// book's files; audio is nil for an ebook. The caller holds lockBookInfoTx and
// the item's row lock, and has written the book's file rows.
func storeBookInfoTx(ctx context.Context, tx pgx.Tx, folderID int, root, contentID string, read bookInfoRead, workIDs map[string]string, audio *audiobookFileInfo) error {
	if workIDs == nil {
		workIDs = map[string]string{}
	}
	var err error
	if audio == nil && read.fingerprint == "" && len(workIDs) == 0 {
		_, err = tx.Exec(ctx, `DELETE FROM book_info_files WHERE media_folder_id = $1 AND root_path = $2`, folderID, root)
	} else {
		var tags *bookInfo
		var isbn string
		if audio != nil {
			tags, isbn = &audio.tags, audio.isbn
		}
		_, err = tx.Exec(ctx, `
			INSERT INTO book_info_files (media_folder_id, root_path, content_id, fingerprint, info, tags, isbn, work_ids, updated_at)
			VALUES ($1, $2, $3, $4, $5, $6, NULLIF($7, ''), $8, clock_timestamp())
			ON CONFLICT (media_folder_id, root_path) DO UPDATE SET
				content_id = EXCLUDED.content_id, fingerprint = EXCLUDED.fingerprint, info = EXCLUDED.info, tags = EXCLUDED.tags,
				isbn = EXCLUDED.isbn, work_ids = EXCLUDED.work_ids, updated_at = EXCLUDED.updated_at
		`, folderID, root, contentID, read.fingerprint, read, tags, isbn, workIDs)
	}
	if err != nil {
		return fmt.Errorf("store book info: %w", err)
	}
	return catalog.SyncFileWorkClaimsTx(ctx, tx, contentID)
}

// settleBookInfo records a read that changes nothing about the book, so the next
// scan does not repeat it. A read another scan published meanwhile stays.
func (r *FileRepository) settleBookInfo(ctx context.Context, folderID int, root, contentID string, stored *storedBookInfo, read bookInfoRead) error {
	var updatedAt *time.Time
	if stored != nil {
		updatedAt = &stored.updatedAt
	}
	if _, err := r.pool.Exec(ctx, `
		INSERT INTO book_info_files (media_folder_id, root_path, content_id, fingerprint, info, updated_at)
		VALUES ($1, $2, $3, $4, $5, clock_timestamp())
		ON CONFLICT (media_folder_id, root_path) DO UPDATE SET
			fingerprint = EXCLUDED.fingerprint, info = EXCLUDED.info, updated_at = EXCLUDED.updated_at
		WHERE book_info_files.updated_at = $6
	`, folderID, root, contentID, read.fingerprint, read, updatedAt); err != nil {
		return fmt.Errorf("settle book info: %w", err)
	}
	return nil
}

// otherWorkWhere is true when the files of the item contentIDExpr name another
// work than idsExpr, a JSON object of work ids by key, does. Such an item is
// another book, however alike the details are.
func otherWorkWhere(contentIDExpr, idsExpr string) string {
	return `EXISTS (SELECT 1 FROM media_item_work_ids other_work
		WHERE other_work.content_id = ` + contentIDExpr + ` AND other_work.source = '` + bookid.SourceFile + `'
		  AND other_work.provider_id <> ` + idsExpr + `::jsonb ->> other_work.provider)`
}

// dropMissingBookInfo takes back the work ids that only a file now missing
// named, on items that still have another file, and deletes the rows of paths
// that hold no file row any more. Renaming a tagged folder leaves its old path's
// id on the item until the old path is marked missing, after the new one was
// read. exactPath limits it to one file's book. Failures are logged: the next
// scan tries again.
func (s *Scanner) dropMissingBookInfo(ctx context.Context, folderID int, exactPath string) {
	var roots []string // nil for every book
	if exactPath != "" {
		// An audiobook is rooted at its file, folder, or disc folder's parent.
		dir := filepath.Dir(exactPath)
		roots = []string{exactPath, dir, filepath.Dir(dir)}
	}
	pool := s.fileRepo.Pool()
	rows, err := pool.Query(ctx, `
		WITH missing AS (
			SELECT b.root_path, b.content_id, b.work_ids,
			       NOT EXISTS (SELECT 1 FROM media_files mf WHERE mf.media_folder_id = b.media_folder_id AND mf.observed_root_path = b.root_path) AS gone
			FROM book_info_files b
			WHERE b.media_folder_id = $1 AND ($2::text[] IS NULL OR b.root_path = ANY($2))
			  AND NOT EXISTS (
				SELECT 1 FROM media_files mf
				WHERE mf.media_folder_id = b.media_folder_id AND mf.observed_root_path = b.root_path
				  AND mf.content_id = b.content_id AND mf.missing_since IS NULL)
		), deleted AS (
			DELETE FROM book_info_files b USING missing m
			WHERE b.media_folder_id = $1 AND b.root_path = m.root_path AND m.gone AND m.work_ids = '{}'::jsonb
		)
		SELECT DISTINCT m.content_id FROM missing m
		WHERE m.work_ids <> '{}'::jsonb
		  AND EXISTS (SELECT 1 FROM media_files mf WHERE mf.content_id = m.content_id AND mf.missing_since IS NULL)
	`, folderID, roots)
	var contentIDs []string
	if err == nil {
		contentIDs, err = pgx.CollectRows(rows, pgx.RowTo[string])
	}
	for _, contentID := range contentIDs {
		err = errors.Join(err, pgx.BeginFunc(ctx, pool, func(tx pgx.Tx) error {
			if _, err := tx.Exec(ctx, `SELECT 1 FROM media_items WHERE content_id = $1 FOR UPDATE`, contentID); err != nil {
				return err
			}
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
	if err != nil {
		slog.WarnContext(ctx, "book scan: clearing work ids of missing files failed", "component", "scanner",
			"folder_id", folderID, "error", err)
	}
}

// setBookFileIDTx stores the ASIN or ISBN a book's files give. On a matched book
// it only fills a missing one. On an unmatched book it replaces the stored one,
// even when another item of the type holds value and this book ends without:
// the superseded ID would go on steering the match. Without a value, previous,
// which the info files gave before, goes unless another file of the item
// carries it.
func setBookFileIDTx(ctx context.Context, tx pgx.Tx, contentID, itemType, provider, value, previous string, matched bool) error {
	if !matched && value+previous != "" {
		if _, err := tx.Exec(ctx, `
			DELETE FROM media_item_provider_ids p
			WHERE p.content_id = $1 AND p.provider = $2 AND p.provider_id <> $3
			  AND ($3 <> '' OR p.provider_id = $4 AND NOT EXISTS (
				SELECT 1 FROM media_files mf
				WHERE mf.content_id = $1 AND mf.missing_since IS NULL AND mf.content_group_key = $5 || p.provider_id))
		`, contentID, provider, value, previous, ebookISBNKeyPrefix); err != nil {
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
// book without a match, people that differ from the stored credits replace them.
// On a matched one they only add a kind the book has no credit for. A lock in
// locks on the item keeps its credits. The caller holds the item's row lock.
func (s *Scanner) writeBookCreditsTx(ctx context.Context, tx pgx.Tx, contentID string, people []models.ItemPerson, matched bool, locks ...int) error {
	if len(people) == 0 {
		return nil
	}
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
	stored, kinds := credits[contentID], []models.PersonKind{models.PersonKindAuthor, models.PersonKindNarrator}
	if matched {
		people = slices.DeleteFunc(slices.Clone(people), func(p models.ItemPerson) bool {
			return slices.ContainsFunc(stored, func(s models.ItemPerson) bool { return s.Kind == p.Kind })
		})
		kinds = catalog.PersonKindsOf(people)
	} else if len(stored) == len(people) && bookCreditsContain(stored, people) {
		return nil
	}
	return s.itemRepo.ReplacePeopleKindsTx(ctx, tx, contentID, kinds, people)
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
