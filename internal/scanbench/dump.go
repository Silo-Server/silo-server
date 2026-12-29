package scanbench

import (
	"bufio"
	"bytes"
	"cmp"
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"hash"
	"io"
	"maps"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/jackc/pgx/v5"
	"golang.org/x/sync/errgroup"
)

// The parity check compares whole databases. It reads every table there is, so
// one a change adds or forgets shows up without anybody listing it, and it
// leaves out only what the rules below name.

// dumpIgnoredTables hold nothing a scan decides.
var dumpIgnoredTables = map[string]string{
	"goose_db_version":     "schema history",
	"idgen_machine_leases": "held by the running process",
	"server_settings":      "not written by a scan",
	"operational_logs":     "log lines",
	"activity_log":         "log lines",
	"policy_decisions":     "log lines",
	// Rows of deleted or renamed artwork wait here for a sweep. When they
	// arrive depends on which of two versions matched first.
	"artwork_revision_gc_candidates": "clean-up queue",
}

const changeQueueTable = "catalog_item_change_events"

// dumpDistinctTables are change feeds. How often a change is announced may
// differ, what is announced may not.
var dumpDistinctTables = map[string]bool{changeQueueTable: true, "catalog_search_index_events": true}

// dumpRacingRows name rows that are there or not depending on which of two
// workers was first, whatever the build. One side may lack such a row, which is
// counted. Where both sides have it, it must be the same. See isRacing.
var dumpRacingRows = map[string]string{
	// Workers that match two versions of a film at once can lose its claim.
	"media_item_groups": racingClaims,
	"media_item_roots":  racingClaims,
	// Matching one part of a film settles the others. Their rows stay until the
	// next scan of the library, and no worker may claim them.
	"movie_match_queue": "leftover rows of files that are matched",
	// A match worker records the folder a file was seen in, or lies in, and the
	// scan the place it takes for the title's, which can be below that. The scan
	// then deletes what it didn't record itself, if the worker was faster.
	"skipped_media_roots": "folders that only a match worker records",
	// A moved title leaves its library if the scan sees that the old file is gone
	// before a worker matches the new one.
	changeQueueTable: "removals that a later event takes back",
}

const racingClaims = "claims of films with several files"

const racingPrefix = "racing "

// dumpKeptTimes are timestamps that come from the files, not from the clock.
var dumpKeptTimes = map[string]bool{"media_files.file_modified_at": true}

// dumpIgnoredColumns hold a value that is random by design.
var dumpIgnoredColumns = map[string]string{
	"movie_match_queue.lease_token":       "random",
	"series_root_match_queue.lease_token": "random",
	"metadata_image_cache_jobs.locked_by": "random",
	"user_watch_progress.synced_seq":      "counts the writes to every row of the table",
}

type dumpColumn struct {
	name, kind string
	generated  bool // an identity or serial value
	key        bool
	references string // the table a foreign key points to
}

type dumpTable struct {
	name    string
	columns []dumpColumn
}

// catalogLabels replaces generated IDs by what they stand for.
type catalogLabels struct {
	files, folders, people map[string]string
	content                map[string]string
	local                  map[string]bool // path-based IDs the catalog still has
	// What isRacing looks up: films with several files, the folders and groups
	// such a film may claim because files of it are there, or were if all of them
	// are gone, matched files that are still queued, skipped folders that are
	// some file's folder but no title's place, and removals followed by an
	// addition.
	several, claims, matched, workerOnly, takenBack map[string]bool
	// below counts the files below each folder, named by library ID and path.
	below map[string]int
	// Every generated ID was made between these two moments.
	oldest, newest time.Time
}

// isFileColumn reports a column that points at a media file, with or without a
// foreign key.
func isFileColumn(table string, c dumpColumn) bool {
	return c.references == "media_files" || (table == "media_files" && c.name == "id") || (strings.HasSuffix(c.name, "file_id") && c.kind != "text")
}

// dumpFolderColumns point at a library without a foreign key.
var dumpFolderColumns = map[string]bool{"library_id": true, "media_folder_id": true, "folder_id": true, "match_folder_id": true}

func isFolderColumn(table string, c dumpColumn) bool {
	return c.references == "media_folders" || (table == "media_folders" && c.name == "id") || dumpFolderColumns[c.name]
}

// dumpTitleColumns name a title, season or episode.
var dumpTitleColumns = map[string]bool{"content_id": true, "item_id": true, "series_id": true, "episode_id": true}

const (
	dumpSchemaPrefix = "#schema "
	// dumpRemovalsPrefix introduces what renameKeepsRemovals found.
	dumpRemovalsPrefix = "#rename keeps removals "
)

