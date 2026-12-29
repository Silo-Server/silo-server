package scanbench

import (
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"
)

func TestDiffDumpDirs(t *testing.T) {
	const base = "#schema extras id,parent\n" +
		"extras\t{\"id\":\"a\"}\t{\"id\":\"a\",\"parent\":\"m1\"}\n" +
		"extras\t{\"id\":\"b\"}\t{\"id\":\"b\",\"parent\":\"m2\"}\n" +
		"#schema feed change\n" +
		"feed\t{}\t{\"change\":\"added\"}\n" +
		"feed\t{}\t{\"change\":\"added\"}\n"
	for _, tc := range []struct {
		name string
		head string
		same bool
		want []string // in the report
	}{
		{"the same rows in another order", "#schema feed change\n" +
			"feed\t{}\t{\"change\":\"added\"}\n" +
			"feed\t{}\t{\"change\":\"added\"}\n" +
			"#schema extras id,parent\n" +
			"extras\t{\"id\":\"b\"}\t{\"id\":\"b\",\"parent\":\"m2\"}\n" +
			"extras\t{\"id\":\"a\"}\t{\"id\":\"a\",\"parent\":\"m1\"}\n", true, []string{"Catalogs: same"}},
		{"another parent", strings.Replace(base, `"m2"`, `"m1"`, 1), false,
			[]string{"`extras` after pass: 1 rows only in base, 1 only in head", `{"id":"b"}: parent "m2" -> "m1"`}},
		{"a row less", strings.Replace(base, "feed\t{}\t{\"change\":\"added\"}\n", "", 1), false,
			[]string{"`feed` after pass: 1 rows only in base, 0 only in head"}},
		// A head that adds a column can still be compared by the others.
		{"a value in a new column", strings.NewReplacer("id,parent", "id,parent,kind", `"m1"`, `"m1","kind":"x"`, `"m2"`, `"m2","kind":"y"`).Replace(base), true,
			[]string{"Catalogs: same in what both sides have", "only one side has extras.kind. Up to 2 rows"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dirs := []string{t.TempDir(), t.TempDir()}
			for i, content := range []string{base, tc.head} {
				if err := os.WriteFile(filepath.Join(dirs[i], "pass.dump"), []byte(content), 0o600); err != nil {
					t.Fatal(err)
				}
			}
			diff, err := DiffDumpDirs(dirs[0], dirs[1])
			if err != nil {
				t.Fatal(err)
			}
			report := (&RunDiff{Diff: diff, Same: diff.Same()}).Format(10)
			if diff.Same() != tc.same {
				t.Errorf("Same() = %t, want %t:\n%s", diff.Same(), tc.same, report)
			}
			for _, want := range tc.want {
				if !strings.Contains(report, want) {
					t.Errorf("report lacks %q:\n%s", want, report)
				}
			}
		})
	}
}

