package tv

import (
	"cmp"
	"context"
	"maps"
	"math/bits"
	"slices"

	"github.com/jackc/pgx/v5"

	"github.com/Silo-Server/silo-server/internal/access"
)

// What an administrator reads of allowances: who holds them, who reaches a
// source or a collection, and why a profile does or does not see a channel.

// AccessSubjectInfo is a subject with what names it: an access group's
// name, an account's name, or a profile's name and its account's.
type AccessSubjectInfo struct {
	AccessSubject
	Name     string
	UserName string
	Child    bool
}

// AccessSubjectKey orders subjects: groups, then accounts, then profiles,
// each by id. A list's cursor is the key of its last subject.
type AccessSubjectKey struct {
	Rank      int
	GroupID   int64
	UserID    int
	ProfileID string
}

// Key is the subject's place in the order.
func (s AccessSubject) Key() AccessSubjectKey {
	rank := 2
	switch s.Kind {
	case AccessSubjectGroup:
		rank = 0
	case AccessSubjectUser:
		rank = 1
	}
	return AccessSubjectKey{Rank: rank, GroupID: s.GroupID, UserID: s.UserID, ProfileID: s.ProfileID}
}

// CompareAccessSubjectKeys orders subject keys: groups, accounts, profiles.
func CompareAccessSubjectKeys(a, b AccessSubjectKey) int {
	return cmp.Or(cmp.Compare(a.Rank, b.Rank), cmp.Compare(a.GroupID, b.GroupID), cmp.Compare(a.UserID, b.UserID), cmp.Compare(a.ProfileID, b.ProfileID))
}

func subjectOfRank(rank int, groupID int64, userID int, profileID string) AccessSubject {
	switch rank {
	case 0:
		return AccessSubject{Kind: AccessSubjectGroup, GroupID: groupID}
	case 1:
		return AccessSubject{Kind: AccessSubjectUser, UserID: userID}
	}
	return AccessSubject{Kind: AccessSubjectProfile, UserID: userID, ProfileID: profileID}
}

// subjectRankSQL is a row a's subject's rank in AccessSubjectKey order.
const subjectRankSQL = `CASE WHEN a.access_group_id IS NOT NULL THEN 0 WHEN a.profile_id IS NULL THEN 1 ELSE 2 END`

// subjectNamesSQL joins the names of a subject s (rank, gid, uid, pid).
const subjectNamesSQL = `
	LEFT JOIN access_groups g ON s.rank = 0 AND g.id = s.gid
	LEFT JOIN users u ON s.rank > 0 AND u.id = s.uid
	LEFT JOIN user_profiles p ON s.rank = 2 AND p.user_id = s.uid AND p.id = s.pid`

const subjectNameColumns = `CASE s.rank WHEN 0 THEN COALESCE(g.name, '') WHEN 1 THEN COALESCE(u.username, '') ELSE COALESCE(p.name, '') END,
	CASE WHEN s.rank = 2 THEN COALESCE(u.username, '') ELSE '' END, COALESCE(p.is_child, false)`

// AccessReachItem lists a subject's matching allowances. Whole requires
// at least one enabled channel and complete coverage by those allowances.
type AccessReachItem struct {
	Subject AccessSubjectInfo
	Via     []AccessTarget
	Whole   bool
}

// AccessReach is a page of configured allowances, before profile rules.
type AccessReach struct {
	Mode     AccessMode
	Channels int
	Items    []AccessReachItem
	More     bool
}

// ReachOf returns subjects in key order that name the requested source
// or collection, or reach at least one enabled channel in it.
func (r *Repository) ReachOf(ctx context.Context, sourceID, collectionID string, after *AccessSubjectKey, limit int) (AccessReach, error) {
	var out AccessReach
	err := r.snapshot(ctx, func(tx *Repository) error {
		var err error
		out, err = tx.reachOf(ctx, sourceID, collectionID, after, limit)
		return err
	})
	return out, err
}

const reachMembersSQL = allowedChannelsSQL + `
	AND (($1 <> '' AND ch.source_id = $1)
	  OR ($2 <> '' AND EXISTS (SELECT FROM tv_collection_members m WHERE m.collection_id = $2 AND m.channel_id = ch.id)))`