func dumpCatalogFile(ctx context.Context, conn *pgx.Conn, path string, workers int) error {
	if err := os.MkdirAll(filepath.Dir(path), 0o750); err != nil {
		return err
	}
	f, err := os.Create(path) //nolint:gosec // Directory chosen by the operator.
	if err != nil {
		return err
	}
	w := bufio.NewWriterSize(f, 1<<20)
	return errors.Join(dumpCatalog(ctx, conn, w, workers), w.Flush(), f.Close())
}

// dumpCatalog writes one line per row: table, primary key and columns, with
// generated IDs, times and random values replaced. Two databases that hold the
// same catalog give the same lines, with the tables in any order. Each worker
// opens a connection like conn.
func dumpCatalog(ctx context.Context, conn *pgx.Conn, w io.Writer, workers int) error {
	tables, err := dumpTables(ctx, conn)
	if err != nil {
		return err
	}
	labels, err := loadCatalogLabels(ctx, conn)
	if err != nil {
		return err
	}
	kept, err := renameKeepsRemovals(ctx, conn)
	if err != nil {
		return err
	}
	if _, err := fmt.Fprintf(w, "%s%t\n", dumpRemovalsPrefix, kept); err != nil {
		return err
	}
	now := time.Now()
	queue := make(chan dumpTable, len(tables))
	for _, t := range tables {
		if _, ignored := dumpIgnoredTables[t.name]; !ignored {
			queue <- t
		}
	}
	close(queue)
	var writing sync.Mutex
	group, ctx := errgroup.WithContext(ctx)
	for range workers {
		group.Go(func() error {
			own, err := pgx.ConnectConfig(ctx, conn.Config())
			if err != nil {
				return err
			}
			defer func() { _ = own.Close(context.WithoutCancel(ctx)) }()
			for t := range queue {
				lines, err := labels.dumpRows(ctx, own, t, now)
				if err != nil {
					return fmt.Errorf("dump %s: %w", t.name, err)
				}
				writing.Lock()
				err = t.write(w, lines)
				writing.Unlock()
				if err != nil {
					return err
				}
			}
			return nil
		})
	}
	return group.Wait()
}

func (t dumpTable) write(w io.Writer, lines []string) error {
	names := make([]string, len(t.columns))
	for i, c := range t.columns {
		names[i] = c.name
	}
	if _, err := fmt.Fprintf(w, "%s%s %s\n", dumpSchemaPrefix, t.name, strings.Join(names, ",")); err != nil {
		return err
	}
	for _, line := range lines {
		if _, err := io.WriteString(w, line+"\n"); err != nil {
			return err
		}
	}
	return nil
}

func dumpTables(ctx context.Context, conn *pgx.Conn) ([]dumpTable, error) {
	const columns = `
		SELECT c.relname, a.attname, format_type(a.atttypid, NULL),
			a.attidentity <> '' OR COALESCE(pg_get_expr(d.adbin, d.adrelid) LIKE 'nextval(%', false),
			COALESCE(a.attnum = ANY (pk.conkey), false),
			COALESCE((SELECT f.confrelid::regclass::text FROM pg_constraint f
				WHERE f.conrelid = c.oid AND f.contype = 'f' AND f.conkey = ARRAY[a.attnum] LIMIT 1), '')
		FROM pg_class c
		JOIN pg_attribute a ON a.attrelid = c.oid AND a.attnum > 0 AND NOT a.attisdropped
		LEFT JOIN pg_attrdef d ON d.adrelid = c.oid AND d.adnum = a.attnum
		LEFT JOIN pg_constraint pk ON pk.conrelid = c.oid AND pk.contype = 'p'
		WHERE c.relnamespace = 'public'::regnamespace AND c.relkind IN ('r', 'p') AND NOT c.relispartition
		ORDER BY c.relname, a.attnum`
	rows, err := conn.Query(ctx, columns) //nolint:rowserrcheck // pgx.ForEachRow returns it.
	if err != nil {
		return nil, err
	}
	var tables []dumpTable
	var table string
	var c dumpColumn
	_, err = pgx.ForEachRow(rows, []any{&table, &c.name, &c.kind, &c.generated, &c.key, &c.references}, func() error {
		if len(tables) == 0 || tables[len(tables)-1].name != table {
			tables = append(tables, dumpTable{name: table})
		}
		last := &tables[len(tables)-1]
		last.columns = append(last.columns, c)
		return nil
	})
	return tables, err
}

