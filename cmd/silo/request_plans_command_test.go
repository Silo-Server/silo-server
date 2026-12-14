package main

import (
	"errors"
	"io"
	"os"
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

func TestRequestPlansRetireOrderRequiresConfirmation(t *testing.T) {
	ctx := t.Context()
	args := []string{"retire-order", "-request", "r", "-target", "6", "-attempt", "2", "-connection", "desk", "-env", t.TempDir() + "/missing"}
	// Only a fully specified command may reach the database bootstrap step.
	for _, omit := range []int{1, 3, 5, 7, -1} {
		var input []string
		for i := 0; i < len(args); i++ {
			if i == omit {
				i++
				continue
			}
			input = append(input, args[i])
		}
		if omit != -1 {
			input = append(input, "-confirm-stopped")
		}
		if err := runRequestPlansCommand(ctx, input, io.Discard); err == nil || errors.Is(err, os.ErrNotExist) {
			t.Fatalf("incomplete command reached bootstrap: %v", err)
		}
	}
	if err := runRequestPlansCommand(ctx, append(args, "-confirm-stopped"), io.Discard); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("valid command did not reach bootstrap: %v", err)
	}
}
