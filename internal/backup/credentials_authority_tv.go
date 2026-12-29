package backup

import (
	"context"
	"encoding/json"
	"fmt"
	"slices"
)

// tvReach is a reach of Live: the allowed targets, each as a key
// (tvTargetKeysSQL), or tvReachAll; and by key the channels each target
// reaches (tvTargetChannels), in order. A target holds up to every channel of
// the server, so channels is one map for all the profiles read from a
// snapshot.
type tvReach struct {
	targets  []string
	channels map[string][]string
}

// widerThan reports a restored reach that reaches what the live one does
// not: anything, where live reaches only some; a target live lacks; or a
// channel no target of live reaches, one taken out of a target or turned off
// since the backup, which would come back.
func (restored tvReach) widerThan(live tvReach) bool {
	if tvTargetsWider(restored.targets, live.targets) {
		return true
	}
	if slices.Contains(live.targets, tvReachAll) {
		return false
	}
	reaches := func(channel string) bool {
		return slices.ContainsFunc(live.targets, func(target string) bool {
			_, found := slices.BinarySearch(live.channels[target], channel)
			return found
		})
	}
	return slices.ContainsFunc(restored.targets, func(target string) bool {
		// Live holds the target too, most often with the same channels.
		now := live.channels[target]
		for _, channel := range restored.channels[target] {
			for len(now) > 0 && now[0] < channel {
				now = now[1:]
			}
			if (len(now) == 0 || now[0] != channel) && !reaches(channel) {
				return true
			}
		}
		return false
	})
}

// tvTargetsWider reports restored targets that reach what the live ones do
// not by their keys alone: everything, where live reaches only some, or a
// target live lacks.
func tvTargetsWider(restored, live []string) bool {
	if slices.Contains(live, tvReachAll) {
		return false
	}
	return slices.Contains(restored, tvReachAll) || hasOther(restored, live)
}

// readTVReach is the reach of targets, with the channels of those that known,
// the snapshot's, does not hold yet read into it.
func readTVReach(ctx context.Context, q queryer, members string, targets []string, known map[string][]string) (tvReach, error) {
	for _, target := range targets {
		if _, read := known[target]; read || target == tvReachAll {
			continue
		}
		channels, err := tvTargetChannels(ctx, q, members, target)
		if err != nil {
			return tvReach{}, fmt.Errorf("reading what a Live allowance reaches: %w", err)
		}
		known[target] = channels
	}
	return tvReach{targets: targets, channels: known}, nil
}

// tvTargetChannels lists the channels a target, given as its key, reaches
// now: enabled, listed by its source, and of a source that is on, as the admin
// counts read them (internal/tv allowedChannelsSQL). members is
// tvTables.members. They are in Go's order, not the database's.
func tvTargetChannels(ctx context.Context, q queryer, members, key string) ([]string, error) {
	const live = ` AND ch.enabled AND ch.present AND EXISTS (SELECT 1 FROM tv_sources s WHERE s.id = ch.source_id AND s.enabled)`
	var target [4]*string // as tvTargetKeysSQL writes it
	if err := json.Unmarshal([]byte(key), &target); err != nil {
		return nil, err
	}
	var channels []string
	var err error
	switch kind, source, group, collection := target[0], target[1], target[2], target[3]; *kind {
	case "source":
		err = q.QueryRow(ctx, `SELECT ARRAY(SELECT ch.id FROM tv_channels ch WHERE ch.source_id = $1`+live+`)`, source).Scan(&channels)
	case "source_group":
		err = q.QueryRow(ctx, `SELECT ARRAY(SELECT ch.id FROM tv_channels ch
			WHERE ch.source_id = $1 AND ch.source_group COLLATE "C" = $2`+live+`)`, source, group).Scan(&channels)
	case "collection":
		err = q.QueryRow(ctx, `SELECT ARRAY(SELECT DISTINCT ch.id FROM `+members+` cc JOIN tv_channels ch ON ch.id = cc.channel_id
			WHERE cc.collection_id = $1`+live+`)`, collection).Scan(&channels)
	default:
		err = fmt.Errorf("unknown target %q", *kind)
	}
	slices.Sort(channels)
	return channels, err
}