func loadCatalogLabels(ctx context.Context, conn *pgx.Conn) (*catalogLabels, error) {
	l := new(catalogLabels)
	var err error
	load := func(sql string) map[string]string {
		out := make(map[string]string)
		if err != nil {
			return out
		}
		var rows pgx.Rows
		if rows, err = conn.Query(ctx, sql); err != nil { //nolint:rowserrcheck // pgx.ForEachRow returns it.
			return out
		}
		var id, label string
		_, err = pgx.ForEachRow(rows, []any{&id, &label}, func() error {
			out[id] = label
			return nil
		})
		return out
	}
	l.folders = load(`SELECT id::text, 'library(' || name || ')' FROM media_folders`)
	l.files = load(`SELECT id::text, 'file(' || file_path || ')' FROM media_files`)
	l.people = load(`SELECT id::text, 'person(' || name || '|' || tmdb_id || '|' || tvdb_id || '|' || imdb_id || ')' FROM people`)
	// IDs made from a provider ID or from one file's path must agree. The rest
	// are named by what they stand for: Sonyflake IDs, and the path-based ID of
	// an unmatched title with several files, which comes from the file a worker
	// happened to reach first.
	l.content = load(`
		WITH items AS (
			SELECT i.content_id, f.files, 'item(' || i.type || '|' || COALESCE(i.title, '') || '|' || COALESCE(i.year, 0) || '|' || COALESCE(f.first, '') || ')' AS label
			FROM media_items i
			LEFT JOIN (SELECT content_id, count(*) AS files, min(file_path COLLATE "C") AS first FROM media_files GROUP BY 1) f ON f.content_id = i.content_id
		)
		SELECT content_id, label FROM items WHERE content_id ~ '^[0-9]+$' OR (content_id LIKE 'local-%' AND files > 1)
		UNION ALL
		SELECT s.content_id, 'season(' || i.label || '|' || s.season_number || ')' FROM seasons s JOIN items i ON i.content_id = s.series_id
		WHERE s.content_id ~ '^[0-9]+$'
		UNION ALL
		SELECT e.content_id, 'episode(' || i.label || '|' || e.season_number || '|' || e.episode_number || ')'
		FROM episodes e JOIN items i ON i.content_id = e.series_id
		WHERE e.content_id ~ '^[0-9]+$'`)
	set := func(sql string) map[string]bool {
		out := make(map[string]bool)
		for id := range load(sql) {
			out[id] = true
		}
		return out
	}
	l.local = set(`SELECT content_id, '' FROM media_items WHERE content_id LIKE 'local-%'
		UNION ALL SELECT content_id, '' FROM media_extras WHERE content_id LIKE 'local-%'`)
	l.several = set(`SELECT content_id, '' FROM media_files WHERE content_id LIKE 'movie-%' GROUP BY 1 HAVING count(*) > 1`)
	l.claims = set(`SELECT concat_ws(' ', media_folder_id, content_id, kind, claim), '' FROM (
			SELECT *, bool_and(missing_since IS NOT NULL) OVER (PARTITION BY content_id) AS gone FROM media_files WHERE content_id LIKE 'movie-%') files,
		LATERAL (VALUES ('root', canonical_root_path), ('root', observed_root_path), ('group', content_group_key)) places (kind, claim)
		WHERE (missing_since IS NULL OR gone) AND claim <> ''`)
	l.matched = set(`SELECT f.id::text, '' FROM movie_match_queue q JOIN media_files f ON f.id = q.media_file_id JOIN media_items i ON i.content_id = f.content_id
		WHERE lower(trim(i.status)) NOT IN ('pending', 'unmatched', 'ambiguous')`)
	l.workerOnly = set(`SELECT s.media_folder_id || ' ' || s.root_path, '' FROM skipped_media_roots s WHERE s.reason = '` + missingFolderIDs + `'
		AND EXISTS (SELECT 1 FROM media_files f WHERE f.media_folder_id = s.media_folder_id
			AND COALESCE(NULLIF(f.observed_root_path, ''), regexp_replace(f.file_path, '/[^/]*$', '')) = s.root_path)
		AND NOT EXISTS (SELECT 1 FROM media_files f WHERE f.media_folder_id = s.media_folder_id AND f.canonical_root_path = s.root_path)`)
	l.below = make(map[string]int)
	for _, place := range load(`SELECT id::text, media_folder_id || ' ' || file_path FROM media_files WHERE missing_since IS NULL`) {
		for i := strings.LastIndexByte(place, '/'); i > 0; i = strings.LastIndexByte(place[:i], '/') {
			l.below[place[:i]]++
		}
	}
	l.takenBack = set(`SELECT e.id::text, '' FROM catalog_item_change_events e
		WHERE e.change = 'removed' AND EXISTS (SELECT 1 FROM catalog_item_change_events later
			WHERE later.content_id = e.content_id AND later.library_id = e.library_id AND later.change = 'added' AND later.id > e.id)`)
	if err == nil {
		err = conn.QueryRow(ctx, "SELECT min(tstamp) - interval '1 day', now() + interval '1 hour' FROM goose_db_version").Scan(&l.oldest, &l.newest)
	}
	if err != nil {
		return nil, fmt.Errorf("name generated IDs: %w", err)
	}
	return l, nil
}

