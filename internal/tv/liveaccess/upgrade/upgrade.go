// Package upgrade turns the allowances of a database from before live access
// settings into settings. The migration runs it, and a restore asks it what an
// older backup will give once it is migrated.
package upgrade

import (
	"context"
	"encoding/json"
	"fmt"
	"slices"

	"github.com/Silo-Server/silo-server/internal/access"
	"github.com/Silo-Server/silo-server/internal/tv/liveaccess"
)

// scheduledSourceID is tv.ScheduledSourceID, the source of virtual channels.
const scheduledSourceID = "scheduled"

// QueryText runs a statement that answers one row with one text.
type QueryText func(ctx context.Context, sql string) (string, error)

// shapeSQL says what the tables of a database have: a backup can be older than
// some of them.
const shapeSQL = `SELECT json_build_object(
	'Channels', EXISTS (SELECT FROM information_schema.columns WHERE table_schema = 'public' AND table_name = 'tv_channels' AND column_name = 'source_group'),
	'Collections', to_regclass('public.tv_collection_channels') IS NOT NULL,
	'Groups', to_regclass('public.tv_collection_groups') IS NOT NULL,
	'Follow', EXISTS (SELECT FROM information_schema.columns WHERE table_schema = 'public' AND table_name = 'tv_collections' AND column_name = 'follow_source_id'),
	'LeftOut', to_regclass('public.tv_collection_left_out') IS NOT NULL,
	'Allowances', to_regclass('public.tv_access_allowances') IS NOT NULL,
	'Grants', to_regclass('public.tv_profile_collection_grants') IS NOT NULL)::text`

type shape struct{ Channels, Collections, Groups, Follow, LeftOut, Allowances, Grants bool }

// sql is who had what, as one JSON value of one moment. Whether a channel is
// off is read and decides nothing: an upgrade while a source is off must not
// take its channels away.
func (has shape) sql() string {
	either := func(there bool, query, otherwise string) string {
		if there {
			return query
		}
		return otherwise
	}
	const empty = `'[]'::json`
	return `SELECT json_build_object(
	'Restricted', COALESCE((SELECT value <> 'everyone' FROM server_settings WHERE key = 'tv.access_mode'), false),
	'Channels', ` + either(has.Channels, `(SELECT COALESCE(json_agg(json_build_object('ID', c.id, 'Source', c.source_id, 'Group', c.source_group, 'Rating', c.content_rating,
			'Off', NOT (c.enabled AND c.present AND s.enabled)) ORDER BY c.id), '[]') FROM tv_channels c JOIN tv_sources s ON s.id = c.source_id)`, empty) + `,
	'Collections', ` + either(has.Channels && has.Collections, `(SELECT COALESCE(json_agg(json_build_object('ID', c.id,
			'Own', ARRAY(SELECT channel_id FROM tv_collection_channels o WHERE o.collection_id = c.id ORDER BY channel_id),
			'LeftOut', `+either(has.LeftOut, `ARRAY(SELECT channel_id FROM tv_collection_left_out x WHERE x.collection_id = c.id ORDER BY channel_id)`, empty)+`,
			'Follows', `+either(has.Groups, `(SELECT COALESCE(json_agg(json_build_object('SourceID', g.source_id, 'Group', g.source_group) ORDER BY g.source_id, g.source_group), '[]')
				FROM tv_collection_groups g WHERE g.collection_id = c.id)`,
		// Before a collection could follow several groups, its row named the one.
		either(has.Follow, `CASE WHEN c.follow_source_id IS NULL THEN '[]'::json ELSE json_build_array(json_build_object('SourceID', c.follow_source_id, 'Group', c.follow_group)) END`, empty))+`) ORDER BY c.id), '[]') FROM tv_collections c)`, empty) + `,
	'Groups', (SELECT COALESCE(json_agg(id ORDER BY id), '[]') FROM access_groups),
	'Accounts', (SELECT COALESCE(json_agg(json_build_object('ID', id, 'Admin', role IS NOT DISTINCT FROM 'admin', 'GroupID', COALESCE(access_group_id, 0)) ORDER BY id), '[]') FROM users),
	'Profiles', (SELECT COALESCE(json_agg(json_build_object('UserID', user_id, 'ID', id, 'Name', name, 'Child', is_child, 'Ceiling', COALESCE(max_content_rating, ''),
			'Advisory', COALESCE(max_advisory_age, 0), 'Require', require_advisory_age) ORDER BY user_id, id), '[]') FROM user_profiles),
	'Allowances', ` + either(has.Allowances, `(SELECT COALESCE(json_agg(json_build_object('GroupID', COALESCE(access_group_id, 0), 'UserID', COALESCE(user_id, 0), 'ProfileID', COALESCE(profile_id, ''),
			'Target', target, 'Source', COALESCE(source_id, ''), 'Group', COALESCE(source_group, ''), 'Collection', COALESCE(collection_id, '')) ORDER BY id), '[]') FROM tv_access_allowances)`,
		// Before allowances, a profile's grants were all there was.
		either(has.Grants, `(SELECT COALESCE(json_agg(json_build_object('GroupID', 0, 'UserID', user_id, 'ProfileID', profile_id, 'Target', 'collection', 'Collection', collection_id)
			ORDER BY user_id, profile_id, collection_id), '[]') FROM tv_profile_collection_grants)`, empty)) + `
)::text`
}

