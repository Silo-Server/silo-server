package bookworks

import (
	"context"
	"encoding/json"
	"fmt"
	"maps"
	"path/filepath"
	"slices"
	"strings"

	"github.com/jackc/pgx/v5"

	"github.com/Silo-Server/silo-server/internal/bookid"
	"github.com/Silo-Server/silo-server/internal/catalog"
	"github.com/Silo-Server/silo-server/internal/contentid"
	"github.com/Silo-Server/silo-server/internal/pathscope"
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

	// maxTitleMatches bounds how many books of one title are compared by
	// author, and maxFolderFiles how many files a title folder may hold.
	maxTitleMatches = 2000
	maxFolderFiles  = 2000
)

// firstAuthorSQL is the name of the first credited author of the item idExpr
// gives (kind 7 is models.PersonKindAuthor).
func firstAuthorSQL(idExpr string) string {
	return `(SELECT p.name FROM item_people ip JOIN people p ON p.id = ip.person_id
		WHERE ip.content_id = ` + idExpr + ` AND ip.kind = 7 ORDER BY ip.sort_order, ip.id LIMIT 1)`
}

// inBookLibrarySQL holds when the item idExpr gives is in a library that shows
// books. A manga chapter is an ebook row too; the scanner can publish one
// before it writes the manga_chapters link that editionSQL excludes.
func inBookLibrarySQL(idExpr string) string {
	return `EXISTS (SELECT 1 FROM media_item_libraries mil JOIN media_folders f ON f.id = mil.media_folder_id
		WHERE mil.content_id = ` + idExpr + ` AND lower(btrim(f.type)) <> 'manga')`
}

// editionsSQL reads what the link rules need about each edition in $1.
var editionsSQL = `
	SELECT mi.content_id, mi.type, mi.title, COALESCE(mi.title_normalized, ''), mi.created_at, mi.identity_chosen_at,
	       COALESCE(` + firstAuthorSQL("mi.content_id") + `, ''),
	       COALESCE(s.series_name, ''), s.series_index::float8,
	       COALESCE((SELECT jsonb_agg(jsonb_build_array(w.provider, w.provider_id, w.source) ORDER BY w.provider)
	                 FROM media_item_work_ids w WHERE w.content_id = mi.content_id), '[]'::jsonb),
	       COALESCE((SELECT jsonb_object_agg(p.provider, p.provider_id)
	                 FROM media_item_provider_ids p WHERE p.content_id = mi.content_id), '{}'::jsonb),
	       COALESCE(file.file_path, ''), COALESCE(NULLIF(file.canonical_root_path, ''), file.file_path, ''), COALESCE(file.observed_root_path, ''),
	       ` + inBookLibrarySQL("mi.content_id") + `,
	       COALESCE(be.work_content_id, ''), COALESCE(be.link_source, '')
	FROM media_items mi
	LEFT JOIN book_editions be ON be.edition_content_id = mi.content_id
	LEFT JOIN LATERAL (
		SELECT series_name, series_index FROM audiobook_series WHERE content_id = mi.content_id AND mi.type = 'audiobook'
		UNION ALL
		SELECT series_name, series_index FROM ebook_series WHERE content_id = mi.content_id AND mi.type = 'ebook'
		LIMIT 1
	) s ON true
	LEFT JOIN LATERAL (
		SELECT mf.file_path, mf.canonical_root_path, mf.observed_root_path
		FROM media_files mf WHERE mf.content_id = mi.content_id
		ORDER BY mf.missing_since IS NOT NULL, mf.id
		LIMIT 1
	) file ON true
	WHERE mi.content_id = ANY($1::text[])
	  AND mi.type IN ('audiobook', 'ebook')
	  AND ` + catalog.MangaChapterExclusionWhere("mi")

func readEditions(ctx context.Context, tx pgx.Tx, ids []string) ([]*edition, error) {
	rows, err := tx.Query(ctx, editionsSQL, ids)
	if err != nil {
		return nil, fmt.Errorf("reading editions: %w", err)
	}
	return pgx.CollectRows(rows, func(row pgx.CollectableRow) (*edition, error) {
		var e edition
		var kind, filePath, observedRoot string
		var claims, providerIDs []byte
		if err := row.Scan(&e.id, &kind, &e.title, &e.titleNormalized, &e.createdAt, &e.identityChosenAt,
			&e.author, &e.seriesName, &e.seriesIndex, &claims, &providerIDs,
			&filePath, &e.rootPath, &observedRoot, &e.inLibrary, &e.workID, &e.linkSource); err != nil {
			return nil, err
		}
		var stored [][3]string
		if err := json.Unmarshal(claims, &stored); err != nil {
			return nil, fmt.Errorf("decoding work ids of %s: %w", e.id, err)
		}
		for _, c := range stored {
			e.claims = append(e.claims, newClaim(c[0], c[1], c[2]))
		}
		if err := json.Unmarshal(providerIDs, &e.providerIDs); err != nil {
			return nil, fmt.Errorf("decoding provider ids of %s: %w", e.id, err)
		}
		e.folder = titleFolder(kind, filePath, observedRoot)
		return &e, nil
	})
}