// dumpRows returns the table's lines in order.
func (l *catalogLabels) dumpRows(ctx context.Context, conn *pgx.Conn, t dumpTable, now time.Time) ([]string, error) {
	rows, err := conn.Query(ctx, "SELECT to_jsonb(t) FROM "+pgx.Identifier{t.name}.Sanitize()+" t") //nolint:rowserrcheck // pgx.ForEachRow returns it.
	if err != nil {
		return nil, err
	}
	var lines []string
	var raw []byte
	_, err = pgx.ForEachRow(rows, []any{&raw}, func() error {
		var row map[string]any
		dec := json.NewDecoder(bytes.NewReader(raw))
		dec.UseNumber()
		if err := dec.Decode(&row); err != nil {
			return err
		}
		table := t.name
		if l.isRacing(table, row) {
			table = racingPrefix + table
		}
		if t.name == "skipped_media_roots" {
			l.settleSkipped(row)
		}
		labels, gone := l, l.ofGoneLibrary(t, row)
		if gone {
			// An unmatched title that came back with its library has its old ID
			// again only if a worker read the same file first.
			labels = &catalogLabels{files: l.files, folders: l.folders, people: l.people, oldest: l.oldest, newest: l.newest}
		}
		key := make(map[string]any)
		for _, c := range t.columns {
			value, keep := labels.canonical(t.name, c, row[c.name], now)
			if !keep {
				delete(row, c.name)
				continue
			}
			if gone && !dumpDistinctTables[t.name] && dumpTitleColumns[c.name] && value != nil {
				// Once such a title is matched, its new ID also reaches what the
				// deleted library left behind, but only under the old ID.
				value = "a title of a deleted library"
			}
			row[c.name] = value
			if c.key {
				key[c.name] = value
			}
		}
		if isTemporary(t.name, row) {
			return nil
		}
		line, err := formatDumpLine(table, key, row)
		lines = append(lines, line)
		return err
	})
	slices.Sort(lines)
	if dumpDistinctTables[t.name] {
		lines = slices.Compact(lines)
	}
	return lines, err
}

// settleSkipped replaces what depends on who wrote a skipped folder's row last.
func (l *catalogLabels) settleSkipped(row map[string]any) {
	root := fmt.Sprint(row["root_path"])
	// Whichever file a worker reached first.
	if sample, ok := row["sample_file_path"].(string); ok && strings.HasPrefix(sample, root) {
		row["sample_file_path"] = "a file in the folder"
	}
	// A match worker counts every file below the folder, the scan only those it
	// takes for the title's.
	count, err := strconv.Atoi(fmt.Sprint(row["file_count"]))
	if err == nil && count > 0 && count <= l.below[fmt.Sprintf("%v %s", row["media_folder_id"], root)] {
		row["file_count"] = "some or all of its files"
	}
}

// ofGoneLibrary reports a row left over from a deleted library.
func (l *catalogLabels) ofGoneLibrary(t dumpTable, row map[string]any) bool {
	return slices.ContainsFunc(t.columns, func(c dumpColumn) bool {
		return isFolderColumn(t.name, c) && row[c.name] != nil && l.folders[fmt.Sprint(row[c.name])] == ""
	})
}

const missingFolderIDs = "missing_folder_ids"

// isRacing reports a row that dumpRacingRows describes, from its raw values.
func (l *catalogLabels) isRacing(table string, row map[string]any) bool {
	value := func(column string) string { return fmt.Sprint(row[column]) }
	switch table {
	case "media_item_groups":
		return l.mayClaim(row, "group", "content_group_key")
	case "media_item_roots":
		return l.mayClaim(row, "root", "canonical_root_path")
	case "movie_match_queue":
		return l.matched[value("media_file_id")] && row["state"] == "pending" && row["deferred_extra_paths"] == nil &&
			row["rerun_requested"] != true && row["lease_forced_rerun"] != true
	case "skipped_media_roots":
		return row["reason"] == missingFolderIDs && l.workerOnly[value("media_folder_id")+" "+value("root_path")]
	case changeQueueTable:
		return l.takenBack[value("id")]
	}
	return false
}

