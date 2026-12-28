package bookworks

import (
	"cmp"
	"context"
	"encoding/json"
	"fmt"
	"maps"
	"path/filepath"
	"slices"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/Silo-Server/silo-server/internal/bookid"
	"github.com/Silo-Server/silo-server/internal/catalog"
	"github.com/Silo-Server/silo-server/internal/contentid"
)

// workCatalogs maps a stored work key to the content ID provider it anchors.
var workCatalogs = map[string]string{
	bookid.KeyOpenLibraryWork: contentid.ProviderOpenLibrary,
	bookid.KeyHardcover:       contentid.ProviderHardcover,
}

// claimSourceFile is the media_item_work_ids source of an ID read from the
// edition's own files or folder name.
const claimSourceFile = "file"

const (
	kindAudiobook = "audiobook"
	kindEbook     = "ebook"

	// maxTitleMatches bounds how many books of one title or series position are
	// compared by author, and maxFolderFiles how many files a title folder may
	// hold.
	maxTitleMatches = 2000
	maxFolderFiles  = 500
)

// reader reads the editions, works and decisions that load follows. dbReader
// reads PostgreSQL.
type reader interface {
	// editions returns the audiobooks and ebooks among ids.
	editions(ctx context.Context, ids []string) ([]*edition, error)
	// related returns the editions that share a work ID, an edition ID, a
	// series position with the author, or a title with the author and no other
	// position, with one of editions, and those that name one of the workIDs.
	related(ctx context.Context, editions []*edition, workIDs []string) ([]string, error)
	// folderBooks returns the books in or under each folder, and leaves out a
	// folder that is a library's root or holds too many files.
	folderBooks(ctx context.Context, folders []string) (map[string][]folderBook, error)
	// works returns the works among ids, and which of ids any item has.
	works(ctx context.Context, ids []string) (works []*work, held []string, err error)
	// decisions returns the pairs with one of ids that an admin confirmed as
	// one book, and those they said are not.
	decisions(ctx context.Context, ids []string) (confirmed, ignored []pair, err error)
}

// folderBook is a book with files in a folder. missing means that none of them is
// there any more, and tied that a folder is why it is in its work.
type folderBook struct {
	id, kind      string
	missing, tied bool
}

// load reads the editions and every edition connected to one of them: by a rule, by
// an admin's decision, or by sharing a work now. It leaves out an ID that is not an
// audiobook or ebook, or is a manga chapter.
//
// Every relation it follows holds both ways, so each edition of a connected set
// leads to the same set, except past the bounds of related and folderBooks.
func load(ctx context.Context, r reader, ids ...string) (*state, error) {
	fresh, err := r.editions(ctx, ids)
	if err != nil {
		return nil, err
	}
	st := &state{
		editions:  make(map[string]*edition),
		works:     make(map[string]*work),
		confirmed: make(map[pair]bool),
		ignored:   make(map[pair]bool),
		folders:   make(map[pair]string),
		taken:     make(map[string]bool),
	}
	seen := make(map[string]bool)
	for _, id := range ids {
		seen[id] = true
	}
	var newWorks []string
	for {
		for _, e := range fresh {
			st.editions[e.id] = e
		}
		fresh = slices.DeleteFunc(fresh, func(e *edition) bool { return !e.takesPart() })
		if len(fresh) == 0 && len(newWorks) == 0 {
			return st, nil
		}
		wanted, err := r.related(ctx, fresh, newWorks)
		if err != nil {
			return nil, err
		}
		found, err := st.followFolders(ctx, r, fresh)
		if err != nil {
			return nil, err
		}
		wanted = append(wanted, found...)
		if found, err = st.followDecisions(ctx, r, fresh); err != nil {
			return nil, err
		}
		wanted = append(wanted, found...)
		if found, newWorks, err = st.followWorks(ctx, r, fresh); err != nil {
			return nil, err
		}
		wanted = append(wanted, found...)

		wanted = slices.DeleteFunc(wanted, func(id string) bool {
			skip := seen[id]
			seen[id] = true
			return skip
		})
		if fresh = nil; len(wanted) == 0 {
			continue
		}
		if fresh, err = r.editions(ctx, wanted); err != nil {
			return nil, err
		}
	}
}