func newClaim(key, value, source string) claim {
	c := claim{provider: workCatalogs[key], value: value, file: source == claimSourceFile}
	if id, ok := contentid.ForBook(c.provider, value); ok {
		c.value, c.contentID = id, id
	}
	return c
}

// titleFolder returns the folder that holds an edition, or "" for a loose
// audio file, whose folder is shared with other books. An ebook is rooted at
// its file, so its folder may turn out to be shared too.
func titleFolder(kind, filePath, observedRoot string) string {
	switch {
	case filePath == "":
		return ""
	case kind == kindEbook:
		return filepath.Dir(filePath)
	case observedRoot == filePath:
		return ""
	}
	return observedRoot
}

// editionIDs returns the IDs that name this edition and no other. An ASIN
// names a recording or a Kindle edition, but stores reuse one across formats
// and regions, so it links nothing.
func editionIDs(e *edition) map[string]string {
	ids := make(map[string]string, len(e.providerIDs))
	for provider, value := range e.providerIDs {
		if !bookid.IsASINProvider(provider) && value != "" {
			ids[provider] = value
		}
	}
	return ids
}

// localIDs returns the local work IDs the edition derives, the preferred one
// first.
func localIDs(e *edition) []string {
	anchors := contentid.BookAnchors{RootPath: e.rootPath}
	anchors.ISBN, _ = bookid.CanonicalISBN(e.providerIDs[bookid.ISBNProvider])
	for _, provider := range slices.Sorted(maps.Keys(e.providerIDs)) {
		if bookid.IsASINProvider(provider) {
			anchors.ASIN = e.providerIDs[provider]
			break
		}
	}
	return contentid.LocalBookIDs(anchors)
}

// candidatesSQL finds the editions that may be the same book as edition $1:
// one branch per link rule, each on its own index, so that the plan stays the
// same once PostgreSQL caches it for any parameters. The series and title
// branches also return the author, which narrows them before the editions are
// read in full.
var candidatesSQL = `
	SELECT target_content_id, 'confirmed', '' FROM literary_work_match_decisions
	WHERE source_content_id = $1 AND decision = 'confirmed'
	UNION ALL
	SELECT source_content_id, 'confirmed', '' FROM literary_work_match_decisions
	WHERE target_content_id = $1 AND decision = 'confirmed'
	UNION ALL
	SELECT w.content_id, 'id', ''
	FROM unnest($2::text[], $3::text[]) AS k(provider, id)
	JOIN media_item_work_ids w ON w.provider = k.provider AND w.provider_id = k.id
	UNION ALL
	SELECT p.content_id, 'id', ''
	FROM unnest($4::text[], $5::text[]) AS k(provider, id)
	JOIN media_item_provider_ids p ON p.provider = k.provider AND p.provider_id = k.id
	  AND p.item_type IN ('audiobook', 'ebook')
	UNION ALL
	(SELECT s.content_id, 'metadata', ` + firstAuthorSQL("s.content_id") + `
	 FROM audiobook_series s WHERE lower(s.series_name) = lower($6) AND s.series_index = $7::float8::numeric LIMIT ` + fmt.Sprint(maxTitleMatches) + `)
	UNION ALL
	(SELECT s.content_id, 'metadata', ` + firstAuthorSQL("s.content_id") + `
	 FROM ebook_series s WHERE lower(s.series_name) = lower($6) AND s.series_index = $7::float8::numeric LIMIT ` + fmt.Sprint(maxTitleMatches) + `)
	UNION ALL
	(SELECT mi.content_id, 'metadata', ` + firstAuthorSQL("mi.content_id") + `
	 FROM media_items mi WHERE mi.title_normalized = $8 AND mi.type IN ('audiobook', 'ebook') LIMIT ` + fmt.Sprint(maxTitleMatches) + `)`

