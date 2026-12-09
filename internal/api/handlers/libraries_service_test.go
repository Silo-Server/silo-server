package handlers

import (
	"context"
	"errors"
	"net/http"
	"strings"
	"testing"

	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/Silo-Server/silo-server/internal/catalog"
)

// The admin page polls the matcher queue and cancels a fetch when it
// refetches, so a fetch the client abandoned must not log a server failure;
// a database that is really down still must.
func TestListMetadataMatchQueues_LogsOnlyRealFailures(t *testing.T) {
	// Nothing listens on port 1: a query either sees the canceled context or
	// fails to connect.
	pool, err := pgxpool.New(t.Context(), "postgres://silo@127.0.0.1:1/silo?sslmode=disable&connect_timeout=2")
	if err != nil {
		t.Fatalf("pgxpool.New: %v", err)
	}
	t.Cleanup(pool.Close)
	h := &LibraryHandler{folderRepo: catalog.NewFolderRepository(pool)}
	logs := captureDefaultLog(t)

	abandoned, cancel := context.WithCancel(t.Context())
	cancel()
	if _, err := h.ListMetadataMatchQueues(abandoned); err == nil {
		t.Fatal("abandoned request: want an error")
	}
	if strings.Contains(logs.String(), "level=ERROR") {
		t.Fatalf("an abandoned request was logged as a failure: %q", logs.String())
	}

	if _, err := h.ListMetadataMatchQueues(t.Context()); err == nil {
		t.Fatal("unreachable database: want an error")
	}
	if !strings.Contains(logs.String(), "level=ERROR") {
		t.Fatalf("an unreachable database was not logged as a failure: %q", logs.String())
	}
}

// Bytes that are not an image the poster accepts are the client's fault.
func TestEncodeLibraryPosterRejectsNonImages(t *testing.T) {
	for _, data := range []string{"not an image", `<svg xmlns="http://www.w3.org/2000/svg" width="16" height="9"/>`} {
		_, err := encodeLibraryPoster(t.Context(), 1, []byte(data))
		if apiErr, ok := errors.AsType[*APIError](err); !ok || apiErr.Status != http.StatusBadRequest {
			t.Errorf("encodeLibraryPoster(%.12q) error = %v, want a 400", data, err)
		}
	}
}
