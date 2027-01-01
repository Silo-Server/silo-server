package backup

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"

	"github.com/jackc/pgx/v5"

	"github.com/Silo-Server/silo-server/internal/access"
	"github.com/Silo-Server/silo-server/internal/auth"
	"github.com/Silo-Server/silo-server/internal/catalog"
	"github.com/Silo-Server/silo-server/internal/models"
	"github.com/Silo-Server/silo-server/internal/requests"
	"github.com/Silo-Server/silo-server/internal/requestsystem/permissions"
	"github.com/Silo-Server/silo-server/internal/userstore"
	"github.com/Silo-Server/silo-server/internal/userstore/pgstore"
)

// accountAuthority is what an account may do: its rank (the Owner over
// admin over user), whether it can sign in, break-glass access, its
// effective account policy, and its profiles' restrictions by profile id.
type accountAuthority struct {
	rank       int
	enabled    bool
	breakGlass bool
	policy     access.EffectiveUserPolicy
	// requests is its request policy (requests.LayeredPolicy): whether and
	// how often it may request titles, and whether they auto-approve.
	requests requests.EffectivePolicy
	// requestPermissions is what it may use of the request systems'
	// permissions, such as 4K, and whether it may approve requests.
	requestPermissions permissions.Policy
	// libraries are the libraries it can see: its policy's, or, when that
	// names none (every library), every enabled library of its server, so
	// a server with more libraries counts as wider.
	libraries []int
	profiles  map[string]profileLimits
}

// profileLimits are a profile's protections and restrictions: its PIN,
// whether it manages the household (the primary profile), a child
// profile, its rating and advisory-age ceilings, its block from requests, its excluded tags, its library restriction,
// its playback-quality ceiling, and the titles allowed above its ceilings.
type profileLimits struct {
	pin                bool
	primary            bool
	child              bool
	ceiling            string
	advisoryAge        *int
	requireAdvisoryAge bool
	requestsBlocked    bool
	// requestPermissions is what the household narrowed for the profile.
	requestPermissions permissions.Narrowing
	// excludedTags are the custom tags the profile may not see.
	excludedTags []string
	restricted   bool
	libraries    []int
	quality      string
	// allowedTitles are the titles the profile may watch above its
	// ceilings: its title allowances and the titles of its live-allowed
	// collections, resolved as the access scope resolves them.
	allowedTitles []string
	// directTitles are its own title allowances, every row: allowedTitles
	// stops at userstore.MaxAllowedTitles, so a row past it would be
	// invisible to the comparison yet could become effective later.
	directTitles []string
	// allowedCollections are the personal collections it is allowed live. They
	// are compared on their own: a collection empty today resolves no title,
	// yet allows whatever is added to it later.
	allowedCollections []string
	// allowedServerCollections are the server collections it is allowed live.
	allowedServerCollections []string
	// allowedLiveServerCollections are the visible, account-accessible server
	// collections it is allowed live: a backup that restores a collection as
	// visible or within the account's libraries while live hid or moved it
	// widens what the profile may see.
	allowedLiveServerCollections []string
	// allowedServerDefs capture the collection_type, query_definition,
	// source_url, source_config, and sync_schedule of every allowed server
	// collection: a changed smart rule or external sync source can admit
	// titles not yet materialized or synced.
	allowedServerDefs []string
	// collectionTitles are every stored/materialized member of those personal
	// and server collections, uncapped: allowedTitles reads only a bounded
	// number of live-collection entries, so a member past that bound would be
	// invisible to the comparison yet could become effective later.
	collectionTitles []string
	// tvCollections are the TV channel collections granted to it, and
	// tvChannels the channels of those collections. A child profile sees no
	// channel without a grant, so a grant revoked here since the backup, or
	// a channel taken out of a granted collection, would come back.
	tvCollections []string
	tvChannels    []string
	// tvReach is what it may reach of Live (access rule 3): the targets
	// of its access group's, its account's and its own allowances, or
	// tvReachAll when the access mode is everyone or the account is an
	// administrator, or when an allowance names every channel.
	tvReach tvReach
	// evaluatedSmartTitles pair each allowed smart server collection ID with
	// every title its query matches in this snapshot (collectionID + ":" +
	// titleID), kept separate from collectionTitles so a dormant or hidden
	// collection holding the same title cannot mask a new smart match.
	evaluatedSmartTitles []string
	// smartEvalFailed records that at least one allowed smart server
	// collection could not be evaluated in this snapshot. A restored profile
	// with smartEvalFailed is always treated as looser so credentials never
	// carry onto an unevaluated smart allowance, even if live also failed.
	smartEvalFailed bool
}

type smartEvalResult struct {
	entries []string
	failed  bool
}

// tvReachAll is the reach of a profile no allowance limits.
const tvReachAll = "all"

