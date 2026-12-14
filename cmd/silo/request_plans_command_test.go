package main

import (
	"io"
	"strings"
	"testing"
)

func TestRequestPlansRequiresDrainedWritersAndRevision(t *testing.T) {
	t.Setenv("DATABASE_URL", "")
	t.Setenv("DATABASE_URL_FILE", "")
	for _, args := range [][]string{
		{"enable", "-media", "movie", "-revision", "42"},
		{"enable", "-media", "movie", "-drained"},
		{"pause", "-media", "series", "-revision", "42"},
		{"enable", "-media", "other", "-drained", "-revision", "42"},
	} {
		if err := runRequestPlansCommand(t.Context(), args, io.Discard); err == nil || !strings.Contains(err.Error(), "-drained") {
			t.Fatalf("%q: %v", args, err)
		}
	}
}