// Load reads a database from before settings, one from before allowances
// included.
func Load(ctx context.Context, query QueryText) (liveaccess.Legacy, error) {
	var has shape
	text, err := query(ctx, shapeSQL)
	if err == nil {
		err = json.Unmarshal([]byte(text), &has)
	}
	if err == nil {
		text, err = query(ctx, has.sql())
	}
	if err != nil {
		return liveaccess.Legacy{}, fmt.Errorf("reading live TV allowances: %w", err)
	}
	var in struct {
		Restricted bool
		Channels   []struct {
			ID, Source, Group, Rating string
			Off                       bool
		}
		Collections []liveaccess.Collection
		Groups      []int64
		Accounts    []struct {
			ID      int
			Admin   bool
			GroupID int64
		}
		Profiles []struct {
			UserID            int
			ID, Name, Ceiling string
			Child, Require    bool
			Advisory          int
		}
		Allowances []struct {
			GroupID                                      int64
			UserID                                       int
			ProfileID, Target, Source, Group, Collection string
		}
	}
	if err := json.Unmarshal([]byte(text), &in); err != nil {
		return liveaccess.Legacy{}, fmt.Errorf("reading live TV allowances: %w", err)
	}
	out := liveaccess.Legacy{Restricted: in.Restricted, Collections: in.Collections, Groups: make(map[int64][]liveaccess.LegacyTarget, len(in.Groups)),
		Accounts: make(map[int]liveaccess.LegacyAccount, len(in.Accounts)), Profiles: make(map[liveaccess.ProfileKey]liveaccess.LegacyProfile, len(in.Profiles))}
	for _, c := range in.Channels {
		channel := liveaccess.Channel{ID: c.ID, SourceID: c.Source, Group: c.Group, Rating: c.Rating, Virtual: c.Source == scheduledSourceID, Off: c.Off}
		if channel.Virtual {
			channel.Group = ""
		}
		out.Channels = append(out.Channels, channel)
	}
	for _, id := range in.Groups {
		out.Groups[id] = nil
	}
	for _, a := range in.Accounts {
		out.Accounts[a.ID] = liveaccess.LegacyAccount{Admin: a.Admin, GroupID: a.GroupID}
	}
	for _, p := range in.Profiles {
		out.Profiles[liveaccess.ProfileKey{UserID: p.UserID, ProfileID: p.ID}] = liveaccess.LegacyProfile{Name: p.Name, Child: p.Child,
			Limits: access.MaturityLimits{MaxContentRating: p.Ceiling, MaxAdvisoryAge: p.Advisory, RequireAdvisoryAge: p.Require}}
	}
	for _, a := range in.Allowances {
		target := liveaccess.LegacyTarget{Target: liveaccess.Target{Kind: liveaccess.TargetKind(a.Target), SourceID: a.Source, Group: a.Group, CollectionID: a.Collection}}
		switch a.Target {
		case "all":
			target = liveaccess.LegacyTarget{All: true}
		case string(liveaccess.TargetSource), string(liveaccess.TargetSourceGroup), string(liveaccess.TargetCollection):
		default:
			// Guessing what it gave could give or take the wrong channels.
			return liveaccess.Legacy{}, fmt.Errorf("a live TV allowance names %q, which this server doesn't know", a.Target)
		}
		key := liveaccess.ProfileKey{UserID: a.UserID, ProfileID: a.ProfileID}
		switch {
		case a.GroupID != 0:
			out.Groups[a.GroupID] = append(out.Groups[a.GroupID], target)
		case a.ProfileID == "":
			account := out.Accounts[a.UserID]
			account.Targets = append(account.Targets, target)
			out.Accounts[a.UserID] = account
		default:
			p := out.Profiles[key]
			p.Targets = append(p.Targets, target)
			out.Profiles[key] = p
		}
	}
	return out, nil
}