// followFolders returns the books that are alone in a folder with one of
// editions. That folder is the edition's own or the one above it, so that
// "Title/book.epub" and "Title/audio/book.m4b" find each other. A book whose
// files are missing still counts, unless another of its type has replaced it.
//
// It also returns the books there that a folder ties: one of editions may be what
// keeps them from being alone now.
func (st *state) followFolders(ctx context.Context, r reader, editions []*edition) ([]string, error) {
	var folders []string
	for _, e := range editions {
		if e.folder == "" {
			continue
		}
		for _, folder := range []string{e.folder, filepath.Dir(e.folder)} {
			// sharesTitleFolder rejects the author's folder, which can be large.
			if personKey(filepath.Base(folder)) != e.author {
				folders = append(folders, folder)
			}
		}
	}
	slices.Sort(folders)
	books, err := r.folderBooks(ctx, slices.Compact(folders))
	if err != nil {
		return nil, err
	}
	var found []string
	for folder, all := range books {
		here := make(map[string]bool) // by type
		for _, b := range all {
			here[b.kind] = here[b.kind] || !b.missing
		}
		var ids []string
		for _, b := range all {
			if !b.missing || !here[b.kind] {
				ids = append(ids, b.id)
			}
			if b.tied {
				found = append(found, b.id)
			}
		}
		if len(ids) != 2 {
			continue
		}
		found = append(found, ids...)
		// The folder above may hold the same two books and no more.
		if p := pairOf(ids[0], ids[1]); len(folder) > len(st.folders[p]) {
			st.folders[p] = folder
		}
	}
	return found, nil
}

func (st *state) followDecisions(ctx context.Context, r reader, editions []*edition) ([]string, error) {
	ids := make([]string, len(editions))
	for i, e := range editions {
		ids[i] = e.id
	}
	confirmed, ignored, err := r.decisions(ctx, ids)
	if err != nil {
		return nil, err
	}
	var found []string
	for _, p := range confirmed {
		st.confirmed[p] = true
		found = append(found, p[0], p[1])
	}
	for _, p := range ignored {
		st.ignored[p] = true
	}
	return found, nil
}

// followWorks reads the works the editions have, and those whose ID they name.
// It returns the works' editions, and the catalog IDs of the works it added,
// which other editions may name.
func (st *state) followWorks(ctx context.Context, r reader, editions []*edition) (members, added []string, err error) {
	follow := make(map[string]bool)
	for _, e := range editions {
		if e.workID != "" {
			follow[e.workID] = true
		}
		for _, c := range e.claims {
			if c.contentID != "" {
				follow[c.contentID] = true
			}
		}
		for _, id := range localIDs(e) {
			// A work that only has the ID this edition would derive is no
			// relation, but its ID is taken.
			if !follow[id] {
				follow[id] = false
			}
		}
	}
	for id := range st.works {
		delete(follow, id)
	}
	if len(follow) == 0 {
		return nil, nil, nil
	}
	works, held, err := r.works(ctx, slices.Sorted(maps.Keys(follow)))
	if err != nil {
		return nil, nil, err
	}
	for _, id := range held {
		st.taken[id] = true
	}
	for _, w := range works {
		if !follow[w.id] {
			continue
		}
		st.works[w.id] = w
		members = append(members, w.members...)
		if contentid.IsProviderAnchored(w.id) {
			added = append(added, w.id)
		}
	}
	return members, added, nil
}

// localIDs returns the local work IDs the edition derives, the preferred one
// first.
func localIDs(e *edition) []string {
	isbn, _ := bookid.CanonicalISBN(e.editionIDs[bookid.ISBNProvider])
	return contentid.LocalBookIDs(contentid.BookAnchors{Title: e.written, Position: e.seriesIndex, ISBN: isbn, ASIN: e.asin, RootPath: e.rootPath})
}

func newClaim(provider, value, source string, changedAt time.Time) claim {
	c := claim{provider: provider, value: value, file: source == claimSourceFile, changedAt: changedAt}
	if id, ok := contentid.ForBook(provider, value); ok {
		c.value, c.contentID = id, id
	}
	return c
}