func (r *Repository) reachOf(ctx context.Context, sourceID, collectionID string, after *AccessSubjectKey, limit int) (AccessReach, error) {
	// The scheduled source cannot be named by an allowance.
	table := `tv_sources WHERE id = $1 AND id <> '` + ScheduledSourceID + `'`
	if collectionID != "" {
		table = `tv_collections WHERE id = $2`
	}
	var restricted bool
	out := AccessReach{Mode: AccessEveryone}
	if err := r.db.QueryRow(ctx, `
		SELECT `+restrictedSQL+`, (SELECT count(*) FROM (`+reachMembersSQL+`) members)
		FROM `+table, sourceID, collectionID).Scan(&restricted, &out.Channels); err != nil {
		return AccessReach{}, storeError(err)
	}
	if restricted {
		out.Mode = AccessRestricted
	}

	from := AccessSubjectKey{Rank: -1}
	if after != nil {
		from = *after
	}
	type row struct {
		Rank                      int
		GroupID                   int64
		UserID                    int
		ProfileID                 string
		Name, UserName            string
		Child                     bool
		Kind, Source, Group, Coll string
	}
	// Page subjects with a matching allowance first. The extra subject
	// tells us whether to issue a cursor. Resolve names and overlaps only
	// for this page, and keep all matching grants of each subject together.
	rows, err := queryAll(ctx, r.db, pgx.RowToStructByPos[row], `
		WITH members AS MATERIALIZED (`+reachMembersSQL+`), page AS (
			SELECT `+subjectRankSQL+` AS rank, COALESCE(a.access_group_id, 0) AS gid, COALESCE(a.user_id, 0) AS uid,
				COALESCE(a.profile_id, '') COLLATE "C" AS pid, array_agg(a.id) AS ids
			FROM tv_access_allowances a
			WHERE (`+subjectRankSQL+`, COALESCE(a.access_group_id, 0), COALESCE(a.user_id, 0), COALESCE(a.profile_id, '') COLLATE "C")
					> ($3::int, $4::bigint, $5::int, $6::text COLLATE "C")
			  AND (a.target = 'all'
				OR (a.target = 'source' AND (a.source_id = $1 OR a.source_id IN (SELECT source_id FROM members)))
				OR (a.target = 'source_group' AND (a.source_id, a.source_group) IN (SELECT source_id, source_group FROM members))
				OR (a.target = 'collection' AND (a.collection_id = $2 OR a.collection_id IN (
					SELECT m.collection_id FROM tv_collection_members m JOIN members ch ON ch.id = m.channel_id))))
			GROUP BY 1, 2, 3, 4
			ORDER BY 1, 2, 3, 4
			LIMIT $7
		)
		SELECT s.rank, s.gid, s.uid, s.pid, `+subjectNameColumns+`,
			a.target, COALESCE(a.source_id, ''), COALESCE(a.source_group, ''), COALESCE(a.collection_id, '')
		FROM page s `+subjectNamesSQL+`
		CROSS JOIN LATERAL unnest(s.ids) AS matched(id)
		JOIN tv_access_allowances a ON a.id = matched.id
		ORDER BY 1, 2, 3, 4`, sourceID, collectionID, from.Rank, from.GroupID, from.UserID, from.ProfileID, limit+1)
	if err != nil {
		return AccessReach{}, err
	}
	var item *AccessReachItem
	for _, row := range rows {
		subject := subjectOfRank(row.Rank, row.GroupID, row.UserID, row.ProfileID)
		if item == nil || item.Subject.AccessSubject != subject {
			if len(out.Items) == limit {
				out.More = true
				break
			}
			info := AccessSubjectInfo{AccessSubject: subject, Name: row.Name, UserName: row.UserName, Child: row.Child}
			out.Items = append(out.Items, AccessReachItem{Subject: info})
			item = &out.Items[len(out.Items)-1]
		}
		target := AccessTarget{Kind: AccessTargetKind(row.Kind), SourceID: row.Source, Group: row.Group, CollectionID: row.Coll}
		item.Via = append(item.Via, target)
		if target.Kind == AccessTargetAll || target.Kind == AccessTargetSource && target.SourceID == sourceID ||
			target.Kind == AccessTargetCollection && target.CollectionID == collectionID {
			item.Whole = out.Channels > 0
		}
	}
	for _, item := range out.Items {
		slices.SortFunc(item.Via, compareTargets)
	}
	if out.Channels > 0 {
		if err := r.coverage(ctx, sourceID, collectionID, out); err != nil {
			return AccessReach{}, err
		}
	}
	return out, nil
}