// One build can catalog a library in two ways. That must not read as a
// difference between two builds, and must not hide one either.
func TestCompareRuns(t *testing.T) {
	run := func(owner, title string) string {
		dir := t.TempDir()
		content := "#schema extras id,parent\nextras\t{\"id\":\"a\"}\t{\"id\":\"a\",\"parent\":\"" + owner + "\"}\n" +
			"#schema items id,title\nitems\t{\"id\":\"m\"}\t{\"id\":\"m\",\"title\":\"" + title + "\"}\n"
		if err := os.WriteFile(filepath.Join(dir, "pass.dump"), []byte(content), 0o600); err != nil {
			t.Fatal(err)
		}
		return dir
	}
	for _, tc := range []struct {
		name       string
		base, head []string
		all        bool // every head run must match
		want       string
	}{
		{"a later run agrees", []string{run("m1", "A"), run("m2", "A")}, []string{run("m2", "A")}, false, "same"},
		{"one of two head runs is wrong", []string{run("m1", "A"), run("m1", "A")}, []string{run("m1", "A"), run("m2", "A")}, false, "same"},
		{"one of two head runs is wrong, and all count", []string{run("m1", "A"), run("m1", "A")}, []string{run("m1", "A"), run("m2", "A")}, true, "same in 1 of 2 head runs"},
		{"the base varies in the same table", []string{run("m1", "A"), run("m2", "A")}, []string{run("m3", "A")}, false, "inconclusive"},
		{"the head also differs elsewhere", []string{run("m1", "A"), run("m2", "A")}, []string{run("m3", "B")}, false, "DIFFERENT"},
		{"a later head run also differs elsewhere", []string{run("m1", "A"), run("m2", "A")}, []string{run("m3", "A"), run("m3", "B")}, false, "DIFFERENT"},
		{"no head run agrees, and all count", []string{run("m1", "A"), run("m1", "A")}, []string{run("m2", "A"), run("m2", "A")}, true, "DIFFERENT"},
		{"each table is what some base run gave", []string{run("m1", "A"), run("m2", "B")}, []string{run("m1", "B")}, true, "same"},
		{"the base never varies", []string{run("m1", "A"), run("m1", "A")}, []string{run("m2", "A")}, false, "DIFFERENT"},
	} {
		diff, err := compareRuns(tc.base, tc.head, tc.all)
		if err != nil {
			t.Fatal(err)
		}
		if got := diff.Verdict(); got != tc.want {
			t.Errorf("%s: verdict = %q, want %q", tc.name, got, tc.want)
		}
	}
}

// Each table can be what some base run gave while two of them contradict each
// other. Tables that say together which film a file belongs to have to match in
// one run.
func TestCompareRunsKeepsLinkedTablesTogether(t *testing.T) {
	run := func(fileOf, claimOf string) string {
		dir := t.TempDir()
		content := "#schema media_files path,content_id\nmedia_files\t{\"path\":\"a\"}\t{\"path\":\"a\",\"content_id\":\"" + fileOf + "\"}\n" +
			"#schema media_item_roots root,content_id\nmedia_item_roots\t{\"root\":\"r\"}\t{\"root\":\"r\",\"content_id\":\"" + claimOf + "\"}\n"
		if err := os.WriteFile(filepath.Join(dir, "pass.dump"), []byte(content), 0o600); err != nil {
			t.Fatal(err)
		}
		return dir
	}
	diff, err := compareRuns([]string{run("m1", "m1"), run("m2", "m2")}, []string{run("m1", "m2")}, false)
	if err != nil {
		t.Fatal(err)
	}
	if diff.Same || diff.Pieced > 0 {
		t.Errorf("a file of one film in a folder claimed for another passed: %+v", diff)
	}
}

// A row that depends on which worker was first may be missing on one side. Where
// both have it, it must be the same.
func TestDiffComparesRacingRowsBothSidesHave(t *testing.T) {
	diff := func(table, baseRows, headRows string) *DumpDiff {
		t.Helper()
		dirs := []string{t.TempDir(), t.TempDir()}
		for i, rows := range []string{baseRows, headRows} {
			if err := os.WriteFile(filepath.Join(dirs[i], "pass.dump"), []byte("#schema "+table+" root,film\n"+rows), 0o600); err != nil {
				t.Fatal(err)
			}
		}
		d, err := DiffDumpDirs(dirs[0], dirs[1])
		if err != nil {
			t.Fatal(err)
		}
		return d
	}
	claim := func(root, film string) string {
		return "racing media_item_roots\t{\"root\":\"" + root + "\"}\t{\"root\":\"" + root + "\",\"film\":\"" + film + "\"}\n"
	}
	settled := func(root, film string) string { return strings.TrimPrefix(claim(root, film), racingPrefix) }
	removal := func(film string) string {
		return "racing " + changeQueueTable + "\t{}\t{\"film\":\"" + film + "\"}\n"
	}
	lasting := func(film string) string { return strings.TrimPrefix(removal(film), racingPrefix) }
	for _, tc := range []struct {
		name, table, base, head string
		same                    bool
		baseRows, headRows      int
	}{
		{"a lost claim", "media_item_roots", claim("a", "m1") + claim("b", "m2"), claim("a", "m1"), true, 2, 1},
		{"a claim that names another film", "media_item_roots", claim("a", "m1"), claim("a", "m2"), false, 1, 1},
		{"a claim only one side calls racing", "media_item_roots", claim("a", "m1"), settled("a", "m1"), true, 1, 0},
		{"such a claim that names another film", "media_item_roots", claim("a", "m1"), settled("a", "m2"), false, 1, 0},
		{"a settled claim that is missing", "media_item_roots", claim("a", "m1") + settled("b", "m2"), claim("a", "m1"), false, 1, 1},
		{"removals without a key", changeQueueTable, removal("m1") + removal("m2"), removal("m2") + removal("m3") + removal("m4"), true, 2, 3},
		{"a removal taken back beside one that lasts", changeQueueTable, removal("m1") + lasting("m1"), lasting("m1"), true, 1, 0},
		{"a removal that lasts on one side", changeQueueTable, removal("m1"), lasting("m1"), false, 1, 0},
	} {
		d := diff(tc.table, tc.base, tc.head)
		if d.Same() != tc.same {
			t.Errorf("%s: same = %t, want %t", tc.name, d.Same(), tc.same)
		}
		if got := d.Racing[tc.table]; got == nil || got.Base != tc.baseRows || got.Head != tc.headRows {
			t.Errorf("%s: counted %+v, want %d and %d", tc.name, got, tc.baseRows, tc.headRows)
		}
	}
}