// titleFolder returns the folder of an edition. An audiobook is rooted at its
// folder, or at its file when other books share the folder, as an ebook always
// is.
func titleFolder(filePath, observedRoot string) string {
	switch observedRoot {
	case "", filePath:
		if filePath == "" {
			return ""
		}
		return filepath.Dir(filePath)
	}
	return observedRoot
}

type dbReader struct{ tx querier }

// editionIDsSQL lists the IDs that name editions, one row for each. It is the
// only place they are read from. where names the content_id, or the provider and
// provider_id, of the rows wanted, so that an index serves each part.
//
// The ISBN of an edition that has none of its own is the one its files gave
// last. An ID another item of the type holds is not stored as its own, and an
// audiobook's files often give that of the printed book.
func editionIDsSQL(where string) string {
	return `(SELECT content_id, provider, provider_id FROM media_item_provider_ids
		WHERE item_type IN ('audiobook', 'ebook') AND ` + where + `
		UNION ALL
		SELECT content_id, provider, provider_id FROM (
			SELECT content_id, '` + bookid.ISBNProvider + `'::text AS provider, isbn AS provider_id, (updated_at, media_folder_id, root_path) AS read
			FROM book_info_files WHERE isbn IS NOT NULL
		) given
		WHERE ` + where + `
		  AND NOT EXISTS (SELECT 1 FROM media_item_provider_ids own
			WHERE own.content_id = given.content_id AND own.provider = '` + bookid.ISBNProvider + `')
		  AND NOT EXISTS (SELECT 1 FROM book_info_files later
			WHERE later.content_id = given.content_id AND later.isbn IS NOT NULL
			  AND (later.updated_at, later.media_folder_id, later.root_path) > given.read))`
}

// firstAuthorSQL is the name of the first credited author of the item idExpr
// gives (kind 7 is models.PersonKindAuthor).
func firstAuthorSQL(idExpr string) string {
	return `COALESCE((SELECT p.name FROM item_people ip JOIN people p ON p.id = ip.person_id
		WHERE ip.content_id = ` + idExpr + ` AND ip.kind = 7 ORDER BY ip.sort_order, ip.id LIMIT 1), '')`
}

// editionsSQL reads what the link rules need about each edition in $1.
var editionsSQL = `
	SELECT mi.content_id, mi.type, COALESCE(mi.title_normalized, ''), mi.title, mi.created_at, COALESCE(mi.identity_chosen_at, 'epoch'),
	       ` + firstAuthorSQL("mi.content_id") + `, lower(COALESCE(s.series_name, '')), s.series_index::float8,
	       COALESCE((SELECT jsonb_agg(jsonb_build_object('key', w.provider, 'id', w.provider_id, 'source', w.source, 'at', w.updated_at) ORDER BY w.provider)
	                 FROM media_item_work_ids w WHERE w.content_id = mi.content_id), '[]'::jsonb),
	       COALESCE((SELECT jsonb_object_agg(p.provider, p.provider_id)
	                 FROM ` + editionIDsSQL("content_id = mi.content_id") + ` p), '{}'::jsonb),
	       COALESCE(file.file_path, ''), COALESCE(NULLIF(file.canonical_root_path, ''), file.file_path, ''), COALESCE(file.observed_root_path, ''),
	       ` + catalog.InBooksLibraryWhere("mi.content_id") + `, COALESCE(file.missing, true),
	       COALESCE(be.work_content_id, ''), COALESCE(be.link_source, ''), COALESCE(be.created_at, now())
	FROM media_items mi
	LEFT JOIN book_editions be ON be.edition_content_id = mi.content_id
	LEFT JOIN LATERAL (
		SELECT series_name, series_index FROM audiobook_series WHERE content_id = mi.content_id AND mi.type = 'audiobook'
		UNION ALL
		SELECT series_name, series_index FROM ebook_series WHERE content_id = mi.content_id AND mi.type = 'ebook'
		LIMIT 1
	) s ON true
	LEFT JOIN LATERAL (
		SELECT mf.file_path, mf.canonical_root_path, mf.observed_root_path, mf.missing_since IS NOT NULL AS missing
		FROM media_files mf WHERE mf.content_id = mi.content_id
		ORDER BY mf.missing_since IS NOT NULL, mf.id
		LIMIT 1
	) file ON true
	WHERE mi.content_id = ANY($1::text[])
	  AND mi.type IN ('audiobook', 'ebook')
	  AND ` + catalog.MangaChapterExclusionWhere("mi")

