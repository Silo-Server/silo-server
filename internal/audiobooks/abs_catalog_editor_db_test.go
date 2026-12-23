package audiobooks

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/Silo-Server/silo-server/internal/audiobooks/abs"
	"github.com/Silo-Server/silo-server/internal/catalog"
	"github.com/Silo-Server/silo-server/internal/models"
	"github.com/Silo-Server/silo-server/internal/scanner"
)

// absEditFixture is one scanned book whose stub ffprobe tags it and logs
// each read.
type absEditFixture struct {
	t                 *testing.T
	pool              *pgxpool.Pool
	folder            *models.MediaFolder
	ffprobe, probeLog string
	id                string
	editor            *ABSCatalogEditor
	store             *ABSMediaStore
}

func newABSEditFixture(t *testing.T) *absEditFixture {
	t.Helper()
	dsn := os.Getenv("SILO_TEST_DATABASE_URL")
	if dsn == "" {
		t.Skip("SILO_TEST_DATABASE_URL is not set")
	}
	ctx := t.Context()
	pool, err := pgxpool.New(ctx, dsn)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(pool.Close)
	root, tools := t.TempDir(), t.TempDir()
	part := filepath.Join(root, "Tag Author", "Tag Title", "part1.mp3")
	if err := os.MkdirAll(filepath.Dir(part), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(part, []byte("audio"), 0o644); err != nil {
		t.Fatal(err)
	}
	f := &absEditFixture{t: t, pool: pool, ffprobe: filepath.Join(tools, "ffprobe"), probeLog: filepath.Join(tools, "probes.log")}
	writeRefreshTestTool(t, f.ffprobe, `#!/bin/sh
for last; do :; done
echo "$last" >> '`+f.probeLog+`'
cat <<'JSON'
{"format":{"format_name":"mp3","duration":"60.0","size":"1","bit_rate":"64000","tags":{"title":"Tag Title","artist":"Tag Author","narrator":"Tag Narrator","genre":"Tag Genre","date":"2001","series":"Tag Saga","series-part":"1","comment":"Tag overview"}},"streams":[{"index":0,"codec_type":"audio","codec_name":"mp3","channels":2}],"chapters":[{"id":0,"start_time":"0.000000","end_time":"60.000000","tags":{"title":"Tag Chapter"}}]}
JSON
`)
	var folderID int
	if err := pool.QueryRow(ctx, `INSERT INTO media_folders (type, name) VALUES ('audiobooks', $1) RETURNING id`,
		fmt.Sprintf("abs-edit-%d", time.Now().UnixNano())).Scan(&folderID); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		bg := context.Background()
		_, _ = pool.Exec(bg, `DELETE FROM media_items WHERE content_id IN (SELECT content_id FROM media_item_libraries WHERE media_folder_id = $1)`, folderID)
		_, _ = pool.Exec(bg, `DELETE FROM media_files WHERE media_folder_id = $1`, folderID)
		_, _ = pool.Exec(bg, `DELETE FROM media_folders WHERE id = $1`, folderID)
	})
	f.folder = &models.MediaFolder{ID: folderID, Type: "audiobooks", Paths: []string{root}, Enabled: true}
	f.scan(false)
	f.id = bookContentID(t, ctx, pool, part)
	items := catalog.NewItemRepository(pool)
	f.editor = &ABSCatalogEditor{Pool: pool, Items: items, People: catalog.NewPersonRepository(pool)}
	f.store = &ABSMediaStore{Items: items, Files: scanner.NewFileRepository(pool), Pool: pool}
	return f
}

// scan scans the library; with reread it reads every book's tags again, as
// a scan of changed files does, and checks that it did.
func (f *absEditFixture) scan(reread bool) {
	f.t.Helper()
	ctx := f.t.Context()
	if reread {
		truncateProbeLog(f.t, f.probeLog)
		ctx = scanner.WithAudiobookLibraryTagReread(ctx)
	}
	s := scanner.NewScanner(scanner.NewFileRepository(f.pool), f.ffprobe, nil, 1, false, time.Hour)
	if _, err := s.ScanAudiobookFolder(ctx, f.folder, true); err != nil {
		f.t.Fatal(err)
	}
	if reread && len(probedParts(f.t, f.probeLog)) == 0 {
		f.t.Fatal("the rescan did not read the book's tags")
	}
}

