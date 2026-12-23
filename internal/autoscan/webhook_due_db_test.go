package autoscan

import "testing"

// The retry task runs only when HasDueWebhookDeliveries says so. It must be
// true for a delivery whose first attempt died with its server, or the changes
// it carries are never scanned.
func TestHasDueWebhookDeliveriesDB(t *testing.T) {
	ctx, pool, repo, src, _ := newPruneEventsDBTest(t)
	// Rows other tests left in this package's database would count too.
	if _, err := pool.Exec(ctx, `DELETE FROM autoscan_webhook_deliveries`); err != nil {
		t.Fatal(err)
	}
	delivery, err := repo.CreateWebhookDelivery(ctx, ChangeIngest{SourceID: src.ID, ProviderEventType: "Download"})
	if err != nil {
		t.Fatal(err)
	}
	for _, step := range []struct {
		name, set string
		want      bool
	}{
		{"accepted, first attempt running", `locked_at = now()`, false},
		{"its server died", `locked_at = now() - interval '6 minutes'`, true},
		{"waiting for its retry", `locked_at = NULL, next_attempt_at = now() + interval '1 minute'`, false},
		{"retry due", `next_attempt_at = now()`, true},
	} {
		if _, err := pool.Exec(ctx, `UPDATE autoscan_webhook_deliveries SET `+step.set+` WHERE id = $1`, delivery.ID); err != nil {
			t.Fatal(err)
		}
		if due, err := repo.HasDueWebhookDeliveries(ctx); err != nil || due != step.want {
			t.Errorf("%s: HasDueWebhookDeliveries = %v, %v; want %v", step.name, due, err, step.want)
		}
	}
	if claimed, err := repo.ClaimWebhookDeliveries(ctx, "retry", 10); err != nil || len(claimed) != 1 {
		t.Errorf("claimed %d due deliveries (%v), want 1", len(claimed), err)
	}
}