// mayClaim reports whether a claim is that of a film with several files, one of
// which is where the claim says. A claim of any other place is wrong.
func (l *catalogLabels) mayClaim(row map[string]any, kind, column string) bool {
	film := fmt.Sprint(row["content_id"])
	return l.several[film] && l.claims[fmt.Sprintf("%v %s %s %v", row["media_folder_id"], film, kind, row[column])]
}

// isTemporary reports a change announced for a replaced ID. Such an ID comes
// from the clock or from whichever file was read first, so two runs of one
// build announce different ones.
func isTemporary(table string, row map[string]any) bool {
	return dumpDistinctTables[table] && row["content_id"] == replacedID
}

func formatDumpLine(table string, key, row map[string]any) (string, error) {
	var out bytes.Buffer
	enc := json.NewEncoder(&out)
	enc.SetEscapeHTML(false)
	out.WriteString(table + "\t")
	if err := enc.Encode(key); err != nil {
		return "", err
	}
	out.Truncate(out.Len() - 1)
	out.WriteByte('\t')
	if err := enc.Encode(row); err != nil {
		return "", err
	}
	return strings.TrimSuffix(out.String(), "\n"), nil
}

// canonical returns the value to compare, and whether to compare it at all.
func (l *catalogLabels) canonical(table string, c dumpColumn, value any, now time.Time) (any, bool) {
	name := table + "." + c.name
	if _, ignored := dumpIgnoredColumns[name]; ignored {
		return nil, false
	}
	if value == nil {
		return nil, true
	}
	text := fmt.Sprint(value)
	switch {
	case isFileColumn(table, c):
		return cmp.Or(l.files[text], "file(gone)"), true
	case isFolderColumn(table, c):
		return cmp.Or(l.folders[text], "library(gone)"), true
	case c.references == "people", table == "people" && c.name == "id":
		return cmp.Or(l.people[text], "person(gone)"), true
	case c.generated, c.name == "id" && (sonyflakePattern.MatchString(text) || ulidPattern.MatchString(text)):
		return nil, false
	case strings.HasPrefix(c.kind, "timestamp") && !dumpKeptTimes[name]:
		at, err := time.Parse(time.RFC3339Nano, text)
		if err != nil {
			return text, true
		}
		return coarseTime(at.Sub(now)), true
	case c.kind == "uuid":
		return "set", true
	}
	return l.relabel(value), true
}

// coarseTime tells what is due from what waits. Schedules carry a random part,
// and a dump comes seconds after what it shows, so it tells seconds from minutes
// and hours, and tomorrow from next month, but no more.
func coarseTime(ahead time.Duration) string {
	switch {
	case ahead > time.Hour:
		return fmt.Sprintf("in %d days", int(ahead.Hours()/24+0.5))
	case ahead > 10*time.Minute:
		return "within the hour"
	case ahead > time.Second: // The shortest retry comes after 15.
		return "within minutes"
	default:
		return "set"
	}
}

var (
	generatedPattern = regexp.MustCompile(`[0-9]{15,20}|local-[0-9a-f]{28}`)
	sonyflakePattern = regexp.MustCompile(`^[0-9]{15,20}$`)
	ulidPattern      = regexp.MustCompile(`^[0-9A-HJKMNP-TV-Z]{26}$`)
)

// replacedID stands for a generated ID that no title, season, episode or extra
// has anymore: the title was matched or merged since, or its files are gone.
const replacedID = "an ID no longer in use"

// generated reports whether a number that no title has can be the ID of one
// that is gone. The upper bits of a generated ID count the 10 ms since the
// start of 2024. Any other long number is part of the value, such as a path.
func (l *catalogLabels) generated(id string) bool {
	n, err := strconv.ParseInt(id, 10, 64)
	if err != nil {
		return false
	}
	at := time.Date(2024, time.January, 1, 0, 0, 0, 0, time.UTC).Add(time.Duration(n>>24) * 10 * time.Millisecond)
	return at.After(l.oldest) && at.Before(l.newest)
}

// relabel replaces generated content IDs anywhere inside a value.
func (l *catalogLabels) relabel(value any) any {
	switch v := value.(type) {
	case string:
		if len(v) < 15 {
			return v
		}
		return generatedPattern.ReplaceAllStringFunc(v, func(id string) string {
			switch label := l.content[id]; {
			case label != "":
				return label
			case l.local[id], !strings.HasPrefix(id, "local-") && !l.generated(id):
				return id
			default:
				return replacedID
			}
		})
	case json.Number:
		return v.String()
	case []any:
		for i := range v {
			v[i] = l.relabel(v[i])
		}
	case map[string]any:
		for name := range v {
			v[name] = l.relabel(v[name])
		}
	}
	return value
}