// readAuthority reads the authority of the accounts ids in tx's database;
// an account that is not there is left out.
func readAuthority(ctx context.Context, tx pgx.Tx, ids []int) (map[int]accountAuthority, error) {
	out := map[int]accountAuthority{}
	if len(ids) == 0 {
		return out, nil
	}
	var enabled []int
	if err := tx.QueryRow(ctx, `SELECT coalesce(array_agg(id ORDER BY id), '{}') FROM media_folders WHERE enabled`).Scan(&enabled); err != nil {
		return nil, fmt.Errorf("reading libraries: %w", err)
	}
	allowSQL, err := allowanceSQL(ctx, tx)
	if err != nil {
		return nil, err
	}
	allowSQL.tvCollections, allowSQL.tvChannels, allowSQL.tvReach, allowSQL.tvMembers, err = tvGrantSQL(ctx, tx)
	if err != nil {
		return nil, err
	}
	// A backup taken before profiles could be blocked from requests has no
	// block, so its profiles read as unblocked.
	requestsBlocked := "FALSE"
	if has, err := columnExists(ctx, tx, tableUserProfiles, "requests_blocked"); err != nil {
		return nil, err
	} else if has {
		requestsBlocked = "p.requests_blocked"
	}
	// Likewise a backup taken before custom tags excludes none.
	excludedTags := "'{}'::text[]"
	if has, err := columnExists(ctx, tx, tableUserProfiles, "excluded_tags"); err != nil {
		return nil, err
	} else if has {
		excludedTags = "p.excluded_tags"
	}
	// Reuse smart-collection query evaluations across all accounts read from
	// this snapshot so a shared smart rule runs once per snapshot, not once
	// per credential-owning account.
	evaluatedSmart := make(map[string]smartEvalResult)
	// So with the channels of each Live target.
	allowSQL.tvTargets = make(map[string][]string)
	for _, id := range ids {
		user, err := auth.UserInTransaction(ctx, tx, id)
		if auth.IsNotFound(err) {
			continue
		}
		if err != nil {
			return nil, fmt.Errorf("reading account %d: %w", id, err)
		}
		var group *access.GroupPolicy
		if access.GroupApplies(user) {
			if group, err = access.GroupPolicyInTransaction(ctx, tx, id); err != nil {
				return nil, fmt.Errorf("reading account %d's access group: %w", id, err)
			}
		}
		a := accountAuthority{rank: roleRank(user), enabled: user.Enabled, breakGlass: user.BreakGlass,
			policy: access.ApplyGroupPolicy(user, group)}
		a.libraries = enabled
		if a.policy.LibraryIDs != nil {
			a.libraries = a.policy.LibraryIDs
		}
		if a.requests, err = requestPolicy(ctx, tx, user, a.policy.RequestsAllowed); err != nil {
			return nil, fmt.Errorf("reading account %d's request policy: %w", id, err)
		}
		if a.profiles, err = readProfileLimits(ctx, tx, id, allowSQL, requestsBlocked, excludedTags, evaluatedSmart); err != nil {
			return nil, err
		}
		var narrowed map[string]permissions.Narrowing
		if a.requestPermissions, narrowed, err = permissions.ReadAuthority(ctx, tx, user); err != nil {
			return nil, fmt.Errorf("reading account %d's request permissions: %w", id, err)
		}
		for profile, limits := range a.profiles {
			limits.requestPermissions = narrowed[profile]
			a.profiles[profile] = limits
		}
		out[id] = a
	}
	return out, nil
}

func roleRank(user *models.User) int {
	switch {
	case user.IsOwner:
		return 2
	case user.Role == models.RoleAdmin:
		return 1
	}
	return 0
}

