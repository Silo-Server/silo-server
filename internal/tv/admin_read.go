package tv

import (
	"context"
	"time"

	"github.com/jackc/pgx/v5"
)

// adminChannelSelect reads a channel with its rule, how far its timeline
// reaches and the collections that list it, in one statement, so every part
// is of one moment: a rule write bumps the channel's revision in the
// transaction that stores the rule, and a reader never pairs one revision
// with the other's rule.
//
// A channel's slots never overlap, so the one that starts last ends last and
// the unique index on (channel_id, start_at) finds it.
const adminChannelSelect = `
	SELECT c.id, c.source_id, c.source_channel_id, c.number, c.name, c.callsign, c.enabled, c.present,
		c.tags, c.content_rating, c.artwork_ref, c.color, c.on_screen_logo, c.on_screen_logo_ref, c.guide_min_duration_seconds, c.program_kind, c.revision, c.created_at, c.updated_at,
		r.channel_id IS NOT NULL, r.selector, r.ordering, r.seed, r.anchor_at, r.revision, r.built_at, r.built_candidates,
		(SELECT p.end_at FROM tv_epg_programs p WHERE p.channel_id = c.id ORDER BY p.start_at DESC LIMIT 1),
		ARRAY(SELECT cc.collection_id FROM tv_collection_members cc WHERE cc.channel_id = c.id ORDER BY cc.collection_id),
		s.id IS NOT NULL, COALESCE(s.name, ''), COALESCE(s.enabled, false), COALESCE(s.number_mode, ''),
		c.source_name, c.source_number, c.name_overridden, c.number_overridden, c.source_group
	FROM tv_channels c
	LEFT JOIN tv_virtual_rules r ON r.channel_id = c.id
	LEFT JOIN tv_sources s ON s.id = c.source_id AND s.kind <> 'scheduled'`

func scanAdminChannel(row pgx.CollectableRow) (AdminChannel, error) {
	var (
		out      AdminChannel
		hasRule  bool
		selector []byte
		ordering *RuleOrdering
		seed     *int64
		anchorAt *time.Time
		revision *int64
		rule     Rule
		isLive   bool
		live     LiveOrigin
	)
	c := &out.Channel
	err := row.Scan(&c.ID, &c.SourceID, &c.SourceChannelID, &c.Number, &c.Name, &c.Callsign, &c.Enabled, &c.Present,
		&c.Tags, &c.ContentRating, &c.ArtworkRef, &c.Color, &c.OnScreenLogo, &c.OnScreenLogoRef, &c.GuideMinSeconds, &c.ProgramKind, &c.Revision, &c.CreatedAt, &c.UpdatedAt,
		&hasRule, &selector, &ordering, &seed, &anchorAt, &revision, &rule.BuiltAt, &rule.BuiltCandidates,
		&out.HorizonAt, &out.CollectionIDs,
		&isLive, &live.SourceName, &live.SourceEnabled, &live.NumberMode, &live.Name, &live.Number, &live.NameOverridden,
		&live.NumberOverridden, &c.SourceGroup)
	if err != nil {
		return AdminChannel{}, err
	}
	if isLive {
		out.Live = &live
	} else {
		c.SourceGroup = ""
	}
	if hasRule {
		rule.ChannelID, rule.Selector = c.ID, selector
		rule.Ordering, rule.Seed, rule.AnchorAt, rule.Revision = *ordering, *seed, *anchorAt, *revision
		out.Rule = &rule
	}
	return out, nil
}

// GetAdminChannel reads one channel as an administrator edits it.
func (r *Repository) GetAdminChannel(ctx context.Context, id string) (AdminChannel, error) {
	return queryOne(ctx, r.db, scanAdminChannel, adminChannelSelect+` WHERE c.id = $1`, id)
}