// DumpDiff lists what differs between two sets of dumps.
type DumpDiff struct {
	Base, Head string // the directories compared
	Dumps      int    // pairs compared
	Rows       int    // rows compared on the base side
	Notes      []string
	Tables     []TableDiff
	// OneSided counts the rows, or values, of each table and column that only
	// one side has. Nothing says whether they are right.
	OneSided map[string]int
	// Racing counts the rows of dumpRacingRows in each table.
	Racing map[string]*RacingRows
}

// RacingRows counts rows that depend on which worker was first.
type RacingRows struct {
	Base, Head int      // over all dumps
	Uneven     []string // the dumps where the sides differ, with both numbers
}

// TableDiff is one table's differing rows in one dump.
type TableDiff struct {
	Dump, Table string
	OnlyBase    int
	OnlyHead    int
	Examples    []string
}

func (d *DumpDiff) tableNames() string {
	var names []string
	for _, t := range d.Tables {
		names = append(names, t.Table)
	}
	slices.Sort(names)
	return strings.Join(slices.Compact(names), ", ")
}

// Same reports that every row agreed.
func (d *DumpDiff) Same() bool { return len(d.Tables) == 0 }

func (d *DumpDiff) formatNotes() string {
	var b strings.Builder
	for _, name := range slices.Sorted(maps.Keys(d.OneSided)) {
		fmt.Fprintf(&b, "**Not compared:** only one side has %s. Up to %d rows hold a value. Check them yourself.\n", name, d.OneSided[name])
	}
	for _, note := range d.Notes {
		fmt.Fprintf(&b, "Note: %s\n", note)
	}
	for _, table := range slices.Sorted(maps.Keys(d.Racing)) {
		if uneven := d.Racing[table].Uneven; len(uneven) > 0 {
			fmt.Fprintf(&b, "Note: %s in `%s`, base and head: %s\n", dumpRacingRows[table], table, strings.Join(uneven, ", "))
		}
	}
	return b.String()
}

// formatTables lists the differences with at most examples rows each.
func (d *DumpDiff) formatTables(examples int) string {
	var b strings.Builder
	for _, t := range d.Tables {
		fmt.Fprintf(&b, "- `%s` after %s: %d rows only in base, %d only in head\n", t.Table, t.Dump, t.OnlyBase, t.OnlyHead)
		for _, line := range t.Examples[:min(examples, len(t.Examples))] {
			fmt.Fprintf(&b, "  - %s\n", line)
		}
	}
	return b.String()
}

// DiffDumpDirs compares the dumps of the same names in two directories.
func DiffDumpDirs(base, head string) (*DumpDiff, error) {
	names := make(map[string]int)
	for i, dir := range []string{base, head} {
		paths, err := filepath.Glob(filepath.Join(dir, "*.dump"))
		if err != nil {
			return nil, err
		}
		if len(paths) == 0 {
			return nil, fmt.Errorf("%s holds no dumps", dir)
		}
		for _, path := range paths {
			names[filepath.Base(path)] |= 1 << i
		}
	}
	diff := &DumpDiff{Base: base, Head: head, OneSided: make(map[string]int), Racing: make(map[string]*RacingRows)}
	for _, name := range slices.Sorted(maps.Keys(names)) {
		if names[name] != 3 {
			return nil, fmt.Errorf("only one side has %s", name)
		}
		if err := diff.addPair(name, filepath.Join(base, name), filepath.Join(head, name)); err != nil {
			return nil, err
		}
	}
	return diff, nil
}

type dump struct {
	path     string
	removals string // whether a rename keeps queued removals
	columns  map[string][]string
	sums     map[string]hash.Hash      // of each table's lines
	lines    map[string]int            // number of each table's lines
	racing   map[string]int            // how many of them are racing rows
	rows     map[string]map[string]int // table, then line, then count
}

// openDump reads a dump without keeping its rows, which can take gigabytes.
func openDump(path string) (*dump, error) {
	d := &dump{path: path, columns: make(map[string][]string), sums: make(map[string]hash.Hash), lines: make(map[string]int),
		racing: make(map[string]int), rows: make(map[string]map[string]int)}
	err := d.each(func(table, line string) {
		if d.sums[table] == nil {
			d.sums[table] = sha256.New()
		}
		_, _ = io.WriteString(d.sums[table], line+"\n")
		d.lines[table]++
		if strings.HasPrefix(line, racingPrefix) {
			d.racing[table]++
		}
	})
	return d, err
}

