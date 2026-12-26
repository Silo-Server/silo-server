package tv

import (
	"context"
	"strings"
	"time"

	"github.com/Silo-Server/silo-server/internal/access"
)

func (q ChannelQuery) wantsPersonal() bool {
	return (q.IncludePersonal || q.PersonalOnly) && !q.Manage && q.Mode != ModeLive && q.Group == "" && q.CollectionID == ""
}

func (l lineup) personalPage(q ChannelQuery) []VisibleChannel {
	if !q.wantsPersonal() {
		return nil
	}
	if SearchKey(q.Search) != "" || q.Kind != "" {
		return l.personalMatches
	}
	var list []VisibleChannel
	for _, c := range l.viewer.personal {
		if !q.FavoritesOnly || c.Favorite {
			list = append(list, c.channel())
		}
	}
	return list
}

// The private prefix is bounded by the profile limit. Its program titles
// never enter the shared search snapshots. Resolve matches under the same
// playback policy as the guide, even for a retained slot from an earlier edit.
func (r *Repository) personalMatches(ctx context.Context, v viewer, q ChannelQuery, at time.Time) ([]VisibleChannel, error) {
	search, searched, err := readSearch(q.Search)
	if err != nil {
		return nil, err
	}
	matches := func(name string) bool {
		folded := withoutAccents(searchFold(name))
		for _, word := range search.plainWords {
			if !strings.Contains(folded, string(word)) {
				return false
			}
		}
		return true
	}
	var ids []string
	for _, c := range v.personal {
		if !q.FavoritesOnly || c.Favorite {
			ids = append(ids, c.ID)
		}
	}
	if len(ids) == 0 {
		return nil, nil
	}
	until := at
	if searched {
		until = at.Add(UpcomingWindow)
	}
	// Discard inaccessible slots in SQL before matching their titles.
	// Only the current slot and first upcoming match per channel need to
	// survive this scan, even for a full day of short clips.
	files, args := playableFileSQL(v.filter, "mf.id=p.file_id", []any{ids, at, until})
	rows, err := r.db.Query(ctx, `SELECT id,channel_id,start_at,end_at,title,season_number,episode_number,categories
  FROM tv_personal_programs p WHERE channel_id=ANY($1) AND end_at>$2 AND start_at<=$3
    AND EXISTS (`+files+`) ORDER BY channel_id,start_at`, args...)
	if err != nil {
		return nil, storeError(err)
	}
	defer rows.Close()
	now := map[string]Program{}
	found := map[string]Program{}
	for rows.Next() {
		slot := Program{Origin: ProgramOriginScheduled}
		if err := rows.Scan(&slot.ID, &slot.ChannelID, &slot.StartAt, &slot.EndAt, &slot.Title, &slot.SeasonNumber, &slot.EpisodeNumber, &slot.Categories); err != nil {
			return nil, storeError(err)
		}
		if !slot.StartAt.After(at) {
			now[slot.ChannelID] = slot
		}
		if _, ok := found[slot.ChannelID]; !ok && searched && matches(slot.Title) {
			found[slot.ChannelID] = slot
		}
	}
	if err := rows.Err(); err != nil {
		return nil, storeError(err)
	}
	var result []VisibleChannel
	for _, c := range v.personal {
		if q.FavoritesOnly && !c.Favorite {
			continue
		}
		ch := c.channel()
		if q.Kind != "" {
			slot, ok := now[c.ID]
			if !ok {
				continue
			}
			if kind, _ := slot.Kind(ch.Channel); kind != q.Kind {
				continue
			}
		}
		if searched {
			if matches(c.Name) {
				ch.Match = &SearchMatch{}
			} else if slot, ok := found[c.ID]; ok {
				ch.Match = &SearchMatch{Program: !slot.StartAt.After(at), Upcoming: slot.StartAt.After(at), ProgramTitle: slot.Title, ProgramID: slot.ID, StartAt: slot.StartAt, EndAt: slot.EndAt}
			} else {
				continue
			}
		}
		result = append(result, ch)
	}
	return result, nil
}

// Keep the server-only plan for large live lineups. A mixed read can reach
// only the channel IDs selected by this profile's projection.
func guidePrograms(ids []string) string {
	for _, id := range ids {
		if strings.HasPrefix(id, PersonalChannelPrefix) || strings.HasPrefix(id, PersonalProgramPrefix) {
			const columns = `id,channel_id,start_at,end_at,title,subtitle,description,season_number,episode_number,
    categories,icon_artwork_ref,rating,is_live,is_new,origin,file_id,release_year,is_premiere,previously_shown,
    star_rating,icon_ciphertext,inferred_kind`
			return `(SELECT ` + columns + ` FROM tv_epg_programs UNION ALL SELECT ` + columns + ` FROM tv_personal_programs) viewer_programs`
		}
	}
	return "tv_epg_programs"
}

func (p *Projector) directLineup(ctx context.Context, scope access.Scope, id string, fn func(*Repository, lineup) error) error {
	if strings.HasPrefix(id, PersonalChannelPrefix) || strings.HasPrefix(id, PersonalProgramPrefix) {
		return p.withVerifiedLineup(ctx, scope, fn)
	}
	return p.withLineup(ctx, scope, fn)
}

func (p *Projector) dropPersonal(userID int, profileID string) {
	if p.cache == nil {
		return
	}
	c := p.cache
	c.mu.Lock()
	defer c.mu.Unlock()
	for _, elem := range c.entries {
		entry, _ := elem.Value.(*lineupEntry)
		if v := entry.l.viewer; v.userID == userID && v.profileID == profileID {
			c.removeLocked(elem)
		}
	}
	// A load may have read before this change. Let its waiters finish,
	// without retaining it for later reads.
	prefix := ownerKey(userID, profileID)
	for key := range c.loading {
		if strings.HasPrefix(key, prefix) {
			delete(c.loading, key)
		}
	}
}

// A private list must reflect lost eligibility even if a replica missed
// its change notification. Verification can still reuse the server base.
func (p *Projector) queryLineup(ctx context.Context, scope access.Scope, q ChannelQuery) (lineup, error) {
	if !q.wantsPersonal() && !q.Manage {
		return p.cachedLineup(ctx, scope)
	}
	var out lineup
	err := p.withVerifiedLineup(ctx, scope, func(_ *Repository, l lineup) error { out = l; return nil })
	return out, err
}