// coverage works out the intersection with each distinct partial target
// once. Channel positions are local to one query. Only a subject that may
// cover the target through a union needs a bitset.
func (r *Repository) coverage(ctx context.Context, sourceID, collectionID string, page AccessReach) error {
	places := make(map[AccessTarget][]int32)
	var sources, groupSources, groups, collections []string
	for _, item := range page.Items {
		if item.Whole {
			continue
		}
		for _, t := range item.Via {
			if _, seen := places[t]; seen {
				continue
			}
			places[t] = nil
			switch t.Kind {
			case AccessTargetSource:
				sources = append(sources, t.SourceID)
			case AccessTargetSourceGroup:
				groupSources, groups = append(groupSources, t.SourceID), append(groups, t.Group)
			case AccessTargetCollection:
				collections = append(collections, t.CollectionID)
			}
		}
	}
	if len(places) == 0 {
		return nil
	}
	rows, err := r.db.Query(ctx, `
		WITH members AS MATERIALIZED (
			SELECT (row_number() OVER () - 1)::int AS pos, ch.* FROM (`+reachMembersSQL+`) ch
		)
		SELECT 'source', source_id, '', '', array_agg(pos)
			FROM members WHERE source_id = ANY ($3) GROUP BY source_id
		UNION ALL
		SELECT 'source_group', source_id, source_group, '', array_agg(pos)
			FROM members WHERE (source_id, source_group) IN (SELECT * FROM unnest($4::text[], $5::text[]))
			GROUP BY source_id, source_group
		UNION ALL
		SELECT 'collection', '', '', m.collection_id, array_agg(DISTINCT ch.pos)
			FROM tv_collection_members m JOIN members ch ON ch.id = m.channel_id
			WHERE m.collection_id = ANY ($6) GROUP BY m.collection_id`,
		sourceID, collectionID, sources, groupSources, groups, collections)
	if err != nil {
		return storeError(err)
	}
	defer rows.Close()
	for rows.Next() {
		var t AccessTarget
		var positions []int32
		if err := rows.Scan(&t.Kind, &t.SourceID, &t.Group, &t.CollectionID, &positions); err != nil {
			return storeError(err)
		}
		places[t] = positions
	}
	if err := rows.Err(); err != nil {
		return storeError(err)
	}

	page.markWhole(places)
	return nil
}

// markWhole checks unions only if the sum of the individual intersections
// could cover the target. Reuse one bitset across subjects on this page.
func (page AccessReach) markWhole(places map[AccessTarget][]int32) {
	var covered []uint64
	for i, item := range page.Items {
		if item.Whole {
			continue
		}
		total := 0
		for _, t := range item.Via {
			total += len(places[t])
			if len(places[t]) == page.Channels {
				page.Items[i].Whole = true
				break
			}
		}
		if page.Items[i].Whole || total < page.Channels {
			continue
		}
		if covered == nil {
			covered = make([]uint64, (page.Channels+63)/64)
		} else {
			clear(covered)
		}
		for _, t := range item.Via {
			for _, p := range places[t] {
				covered[p/64] |= 1 << (p % 64)
			}
		}
		count := 0
		for _, word := range covered {
			count += bits.OnesCount64(word)
		}
		page.Items[i].Whole = count == page.Channels
	}
}

// AdminSettings are the settings with what an administrator's page shows
// beside them, which no write takes.
type AdminSettings struct {
	Settings
	// RestrictedAccess are the allowance counts for the mode preview.
	RestrictedAccess AccessCounts
	// ImportDir is the directory a source's file is read from, empty when
	// this server has none.
	ImportDir string
	// UnratedLiveChannels counts the live channels that are on and have no
	// content rating (Repository.UnratedLiveChannels), and
	// GuideRatedLiveChannels those with a rated program on now or ahead, nil
	// when that could not be read (Repository.GuideRatedLiveChannels).
	UnratedLiveChannels    int
	GuideRatedLiveChannels *int
}

// AccessCounts describes configured allowances before profile rules: the enabled
// accounts that are not administrators and hold an allowance through their
// group, themselves or a profile (it may reach no channel), and the
// enabled administrators.
type AccessCounts struct {
	Accounts       int
	Administrators int
}

