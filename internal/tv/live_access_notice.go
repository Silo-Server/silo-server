package tv

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"slices"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/Silo-Server/silo-server/internal/tv/liveaccess"
	"github.com/Silo-Server/silo-server/internal/tv/liveaccess/upgrade"
)

// UpgradeNotice is what the upgrade to live access settings changed, for an
// administrator to read until one dismisses it.
type UpgradeNotice struct {
	At time.Time
	// Collections are those it made that are still there.
	Collections []NamedID
	// Profiles are those it changed something for, first who lost the most.
	// Total counts them, also those past MaxNoticeProfiles.
	Profiles []UpgradeNoticeProfile
	Total    int
	// NoLiveStreams is how many accounts are shown live channels again that
	// may have no live stream.
	NoLiveStreams int
}

// MaxNoticeProfiles bounds the profiles a notice lists.
const MaxNoticeProfiles = 100

// NamedID is the id and the name of a channel or collection.
type NamedID struct{ ID, Name string }

// UpgradeNoticeProfile is what the upgrade changed for one profile.
type UpgradeNoticeProfile struct {
	Profile               liveaccess.ProfileKey
	UserName, ProfileName string
	// Lost and Automatic name the first channels of each: those it has no
	// longer, and virtual ones its rating limit now gives it.
	Lost, Automatic           []NamedID
	LostCount, AutomaticCount int
	// Restorable says that some of the lost ones come back when its account
	// is given them.
	Restorable bool
	// ChildCeiling says that it is a child without a rating limit, for whom
	// Live now has one (liveaccess.ChildCeiling).
	ChildCeiling bool
}

// UpgradeNotice reads the notice: nil when the upgrade changed nothing for
// anyone or it was dismissed.
func (r *Repository) UpgradeNotice(ctx context.Context) (*UpgradeNotice, error) {
	var content []byte
	out := &UpgradeNotice{}
	err := r.db.QueryRow(ctx, `SELECT content, created_at FROM tv_access_notice WHERE dismissed_at IS NULL`).Scan(&content, &out.At)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, storeError(err)
	}
	var stored upgrade.Notice
	if err := json.Unmarshal(content, &stored); err != nil {
		return nil, storeError(err)
	}
	slices.SortFunc(stored.Profiles, func(a, b upgrade.NoticeProfile) int {
		return cmp.Or(cmp.Compare(b.Lost.Count, a.Lost.Count), cmp.Compare(a.UserID, b.UserID), cmp.Compare(a.ProfileID, b.ProfileID))
	})
	out.Total, out.NoLiveStreams = len(stored.Profiles), stored.NoLiveStreams
	stored.Profiles = stored.Profiles[:min(out.Total, MaxNoticeProfiles)]

	var channels, profiles []string
	for _, p := range stored.Profiles {
		channels = append(append(channels, p.Lost.IDs...), p.Automatic.IDs...)
		profiles = append(profiles, p.ProfileID)
	}
	type named struct {
		Kind         string
		UserID       int
		ID, Of, Name string
	}
	rows, err := queryAll(ctx, r.db, pgx.RowToStructByPos[named], `
		SELECT 'channel', 0, id, '', name FROM tv_channels WHERE id = ANY ($1)
		UNION ALL SELECT 'collection', 0, id, '', name FROM tv_collections WHERE id = ANY ($2)
		UNION ALL SELECT 'profile', p.user_id, p.id, COALESCE(u.username, ''), p.name FROM user_profiles p JOIN users u ON u.id = p.user_id WHERE p.id = ANY ($3)`,
		textArray(channels), textArray(stored.Collections), textArray(profiles))
	if err != nil {
		return nil, err
	}
	names := make(map[[2]string]string, len(rows))
	people := make(map[liveaccess.ProfileKey]named, len(rows))
	for _, row := range rows {
		if row.Kind == "profile" {
			people[liveaccess.ProfileKey{UserID: row.UserID, ProfileID: row.ID}] = row
		} else {
			names[[2]string{row.Kind, row.ID}] = row.Name
		}
	}
	// What was deleted since is left out.
	list := func(kind string, ids []string) []NamedID {
		var out []NamedID
		for _, id := range ids {
			if name, there := names[[2]string{kind, id}]; there {
				out = append(out, NamedID{id, name})
			}
		}
		return out
	}
	out.Collections = list("collection", stored.Collections)
	for _, p := range stored.Profiles {
		key := liveaccess.ProfileKey{UserID: p.UserID, ProfileID: p.ProfileID}
		who, there := people[key]
		if !there {
			out.Total--
			continue
		}
		out.Profiles = append(out.Profiles, UpgradeNoticeProfile{Profile: key, UserName: who.Of, ProfileName: who.Name,
			Lost: list("channel", p.Lost.IDs), LostCount: p.Lost.Count, Restorable: p.Restorable, Automatic: list("channel", p.Automatic.IDs), AutomaticCount: p.Automatic.Count,
			ChildCeiling: p.ChildCeiling})
	}
	return out, nil
}

// DismissUpgradeNotice puts the notice away for every administrator.
func (r *Repository) DismissUpgradeNotice(ctx context.Context) error {
	return exec(ctx, r.db, `UPDATE tv_access_notice SET dismissed_at = now() WHERE dismissed_at IS NULL`)
}