// editedBook is what the ABS store reads of the book.
type editedBook struct {
	title, tagline, overview, studios, genres, credits, series, chapters string
	year                                                                 int
}

func (f *absEditFixture) read() editedBook {
	f.t.Helper()
	item, err := f.store.GetAudiobookByID(f.t.Context(), f.id, catalog.AccessFilter{})
	if err != nil || item == nil {
		f.t.Fatalf("read book: %v", err)
	}
	var credits, chapters, series []string
	for _, p := range item.People {
		credits = append(credits, fmt.Sprintf("%d %s", p.Kind, p.Name))
	}
	for _, c := range item.AudiobookChapters {
		chapters = append(chapters, fmt.Sprintf("%s %g-%g", c.Title, c.StartSeconds, c.EndSeconds))
	}
	for _, s := range item.AudiobookSeries {
		idx := "-"
		if s.Index != nil {
			idx = strconv.FormatFloat(*s.Index, 'f', -1, 64)
		}
		series = append(series, s.Name+" #"+idx)
	}
	return editedBook{
		title: item.Title, tagline: item.Tagline, overview: item.Overview, year: item.Year,
		studios: strings.Join(item.Studios, ","), genres: strings.Join(item.Genres, ","),
		credits: strings.Join(credits, ","), series: strings.Join(series, ","), chapters: strings.Join(chapters, ","),
	}
}

// An edit through the Audiobookshelf API survives a scan that reads the
// book's tags again: each edited field keeps its value under its lock, the
// chapter list stays over the files' chapters, and an author or series
// rename stays on the book.
func TestABSEditsSurviveRescanDB(t *testing.T) {
	f := newABSEditFixture(t)
	ctx := t.Context()
	text := func(s string) *string { return &s }
	year, position := 1999, 2.5
	if err := f.editor.UpdateBook(ctx, f.id, abs.BookEdit{
		Title: text("Edited Title"), Subtitle: text("Edited Subtitle"), Description: text("Edited overview"),
		Publisher: text("Edited House"), PublishedYear: &year, Genres: &[]string{"Edited Genre"},
		Authors: &[]string{"Edited Author"}, Narrators: &[]string{"Edited Narrator"},
		Series: &[]abs.SeriesEdit{{Name: "Edited Saga", Sequence: &position}},
	}); err != nil {
		t.Fatal(err)
	}
	if err := f.editor.SetChapters(ctx, f.id, []abs.ChapterABS{{Start: 0, End: 25, Title: "One"}, {Start: 25, End: 60, Title: "Two"}}); err != nil {
		t.Fatal(err)
	}
	want := editedBook{
		title: "Edited Title", tagline: "Edited Subtitle", overview: "Edited overview", year: 1999,
		studios: "Edited House", genres: "Edited Genre", credits: "7 Edited Author,8 Edited Narrator",
		series: "Edited Saga #2.5", chapters: "One 0-25,Two 25-60",
	}
	if got := f.read(); got != want {
		t.Fatalf("after the edit, book = %+v, want %+v", got, want)
	}
	f.scan(true)
	if got := f.read(); got != want {
		t.Fatalf("after a rescan, book = %+v, want %+v", got, want)
	}

	var authorID int64
	if err := f.pool.QueryRow(ctx, `SELECT person_id FROM item_people WHERE content_id = $1 AND kind = 7`, f.id).Scan(&authorID); err != nil {
		t.Fatal(err)
	}
	if _, merged, err := f.editor.RenameAuthor(ctx, strconv.FormatInt(authorID, 10), "Renamed Author"); err != nil || merged {
		t.Fatalf("RenameAuthor: merged %v, %v", merged, err)
	}
	if err := f.editor.RenameSeries(ctx, abs.SeriesID("Edited Saga"), "Renamed Saga"); err != nil {
		t.Fatal(err)
	}
	f.scan(true)
	want.credits, want.series = "7 Renamed Author,8 Edited Narrator", "Renamed Saga #2.5"
	if got := f.read(); got != want {
		t.Fatalf("after renames and a rescan, book = %+v, want %+v", got, want)
	}
	var locked []int
	if err := f.pool.QueryRow(ctx, `SELECT locked_fields FROM media_items WHERE content_id = $1`, f.id).Scan(&locked); err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(locked, []int{0, 1, 2, 3, 5, 13, 18}) {
		t.Errorf("locked_fields = %v, want the edited fields' locks", locked)
	}
}
