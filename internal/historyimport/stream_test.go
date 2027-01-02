package historyimport

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"testing"
)

// A resumed admin import reads earlier rows again to learn which items it has
// imported, so an older play past the checkpoint stays out of history. A source
// can send a longer page than before, and its rows past the checkpoint still count.
func TestPlexAdminResumeKeepsOlderPlaysOut(t *testing.T) {
	t.Parallel()
	rows := []string{
		`{"ratingKey":"1","type":"movie","viewedAt":300,"Guid":[{"id":"tmdb://1"}]}`,
		`{"ratingKey":"1","type":"movie","viewedAt":200,"Guid":[{"id":"tmdb://1"}]}`,
		`{"ratingKey":"2","type":"movie","viewedAt":100,"Guid":[{"id":"tmdb://2"}]}`,
	}
	for name, pageRows := range map[string]int{"one row a page": 1, "every row at once": len(rows)} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				start, _ := strconv.Atoi(r.URL.Query().Get("X-Plex-Container-Start"))
				w.Header().Set("Content-Type", "application/json")
				_, _ = fmt.Fprintf(w, `{"MediaContainer":{"totalSize":%d,"Metadata":[%s]}}`, len(rows), strings.Join(rows[start:min(start+pageRows, len(rows))], ","))
			}))
			t.Cleanup(server.Close)

			var got []string
			provider := NewPlexAdminProvider(newUnthrottledPlexClient(), server.URL, "t", "1")
			err := provider.Stream(trustLoopback(context.Background()), &StreamPosition{Stage: plexStageHistory, Offset: 1}, func(batch RecordBatch) error {
				for _, record := range batch.Records {
					got = append(got, record.ExternalID)
				}
				return nil
			})
			if err != nil {
				t.Fatal(err)
			}
			if len(got) != 1 || got[0] != "2" {
				t.Fatalf("records = %v, want only the item first seen past the checkpoint", got)
			}
		})
	}
}