// adminCollectionSelect reads a collection with its own channels and those
// left out, both empty when $1 asks for a summary, how its groups stand, and
// how many profiles it is granted to, in one statement.
const adminCollectionSelect = `
	SELECT c.id, c.name, c.sort_order, c.channel_order, c.default_visible, c.revision, c.created_at, c.updated_at,
		CASE WHEN $1::boolean THEN ARRAY[]::text[]
			ELSE ARRAY(SELECT cc.channel_id FROM tv_collection_channels cc WHERE cc.collection_id = c.id ORDER BY cc.position, cc.channel_id) END,
		CASE WHEN $1::boolean THEN ARRAY[]::text[]
			ELSE ARRAY(SELECT x.channel_id FROM tv_collection_left_out x WHERE x.collection_id = c.id ORDER BY x.channel_id) END,
		(SELECT count(*)::int FROM tv_collection_members cc WHERE cc.collection_id = c.id),
		(SELECT COALESCE(jsonb_agg(jsonb_build_object('source_id', g.source_id, 'group', g.source_group,
			'state', CASE WHEN s.id IS NULL THEN 'source_missing' WHEN held.listed = 0 THEN 'group_missing' ELSE 'following' END,
			'channels', held.channels, 'left_out', held.left_out) ORDER BY g.position, g.source_id, g.source_group), '[]')
			FROM tv_collection_groups g
			LEFT JOIN tv_sources s ON s.id = g.source_id
			CROSS JOIN LATERAL (
				SELECT count(*) AS listed, count(*) FILTER (WHERE x.channel_id IS NOT NULL AND o.channel_id IS NULL) AS left_out,
					count(*) FILTER (WHERE ch.enabled AND x.channel_id IS NULL AND o.channel_id IS NULL) AS channels
				FROM tv_channels ch
				LEFT JOIN tv_collection_left_out x ON x.collection_id = g.collection_id AND x.channel_id = ch.id
				LEFT JOIN tv_collection_channels o ON o.collection_id = g.collection_id AND o.channel_id = ch.id
				WHERE ch.source_id = g.source_id AND ch.source_group COLLATE "C" = g.source_group COLLATE "C" AND ch.present
			) held
			WHERE g.collection_id = c.id),
		(SELECT count(*)::int FROM ` + grantsTable + ` g WHERE g.collection_id = c.id)
	FROM tv_collections c`

func scanAdminCollection(row pgx.CollectableRow) (AdminCollection, error) {
	var out AdminCollection
	c := &out.Collection
	err := row.Scan(&c.ID, &c.Name, &c.SortOrder, &c.ChannelOrder, &c.DefaultVisible, &c.Revision, &c.CreatedAt, &c.UpdatedAt,
		&out.ChannelIDs, &out.LeftOut, &out.ChannelCount, &out.SyncedGroups, &out.GrantedProfileCount)
	for _, group := range out.SyncedGroups {
		c.Groups = append(c.Groups, group.CollectionGroup)
	}
	return out, err
}

// GetAdminCollection reads one collection as an administrator edits it.
func (r *Repository) GetAdminCollection(ctx context.Context, id string) (AdminCollection, error) {
	return queryOne(ctx, r.db, scanAdminCollection, adminCollectionSelect+` WHERE c.id = $2`, false, id)
}

// ListAdminCollectionsPage returns up to limit collections after the key, in
// the order ListCollections gives. Summary pages carry the counts but
// leave the channel lists empty.
func (r *Repository) ListAdminCollectionsPage(ctx context.Context, after *CollectionPageKey, limit int, summary bool) ([]AdminCollection, error) {
	var (
		sortOrder int
		createdAt *time.Time
		id        string
	)
	if after != nil {
		sortOrder, createdAt, id = after.SortOrder, &after.CreatedAt, after.ID
	}
	return queryAll(ctx, r.db, scanAdminCollection, adminCollectionSelect+`
		WHERE $3::timestamptz IS NULL OR (c.sort_order, c.created_at, c.id) > ($2, $3, $4)
		ORDER BY c.sort_order, c.created_at, c.id LIMIT $5`, summary, sortOrder, createdAt, id, limit)
}