// load keeps the rows of the tables where the two dumps differ.
func (d *dump) load(other *dump) error {
	differs := make(map[string]bool)
	for table := range d.sums {
		differs[table] = other.sums[table] == nil || !slices.Equal(d.columns[table], other.columns[table]) ||
			!bytes.Equal(d.sums[table].Sum(nil), other.sums[table].Sum(nil))
	}
	return d.each(func(table, line string) {
		if !differs[table] {
			return
		}
		name, rest, _ := strings.Cut(line, "\t")
		if d.rows[name] == nil {
			d.rows[name] = make(map[string]int)
		}
		d.rows[name][rest]++
	})
}

// each calls visit for every row with the table it belongs to.
func (d *dump) each(visit func(table, line string)) error {
	path := d.path
	f, err := os.Open(path) //nolint:gosec // Path given by the operator.
	if err != nil {
		return err
	}
	defer func() { _ = f.Close() }()
	lines := bufio.NewReaderSize(f, 1<<20)
	table := ""
	for {
		line, err := lines.ReadString('\n')
		if errors.Is(err, io.EOF) && line == "" {
			return nil
		}
		if err != nil {
			return fmt.Errorf("read %s: %w", path, err)
		}
		line = strings.TrimSuffix(line, "\n")
		if kept, ok := strings.CutPrefix(line, dumpRemovalsPrefix); ok {
			d.removals = kept
			continue
		}
		if schema, ok := strings.CutPrefix(line, dumpSchemaPrefix); ok {
			name, columns, _ := strings.Cut(schema, " ")
			table, d.columns[name] = name, strings.Split(columns, ",")
			continue
		}
		visit(table, line)
	}
}

func (d *DumpDiff) addPair(name, basePath, headPath string) error {
	base, err := openDump(basePath)
	if err != nil {
		return err
	}
	head, err := openDump(headPath)
	if err != nil {
		return err
	}
	if err := errors.Join(base.load(head), head.load(base)); err != nil {
		return err
	}
	d.Dumps++
	for _, count := range base.lines {
		d.Rows += count
	}
	note := func(format string, args ...any) {
		if text := fmt.Sprintf(format, args...); !slices.Contains(d.Notes, text) {
			d.Notes = append(d.Notes, text)
		}
	}
	if base.removals != head.removals {
		note("silo_rename_content_ids treats queued removals differently in the two databases, because it follows how PostgreSQL laid out its own tables. "+
			"One side's migrations moved a table, or changed the function. Removals in %s aren't compared", changeQueueTable)
		for _, rows := range []map[string]int{base.rows[changeQueueTable], head.rows[changeQueueTable]} {
			maps.DeleteFunc(rows, func(line string, _ int) bool { return strings.Contains(line, `"change":"removed"`) })
		}
	}
	tables := maps.Clone(base.columns)
	maps.Copy(tables, head.columns)
	for _, table := range slices.Sorted(maps.Keys(tables)) {
		if base.columns[table] == nil || head.columns[table] == nil {
			d.oneSided("table "+table, base.lines[table]+head.lines[table])
			continue
		}
		var uneven []string
		for _, column := range slices.Concat(base.columns[table], head.columns[table]) {
			if slices.Contains(base.columns[table], column) != slices.Contains(head.columns[table], column) {
				uneven = append(uneven, column)
			}
		}
		if len(uneven) > 0 {
			for _, column := range uneven {
				d.oneSided(table+"."+column, 0)
			}
			for _, rows := range []map[string]map[string]int{base.rows, head.rows} {
				for _, name := range []string{table, racingPrefix + table} {
					var values map[string]int
					if rows[name], values, err = dropColumns(rows[name], uneven); err != nil {
						return err
					}
					for column, count := range values {
						d.oneSided(table+"."+column, count)
					}
				}
			}
		}
		if b, h := base.racing[table], head.racing[table]; b+h > 0 {
			d.countRacing(table, strings.TrimSuffix(name, ".dump"), b, h)
			addSharedKeys(base.rows, head.rows, table)
		}
		if t := diffRows(base.rows[table], head.rows[table]); t.OnlyBase+t.OnlyHead > 0 {
			t.Dump, t.Table = strings.TrimSuffix(name, ".dump"), table
			d.Tables = append(d.Tables, t)
		}
	}
	return nil
}

func (d *DumpDiff) oneSided(name string, count int) {
	d.OneSided[name] = max(d.OneSided[name], count)
}