// RestrictedAccessCounts counts AccessCounts.
func (r *Repository) RestrictedAccessCounts(ctx context.Context) (AccessCounts, error) {
	var out AccessCounts
	err := r.db.QueryRow(ctx, `
		SELECT
			(SELECT count(*)::int FROM users u WHERE COALESCE(u.enabled, true) AND u.role IS DISTINCT FROM 'admin' AND (
				EXISTS (SELECT 1 FROM tv_access_allowances a WHERE a.user_id = u.id)
				OR EXISTS (SELECT 1 FROM tv_access_allowances a WHERE a.access_group_id = u.access_group_id))),
			(SELECT count(*)::int FROM users u WHERE COALESCE(u.enabled, true) AND u.role = 'admin')`).
		Scan(&out.Accounts, &out.Administrators)
	if err != nil {
		return AccessCounts{}, storeError(err)
	}
	return out, nil
}

// UnratedLiveChannels counts the live channels in lineups that have no
// content rating of their own: a profile with a rating limit is shown one
// only by a rating its guide gives a program or by a collection granted to
// the profile (viewer.admitsLiveSlot).
func (r *Repository) UnratedLiveChannels(ctx context.Context) (int, error) {
	return r.countLiveChannels(ctx, `c.content_rating = ''`)
}

// GuideRatedLiveChannels counts the live channels in lineups with a program
// on now or ahead whose rating the server can read, as last read for the
// profiles with a rating limit. The caller holds no database connection
// (ratedAheadHolder.get).
func (r *Repository) GuideRatedLiveChannels(ctx context.Context) (int, error) {
	rated, err := r.rated.get(ctx)
	if err != nil || len(rated) == 0 {
		return 0, err
	}
	return r.countLiveChannels(ctx, `c.id = ANY ($2)`, slices.Collect(maps.Keys(rated)))
}

// countLiveChannels counts the live channels in lineups that match where, of
// which args are the values from $2.
func (r *Repository) countLiveChannels(ctx context.Context, where string, args ...any) (int, error) {
	var n int
	err := r.db.QueryRow(ctx, `
		SELECT count(*)::int FROM tv_channels c JOIN tv_sources s ON s.id = c.source_id
		WHERE c.source_id <> $1 AND c.enabled AND c.present AND s.enabled AND `+where, append([]any{ScheduledSourceID}, args...)...).Scan(&n)
	if err != nil {
		return 0, storeError(err)
	}
	return n, nil
}

// AccountProfiles lists an account's profiles, for the cues that tell them
// their access changed.
func (r *Repository) AccountProfiles(ctx context.Context, userID int) ([]ProfileRef, error) {
	return queryAll(ctx, r.db, pgx.RowToStructByPos[ProfileRef], `
		SELECT user_id, id FROM user_profiles WHERE user_id = $1 ORDER BY id`, userID)
}

// The explanation of a profile's access.

// Rule results and reasons, as codes.
const (
	RulePass    = "pass"
	RuleDeny    = "deny"
	RuleSkipped = "skipped"
)

// AccessRuleStep is one rule's verdict on a channel for a profile.
type AccessRuleStep struct {
	Rule   string
	Result string
	Reason string
	// Via are the allowances that passed the rule (access_mode, child).
	Via []AccessGrantRef
}

// AccessGrantRef is one allowance that applies to a profile: whose it is,
// and what it reaches.
type AccessGrantRef struct {
	Subject AccessSubject
	Target  AccessTarget
}

// AccessChannelExplanation is why a profile sees a channel or not.
type AccessChannelExplanation struct {
	Channel Channel
	Visible bool
	Rules   []AccessRuleStep
}

// AccessExplanation is why a profile does or does not see Live TV.
type AccessExplanation struct {
	Mode          AccessMode
	UserName      string
	Administrator bool
	GroupID       *int64
	GroupName     string
	ProfileName   string
	Child         bool
	// Allowances are those of the profile's group, its account and its
	// own, read in either mode.
	Allowances []AccessGrantRef
	// Allowed and Channels are the profile's capability and how many
	// channels it sees now.
	Allowed  bool
	Channels int
	Channel  *AccessChannelExplanation
}