// Exec runs a statement with one JSON argument, $1.
type Exec func(ctx context.Context, sql string, arg string) error

// What Store writes, each statement with its own part as $1, into tables that
// hold no setting yet.
const (
	makeCollectionSQL = `
		INSERT INTO tv_collections (id, name, sort_order, channel_order, default_visible)
		SELECT c ->> 'id', left(c ->> 'name', 200), (SELECT COALESCE(max(sort_order), 0) + 1 FROM tv_collections), 'number', false FROM (SELECT $1::jsonb AS c) made`
	fillCollectionSQL = `
		INSERT INTO tv_collection_channels (collection_id, channel_id, position)
		SELECT made.c ->> 'id', ch.id, ch.place - 1
		FROM (SELECT $1::jsonb AS c) made, jsonb_array_elements_text(made.c -> 'channels') WITH ORDINALITY AS ch (id, place)`
	setGroupsSQL   = `UPDATE access_groups g SET live_access = s.mode FROM jsonb_to_recordset($1::jsonb) AS s (id bigint, mode text) WHERE g.id = s.id`
	setAccountsSQL = `UPDATE users u SET live_access = s.mode FROM jsonb_to_recordset($1::jsonb) AS s (id int, mode text) WHERE u.id = s.id`
	addTargetsSQL  = `
		INSERT INTO tv_access_targets (access_group_id, user_id, profile_id, target, source_id, source_group, collection_id, channel_id, strict)
		SELECT group_id, user_id, profile_id, target, source_id, source_group, collection_id, channel_id, strict
		FROM jsonb_to_recordset($1::jsonb) AS t (group_id bigint, user_id int, profile_id text, target text, source_id text, source_group text,
			collection_id text, channel_id text, strict boolean)`
	allowSQL = `
		INSERT INTO tv_collection_allowed (collection_id, channel_id, source_group)
		SELECT a.collection_id, c.id, c.source_group
		FROM jsonb_to_recordset($1::jsonb) AS a (collection_id text, channel_id text) JOIN tv_channels c ON c.id = a.channel_id`
	noticeSQL = `INSERT INTO tv_access_notice (content) VALUES ($1::jsonb)`
)

// batch is how many rows one statement writes: a large server's conversion is
// written in parts, so none is near what PostgreSQL takes as one value.
const batch = 10_000

type storedTarget struct {
	GroupID      int64  `json:"group_id,omitempty"`
	UserID       int    `json:"user_id,omitempty"`
	ProfileID    string `json:"profile_id,omitempty"`
	Target       string `json:"target"`
	SourceID     string `json:"source_id,omitempty"`
	Group        string `json:"source_group,omitempty"`
	CollectionID string `json:"collection_id,omitempty"`
	ChannelID    string `json:"channel_id,omitempty"`
	Strict       bool   `json:"strict"`
}

// Notice is what the upgrade changed, as tv_access_notice keeps it.
type Notice struct {
	Profiles []NoticeProfile `json:"profiles,omitempty"`
	// Collections are those made for a profile.
	Collections []string `json:"collections,omitempty"`
	// NoLiveStreams is how many accounts are shown live channels again that
	// may have no live stream to play one. The migration counts them.
	NoLiveStreams int `json:"no_live_streams,omitempty"`
}