// readCandidates returns the editions that may be the same book as e, and
// those among them an admin confirmed.
func readCandidates(ctx context.Context, tx pgx.Tx, e *edition) (ids []string, confirmed map[string]bool, err error) {
	var workKeys, workValues, editionKeys, editionValues []string
	for key, catalogName := range workCatalogs {
		for _, c := range e.claims {
			if c.provider != catalogName {
				continue
			}
			for _, value := range storedClaimValues(c) {
				workKeys, workValues = append(workKeys, key), append(workValues, value)
			}
		}
	}
	for provider, value := range editionIDs(e) {
		editionKeys, editionValues = append(editionKeys, provider), append(editionValues, value)
	}
	// Without an author the metadata rules cannot hold, and NULL matches no row.
	var seriesName, title *string
	var seriesIndex *float64
	if personKey(e.author) != "" {
		if e.seriesName != "" && e.seriesIndex != nil {
			seriesName, seriesIndex = &e.seriesName, e.seriesIndex
		}
		if e.titleNormalized != "" {
			title = &e.titleNormalized
		}
	}
	rows, err := tx.Query(ctx, candidatesSQL, e.id, workKeys, workValues, editionKeys, editionValues, seriesName, seriesIndex, title) //nolint:rowserrcheck // pgx.ForEachRow returns rows.Err
	if err != nil {
		return nil, nil, fmt.Errorf("finding editions of the same book as %s: %w", e.id, err)
	}
	confirmed = make(map[string]bool)
	var id, evidence string
	var author *string
	_, err = pgx.ForEachRow(rows, []any{&id, &evidence, &author}, func() error {
		switch {
		case id == e.id:
			return nil
		case evidence == "confirmed":
			confirmed[id] = true
		case evidence == "metadata" && (author == nil || personKey(*author) != personKey(e.author)):
			return nil
		}
		ids = append(ids, id)
		return nil
	})
	if err != nil {
		return nil, nil, fmt.Errorf("finding editions of the same book as %s: %w", e.id, err)
	}
	return ids, confirmed, nil
}

// storedClaimValues returns the forms c's ID may be stored in.
func storedClaimValues(c claim) []string {
	number, isAnchor := strings.CutPrefix(c.contentID, "book-"+contentid.ProviderOpenLibrary+"-")
	if isAnchor {
		return []string{"OL" + number + "W"}
	}
	if number, isAnchor = strings.CutPrefix(c.contentID, "book-"+contentid.ProviderHardcover+"-"); isAnchor {
		return []string{number}
	}
	return []string{c.value}
}

// folderSQL lists the books with a present file at or under a folder, and
// whether that folder is a library's root.
var folderSQL = func() string {
	clauses, _ := pathscope.RangeCoverageClauses("mf.file_path", []string{""}, 1)
	return `
	SELECT mf.content_id, mi.type,
	       EXISTS (SELECT 1 FROM media_folder_paths root WHERE rtrim(root.path, '/') = $1)
	FROM media_folders f
	JOIN media_files mf ON mf.media_folder_id = f.id AND ` + clauses[0] + `
	JOIN media_items mi ON mi.content_id = mf.content_id
	WHERE lower(btrim(f.type)) <> 'manga'
	  AND mf.missing_since IS NULL
	  AND mi.type IN ('audiobook', 'ebook')
	LIMIT ` + fmt.Sprint(maxFolderFiles)
}()

// readTitleFolder returns the editions in e's title folder, by format. It
// returns none for a folder that holds more than one book's files by design: a
// library's root, or a folder named after the author.
func readTitleFolder(ctx context.Context, tx pgx.Tx, e *edition) (map[string][]string, error) {
	if e.folder == "" || personKey(filepath.Base(e.folder)) == personKey(e.author) {
		return nil, nil
	}
	_, args := pathscope.RangeCoverageClauses("mf.file_path", []string{e.folder}, 1)
	rows, err := tx.Query(ctx, folderSQL, args...) //nolint:rowserrcheck // pgx.ForEachRow returns rows.Err
	if err != nil {
		return nil, fmt.Errorf("reading the title folder of %s: %w", e.id, err)
	}
	books := make(map[string][]string)
	files, isRoot := 0, false
	var id, kind string
	_, err = pgx.ForEachRow(rows, []any{&id, &kind, &isRoot}, func() error {
		files++
		if !slices.Contains(books[kind], id) {
			books[kind] = append(books[kind], id)
		}
		return nil
	})
	if err != nil {
		return nil, fmt.Errorf("reading the title folder of %s: %w", e.id, err)
	}
	if isRoot || files == maxFolderFiles {
		return nil, nil
	}
	return books, nil
}

// readWorks returns the works among ids, with their editions, and every id
// that some item has.
func readWorks(ctx context.Context, tx pgx.Tx, ids []string) (works []*work, held []string, err error) {
	rows, err := tx.Query(ctx, `
		SELECT mi.content_id, mi.type = 'book', mi.created_at, COALESCE(bw.anchored_at, mi.created_at),
		       ARRAY(SELECT be.edition_content_id FROM book_editions be
		             WHERE be.work_content_id = mi.content_id ORDER BY be.edition_content_id)
		FROM media_items mi
		LEFT JOIN book_works bw ON bw.work_content_id = mi.content_id
		WHERE mi.content_id = ANY($1::text[])`, ids)
	if err != nil {
		return nil, nil, fmt.Errorf("reading works: %w", err)
	}
	for rows.Next() {
		var w work
		var isBook bool
		if err := rows.Scan(&w.id, &isBook, &w.createdAt, &w.anchoredAt, &w.members); err != nil {
			rows.Close()
			return nil, nil, fmt.Errorf("reading works: %w", err)
		}
		held = append(held, w.id)
		if isBook {
			works = append(works, &w)
		}
	}
	if err := rows.Err(); err != nil {
		return nil, nil, fmt.Errorf("reading works: %w", err)
	}
	return works, held, nil
}