// A long number is only replaced when it can be an ID a scan generated.
func TestRelabelKeepsOtherNumbers(t *testing.T) {
	at := time.Date(2026, time.December, 29, 0, 0, 0, 0, time.UTC)
	id := strconv.FormatInt(int64(at.Sub(time.Date(2024, time.January, 1, 0, 0, 0, 0, time.UTC))/(10*time.Millisecond))<<24, 10)
	l := &catalogLabels{oldest: at.Add(-time.Hour), newest: at.Add(time.Hour)}
	if got := l.relabel("item " + id); got != "item "+replacedID {
		t.Errorf("a generated ID became %q", got)
	}
	const path = "tmdb://poster/1234567890123456.jpg"
	if got := l.relabel(path); got != path {
		t.Errorf("%q became %q", path, got)
	}
}

// Which removals the change queue holds depends on the database's layout. They
// are left out only when the two databases really behave differently.
func TestDiffLeavesOutRemovalsOnlyForDifferentLayouts(t *testing.T) {
	diff := func(baseKeeps, headKeeps string) *DumpDiff {
		t.Helper()
		dirs := []string{t.TempDir(), t.TempDir()}
		for i, content := range []string{
			"#rename keeps removals " + baseKeeps + "\n#schema catalog_item_change_events change\ncatalog_item_change_events\t{}\t{\"change\":\"added\"}\n",
			"#rename keeps removals " + headKeeps + "\n#schema catalog_item_change_events change\ncatalog_item_change_events\t{}\t{\"change\":\"added\"}\n" +
				"catalog_item_change_events\t{}\t{\"change\":\"removed\"}\n",
		} {
			if err := os.WriteFile(filepath.Join(dirs[i], "pass.dump"), []byte(content), 0o600); err != nil {
				t.Fatal(err)
			}
		}
		d, err := DiffDumpDirs(dirs[0], dirs[1])
		if err != nil {
			t.Fatal(err)
		}
		return d
	}
	if d := diff("true", "true"); d.Same() {
		t.Error("an extra removal went unnoticed although both databases behave the same")
	}
	if d := diff("true", "false"); !d.Same() || len(d.Notes) != 1 {
		t.Errorf("different layouts: same = %t with notes %q, want the same with one note", d.Same(), d.Notes)
	}
}

func TestSharedMigrations(t *testing.T) {
	base := map[string]string{"1.sql": "a", "2.sql": "b", "4.sql": "d"}
	head := map[string]string{"1.sql": "a", "2.sql": "changed", "3.sql": "c", "4.sql": "d"}
	if got := strings.Join(sharedMigrations(base, head), " "); got != "1.sql 4.sql" {
		t.Errorf("shared migrations = %q, want the two that both have unchanged", got)
	}
}
