package nodepool

import (
	"testing"
	"time"
)

// A stored health check keeps the time it was asked, so a pool reloaded from
// the database draws the same reservation boundary as the pool the checker
// updated (#5626 review).
func TestHealthReportStoresTheTimeItWasAskedDB(t *testing.T) {
	pool := nodeKeyTestPool(t)
	repo, store := NewRepository(pool), NewAdminConfigurationStore(pool)
	node := createNodeKeyTestNode(t, store, repo, NodeTypeTranscode, nodeKeyTestURL("asked-at"))

	asked := time.Now().Add(-3 * time.Second).Truncate(time.Microsecond)
	if err := repo.UpdateHealthReport(t.Context(), node.ID, node.URL, HealthReport{Healthy: true, AskedAt: asked}); err != nil {
		t.Fatal(err)
	}
	stored, err := repo.GetByID(t.Context(), node.ID)
	if err != nil {
		t.Fatal(err)
	}
	if stored.LastHealthCheck == nil || !stored.LastHealthCheck.Equal(asked) {
		t.Fatalf("stored last_health_check = %v, want the ask time %v", stored.LastHealthCheck, asked)
	}
}