func readIgnoredPairs(ctx context.Context, tx pgx.Tx, ids []string) (map[[2]string]bool, error) {
	//nolint:rowserrcheck // pgx.ForEachRow returns rows.Err
	rows, err := tx.Query(ctx, `
		SELECT source_content_id, target_content_id FROM literary_work_match_decisions
		WHERE decision = 'ignored' AND source_content_id = ANY($1::text[])
		UNION
		SELECT source_content_id, target_content_id FROM literary_work_match_decisions
		WHERE decision = 'ignored' AND target_content_id = ANY($1::text[])`, ids)
	if err != nil {
		return nil, fmt.Errorf("reading ignored matches: %w", err)
	}
	pairs := make(map[[2]string]bool)
	var a, b string
	_, err = pgx.ForEachRow(rows, []any{&a, &b}, func() error {
		pairs[[2]string{a, b}], pairs[[2]string{b, a}] = true, true
		return nil
	})
	if err != nil {
		return nil, fmt.Errorf("reading ignored matches: %w", err)
	}
	return pairs, nil
}

// load reads the edition and everything the decision about it needs. It
// returns nil when id is not an audiobook or ebook, or is a manga chapter.
func load(ctx context.Context, tx pgx.Tx, id string) (*state, error) {
	found, err := readEditions(ctx, tx, []string{id})
	if err != nil || len(found) == 0 {
		return nil, err
	}
	e := found[0]
	st := &state{
		edition:  e,
		editions: map[string]*edition{e.id: e},
		works:    make(map[string]*work),
		folder:   make(map[string]bool),
		taken:    make(map[string]bool),
	}
	if !e.inLibrary {
		return st, nil
	}
	wanted, confirmed, err := readCandidates(ctx, tx, e)
	if err != nil {
		return nil, err
	}
	st.confirmed = confirmed
	inFolder, err := readTitleFolder(ctx, tx, e)
	if err != nil {
		return nil, err
	}
	audiobooks, ebooks := inFolder[kindAudiobook], inFolder[kindEbook]
	for _, other := range slices.Concat(audiobooks, ebooks) {
		if other != e.id && len(audiobooks) > 0 && len(ebooks) > 0 {
			st.folder[other] = true
		}
	}
	if len(audiobooks) == 1 && len(ebooks) == 1 {
		for other := range st.folder {
			st.folderPair = other
			wanted = append(wanted, other)
		}
	}

	// Follow links and claimed IDs until no new edition or work turns up: a
	// rule about a work is a rule about every edition in it.
	seen := map[string]bool{e.id: true}
	lookups := localIDs(e)
	local := slices.Clone(lookups)
	lookedUp := make(map[string]bool)
	fresh := []*edition{e}
	for {
		for _, m := range fresh {
			lookups = append(lookups, m.workID)
			for _, c := range m.claims {
				lookups = append(lookups, c.contentID)
			}
		}
		lookups = slices.DeleteFunc(lookups, func(id string) bool {
			skip := id == "" || lookedUp[id]
			lookedUp[id] = true
			return skip
		})
		if len(lookups) > 0 {
			works, held, err := readWorks(ctx, tx, lookups)
			if err != nil {
				return nil, err
			}
			for _, id := range held {
				st.taken[id] = true
			}
			for _, w := range works {
				if slices.Contains(local, w.id) && w.id != e.workID && !st.linkedTo(w.id) {
					// It only holds an ID this edition would derive.
					lookedUp[w.id] = false
					continue
				}
				st.works[w.id] = w
				wanted = append(wanted, w.members...)
			}
		}
		lookups = nil
		wanted = slices.DeleteFunc(wanted, func(id string) bool {
			skip := seen[id]
			seen[id] = true
			return skip
		})
		if len(wanted) == 0 {
			break
		}
		if fresh, err = readEditions(ctx, tx, wanted); err != nil {
			return nil, err
		}
		for _, m := range fresh {
			st.editions[m.id] = m
		}
		wanted = nil
	}
	if len(st.editions) > 1 {
		if st.ignored, err = readIgnoredPairs(ctx, tx, slices.Collect(maps.Keys(st.editions))); err != nil {
			return nil, err
		}
	}
	return st, nil
}

// linkedTo reports whether an edition read so far belongs to the work.
func (st *state) linkedTo(workID string) bool {
	for _, m := range st.editions {
		if m.workID == workID {
			return true
		}
	}
	return false
}
