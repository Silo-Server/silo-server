package overlays

// BuildCardBadgesSQLForTest exposes buildCardBadgesSQL to package overlays_test
// so query-plan pins exercise the exact production badge query.
var BuildCardBadgesSQLForTest = buildCardBadgesSQL