func readProfileLimits(ctx context.Context, tx pgx.Tx, userID int, a allowanceSQLExprs, requestsBlocked, excludedTags string, evaluatedSmart map[string]smartEvalResult) (map[string]profileLimits, error) {
	rows, err := tx.Query(ctx, `
		SELECT p.id, coalesce(p.pin_hash, '') <> '', p.is_primary, p.is_child, coalesce(p.max_content_rating, ''), p.max_advisory_age::int,
			p.require_advisory_age, `+requestsBlocked+`, `+excludedTags+`, p.library_restrictions_enabled,
			coalesce((SELECT array_agg(a.library_id ORDER BY a.library_id) FROM user_profile_allowed_libraries a WHERE a.user_id = p.user_id AND a.profile_id = p.id), '{}'),
			coalesce(p.max_playback_quality, ''),
			`+a.resolved+`, `+a.direct+`, `+a.collections+`, `+a.serverCollections+`, `+a.liveServerCollections+`, `+a.serverDefs+`, `+a.members+`,
			`+a.tvCollections+`, `+a.tvChannels+`, `+a.tvReach+`
		FROM user_profiles p WHERE p.user_id = $1`, userID)
	if err != nil {
		return nil, fmt.Errorf("reading account %d's profiles: %w", userID, err)
	}
	defer rows.Close()
	out := map[string]profileLimits{}
	for rows.Next() {
		var id string
		var p profileLimits
		if err := rows.Scan(&id, &p.pin, &p.primary, &p.child, &p.ceiling, &p.advisoryAge, &p.requireAdvisoryAge, &p.requestsBlocked, &p.excludedTags, &p.restricted, &p.libraries,
			&p.quality, &p.allowedTitles, &p.directTitles, &p.allowedCollections, &p.allowedServerCollections, &p.allowedLiveServerCollections, &p.allowedServerDefs, &p.collectionTitles,
			&p.tvCollections, &p.tvChannels, &p.tvReach.targets); err != nil {
			return nil, err
		}
		if p.primary {
			// The primary profile inherits its account's libraries; a limit
			// stored on it grants and removes nothing (access.ProfileLibraryLimit).
			p.restricted, p.libraries = false, nil
		}
		out[id] = p
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	for id, p := range out {
		if p.tvReach, err = readTVReach(ctx, tx, a.tvMembers, p.tvReach.targets, a.tvTargets); err != nil {
			return nil, err
		}
		out[id] = p
	}
	if a.hasServer {
		if err := appendEvaluatedSmartMembers(ctx, tx, userID, out, evaluatedSmart); err != nil {
			return nil, err
		}
	}
	return out, nil
}

// appendEvaluatedSmartMembers evaluates every smart server collection allowed
// by any profile of userID directly against tx's catalog snapshot and appends
// collectionID:titleID entries to that profile's evaluatedSmartTitles. That
// catches catalog changes captured in a backup before SmartCountRefresher
// updated library_collection_smart_members without letting another dormant
// collection mask a new smart match. Results are cached in evaluated across
// all accounts read from the same snapshot.
func appendEvaluatedSmartMembers(ctx context.Context, tx pgx.Tx, userID int, profiles map[string]profileLimits, evaluated map[string]smartEvalResult) error {
	rows, err := tx.Query(ctx, `
		SELECT DISTINCT sca.profile_id, lc.id, lc.query_definition
		FROM profile_server_collection_allowances sca
		JOIN library_collections lc ON lc.id = sca.collection_id
		WHERE sca.user_id = $1 AND lc.collection_type = 'smart'
		ORDER BY lc.id, sca.profile_id`, userID)
	if err != nil {
		return fmt.Errorf("reading allowed smart collections for account %d: %w", userID, err)
	}
	type link struct {
		profileID    string
		collectionID string
		defJSON      []byte
	}
	var links []link
	for rows.Next() {
		var l link
		if err := rows.Scan(&l.profileID, &l.collectionID, &l.defJSON); err != nil {
			rows.Close()
			return fmt.Errorf("scanning allowed smart collection: %w", err)
		}
		links = append(links, l)
	}
	if err := rows.Err(); err != nil {
		rows.Close()
		return err
	}
	rows.Close()
	if len(links) == 0 {
		return nil
	}

	// The snapshot is a backup's schema, which can predate the SQL functions the
	// subtitle-language and Dolby Vision rules call, so render those rules inline.
	executor := &catalog.QueryExecutor{InlineRulePredicates: true}
	for _, l := range links {
		res, ok := evaluated[l.collectionID]
		if !ok {
			entries, failed := evaluateSmartCollectionInTx(ctx, tx, executor, l.collectionID, l.defJSON)
			res = smartEvalResult{entries: entries, failed: failed}
			evaluated[l.collectionID] = res
		}
		p, exists := profiles[l.profileID]
		if !exists {
			continue
		}
		if res.failed {
			p.smartEvalFailed = true
		} else if len(res.entries) > 0 {
			p.evaluatedSmartTitles = append(p.evaluatedSmartTitles, res.entries...)
		}
		profiles[l.profileID] = p
	}
	return nil
}

// evaluateSmartCollectionInTx runs one smart server collection's query inside
// a savepoint so a corrupt or schema-mismatched rule cannot abort the outer
// restore transaction. Each match is tagged with collectionID so a hidden
// allowed collection holding the same title cannot mask a new smart match. On
// evaluation failure it returns failed=true so looserThan fails closed and
// never carries credentials onto an unevaluated smart allowance.
func evaluateSmartCollectionInTx(ctx context.Context, tx pgx.Tx, executor *catalog.QueryExecutor, collectionID string, defJSON []byte) ([]string, bool) {
	def, err := catalog.ParseCatalogCollectionQueryDefinition(defJSON)
	if err != nil {
		return nil, true
	}
	subTx, err := tx.Begin(ctx)
	if err != nil {
		return nil, true
	}
	ids, err := executor.MatchTitleIDsWith(ctx, subTx, def, catalog.AccessFilter{}, userstore.LiveEntryScanLimit)
	if err != nil {
		_ = subTx.Rollback(ctx)
		return nil, true
	}
	if err := subTx.Commit(ctx); err != nil {
		return nil, true
	}
	out := make([]string, len(ids))
	for i, id := range ids {
		out[i] = collectionID + ":" + id
	}
	return out, false
}

type allowanceSQLExprs struct {
	hasServer             bool
	resolved              string
	direct                string
	collections           string
	serverCollections     string
	liveServerCollections string
	serverDefs            string
	members               string
	tvCollections         string
	tvChannels            string
	tvReach               string
	// tvMembers is tvTables.members, and tvTargets the channels of the Silo
	// Live targets read so far (tvReach.channels).
	tvMembers string
	tvTargets map[string][]string
}

// allowanceSQL is the select expressions for a profile row p's resolved
// allowed titles, its own title allowances, its allowed personal and server
// collections, and every member of those collections. A backup taken before
// title allowances existed has neither table, and its profiles allow nothing
// above their limits; a backup before server collection allowances existed
// evaluates only the personal tables.
func allowanceSQL(ctx context.Context, q queryer) (allowanceSQLExprs, error) {
	const none = "'{}'::text[]"
	empty := allowanceSQLExprs{
		resolved: none, direct: none, collections: none,
		serverCollections: none, liveServerCollections: none, serverDefs: none,
		members: none,
	}
	for _, table := range []string{"profile_title_allowances", "profile_collection_allowances"} {
		present, err := tableExists(ctx, q, table)
		if err != nil {
			return allowanceSQLExprs{}, err
		}
		if !present {
			return empty, nil
		}
	}
	hasServer := true
	for _, table := range []string{"profile_server_collection_allowances", "library_collection_smart_members"} {
		present, err := tableExists(ctx, q, table)
		if err != nil {
			return allowanceSQLExprs{}, err
		}
		if !present {
			hasServer = false
			break
		}
	}
	out := allowanceSQLExprs{
		hasServer:             hasServer,
		resolved:              "ARRAY(" + pgstore.ProfileAllowedTitleIDsSQLWithServer("p.user_id", "p.id", hasServer) + ")",
		direct:                "ARRAY(SELECT ta.content_id FROM profile_title_allowances ta WHERE ta.user_id = p.user_id AND ta.profile_id = p.id ORDER BY 1)",
		collections:           "ARRAY(SELECT ca.collection_id FROM profile_collection_allowances ca WHERE ca.user_id = p.user_id AND ca.profile_id = p.id ORDER BY 1)",
		serverCollections:     none,
		liveServerCollections: none,
		serverDefs:            none,
		members: `ARRAY(SELECT DISTINCT ci.media_item_id FROM profile_collection_allowances ca
			JOIN user_personal_collection_items ci ON ci.user_id = ca.user_id AND ci.collection_id = ca.collection_id
			WHERE ca.user_id = p.user_id AND ca.profile_id = p.id ORDER BY 1)`,
	}
	if hasServer {
		out.serverCollections = "ARRAY(SELECT sca.collection_id FROM profile_server_collection_allowances sca WHERE sca.user_id = p.user_id AND sca.profile_id = p.id ORDER BY 1)"
		out.liveServerCollections = `ARRAY(SELECT sca.collection_id FROM profile_server_collection_allowances sca
			JOIN library_collections lc ON lc.id = sca.collection_id
			JOIN users u ON u.id = sca.user_id
			LEFT JOIN access_groups ag ON ag.id = u.access_group_id
			WHERE sca.user_id = p.user_id AND sca.profile_id = p.id
			  AND lc.visibility = 'visible'
			  AND ` + pgstore.ServerCollectionAccountAccessibleSQL("u", "ag", "lc") + `
			ORDER BY 1)`
		out.serverDefs = `ARRAY(SELECT jsonb_build_array(
			sca.collection_id,
			lc.collection_type,
			coalesce(lc.query_definition, '{}'::jsonb),
			coalesce(lc.source_url, ''),
			coalesce(lc.source_config, '{}'::jsonb),
			coalesce(lc.sync_schedule, '')
		)::text FROM profile_server_collection_allowances sca
			JOIN library_collections lc ON lc.id = sca.collection_id
			WHERE sca.user_id = p.user_id AND sca.profile_id = p.id ORDER BY 1)`
		out.members = `ARRAY(
			SELECT DISTINCT member_key FROM (
				SELECT ci.media_item_id AS member_key FROM profile_collection_allowances ca
				JOIN user_personal_collection_items ci ON ci.user_id = ca.user_id AND ci.collection_id = ca.collection_id
				WHERE ca.user_id = p.user_id AND ca.profile_id = p.id
				UNION ALL
				SELECT 'server:' || sca.collection_id || ':' || lci.media_item_id AS member_key FROM profile_server_collection_allowances sca
				JOIN library_collections lc ON lc.id = sca.collection_id
				JOIN library_collection_items lci ON lci.collection_id = sca.collection_id
				WHERE sca.user_id = p.user_id AND sca.profile_id = p.id AND lc.collection_type <> 'smart'
				UNION ALL
				SELECT 'server:' || sca.collection_id || ':' || sm.media_item_id AS member_key FROM profile_server_collection_allowances sca
				JOIN library_collections lc ON lc.id = sca.collection_id
				JOIN library_collection_smart_members sm
				  ON sm.collection_id = sca.collection_id
				 AND sm.rule_generation = lc.smart_rule_generation
				WHERE sca.user_id = p.user_id AND sca.profile_id = p.id AND lc.collection_type = 'smart'
			) m ORDER BY 1)`
	}
	return out, nil
}

// widerThan reports whether restored grants anything live does not: a
// higher rank, sign-in or break-glass access live lacks, a wider account
// policy (access.WiderThan), a library it can see that live cannot, a
// household manager (a primary profile) without a PIN where every live one
// has one, a profile only the restored data has, or a profile on both
// sides with a protection or restriction lifted or loosened.
func (restored accountAuthority) widerThan(live accountAuthority) bool {
	if restored.rank > live.rank || restored.enabled && !live.enabled || restored.breakGlass && !live.breakGlass ||
		len(access.WiderThan(restored.policy, live.policy)) > 0 || requestsWider(restored.requests, live.requests) ||
		restored.requestPermissions.WiderThan(live.requestPermissions) || restored.openManager() && !live.openManager() {
		return true
	}
	for _, id := range restored.libraries {
		if !slices.Contains(live.libraries, id) {
			return true
		}
	}
	// A profile only the restored data has (deleted here since) is one a
	// live credential's holder could select, with whatever protection it
	// had then: wider.
	for id, r := range restored.profiles {
		if l, ok := live.profiles[id]; !ok || r.looserThan(l) {
			return true
		}
	}
	return false
}

// openManager reports whether a primary profile has no PIN: whoever acts
// as it manages the household (loosens or deletes the other profiles)
// without one.
func (a accountAuthority) openManager() bool {
	for _, p := range a.profiles {
		if p.primary && !p.pin {
			return true
		}
	}
	return false
}

func (p profileLimits) looserThan(live profileLimits) bool {
	if p.smartEvalFailed {
		return true
	}
	if live.pin && !p.pin || p.primary && !live.primary || live.child && !p.child || live.requireAdvisoryAge && !p.requireAdvisoryAge ||
		live.requestsBlocked && !p.requestsBlocked || p.requestPermissions.LooserThan(live.requestPermissions) {
		return true
	}
	if ceiling := access.NormalizePlaybackQuality(live.quality); ceiling != "" {
		if q := access.NormalizePlaybackQuality(p.quality); q == "" || access.CompareQuality(q, ceiling) > 0 {
			return true
		}
	}
	if access.HasCeiling(live.ceiling) && p.ceiling != live.ceiling {
		liveAge, ok := access.AgeForCeiling(live.ceiling)
		age, known := access.AgeForCeiling(p.ceiling)
		if !access.HasCeiling(p.ceiling) || !ok || !known || *age > *liveAge {
			return true
		}
	}
	if live.advisoryAge != nil && (p.advisoryAge == nil || *p.advisoryAge > *live.advisoryAge) {
		return true
	}
	if live.restricted {
		if !p.restricted {
			return true
		}
		for _, id := range p.libraries {
			if !slices.Contains(live.libraries, id) {
				return true
			}
		}
	}
	// A tag live excludes and the restored profile does not shows the
	// titles carrying it.
	if hasOther(live.excludedTags, p.excludedTags) {
		return true
	}
	return hasOther(p.allowedTitles, live.allowedTitles) || hasOther(p.directTitles, live.directTitles) ||
		hasOther(p.allowedCollections, live.allowedCollections) ||
		hasOther(p.allowedServerCollections, live.allowedServerCollections) ||
		hasOther(p.allowedLiveServerCollections, live.allowedLiveServerCollections) ||
		hasOther(p.allowedServerDefs, live.allowedServerDefs) ||
		hasOther(p.collectionTitles, live.collectionTitles) ||
		hasOther(p.evaluatedSmartTitles, live.evaluatedSmartTitles) ||
		hasOther(p.tvCollections, live.tvCollections) || hasOther(p.tvChannels, live.tvChannels) ||
		p.tvReach.widerThan(live.tvReach)
}

// tvGrantSQL is the select expressions for a profile row p's granted TV
// collections, the channels of those collections, and the targets of its Silo
// Live reach (profileLimits.tvReach), with tvTables.members. Grants are the profiles' own collection
// allowances (tv_access_allowances); a backup from before allowances holds
// them in tv_profile_collection_grants, and reaches every channel, as
// every profile did then. A backup taken before TV channels existed has
// neither table, and its profiles hold no grant. The channels are read as
// access decides them: from tv_collection_members, which adds a
// collection's followed source group to its stored channels, where the
// database has it, and from the stored channels in one from before it.
func tvGrantSQL(ctx context.Context, q queryer) (collections, channels, reach, members string, err error) {
	const none = "'{}'::text[]"
	tables, err := readTVTables(ctx, q)
	if err != nil {
		return "", "", "", "", err
	}
	grants := ""
	switch {
	case tables.allowances:
		grants = "(SELECT user_id, profile_id, collection_id FROM tv_access_allowances WHERE profile_id IS NOT NULL AND target = 'collection')"
	case tables.grants:
		grants = tableTVGrants
	}
	if grants == "" || tables.members == "" {
		return none, none, tvReachAllSQL, "", nil
	}
	collections = "ARRAY(SELECT g.collection_id FROM " + grants + " g WHERE g.user_id = p.user_id AND g.profile_id = p.id ORDER BY 1)"
	channels = `ARRAY(SELECT DISTINCT cc.channel_id FROM ` + grants + ` g
			JOIN ` + tables.members + ` cc ON cc.collection_id = g.collection_id
			WHERE g.user_id = p.user_id AND g.profile_id = p.id ORDER BY 1)`
	reach = tvReachAllSQL
	if tables.allowances {
		// As loadViewer reads it (internal/tv/access.go): restricted unless
		// the mode is stored as everyone or not stored, and an
		// administrator's profiles reach everything.
		reach = `CASE WHEN ` + tvRestrictedSQL + `
				AND (SELECT u.role FROM users u WHERE u.id = p.user_id) IS DISTINCT FROM 'admin'
			THEN ` + tvTargetsSQL(`(a.access_group_id = (SELECT u.access_group_id FROM users u WHERE u.id = p.user_id)
				OR (a.user_id = p.user_id AND (a.profile_id IS NULL OR a.profile_id = p.id)))`) + `
			ELSE ` + tvReachAllSQL + ` END`
	}
	return collections, channels, reach, tables.members, nil
}

// tableTVGrants is the collection grants table of the build before Live
// allowances, kept equal to the profiles' collection allowances while a
// server of that build may run.
const tableTVGrants = "tv_profile_collection_grants"

// tvReachAllSQL is tvReachAll as a text array.
const tvReachAllSQL = "ARRAY['" + tvReachAll + "']"

// tvRestrictedSQL is true when the access mode is restricted, as
// internal/tv reads it: any stored value but everyone.
const tvRestrictedSQL = `COALESCE((SELECT s.value <> 'everyone' FROM server_settings s WHERE s.key = 'tv.access_mode'), false)`

// tvTables is which of the Live access tables a database has, and the
// table that lists a collection's channels as access decides them
// (tv_collection_members where it exists, else the stored channels; ""
// in a database from before TV channels).
type tvTables struct {
	allowances, grants bool
	members            string
}

func readTVTables(ctx context.Context, q queryer) (tvTables, error) {
	var t tvTables
	present := map[string]bool{}
	for _, table := range []string{"tv_access_allowances", tableTVGrants, "tv_collection_channels", "tv_collection_members"} {
		var err error
		if present[table], err = tableExists(ctx, q, table); err != nil {
			return tvTables{}, err
		}
	}
	t.allowances, t.grants = present["tv_access_allowances"], present[tableTVGrants]
	switch {
	case present["tv_collection_members"]:
		t.members = "tv_collection_members"
	case present["tv_collection_channels"]:
		t.members = "tv_collection_channels"
	}
	return t, nil
}

// tvTargetsSQL is the targets of the allowances where selects, each once, as
// an array.
func tvTargetsSQL(where string) string {
	return `ARRAY(SELECT DISTINCT k FROM (` + tvTargetKeysSQL(where) + `) targets ORDER BY 1)`
}

// tvTargetKeysSQL selects each allowance a of tv_access_allowances that
// where selects as its reach key: tvReachAll for every channel, else the
// target as a JSON array.
func tvTargetKeysSQL(where string) string {
	return `SELECT CASE a.target WHEN 'all' THEN '` + tvReachAll + `'
				ELSE json_build_array(a.target, a.source_id, a.source_group, a.collection_id)::text END AS k
			FROM tv_access_allowances a WHERE ` + where
}

// A selective restore compares targets without copying their names into
// the account document. Escaped group names could exceed both the string
// and account limits. Hash the same target key on both sides of the restore.
func tvRestoreTargetsSQL(where string) string {
	return `SELECT CASE WHEN ` + tvRestrictedSQL + ` THEN ARRAY(
			SELECT DISTINCT CASE WHEN k = '` + tvReachAll + `' THEN k
				ELSE encode(sha256(convert_to(k, 'UTF8')), 'hex') END
			FROM (` + tvTargetKeysSQL(where) + `) targets ORDER BY 1)
		ELSE ` + tvReachAllSQL + ` END`
}

// Project the targets in the account read itself. The default mode and
// administrator accounts need no allowance lookup.
func tvAccountTargetsSQL(allowances bool) string {
	if !allowances {
		return tvReachAllSQL
	}
	return `CASE WHEN u.role = 'admin' THEN ` + tvReachAllSQL + ` ELSE (` +
		tvRestoreTargetsSQL(`a.access_group_id = u.access_group_id OR (a.user_id = u.id AND a.profile_id IS NULL)`) +
		`) END`
}

// tvGroupTargets is what an account in group (nil for none) would reach of
// Live here through it, as target keys: its allowances in restricted
// mode, tvReachAll in everyone mode, for an administrator, or in a
// database from before allowances.
func tvGroupTargets(ctx context.Context, q queryer, group *int64, role string) ([]string, error) {
	tables, err := readTVTables(ctx, q)
	if err != nil {
		return nil, err
	}
	if !tables.allowances || role == models.RoleAdmin {
		return []string{tvReachAll}, nil
	}
	reach := []string{}
	err = q.QueryRow(ctx, tvRestoreTargetsSQL(`a.access_group_id = $1::bigint`), group).Scan(&reach)
	if err != nil {
		return nil, fmt.Errorf("reading the Live targets of an access group: %w", err)
	}
	return reach, nil
}

// tvInviteeReach is the Live reach an account created now as user would
// have in q's database: its access group's allowances in restricted mode
// (a new account holds none of its own), everything in everyone mode, for
// an administrator, or in a database from before allowances.
func tvInviteeReach(ctx context.Context, q queryer, user *models.User) (tvReach, error) {
	tables, err := readTVTables(ctx, q)
	if err != nil {
		return tvReach{}, err
	}
	if !tables.allowances || tables.members == "" || user.Role == models.RoleAdmin {
		return tvReach{targets: []string{tvReachAll}}, nil
	}
	var targets []string
	err = q.QueryRow(ctx, `SELECT CASE WHEN `+tvRestrictedSQL+` THEN `+tvTargetsSQL("a.access_group_id = $1::bigint")+`
		ELSE `+tvReachAllSQL+` END`, user.AccessGroupID).Scan(&targets)
	if err != nil {
		return tvReach{}, fmt.Errorf("reading the Live reach of a new account: %w", err)
	}
	return readTVReach(ctx, q, tables.members, targets, map[string][]string{})
}

// hasOther reports whether restored holds an ID live does not. The lists can
// be long (every member of a profile's allowed collections), so live is read
// into a set rather than searched for each ID.
func hasOther(restored, live []string) bool {
	if len(restored) == 0 {
		return false
	}
	have := make(map[string]struct{}, len(live))
	for _, id := range live {
		have[id] = struct{}{}
	}
	for _, id := range restored {
		if _, ok := have[id]; !ok {
			return true
		}
	}
	return false
}

// credentialOwners lists the accounts the live rows of the carried tables
// belong to, by their owner columns.
func credentialOwners(tables []secretTable, live []string) ([]int, error) {
	var ids []int
	for i, t := range tables {
		if len(t.carry.owners) == 0 {
			continue
		}
		var rows []map[string]any
		if err := json.Unmarshal([]byte(live[i]), &rows); err != nil {
			return nil, fmt.Errorf("%s: %w", t.name, err)
		}
		for _, row := range rows {
			for _, column := range t.carry.owners {
				if id, ok := row[column].(float64); ok {
					ids = append(ids, int(id))
				}
			}
		}
	}
	slices.Sort(ids)
	return slices.Compact(ids), nil
}

// inviteeGrant is what an account created from an invitation or an invite
// code gets: a role, the invitation's libraries, and an access group (the
// default group when none is named, unless the role is admin).
type inviteeGrant struct {
	role       string
	libraryIDs []int
	groupID    *int64
}

// grantOf reads the grant of a carried row of table, if it grants one.
func grantOf(table string, row map[string]any) (inviteeGrant, bool) {
	switch table {
	case "invite_codes":
		return inviteeGrant{role: models.RoleUser}, true
	case "plugin_auth_bindings":
		// An account a provider creates is a user in the default group
		// (auth.AccountResolver); one the provider makes an admin is the
		// provider's decision, on both servers alike.
		on, _ := row[columnAutoProvision].(bool)
		return inviteeGrant{role: models.RoleUser}, on
	case "invitations":
		g := inviteeGrant{role: models.RoleUser}
		if role, ok := row["role"].(string); ok {
			g.role = role
		}
		if ids, ok := row["library_ids"].([]any); ok {
			g.libraryIDs = []int{}
			for _, id := range ids {
				if n, ok := id.(float64); ok {
					g.libraryIDs = append(g.libraryIDs, int(n))
				}
			}
		}
		if id, ok := row["access_group_id"].(float64); ok {
			g.groupID = new(int64(id))
		}
		return g, true
	}
	return inviteeGrant{}, false
}

// grantPolicy is what an account created from a grant would get: its
// effective access policy, its request policy request permissions and Live reach.
type grantPolicy struct {
	access             access.EffectiveUserPolicy
	requests           requests.EffectivePolicy
	requestPermissions permissions.Policy
	tvReach            tvReach
}

// widerThan reports whether the policy grants anything live does not.
func (p grantPolicy) widerThan(live grantPolicy) bool {
	return len(access.WiderThan(p.access, live.access)) > 0 || requestsWider(p.requests, live.requests) ||
		p.requestPermissions.WiderThan(live.requestPermissions) ||
		p.tvReach.widerThan(live.tvReach)
}

// inviteePolicy is the policy an account created now from g would get in
// tx's database, as account creation resolves it, its request policy and
// Live reach included.
func inviteePolicy(ctx context.Context, tx pgx.Tx, g inviteeGrant) (grantPolicy, error) {
	user, policy, err := inviteeAccess(ctx, tx, g)
	if err != nil {
		return grantPolicy{}, err
	}
	reqs, err := requestPolicy(ctx, tx, user, policy.RequestsAllowed)
	if err != nil {
		return grantPolicy{}, err
	}
	held, _, err := permissions.ReadAuthority(ctx, tx, user)
	if err != nil {
		return grantPolicy{}, err
	}
	reach, err := tvInviteeReach(ctx, tx, user)
	return grantPolicy{access: policy, requests: reqs, tvReach: reach, requestPermissions: held}, err
}

// inviteeAccess is the account an account created now from g would be,
// and its effective access policy.
func inviteeAccess(ctx context.Context, tx pgx.Tx, g inviteeGrant) (*models.User, access.EffectiveUserPolicy, error) {
	// The permissions account creation stores (auth.NewUserPermissions), so
	// a group's allowed permissions mask the same list here as there.
	permissions, err := auth.NewUserPermissions(models.CreateUserInput{Role: g.role, LibraryIDs: g.libraryIDs, AccessGroupID: g.groupID})
	if err != nil {
		return nil, access.EffectiveUserPolicy{}, err
	}
	user := &models.User{Role: g.role, LibraryIDs: g.libraryIDs, AccessGroupID: g.groupID, Permissions: permissions}
	if user.AccessGroupID == nil && g.role != models.RoleAdmin {
		var id int64
		err := tx.QueryRow(ctx, `SELECT id FROM access_groups WHERE is_default`).Scan(&id)
		if err != nil && !errors.Is(err, pgx.ErrNoRows) {
			return nil, access.EffectiveUserPolicy{}, fmt.Errorf("reading the default access group: %w", err)
		}
		if err == nil {
			user.AccessGroupID = &id
		}
	}
	if !access.GroupApplies(user) {
		return user, access.ApplyGroupPolicy(user, nil), nil
	}
	group, err := access.ReadGroupInTransaction(ctx, tx, *user.AccessGroupID)
	if errors.Is(err, access.ErrGroupNotFound) {
		// The carry drops an invitation whose group is gone.
		return user, access.ApplyGroupPolicy(user, nil), nil
	}
	if err != nil {
		return nil, access.EffectiveUserPolicy{}, fmt.Errorf("reading access group %d: %w", *user.AccessGroupID, err)
	}
	policy := group.Policy()
	return user, access.ApplyGroupPolicy(user, &policy), nil
}

// grantKey names a carried row that grants an account: its table and id.
type grantKey struct {
	table string
	id    int64
}

// inviteePolicies reads, in tx's database, the policy each carried row
// that grants an account would give it.
func inviteePolicies(ctx context.Context, tx pgx.Tx, tables []secretTable, live []string) (map[grantKey]grantPolicy, error) {
	out := map[grantKey]grantPolicy{}
	for i, t := range tables {
		var rows []map[string]any
		if err := json.Unmarshal([]byte(live[i]), &rows); err != nil {
			return nil, fmt.Errorf("%s: %w", t.name, err)
		}
		for _, row := range rows {
			g, ok := grantOf(t.name, row)
			id, hasID := row["id"].(float64)
			if !ok || !hasID {
				continue
			}
			policy, err := inviteePolicy(ctx, tx, g)
			if err != nil {
				return nil, err
			}
			out[grantKey{table: t.name, id: int64(id)}] = policy
		}
	}
	return out, nil
}

// requestPolicy reads, in tx's database, the request policy of user, whose
// requests switch is allowed: the server's request settings, its access
// group's limits, and its own, with no quota for an admin
// (requests.LayeredPolicy). A table an older
// backup does not have counts as unset.
func requestPolicy(ctx context.Context, tx pgx.Tx, user *models.User, allowed bool) (requests.EffectivePolicy, error) {
	settings := requests.Settings{GlobalMaxRequests: 5, GlobalWindowDays: 7}
	err := optionalRow(ctx, tx, `SELECT requests_enabled, global_max_requests, global_window_days, global_auto_approval_enabled
		FROM request_settings WHERE id = true`, nil, &settings.RequestsEnabled, &settings.GlobalMaxRequests, &settings.GlobalWindowDays, &settings.GlobalAutoApprovalEnabled)
	if err != nil {
		return requests.EffectivePolicy{}, err
	}
	var own *requests.UserLimit
	var limit requests.UserLimit
	if err := optionalRow(ctx, tx, `SELECT limit_mode, max_requests, window_days, approval_mode FROM request_user_limits WHERE user_id = $1`,
		[]any{user.ID}, &limit.LimitMode, &limit.MaxRequests, &limit.WindowDays, &limit.ApprovalMode); err != nil {
		return requests.EffectivePolicy{}, err
	}
	if limit.LimitMode != "" || limit.ApprovalMode != "" {
		own = &limit
	}
	var group *requests.GroupLimit
	if access.GroupApplies(user) {
		var g requests.GroupLimit
		if err := optionalRow(ctx, tx, `SELECT limit_mode, max_requests, window_days, approval_mode FROM request_group_limits WHERE group_id = $1`,
			[]any{*user.AccessGroupID}, &g.LimitMode, &g.MaxRequests, &g.WindowDays, &g.ApprovalMode); err != nil {
			return requests.EffectivePolicy{}, err
		}
		if g.LimitMode != "" || g.ApprovalMode != "" {
			group = &g
		}
	}
	return requests.LayeredPolicy(settings, allowed, group, own, user.Role == models.RoleAdmin), nil
}

// optionalRow scans one row of sql into dest in a savepoint: no row, or a
// table or column the database does not have, leaves dest as it is.
func optionalRow(ctx context.Context, tx pgx.Tx, sql string, args []any, dest ...any) error {
	err := pgx.BeginFunc(ctx, tx, func(sp pgx.Tx) error {
		return sp.QueryRow(ctx, sql, args...).Scan(dest...)
	})
	if errors.Is(err, pgx.ErrNoRows) {
		return nil
	}
	if missingInSchema(err) {
		return nil
	}
	return err
}

// requestsWider reports whether a restored request policy lets the account
// request more than live does: at all, without limit, more titles or over
// a shorter window, or with automatic approval.
func requestsWider(restored, live requests.EffectivePolicy) bool {
	canRequest := func(p requests.EffectivePolicy) bool { return p.RequestsEnabled && !p.Blocked }
	switch {
	case canRequest(restored) && !canRequest(live):
		return true
	case !canRequest(restored):
		return false
	case restored.AutoApprove && !live.AutoApprove:
		return true
	case live.Unlimited:
		return false
	case restored.Unlimited:
		return true
	}
	return restored.MaxRequests > live.MaxRequests || restored.WindowDays < live.WindowDays
}
