package handlers

import "github.com/Silo-Server/silo-server/internal/playback"

// Both stores can have a legacy "default" profile for the same account.
// Only join current names when Postgres owns profiles.
func (h *AdminHandler) profilesOutsidePostgres() bool {
	return h.Config != nil && h.Config.UserDB.Backend == "sqlite"
}

func adminProfileJoinSQL(alias string, outsidePostgres bool) string {
	if outsidePostgres {
		return `LEFT JOIN user_profiles up ON FALSE`
	}
	return `LEFT JOIN user_profiles up ON up.user_id = ` + alias + `.user_id AND up.id = ` + alias + `.profile_id`
}

// notPartyGuestSQL is true unless column names a Watch Party guest. A guest's
// stream is recorded under the party's host, so a read about an account or a
// profile leaves it out, while server totals count it.
func notPartyGuestSQL(column string) string {
	return "NOT starts_with(COALESCE(" + column + ", ''), '" + playback.PartyGuestProfilePrefix + "')"
}

// adminHistoryProfileNameSQL is the display name of history row h. It needs
// adminProfileJoinSQL("h", ...) in the same FROM clause.
const adminHistoryProfileNameSQL = `COALESCE(NULLIF(up.name, ''), NULLIF(h.profile_name, ''), h.profile_id)`

// insightsProfileJoinSQL joins the names for a (user_id, profile_id) group
// row: the profile as up, and its latest recorded history name as pn. The
// history lookup is skipped while the profile still has a name.
func insightsProfileJoinSQL(alias string, outsidePostgres bool) string {
	return adminProfileJoinSQL(alias, outsidePostgres) + insightsRecordedProfileJoinSQL(alias, false)
}

// People search also needs the last nonempty recorded name when a current
// name exists. Other reads only need it as a fallback.
func insightsRecordedProfileJoinSQL(alias string, searching bool) string {
	guard := ""
	if !searching {
		guard = "AND COALESCE(up.name, '') = ''"
	}
	return `
		LEFT JOIN LATERAL (
			SELECT p.profile_name
			FROM admin_playback_history p
			WHERE p.user_id = ` + alias + `.user_id AND p.profile_id = ` + alias + `.profile_id AND p.profile_name <> ''
			  ` + guard + `
			ORDER BY p.ended_at DESC
			LIMIT 1
		) pn ON TRUE`
}

// insightsProfileNameSQL is the display name of a group row. It needs
// insightsProfileJoinSQL in the same FROM clause.
func insightsProfileNameSQL(alias string) string {
	return `COALESCE(NULLIF(up.name, ''), pn.profile_name, ` + alias + `.profile_id)`
}