// NoticeProfile is what changed for one profile.
type NoticeProfile struct {
	UserID    int            `json:"user_id"`
	ProfileID string         `json:"profile_id"`
	Lost      NoticeChannels `json:"lost,omitzero"`
	// Restorable says that some of those come back when its account is given
	// them.
	Restorable bool           `json:"restorable,omitempty"`
	Automatic  NoticeChannels `json:"automatic,omitzero"`
	// ChildCeiling says that Live now applies a rating limit to it that its
	// profile doesn't have (liveaccess.ChildCeiling).
	ChildCeiling bool `json:"child_ceiling,omitempty"`
}

// NoticeChannels counts channels and names the first.
type NoticeChannels struct {
	Count int      `json:"count"`
	IDs   []string `json:"ids"`
}

// noticeNamed is how many channels of a list a notice names.
const noticeNamed = 50

func noticeChannels(ids []string) NoticeChannels {
	return NoticeChannels{Count: len(ids), IDs: ids[:min(len(ids), noticeNamed)]}
}

// Store writes what Convert made.
func Store(ctx context.Context, exec Exec, made liveaccess.Conversion) error {
	type mode struct {
		ID   int64  `json:"id"`
		Mode string `json:"mode"`
	}
	type madeCollection struct {
		ID       string   `json:"id"`
		Name     string   `json:"name"`
		Channels []string `json:"channels"`
	}
	type allowed struct {
		CollectionID string `json:"collection_id"`
		ChannelID    string `json:"channel_id"`
	}
	var groups, accounts []mode
	var targets []storedTarget
	var answers []allowed
	run := func(sql string, part any) error {
		arg, _ := json.Marshal(part) // it holds strings, numbers and booleans
		if err := exec(ctx, sql, string(arg)); err != nil {
			return fmt.Errorf("storing live access settings: %w", err)
		}
		return nil
	}
	target := func(t liveaccess.Target, strict bool) storedTarget {
		return storedTarget{Target: string(t.Kind), SourceID: t.SourceID, Group: t.Group, CollectionID: t.CollectionID, ChannelID: t.ChannelID, Strict: strict}
	}
	s := &made.State
	for id, setting := range s.Groups {
		groups = append(groups, mode{id, string(setting.Mode)})
		for _, t := range setting.Targets {
			row := target(t, false)
			row.GroupID = id
			targets = append(targets, row)
		}
	}
	for id, account := range s.Accounts {
		if account.Own == nil {
			continue
		}
		accounts = append(accounts, mode{int64(id), string(account.Own.Mode)})
		for _, t := range account.Own.Targets {
			row := target(t, false)
			row.UserID = id
			targets = append(targets, row)
		}
	}
	for key, p := range s.Profiles {
		for _, t := range p.Targets {
			row := target(t.Target, t.Strict)
			row.UserID, row.ProfileID = key.UserID, key.ProfileID
			targets = append(targets, row)
		}
	}
	for _, c := range s.Collections {
		for _, id := range c.Allowed {
			answers = append(answers, allowed{c.ID, id})
		}
	}
	notice := Notice{}
	for _, c := range made.Made {
		stored := madeCollection{c.ID, c.Name, c.Own}
		for _, sql := range []string{makeCollectionSQL, fillCollectionSQL} {
			if err := run(sql, stored); err != nil {
				return err
			}
		}
		notice.Collections = append(notice.Collections, c.ID)
	}
	for _, p := range made.Notice.Profiles {
		notice.Profiles = append(notice.Profiles, NoticeProfile{UserID: p.Profile.UserID, ProfileID: p.Profile.ProfileID,
			Lost: noticeChannels(p.Lost), Restorable: p.Restorable, Automatic: noticeChannels(p.Automatic), ChildCeiling: p.ChildCeiling})
	}
	if err := inBatches(setGroupsSQL, groups, run); err != nil {
		return err
	}
	if err := inBatches(setAccountsSQL, accounts, run); err != nil {
		return err
	}
	if err := inBatches(addTargetsSQL, targets, run); err != nil {
		return err
	}
	if err := inBatches(allowSQL, answers, run); err != nil {
		return err
	}
	if len(notice.Profiles)+len(notice.Collections) == 0 {
		return nil
	}
	return run(noticeSQL, notice)
}

func inBatches[T any](sql string, rows []T, run func(sql string, part any) error) error {
	for part := range slices.Chunk(rows, batch) {
		if err := run(sql, part); err != nil {
			return err
		}
	}
	return nil
}