func (r dbReader) editions(ctx context.Context, ids []string) ([]*edition, error) {
	rows, err := r.tx.Query(ctx, editionsSQL, ids)
	if err != nil {
		return nil, fmt.Errorf("reading editions: %w", err)
	}
	return pgx.CollectRows(rows, func(row pgx.CollectableRow) (*edition, error) {
		var e edition
		var author, filePath, observedRoot string
		var claims, editionIDs []byte
		if err := row.Scan(&e.id, &e.kind, &e.title, &e.written, &e.createdAt, &e.identifiedAt, &author, &e.series, &e.seriesIndex,
			&claims, &editionIDs, &filePath, &e.rootPath, &observedRoot, &e.inLibrary, &e.missing, &e.workID, &e.linkSource, &e.linkedAt); err != nil {
			return nil, err
		}
		e.author, e.folder = personKey(author), titleFolder(filePath, observedRoot)
		var stored []struct {
			Key, ID, Source string
			At              time.Time
		}
		if err := json.Unmarshal(claims, &stored); err != nil {
			return nil, fmt.Errorf("decoding work ids of %s: %w", e.id, err)
		}
		for _, c := range stored {
			e.claims = append(e.claims, newClaim(workCatalogs[c.Key], c.ID, c.Source, c.At))
		}
		if err := json.Unmarshal(editionIDs, &e.editionIDs); err != nil {
			return nil, fmt.Errorf("decoding edition ids of %s: %w", e.id, err)
		}
		for provider, value := range e.editionIDs {
			// An ASIN names a recording or a Kindle edition, but stores reuse
			// one across formats and regions, so it links nothing.
			if bookid.IsASINProvider(provider) {
				e.asin = max(e.asin, value)
				delete(e.editionIDs, provider)
			}
		}
		return &e, nil
	})
}

// positionSQL is the series position of the item idExpr gives.
func positionSQL(idExpr string) string {
	return `COALESCE((SELECT series_index FROM audiobook_series WHERE content_id = ` + idExpr + `),
		(SELECT series_index FROM ebook_series WHERE content_id = ` + idExpr + `))::float8`
}

// relatedSQL has one branch per link rule, each on its own index, so that the
// plan stays the same once PostgreSQL caches it for any parameters. All but the
// first return which question found the item, counting edition IDs, then series
// positions, then titles, and what tells the item from others of that answer.
var relatedSQL = `
	SELECT w.content_id, 0, '', '', '', NULL::float8
	FROM unnest($1::text[], $2::text[]) AS k(provider, id)
	JOIN media_item_work_ids w ON w.provider = k.provider AND w.provider_id = k.id
	UNION ALL
	SELECT e.content_id, k.n, COALESCE(mi.title_normalized, ''), mi.title, ` + firstAuthorSQL("e.content_id") + `, ` + positionSQL("e.content_id") + `
	FROM unnest($3::text[], $4::text[]) WITH ORDINALITY AS k(key, id, n)
	CROSS JOIN LATERAL (
		SELECT content_id FROM ` + editionIDsSQL("provider = k.key AND provider_id = k.id") + ` p LIMIT ` + fmt.Sprint(maxTitleMatches) + `
	) e
	JOIN media_items mi ON mi.content_id = e.content_id
	UNION ALL
	SELECT s.content_id, b.n + COALESCE(cardinality($3::text[]), 0), '', '', ` + firstAuthorSQL("s.content_id") + `, NULL
	FROM unnest($5::text[], $6::float8[]) WITH ORDINALITY AS b(series, position, n)
	CROSS JOIN LATERAL (
		(SELECT content_id FROM audiobook_series WHERE lower(series_name) = b.series AND series_index = b.position::numeric LIMIT ` + fmt.Sprint(maxTitleMatches) + `)
		UNION ALL
		(SELECT content_id FROM ebook_series WHERE lower(series_name) = b.series AND series_index = b.position::numeric LIMIT ` + fmt.Sprint(maxTitleMatches) + `)
	) s
	UNION ALL
	SELECT t.content_id, b.n + COALESCE(cardinality($3::text[]), 0) + COALESCE(cardinality($5::text[]), 0), '', '', ` + firstAuthorSQL("t.content_id") + `, ` + positionSQL("t.content_id") + `
	FROM unnest($7::text[]) WITH ORDINALITY AS b(title, n)
	CROSS JOIN LATERAL (
		SELECT content_id FROM media_items WHERE title_normalized = b.title AND type IN ('audiobook', 'ebook') LIMIT ` + fmt.Sprint(maxTitleMatches) + `
	) t`