func (d *DumpDiff) countRacing(table, dump string, base, head int) {
	if d.Racing[table] == nil {
		d.Racing[table] = new(RacingRows)
	}
	r := d.Racing[table]
	r.Base, r.Head = r.Base+base, r.Head+head
	if base != head {
		r.Uneven = append(r.Uneven, fmt.Sprintf("%d and %d after %s", base, head, dump))
	}
}

// addSharedKeys moves the racing rows of a table to its other rows where the
// other side has a row with the same key, racing or not. A table without keys
// can hold the same row twice, a removal that was taken back and one that
// lasts, so there only racing rows are compared with racing ones.
func addSharedKeys(base, head map[string]map[string]int, table string) {
	keyOf := func(line string) string {
		if key, _, _ := strings.Cut(line, "\t"); key != "{}" {
			return key
		}
		return line
	}
	keysOf := func(side map[string]map[string]int) map[string]bool {
		keys := make(map[string]bool)
		for line := range side[racingPrefix+table] {
			keys[keyOf(line)] = true
		}
		for line := range side[table] {
			if key := keyOf(line); key != line {
				keys[key] = true
			}
		}
		return keys
	}
	inBase, inHead := keysOf(base), keysOf(head)
	for _, side := range []map[string]map[string]int{base, head} {
		for line, count := range side[racingPrefix+table] {
			if key := keyOf(line); inBase[key] && inHead[key] {
				if side[table] == nil {
					side[table] = make(map[string]int)
				}
				side[table][line] += count
			}
		}
	}
}

// dropColumns removes columns from rows, and counts the values it removed.
func dropColumns(rows map[string]int, columns []string) (out, values map[string]int, err error) {
	out, values = make(map[string]int, len(rows)), make(map[string]int)
	for line, count := range rows {
		key, row, err := parseDumpLine(line)
		if err != nil {
			return nil, nil, err
		}
		for _, column := range columns {
			if row[column] != nil {
				values[column] += count
			}
			delete(row, column)
			delete(key, column)
		}
		text, err := formatDumpLine("", key, row)
		if err != nil {
			return nil, nil, err
		}
		out[strings.TrimPrefix(text, "\t")] += count
	}
	return out, values, nil
}

func parseDumpLine(line string) (key, row map[string]any, err error) {
	keyText, rowText, _ := strings.Cut(line, "\t")
	err = errors.Join(json.Unmarshal([]byte(keyText), &key), json.Unmarshal([]byte(rowText), &row))
	return key, row, err
}

// diffRows counts the rows each side has alone, and pairs those with the same
// key to show only the columns that differ.
func diffRows(base, head map[string]int) TableDiff {
	var t TableDiff
	onlyBase, onlyHead := make(map[string][]string), make(map[string][]string)
	extra := func(from, other map[string]int, count *int, byKey map[string][]string) {
		for line, n := range from {
			if n -= other[line]; n > 0 {
				*count += n
				key, _, _ := strings.Cut(line, "\t")
				byKey[key] = append(byKey[key], line)
			}
		}
	}
	extra(base, head, &t.OnlyBase, onlyBase)
	extra(head, base, &t.OnlyHead, onlyHead)
	keys := maps.Clone(onlyBase)
	maps.Copy(keys, onlyHead)
	const keep = 50
	for _, key := range slices.Sorted(maps.Keys(keys)) {
		if len(t.Examples) == keep {
			break
		}
		switch b, h := onlyBase[key], onlyHead[key]; {
		case len(b) == 1 && len(h) == 1 && key != "{}":
			t.Examples = append(t.Examples, key+": "+columnDiff(b[0], h[0]))
		default:
			for _, line := range b {
				t.Examples = append(t.Examples, "base only: "+shorten(line, 600))
			}
			for _, line := range h {
				t.Examples = append(t.Examples, "head only: "+shorten(line, 600))
			}
		}
	}
	return t
}

func columnDiff(base, head string) string {
	_, b, errBase := parseDumpLine(base)
	_, h, errHead := parseDumpLine(head)
	if errBase != nil || errHead != nil {
		return shorten(base, 300) + " / " + shorten(head, 300)
	}
	var out []string
	for _, column := range slices.Sorted(maps.Keys(b)) {
		if was, is := fmt.Sprintf("%#v", b[column]), fmt.Sprintf("%#v", h[column]); was != is {
			out = append(out, fmt.Sprintf("%s %s -> %s", column, shorten(was, 160), shorten(is, 160)))
		}
	}
	return strings.Join(out, "; ")
}

func shorten(text string, limit int) string {
	if len(text) <= limit {
		return text
	}
	return text[:limit] + "... (" + strconv.Itoa(len(text)) + " bytes)"
}
