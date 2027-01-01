package backup

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"slices"
	"strconv"
	"strings"

	"github.com/Silo-Server/silo-server/internal/access"
	"github.com/Silo-Server/silo-server/internal/models"
	"github.com/Silo-Server/silo-server/internal/tv"
	"github.com/Silo-Server/silo-server/internal/tv/liveaccess"
	"github.com/Silo-Server/silo-server/internal/tv/liveaccess/upgrade"
)

// tvReachAll is the targets of an account that has every live TV channel.
const tvReachAll = "all"

// liveAccess is who has which live TV channels in one database: by its
// settings, or, in a backup from before them, by those the upgrade will make of
// it once it is restored.
type liveAccess struct {
	state *liveaccess.State
	index *liveaccess.Index
}

func readLiveAccess(ctx context.Context, q queryer) (*liveAccess, error) {
	// The tables of settings are also in a database that still has
	// allowances, which then decide.
	var settings bool
	if err := q.QueryRow(ctx, `SELECT to_regclass('public.tv_access_targets') IS NOT NULL AND to_regclass('public.tv_access_allowances') IS NULL`).Scan(&settings); err != nil {
		return nil, fmt.Errorf("reading live TV access: %w", err)
	}
	var state *liveaccess.State
	if settings {
		loaded, err := tv.ReadAccessState(ctx, q, tv.AccessFacts{LiveOffered: true})
		if err != nil {
			return nil, fmt.Errorf("reading live TV access: %w", err)
		}
		state = &loaded.State
	} else {
		old, err := upgrade.Load(ctx, func(ctx context.Context, sql string) (text string, err error) {
			err = q.QueryRow(ctx, sql).Scan(&text)
			return text, err
		})
		if err != nil {
			return nil, err
		}
		made := liveaccess.Convert(old)
		state = &made.State
	}
	return &liveAccess{state: state, index: liveaccess.NewIndex(state.Channels, state.Collections)}, nil
}

// tvReach is what an account, or one of its profiles, has of Live.
type tvReach struct {
	// targets are what its account was given, each as a key (tvTargetKey), or
	// tvReachAll. They reach channels added later too.
	targets []string
	// own are what was added to a limited profile, and apart from it what of
	// that also opens programs without a rating.
	own []string
	// channels are those that are on and it can watch, and open those of them
	// on which it may watch a program without a rating: what was added says so,
	// or the channel's own rating, which such a program then has. Both are nil
	// for one that has every channel.
	channels, open []string
}

// widerThan reports a restored reach that reaches what the live one does not:
// anything, where live reaches only some; a target live lacks; or a channel
// live can't watch, one taken out of a target, waiting or turned off since the
// backup, which would come back.
func (restored tvReach) widerThan(live tvReach) bool {
	return restored.channels == nil && live.channels != nil || tvTargetsWider(restored.targets, live.targets) || hasOther(restored.own, live.own) ||
		live.channels != nil && hasOther(restored.channels, live.channels) || live.open != nil && hasOther(restored.open, live.open)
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

// setting is the keys of what an account's setting gives.
func settingTargets(s liveaccess.Setting) []string {
	switch s.Mode {
	case liveaccess.ModeAll:
		return []string{tvReachAll}
	case liveaccess.ModeChosen:
		keys := make([]string, len(s.Targets))
		for i, t := range s.Targets {
			keys[i] = tvTargetKey(t)
		}
		return keys
	}
	return []string{}
}

// profile is what a profile has. unrated is the scope's setting for titles
// without a rating, which decides nothing here: both sides are read alike.
func (l *liveAccess) profile(key liveaccess.ProfileKey) tvReach {
	p, setting := l.state.Profiles[key], l.state.AccountSetting(key.UserID)
	out := tvReach{targets: settingTargets(setting)}
	if setting.Mode == liveaccess.ModeAll && !p.Limited && !access.HasCeiling(p.Limits.MaxContentRating) {
		return out
	}
	has := l.index.Profile(l.index.Reach(setting), p)
	on := func(set liveaccess.Set) []string {
		return append([]string{}, l.index.IDs(set.Without(l.index.Off()))...)
	}
	open := has.Granted
	switch {
	case p.Limits.HidesUnadvised(): // a rating is no advisory age
	case access.HasCeiling(p.Limits.MaxContentRating):
		open = open.With(l.index.WithRating().And(has.Channels))
	default:
		open = has.Channels
	}
	out.channels, out.open = on(has.Channels), on(open)
	if p.Limited {
		for _, t := range p.Targets {
			key := tvTargetKey(t.Target)
			out.own = append(out.own, key)
			if !t.Strict {
				out.own = append(out.own, "open "+key)
			}
		}
	}
	return out
}

// newAccount is what an account created now in group (nil for none) would
// have.
func (l *liveAccess) newAccount(group *int64, role string) tvReach {
	setting := liveaccess.Setting{Mode: liveaccess.ModeNone}
	switch {
	case role == models.RoleAdmin:
		setting.Mode = liveaccess.ModeAll
	case group != nil:
		setting = l.state.Groups[*group]
	}
	out := tvReach{targets: settingTargets(setting)}
	if setting.Mode != liveaccess.ModeAll {
		out.channels = append([]string{}, l.index.IDs(l.index.Reach(setting).Without(l.index.Off()))...)
	}
	return out
}

// tvTargetKey is a target as one text: a JSON array as PostgreSQL writes it,
// which the restore sets written so far hold digests of.
func tvTargetKey(t liveaccess.Target) string {
	members := []string{t.SourceID, t.Group, t.CollectionID}
	if t.Kind == liveaccess.TargetChannel {
		members = append(members, t.ChannelID)
	}
	var out strings.Builder
	out.WriteString("[" + jsonText(string(t.Kind)))
	for _, m := range members {
		if m == "" {
			out.WriteString(", null")
		} else {
			out.WriteString(", " + jsonText(m))
		}
	}
	return out.String() + "]"
}

func jsonText(s string) string {
	var out bytes.Buffer
	e := json.NewEncoder(&out)
	e.SetEscapeHTML(false)
	if err := e.Encode(s); err != nil {
		return strconv.Quote(s) // never: a string always encodes
	}
	return strings.TrimSuffix(out.String(), "\n")
}

// tvTargetDigests are targets as a restore set holds them: without the names
// of groups, which could exceed both the string and the account limits.
func tvTargetDigests(targets []string) []string {
	out := make([]string, len(targets))
	for i, key := range targets {
		out[i] = key
		if key != tvReachAll {
			sum := sha256.Sum256([]byte(key))
			out[i] = hex.EncodeToString(sum[:])
		}
	}
	slices.Sort(out)
	return slices.Compact(out)
}

// tvGroupTargets is what an account in group (nil for none) would have here
// through it, as a restore set holds targets.
func tvGroupTargets(ctx context.Context, q queryer, group *int64, role string) ([]string, error) {
	live, err := readLiveAccess(ctx, q)
	if err != nil {
		return nil, err
	}
	return tvTargetDigests(live.newAccount(group, role).targets), nil
}
