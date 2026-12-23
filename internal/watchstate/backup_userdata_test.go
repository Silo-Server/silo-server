package watchstate

import (
	"encoding/json"
	"errors"
	"testing"
	"time"

	"github.com/Silo-Server/silo-server/internal/backup/userdata"
	"github.com/Silo-Server/silo-server/internal/userstore"
)

// TestWatchHistoryWriterMatchesTheDocument: an export written entry by entry
// is the document an import decodes, empty lists included, and stops at its
// size limit.
func TestWatchHistoryWriterMatchesTheDocument(t *testing.T) {
	when := time.Date(2026, 3, 4, 5, 6, 7, 0, time.UTC)
	duration := 42.5
	doc := watchHistoryDocument{
		Progress: []watchProgressEntry{},
		History: []watchPlayEntry{
			{Item: "movie-<1>&", WatchedAt: when, Duration: &duration, Completed: true, Source: string(userstore.WatchHistorySourceManual)},
			{Item: "movie-2", WatchedAt: when, Source: string(userstore.WatchHistorySourceImport)},
		},
		Hidden: []watchHiddenEntry{{Item: "movie-3", HiddenBefore: at(when), UpdatedAt: when, RemovedBefore: at(when)}},
	}
	want, err := json.Marshal(doc)
	if err != nil {
		t.Fatal(err)
	}
	write := func(maxBytes int) (json.RawMessage, int, error) {
		w := newWatchHistoryWriter(maxBytes)
		w.list("progress")
		w.list("history")
		for _, e := range doc.History {
			if err := w.add(e); err != nil {
				return nil, 0, err
			}
		}
		w.list("hidden")
		for _, e := range doc.Hidden {
			if err := w.add(e); err != nil {
				return nil, 0, err
			}
		}
		return w.finish(), w.count, nil
	}
	got, count, err := write(len(want))
	if err != nil || string(got) != string(want) || count != 3 {
		t.Fatalf("wrote %d entries, err %v:\n%s\nwant:\n%s", count, err, got, want)
	}
	if _, _, err := write(len(want) / 2); !errors.Is(err, userdata.ErrTooLarge) {
		t.Fatalf("over the limit: err = %v, want ErrTooLarge", err)
	}
}
