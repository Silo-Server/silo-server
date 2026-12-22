package main

import (
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"
)

func TestPartitionNamesDisjointAndComplete(t *testing.T) {
	names := []string{"TestA", "TestB", "TestC", "TestD", "TestE", "TestF"}
	shards := partitionNames(names, 4)
	if len(shards) != 4 {
		t.Fatalf("len(shards) = %d, want 4", len(shards))
	}
	var flattened []string
	for _, shard := range shards {
		flattened = append(flattened, shard...)
	}
	slices.Sort(flattened)
	if !reflect.DeepEqual(flattened, names) {
		t.Fatalf("flattened = %v, want %v", flattened, names)
	}
	if small := partitionNames([]string{"TestOnly"}, 4); len(small) != 1 {
		t.Fatalf("len(small) = %d, want 1", len(small))
	}
}

func TestSelectNameShardDisjointAndComplete(t *testing.T) {
	names := []string{"TestA", "TestB", "TestC", "TestD", "TestE"}
	var got []string
	for _, spec := range []string{"1/2", "2/2"} {
		idx, tot, err := parseShardSpec(spec)
		if err != nil {
			t.Fatalf("parseShardSpec(%q): %v", spec, err)
		}
		got = append(got, selectNameShard(names, idx, tot)...)
	}
	slices.Sort(got)
	if !reflect.DeepEqual(got, names) {
		t.Fatalf("combined shards = %v, want %v", got, names)
	}
	for _, bad := range []string{"0/2", "3/2", "1/0", "bad", "1/"} {
		if _, _, err := parseShardSpec(bad); err == nil {
			t.Fatalf("parseShardSpec(%q) succeeded, want error", bad)
		}
	}
}

func TestParseTestListAndResults(t *testing.T) {
	rawList := "TestAlpha\nExampleBeta\nFuzzGamma\nTestAlpha\nTest log line with spaces\nwarning: ignored\nok example.com/pkg 0.01s\n"
	got := parseTestList(rawList)
	want := []string{"ExampleBeta", "FuzzGamma", "TestAlpha"}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("parseTestList = %v, want %v", got, want)
	}

	rawOut := "=== RUN   TestAlpha\n    --- PASS: TestAlpha/sub (0.00s)\n--- PASS: TestAlpha (0.01s)\n=== RUN   TestBeta\n--- SKIP: TestBeta (0.00s)\n=== RUN   TestGamma\n--- FAIL: TestGamma (0.02s)\n"
	res := parseTopLevelResults(rawOut)
	wantRes := map[string]string{"TestAlpha": "PASS", "TestBeta": "SKIP", "TestGamma": "FAIL"}
	if !reflect.DeepEqual(res, wantRes) {
		t.Fatalf("parseTopLevelResults = %v, want %v", res, wantRes)
	}
}

func TestVerifyOutcomesDetectsMissingFailAndWorkerError(t *testing.T) {
	names := []string{"TestA", "TestB", "TestC"}
	pass, skip, problems := verifyOutcomes(names, []workerOutcome{
		{index: 0, names: []string{"TestA", "TestB"}, results: map[string]string{"TestA": "PASS", "TestB": "SKIP"}},
		{index: 1, names: []string{"TestC"}, results: map[string]string{"TestC": "PASS"}},
	})
	if pass != 2 || skip != 1 || len(problems) != 0 {
		t.Fatalf("clean run: pass=%d skip=%d problems=%v", pass, skip, problems)
	}

	_, _, problems = verifyOutcomes(names, []workerOutcome{
		{index: 0, names: []string{"TestA"}, results: map[string]string{"TestA": "PASS"}},
		{index: 1, names: []string{"TestB", "TestC"}, results: map[string]string{"TestB": "FAIL"}, err: errors.New("exit status 1")},
	})
	want := []string{"worker 1 exited with error: exit status 1", "FAIL TestB", "MISSING TestC"}
	if !reflect.DeepEqual(problems, want) {
		t.Fatalf("problems = %v, want %v", problems, want)
	}
}

// A pull request that updates a module is the first to need it, so go reports
// the download while it answers.
func TestInspectPackageWhileModulesDownload(t *testing.T) {
	bin := t.TempDir()
	t.Setenv("PATH", bin)
	fakeGo := func(script string) {
		t.Helper()
		if err := os.WriteFile(filepath.Join(bin, "go"), []byte("#!/bin/sh\n"+script), 0o700); err != nil {
			t.Fatal(err)
		}
	}
	fakeGo("echo 'go: downloading example.com/new v1.2.3' >&2\necho example.com/app/pkg\necho /src/pkg\n")
	importPath, dir, err := inspectPackage(t.Context(), "./pkg")
	if err != nil || importPath != "example.com/app/pkg" || dir != "/src/pkg" {
		t.Fatalf("inspectPackage = %q, %q, %v", importPath, dir, err)
	}
	fakeGo("echo 'no such package' >&2\nexit 1\n")
	if _, _, err := inspectPackage(t.Context(), "./pkg"); err == nil || !strings.Contains(err.Error(), "no such package") {
		t.Fatalf("the reason is missing from %v", err)
	}
}