// ExplainAccess explains the access of scope's profile, which the caller
// resolved as a request of that profile would be, and, with channelID, of
// that channel. A profile or channel that does not exist answers
// ErrNotFound.
func (p *Projector) ExplainAccess(ctx context.Context, scope access.Scope, channelID string) (AccessExplanation, error) {
	var out AccessExplanation
	offered := liveChannelsOffered(ctx)
	// Whatever scope says: the limit is read below.
	read := p.repo.readRatings(ctx)
	err := p.repo.snapshot(ctx, func(tx *Repository) error {
		v, ok, err := tx.loadViewer(ctx, scope)
		if err != nil {
			return err
		} else if !ok {
			return ErrNotFound
		}
		// The request resolved its scope before this snapshot: the ceiling
		// stored on the profile now can be stricter than the scope's. The
		// scope's can be stricter too, when a policy sets one.
		var ownCeiling string
		if err := tx.db.QueryRow(ctx, `
			SELECT COALESCE(u.username, ''), u.access_group_id, COALESCE(g.name, ''), COALESCE(p.name, ''), p.max_content_rating
			FROM user_profiles p JOIN users u ON u.id = p.user_id LEFT JOIN access_groups g ON g.id = u.access_group_id
			WHERE p.user_id = $1 AND p.id = $2`, scope.UserID, scope.ProfileID).
			Scan(&out.UserName, &out.GroupID, &out.GroupName, &out.ProfileName, &ownCeiling); err != nil {
			return storeError(err)
		}
		v.limits.MaxContentRating = access.StricterCeiling(ownCeiling, scope.MaxContentRating)
		out.Mode = AccessEveryone
		if v.restricted {
			out.Mode = AccessRestricted
		}
		out.Administrator, out.Child = v.admin, v.isChild
		if out.Allowances, err = tx.profileAllowances(ctx, scope.UserID, scope.ProfileID); err != nil {
			return err
		}
		if channelID != "" {
			found, err := tx.ListChannels(ctx, ChannelFilter{IDs: []string{channelID}})
			if err != nil {
				return err
			}
			if len(found) != 1 {
				return ErrNotFound
			}
			explained, err := tx.explainChannel(ctx, v, out.Allowances, found[0], offered, read)
			if err != nil {
				return err
			}
			out.Channel = &explained
		}
		// The lineup in the same snapshot, not the cache: an explanation
		// never contradicts itself, at the cost of one uncached read.
		l, err := tx.lineupFor(ctx, v, offered, read)
		if err != nil {
			return err
		}
		out.Channels, out.Allowed = l.seenLen(), l.allowed()
		return nil
	})
	if err != nil {
		return AccessExplanation{}, err
	}
	return out, nil
}

// profileAllowances are the allowances of a profile's group, account and
// its own, in subject order and then target order.
func (r *Repository) profileAllowances(ctx context.Context, userID int, profileID string) ([]AccessGrantRef, error) {
	type row struct {
		Rank                      int
		GroupID                   int64
		UserID                    int
		ProfileID                 string
		Kind, Source, Group, Coll string
	}
	rows, err := queryAll(ctx, r.db, pgx.RowToStructByPos[row], `
		SELECT `+subjectRankSQL+`, COALESCE(a.access_group_id, 0), COALESCE(a.user_id, 0), COALESCE(a.profile_id, ''),
			a.target, COALESCE(a.source_id, ''), COALESCE(a.source_group, ''), COALESCE(a.collection_id, '')
		FROM tv_access_allowances a, users u
		WHERE u.id = $1 AND ((a.access_group_id = u.access_group_id)
			OR (a.user_id = $1 AND a.profile_id IS NULL) OR (a.user_id = $1 AND a.profile_id = $2))`, userID, profileID)
	if err != nil {
		return nil, err
	}
	out := make([]AccessGrantRef, len(rows))
	for i, row := range rows {
		out[i] = AccessGrantRef{Subject: subjectOfRank(row.Rank, row.GroupID, row.UserID, row.ProfileID),
			Target: AccessTarget{Kind: AccessTargetKind(row.Kind), SourceID: row.Source, Group: row.Group, CollectionID: row.Coll}}
	}
	slices.SortFunc(out, func(a, b AccessGrantRef) int {
		return cmp.Or(CompareAccessSubjectKeys(a.Subject.Key(), b.Subject.Key()), compareTargets(a.Target, b.Target))
	})
	return out, nil
}