// canMatch reports whether r can hold between an edition and one that has the
// same ID, series position or title. Many books can: those of a series whose
// books are all named after it, or whose files all carry one ISBN.
func canMatch(r rule, e, found *edition) bool {
	if r == ruleEditionID {
		return !tellsApart(r, e, found)
	}
	return e.author == found.author && !differentPositions(e.seriesIndex, found.seriesIndex)
}

func (r dbReader) related(ctx context.Context, editions []*edition, workIDs []string) ([]string, error) {
	var workKeys, workValues []string
	for key, provider := range workCatalogs {
		named := slices.Clone(workIDs)
		for _, e := range editions {
			if c := e.claimIn(provider); c.value != "" {
				named = append(named, c.value)
			}
		}
		for _, id := range named {
			if catalogName, number, ok := contentid.ProviderAnchor(id); ok {
				if catalogName != provider {
					continue
				}
				if id = number; provider == contentid.ProviderOpenLibrary {
					id = "OL" + number + "W"
				}
			}
			workKeys, workValues = append(workKeys, key), append(workValues, id)
		}
	}
	// Editions of one book ask the same, so each question is asked once.
	type question struct {
		rule       rule
		key, value string
		position   float64
	}
	askers := make(map[question][]*edition)
	ask := func(e *edition, q question) { askers[q] = append(askers[q], e) }
	for _, e := range editions {
		for provider, value := range e.editionIDs {
			ask(e, question{rule: ruleEditionID, key: provider, value: value})
		}
		// Without an author the metadata rules cannot hold.
		if e.author == "" {
			continue
		}
		if e.series != "" && e.seriesIndex != nil {
			ask(e, question{rule: ruleSeries, value: e.series, position: *e.seriesIndex})
		}
		if e.title != "" {
			ask(e, question{rule: ruleTitleAuthor, value: e.title})
		}
	}
	// relatedSQL counts them in this order.
	questions := slices.SortedFunc(maps.Keys(askers), func(a, b question) int { return cmp.Compare(a.rule, b.rule) })
	var editionKeys, editionValues, series, titles []string
	var positions []float64
	for _, q := range questions {
		switch q.rule {
		case ruleEditionID:
			editionKeys, editionValues = append(editionKeys, q.key), append(editionValues, q.value)
		case ruleSeries:
			series, positions = append(series, q.value), append(positions, q.position)
		case ruleTitleAuthor:
			titles = append(titles, q.value)
		}
	}
	rows, err := r.tx.Query(ctx, relatedSQL, workKeys, workValues, editionKeys, editionValues, series, positions, titles) //nolint:rowserrcheck // pgx.ForEachRow returns rows.Err
	if err != nil {
		return nil, fmt.Errorf("finding related editions: %w", err)
	}
	var ids []string
	var found edition
	var author string
	var n int
	_, err = pgx.ForEachRow(rows, []any{&found.id, &n, &found.title, &found.written, &author, &found.seriesIndex}, func() error {
		found.author = personKey(author)
		if n == 0 || slices.ContainsFunc(askers[questions[n-1]], func(e *edition) bool { return canMatch(questions[n-1].rule, e, &found) }) {
			ids = append(ids, found.id)
		}
		return nil
	})
	if err != nil {
		return nil, fmt.Errorf("finding related editions: %w", err)
	}
	return ids, nil
}

