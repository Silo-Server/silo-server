package chatgpt

import (
	"testing"
)

func requireConnectionHistory(t *testing.T, store *memoryStore, want bool) {
	t.Helper()
	c := stored(t, store)
	if c.HasConnected != want {
		t.Fatalf("stored connection history=%t, want %t", c.HasConnected, want)
	}
}