// explainChannel runs rules 2 to 5 on one channel for v, as the lineup
// applies them, and says which passed and through what.
func (r *Repository) explainChannel(ctx context.Context, v viewer, allowances []AccessGrantRef, channel Channel, offered bool, read ratings) (AccessChannelExplanation, error) {
	// The collections that hold the channel, among those allowed.
	var collections []string
	for _, a := range allowances {
		if a.Target.Kind == AccessTargetCollection {
			collections = append(collections, a.Target.CollectionID)
		}
	}
	holding := map[string]struct{}{}
	if len(collections) > 0 {
		ids, err := queryAll(ctx, r.db, pgx.RowTo[string], `
			SELECT collection_id FROM tv_collection_members WHERE channel_id = $1 AND collection_id = ANY ($2)`,
			channel.ID, textArray(collections))
		if err != nil {
			return AccessChannelExplanation{}, err
		}
		holding = idSet(ids)
	}
	var sourceEnabled bool
	if err := r.db.QueryRow(ctx, `SELECT COALESCE((SELECT enabled FROM tv_sources WHERE id = $1), false)`, channel.SourceID).
		Scan(&sourceEnabled); err != nil {
		return AccessChannelExplanation{}, storeError(err)
	}
	out := AccessChannelExplanation{Channel: channel}
	denied := false
	step := func(rule string, pass bool, passReason, denyReason string, via []AccessGrantRef) {
		switch {
		case denied:
			out.Rules = append(out.Rules, AccessRuleStep{Rule: rule, Result: RuleSkipped})
		case pass:
			out.Rules = append(out.Rules, AccessRuleStep{Rule: rule, Result: RulePass, Reason: passReason, Via: via})
		default:
			denied = true
			out.Rules = append(out.Rules, AccessRuleStep{Rule: rule, Result: RuleDeny, Reason: denyReason})
		}
	}
	out.Rules = append(out.Rules, AccessRuleStep{Rule: "profile", Result: RulePass})
	// Rule 2.
	stateReason := ""
	switch {
	case !channel.Enabled:
		stateReason = "disabled"
	case !channel.Present:
		stateReason = "not_listed"
	case !sourceEnabled:
		stateReason = "source_disabled"
	case channel.isLive() && !offered:
		stateReason = "live_off"
	}
	step("channel_state", stateReason == "", "enabled", stateReason, nil)
	// Rule 3.
	var via []AccessGrantRef
	for _, a := range allowances {
		_, inCollection := holding[a.Target.CollectionID]
		if allowanceReaches(a.Target, &channel, inCollection) {
			via = append(via, a)
		}
	}
	switch {
	case v.noLive && channel.isLive():
		step("access_mode", false, "", "live_not_allowed", nil)
	case !v.restricted:
		step("access_mode", true, "everyone", "", nil)
	case v.admin:
		step("access_mode", true, "administrator", "", nil)
	default:
		step("access_mode", len(via) > 0, "allowance", "no_allowance", via)
	}
	// Rule 4: the profile's own collection allowances that hold the channel.
	var grants []AccessGrantRef
	for _, a := range via {
		if a.Subject.Kind == AccessSubjectProfile && a.Target.Kind == AccessTargetCollection {
			grants = append(grants, a)
		}
	}
	if v.isChild {
		step("child", len(grants) > 0, "granted", "not_granted", grants)
	} else {
		step("child", true, "not_child", "", nil)
	}
	// Rule 5, and whether a live channel has anything the profile may watch.
	rated, err := v.rated(read)
	if err != nil {
		return AccessChannelExplanation{}, err
	}
	switch something := v.hasSomethingOn(&channel, len(grants) > 0, rated[channel.ID]); {
	case !v.admitsChannelRating(&channel):
		step("rating", false, "", "above_ceiling", nil)
	case channel.ContentRating == "":
		step("rating", something, "unrated", "nothing_rated", nil)
	default:
		step("rating", something, "within_ceiling", "nothing_rated", nil)
	}
	out.Visible = !denied
	return out, nil
}

// allowanceReaches reports whether one allowance's target reaches channel;
// inCollection says whether the channel is in the target's collection.
func allowanceReaches(t AccessTarget, channel *Channel, inCollection bool) bool {
	switch t.Kind {
	case AccessTargetAll:
		return true
	case AccessTargetSource:
		return channel.SourceID == t.SourceID
	case AccessTargetSourceGroup:
		return channel.SourceID == t.SourceID && channel.SourceGroup != "" && channel.SourceGroup == t.Group
	case AccessTargetCollection:
		return inCollection
	}
	return false
}
