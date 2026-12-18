package overlays

import "context"

// BuildCardBadgesSQLForTest exposes buildCardBadgesSQL to package overlays_test
// so query-plan pins exercise the exact production badge query.
var BuildCardBadgesSQLForTest = buildCardBadgesSQL

// MarkDirtyStaleRulesForTest exposes the stale-rule reconcile so a DB test can
// drive it without waiting for Run's hourly tick.
func (r *RuleRefresher) MarkDirtyStaleRulesForTest(ctx context.Context) (int, error) {
	return r.markDirtyStaleRules(ctx)
}
