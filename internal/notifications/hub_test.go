package notifications

import (
	"context"
	"encoding/json"
	"strings"
	"testing"
	"time"

	"github.com/Silo-Server/silo-server/internal/cache"
	"github.com/Silo-Server/silo-server/internal/models"
)

func TestPublishStorageTransitionJobOmitsPrivateDetails(t *testing.T) {
	hub := NewHub("test", &cache.NoopEventBus{})
	events, unsubscribe := hub.EventsHub().Subscribe()
	defer unsubscribe()
	job := &models.AdminJob{
		ID: "transition", JobType: storageTransitionJobType, Status: "running", RequestedAt: time.Now().UTC(),
		RequestPayload: json.RawMessage(`{"secret":"private request"}`),
		ResultPayload:  json.RawMessage(`{"phase":"copying","verified_objects":7,"source_identity":"private bucket","skipped_keys":["private object"]}`),
		Message:        "copying private object", ErrorMessage: "private endpoint",
		ArtifactBucket: "private artifact bucket", ArtifactKey: "private artifact key", PublicURL: "private public URL",
	}
	if err := hub.PublishJob(t.Context(), TypeJobProgress, job); err != nil {
		t.Fatal(err)
	}
	select {
	case event := <-events:
		payload := string(event.Data)
		for _, private := range []string{"private request", "private bucket", "private object", "private endpoint", "private artifact", "private public URL"} {
			if strings.Contains(payload, private) {
				t.Fatalf("job event leaked %q: %s", private, payload)
			}
		}
		var projected models.AdminJob
		if err := json.Unmarshal(event.Data, &projected); err != nil {
			t.Fatal(err)
		}
		var receipt storageTransitionEventResult
		if err := json.Unmarshal(projected.ResultPayload, &receipt); err != nil {
			t.Fatal(err)
		}
		if !event.AdminOnly || projected.ID != job.ID || projected.JobType != job.JobType || projected.Status != job.Status || receipt.Phase != "copying" || receipt.VerifiedObjects != 7 {
			t.Fatalf("safe job event = %+v result=%+v", projected, receipt)
		}
	case <-time.After(time.Second):
		t.Fatal("timed out waiting for storage job event")
	}
	if job.Message != "copying private object" {
		t.Fatal("publishing mutated the diagnostic job row")
	}
}

// Catalog events reach v2 sockets as published: library_id is a string, as
// every v2 identifier is, and absent when the event names no library.
func TestCatalogEventsCarryStringLibraryIDs(t *testing.T) {
	hub := NewHub("test", &cache.NoopEventBus{})
	raw, unsubscribe := hub.EventsHub().Subscribe()
	defer unsubscribe()
	ctx := context.Background()
	if err := hub.PublishCatalogItemChanged(ctx, MetadataUpdateEvent{LibraryID: 12, ContentID: "item-1"}); err != nil {
		t.Fatal(err)
	}
	if err := hub.PublishCatalogLibraryChanged(ctx, LibraryChangeEvent{LibraryID: 12, New: 1}); err != nil {
		t.Fatal(err)
	}
	if err := hub.PublishCatalogItemChanged(ctx, MetadataUpdateEvent{ContentID: "item-2"}); err != nil {
		t.Fatal(err)
	}
	// catalog.item.changed and metadata.updated for each item change, and
	// catalog.library.changed, library.changed and library.item_added.
	for i := range 7 {
		select {
		case env := <-raw:
			var data map[string]json.RawMessage
			if err := json.Unmarshal(env.Data, &data); err != nil {
				t.Fatal(err)
			}
			id, named := data["library_id"]
			wantNamed := i < 5
			if named != wantNamed || (named && string(id) != `"12"`) {
				t.Fatalf("%s data %s: library_id %s, want %v", env.Event, env.Data, id, wantNamed)
			}
		case <-time.After(time.Second):
			t.Fatalf("timed out after %d events", i)
		}
	}
}
