package main

import (
	"encoding/json"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
)

const testModule = "example.com/silo"

func TestParseList(t *testing.T) {
	pins, err := parseList("# comment\n\n./internal/a TestOne  # why\n./internal/b/ TestTwo\n")
	if err != nil {
		t.Fatal(err)
	}
	want := []pin{{"./internal/a", "TestOne"}, {"./internal/b", "TestTwo"}}
	if !reflect.DeepEqual(pins, want) {
		t.Fatalf("pins = %v, want %v", pins, want)
	}
	for name, list := range map[string]string{
		"empty":        "# nothing\n",
		"subtest":      "./internal/a TestOne/sub\n",
		"listed twice": "./internal/a TestOne\n./internal/a/ TestOne\n",
	} {
		if _, err := parseList(list); err == nil {
			t.Errorf("%s: parseList(%q) succeeded", name, list)
		}
	}
}

// A package list that names another package's test would bring back the shared
// file that every pull request conflicted on.
func TestReadListsFromDirectory(t *testing.T) {
	root := t.TempDir()
	write := func(name, list string) {
		t.Helper()
		path := filepath.Join(root, filepath.FromSlash(name))
		if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte(list), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	write("README.md", "not a list\n")
	write("internal/a.txt", "./internal/a TestOne\n")
	write("internal/a/b.txt", "./internal/a/b TestTwo\n")
	pins, err := readLists([]string{root})
	if err != nil {
		t.Fatal(err)
	}
	want := []pin{{"./internal/a/b", "TestTwo"}, {"./internal/a", "TestOne"}}
	if !reflect.DeepEqual(pins, want) {
		t.Fatalf("pins = %v, want %v", pins, want)
	}
	write("internal/c.md", "./internal/c TestThree\n")
	if _, err := readLists([]string{root}); err == nil {
		t.Fatal("ignored a misnamed list")
	}
	if err := os.Remove(filepath.Join(root, "internal", "c.md")); err != nil {
		t.Fatal(err)
	}
	write("internal/a.txt", "./internal/c TestThree\n")
	if _, err := readLists([]string{root}); err == nil {
		t.Fatal("accepted another package's test")
	}
}

// The committed lists must parse and name each test once between them, so a
// malformed edit fails make test-go rather than only the CI job that has a
// database.
func TestCommittedListsAndShards(t *testing.T) {
	pins, err := readLists([]string{"../db-pins.txt", "../db-contracts.txt", "../db-contracts"})
	if err != nil {
		t.Fatal(err)
	}
	for _, shards := range [][]string{
		{"1/2", "2/2"},
		{"1/4", "2/4", "3/4", "4/4"},
		{"1/6", "2/6", "3/6", "4/6", "5/6", "6/6"},
	} {
		checkShards(t, pins, shards)
	}
	if _, err := selectShard(pins, "3/2"); err == nil {
		t.Fatal("accepted invalid shard")
	}
}

// Every package must run on exactly one shard. A package that no shard picks
// would silently stop being tested.
func TestEveryPackageRunsOnOneShard(t *testing.T) {
	pins := []pin{{"./internal/a", "TestOne"}, {"./internal/b", "TestTwo"}, {apiv2Package, "TestThree"},
		{"./cmd/silo", "TestFour"}, {"./internal/f", "TestFive"}, {"./internal/g", "TestSix"}}
	packages := []testPackage{
		{dir: "./cmd/silo", files: 4},
		{dir: "./internal/f", files: 1},
		{dir: "./internal/g", files: 1},
		{dir: "./internal/a", files: 3},
		{dir: apiv2Package, files: 9},
		{dir: "./internal/contractspec", files: 1},
		{dir: "./internal/c", files: 5},
		{dir: "./internal/d", files: 2},
		{dir: "./internal/e", files: 2},
	}
	for _, shards := range [][]string{{"all"}, {"1/2", "2/2"}, {"1/3", "2/3", "3/3"}, {"1/6", "2/6", "3/6", "4/6", "5/6", "6/6"}} {
		ran := map[string]int{}
		for i, shard := range shards {
			group, err := selectShard(pins, shard)
			if err != nil {
				t.Fatal(err)
			}
			listed := map[string]bool{}
			for _, p := range group {
				listed[p.dir] = true
			}
			unlisted, err := shardPackages(packages, pins, shard)
			if err != nil {
				t.Fatal(err)
			}
			for _, p := range unlisted {
				listed[p.dir] = true
				if len(shards) > 2 && isAPIV2Group(p.dir) != (i < apiv2Shards(pins, len(shards))) {
					t.Errorf("shard %s runs %s, which belongs with the internal/apiv2 group", shard, p.dir)
				}
			}
			for dir := range listed {
				ran[dir]++
			}
		}
		for _, p := range packages {
			if ran[p.dir] != 1 {
				t.Errorf("with shards %v, %s runs %d times", shards, p.dir, ran[p.dir])
			}
		}
	}
}

// A list given by hand can name only one part of the internal/apiv2 group. That
// must not leave a shard without tests, which fails the run.
func TestShardsWithPartOfTheAPIV2Group(t *testing.T) {
	others := []pin{{"./internal/a", "TestA"}, {"./internal/b", "TestB"}, {"./internal/c", "TestC"},
		{"./internal/d", "TestD"}, {"./internal/e", "TestE"}}
	for _, part := range []pin{{apiv2Package, "TestOne"}, {"./cmd/silo", "TestTwo"}} {
		checkShards(t, append([]pin{part}, others...), []string{"1/6", "2/6", "3/6", "4/6", "5/6", "6/6"})
	}
}

func checkShards(t *testing.T, pins []pin, shards []string) {
	t.Helper()
	dedicated := apiv2Shards(pins, len(shards))
	seen := make(map[pin]bool)
	for i, shard := range shards {
		group, err := selectShard(pins, shard)
		if err != nil || len(group) == 0 {
			t.Fatalf("shard %s: %d tests, %v", shard, len(group), err)
		}
		for _, p := range group {
			if seen[p] {
				t.Fatalf("duplicate test %v", p)
			}
			seen[p] = true
			if i < dedicated && !isAPIV2Group(p.dir) {
				t.Fatalf("shard %s received non-apiv2-group pin %v", shard, p)
			}
			if dedicated > 0 && i >= dedicated && isAPIV2Group(p.dir) {
				t.Fatalf("shard %s received apiv2-group pin %v", shard, p)
			}
		}
	}
	for _, p := range pins {
		if !seen[p] {
			t.Fatalf("missing test %v", p)
		}
	}
}

func event(action, pkg, test, output string) string {
	line, _ := json.Marshal(testEvent{Action: action, Package: testModule + "/" + pkg, Test: test, Output: output})
	return string(line) + "\n"
}

func TestCheck(t *testing.T) {
	pins := []pin{{"./internal/a", "TestOne"}, {"./internal/b", "TestTwo"}}
	passing := event("run", "internal/a", "TestOne", "") +
		event("pass", "internal/a", "TestOne", "") +
		event("run", "internal/b", "TestTwo", "") +
		event("run", "internal/b", "TestTwo/sub", "") +
		event("pass", "internal/b", "TestTwo/sub", "") +
		event("pass", "internal/b", "TestTwo", "")
	for _, tc := range []struct {
		name, stream string
		want         []string
		// reportHas is text the report must show, such as a skip reason.
		reportHas string
	}{
		{name: "all pass", stream: passing, reportHas: "PASS       ./internal/b TestTwo"},
		{
			name: "no database",
			stream: event("run", "internal/a", "TestOne", "") +
				event("output", "internal/a", "TestOne", "    a_test.go:9: SILO_TEST_DATABASE_URL is not set\n") +
				event("skip", "internal/a", "TestOne", "") +
				event("run", "internal/b", "TestTwo", "") +
				event("skip", "internal/b", "TestTwo", ""),
			want:      []string{"SKIP ./internal/a TestOne", "SKIP ./internal/b TestTwo"},
			reportHas: "SILO_TEST_DATABASE_URL is not set",
		},
		{
			name:   "renamed test",
			stream: event("run", "internal/a", "TestOne", "") + event("pass", "internal/a", "TestOne", ""),
			want:   []string{"MISSING ./internal/b TestTwo"},
		},
		{
			name: "same name in another package",
			stream: passing + event("run", "internal/b", "TestOne", "") +
				event("pass", "internal/b", "TestOne", "") +
				event("run", "internal/a", "TestTwo", "") +
				event("skip", "internal/a", "TestTwo", ""),
			want: []string{"SKIP " + testModule + "/internal/a TestTwo"},
		},
		{
			name: "skipped subtest",
			stream: strings.Replace(passing, event("pass", "internal/b", "TestTwo/sub", ""),
				event("skip", "internal/b", "TestTwo/sub", ""), 1),
			want: []string{"SKIP " + testModule + "/internal/b TestTwo/sub"},
		},
		{
			name: "failed subtest",
			stream: event("run", "internal/a", "TestOne", "") +
				event("pass", "internal/a", "TestOne", "") +
				event("run", "internal/b", "TestTwo", "") +
				event("run", "internal/b", "TestTwo/sub", "") +
				event("output", "internal/b", "TestTwo/sub", "    b_test.go:12: statements = 101, want 9\n") +
				event("fail", "internal/b", "TestTwo/sub", "") +
				event("fail", "internal/b", "TestTwo", ""),
			want: []string{"FAIL ./internal/b TestTwo", "FAIL " + testModule + "/internal/b TestTwo/sub"},
		},
		{
			name: "package stopped mid-test",
			stream: event("run", "internal/a", "TestOne", "") +
				event("pass", "internal/a", "TestOne", "") +
				event("run", "internal/b", "TestTwo", ""),
			want: []string{"UNFINISHED ./internal/b TestTwo"},
		},
		{
			name: "package failed outside tests (e.g. clone or TestMain failure)",
			stream: event("run", "internal/a", "TestOne", "") +
				event("pass", "internal/a", "TestOne", "") +
				event("output", "internal/b", "", "dbpins: copy database failed\n") +
				event("fail", "internal/b", "", ""),
			want: []string{
				"MISSING ./internal/b TestTwo",
				"FAIL " + testModule + "/internal/b (package failed outside tests)",
			},
		},
		{
			name:   "package failed in TestMain teardown after tests passed",
			stream: passing + event("fail", "internal/b", "", ""),
			want: []string{
				"FAIL " + testModule + "/internal/b (package failed outside tests)",
			},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var passthrough strings.Builder
			res, err := readEvents(strings.NewReader(tc.stream), func(line string) { passthrough.WriteString(line) })
			if err != nil {
				t.Fatal(err)
			}
			report, got := res.check(pins, testModule)
			if !reflect.DeepEqual(got, tc.want) {
				t.Fatalf("problems = %q, want %q\npassthrough:\n%s\nreport:\n%s", got, tc.want, passthrough.String(), report)
			}
			if !strings.Contains(report, tc.reportHas) {
				t.Fatalf("report does not show %q:\n%s", tc.reportHas, report)
			}
		})
	}
}