// folderBooksSQL lists the books with files under each folder, and how many
// files it read there. The range operators let the text_pattern_ops index serve
// any plan ('0' is the byte after '/').
var folderBooksSQL = `
	SELECT t.folder, mi.content_id, mi.type, bool_and(files.missing), COALESCE(bool_or(be.link_source = 'folder'), false), sum(count(*)) OVER (PARTITION BY t.folder)::int
	FROM unnest($1::text[]) AS t(folder)
	CROSS JOIN LATERAL (
		SELECT mf.content_id, mf.missing_since IS NOT NULL AS missing
		FROM media_folders f
		JOIN media_files mf ON mf.media_folder_id = f.id
		 AND mf.file_path ~>=~ (t.folder || '/') AND mf.file_path ~<~ (t.folder || '0')
		WHERE lower(btrim(f.type)) <> 'manga' AND mf.content_id IS NOT NULL
		LIMIT ` + fmt.Sprint(maxFolderFiles) + `
	) files
	JOIN media_items mi ON mi.content_id = files.content_id
	LEFT JOIN book_editions be ON be.edition_content_id = mi.content_id
	WHERE NOT EXISTS (SELECT 1 FROM media_folder_paths root WHERE rtrim(root.path, '/') = t.folder)
	GROUP BY t.folder, mi.content_id, mi.type`

func (r dbReader) folderBooks(ctx context.Context, folders []string) (map[string][]folderBook, error) {
	rows, err := r.tx.Query(ctx, folderBooksSQL, folders) //nolint:rowserrcheck // pgx.ForEachRow returns rows.Err
	if err != nil {
		return nil, fmt.Errorf("reading title folders: %w", err)
	}
	books := make(map[string][]folderBook)
	var folder string
	var b folderBook
	var files int
	if _, err := pgx.ForEachRow(rows, []any{&folder, &b.id, &b.kind, &b.missing, &b.tied, &files}, func() error {
		if files < maxFolderFiles {
			books[folder] = append(books[folder], b)
		}
		return nil
	}); err != nil {
		return nil, fmt.Errorf("reading title folders: %w", err)
	}
	return books, nil
}

func (r dbReader) works(ctx context.Context, ids []string) (works []*work, held []string, err error) {
	//nolint:rowserrcheck // pgx.ForEachRow returns rows.Err
	rows, err := r.tx.Query(ctx, `
		SELECT mi.content_id, mi.type = 'book', mi.created_at, COALESCE(bw.anchored_at, mi.created_at),
		       ARRAY(SELECT be.edition_content_id FROM book_editions be
		             WHERE be.work_content_id = mi.content_id ORDER BY be.edition_content_id)
		FROM media_items mi
		LEFT JOIN book_works bw ON bw.work_content_id = mi.content_id
		WHERE mi.content_id = ANY($1::text[])`, ids)
	if err != nil {
		return nil, nil, fmt.Errorf("reading works: %w", err)
	}
	var w work
	var isBook bool
	if _, err := pgx.ForEachRow(rows, []any{&w.id, &isBook, &w.createdAt, &w.anchoredAt, &w.members}, func() error {
		held = append(held, w.id)
		if isBook {
			found := w
			found.members = slices.Clone(w.members)
			works = append(works, &found)
		}
		return nil
	}); err != nil {
		return nil, nil, fmt.Errorf("reading works: %w", err)
	}
	return works, held, nil
}

func (r dbReader) decisions(ctx context.Context, ids []string) (confirmed, ignored []pair, err error) {
	//nolint:rowserrcheck // pgx.ForEachRow returns rows.Err
	rows, err := r.tx.Query(ctx, `
		SELECT source_content_id, target_content_id, decision FROM literary_work_match_decisions
		WHERE source_content_id = ANY($1::text[])
		UNION ALL
		SELECT source_content_id, target_content_id, decision FROM literary_work_match_decisions
		WHERE target_content_id = ANY($1::text[])`, ids)
	if err != nil {
		return nil, nil, fmt.Errorf("reading match decisions: %w", err)
	}
	var a, b, decision string
	if _, err := pgx.ForEachRow(rows, []any{&a, &b, &decision}, func() error {
		if decision == "ignored" {
			ignored = append(ignored, pairOf(a, b))
		} else {
			confirmed = append(confirmed, pairOf(a, b))
		}
		return nil
	}); err != nil {
		return nil, nil, fmt.Errorf("reading match decisions: %w", err)
	}
	return confirmed, ignored, nil
}
