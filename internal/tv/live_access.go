package tv

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"slices"
	"sync"
	"sync/atomic"
	"time"

	"github.com/Silo-Server/silo-server/internal/access"
	"github.com/Silo-Server/silo-server/internal/tv/liveaccess"
)

// Live channels in the lineup, and a profile's access to one.
//
// A live channel is a channel of any source but the built-in scheduled one.
// While the live core does not offer live channels (tv.live_enabled is off,
// a required part has yet to start, or no live TV owner is reachable)
// every live channel is out of every profile's
// lineup, and LiveAccess answers ErrNotFound for it, so no session starts
// and a running one ends at its next fetch. The live core says which through
// SetLiveChannelsOffered; until it does, nothing is offered.

// liveOffered is the live core's answer, set once it starts.
var liveOffered atomic.Pointer[func(context.Context) bool]

// SetLiveChannelsOffered sets what the projection asks, on every lineup read
// and every live access check, to know whether live channels are offered
// now. offered must answer from memory and never wait. Nil offers none. It
// returns a function that puts back what was set before.
func SetLiveChannelsOffered(offered func(context.Context) bool) (restore func()) {
	var next *func(context.Context) bool
	if offered != nil {
		next = &offered
	}
	prior := liveOffered.Swap(next)
	return func() { liveOffered.CompareAndSwap(next, prior) }
}

// LiveChannelsOffered reports whether live channels are offered now.
func LiveChannelsOffered(ctx context.Context) bool { return liveChannelsOffered(ctx) }

func liveChannelsOffered(ctx context.Context) bool {
	offered := liveOffered.Load()
	return offered != nil && (*offered)(ctx)
}

// isLive reports a channel of a live source.
func (c Channel) isLive() bool { return c.SourceID != ScheduledSourceID }

// UnplayableAt reports a live channel that nobody can play at at: the server
// found its stream to be of a kind it cannot package, and still holds so
// (livetv.Playability). The channel stays in every list.
func (c Channel) UnplayableAt(at time.Time) bool { return c.Unsupported > at.Unix() }

// withoutUnofferedLive leaves the live channels out of channels unless
// live channels are offered: what the read asked once, for its whole
// lineup (liveChannelsOffered).
func withoutUnofferedLive(offered bool, channels []Channel) []Channel {
	if offered || !slices.ContainsFunc(channels, Channel.isLive) {
		return channels
	}
	kept := make([]Channel, 0, len(channels))
	for _, channel := range channels {
		if !channel.isLive() {
			kept = append(kept, channel)
		}
	}
	return kept
}

// LiveAccess is what the lineup's rules say of one profile and one live
// channel at one instant.
type LiveAccess struct {
	// SourceID is the channel's source.
	SourceID string
	// Timeshift is the window the profile may seek in: the server's, or 0
	// for a child profile and for one with a maturity limit.
	Timeshift time.Duration
	// ProgramID is the program on air when the guide has one the profile
	// may see.
	ProgramID string
	// Until is when the answer must be asked again: the end of the program
	// on air, or the start of the next one, at most liveAccessLookahead away.
	Until time.Time
	// AccessRevision changes whenever what decided this answer changes: the
	// profile's limits, whether it is a child, what it was given, and
	// the channel's rating and source.
	AccessRevision string
	// NoStreams says that its account may have no live stream at all: it sees
	// the channel, and a session it still has ends.
	NoStreams bool
}

// liveAccessLookahead bounds how far ahead LiveAccess reads the guide, and
// so its Until.
const liveAccessLookahead = time.Hour

// liveAccessFresh is how long an answer is reused for the same profile and
// channel. Access is asked on every playlist and segment fetch, a few times
// each segment for every viewer, so the reads are made at most once in this
// time; a grant revoked or a channel disabled reaches a running session
// within it. The switch that turns live channels off is read on every call
// and is not delayed by it.
const liveAccessFresh = 4 * time.Second

// liveAccessCacheMax bounds the cached answers; past it the expired ones go,
// and if that is not enough, all of them.
const liveAccessCacheMax = 4096

// LiveAccess answers whether the scope's profile may watch the live channel
// channelID at at, and what of it: rules 1 to 5 decide whether the channel
// is the profile's at all, and a profile whose access depends on what is on
// air (a child, or one with a maturity limit) is then admitted by what is on
// air (admitsOnAir, the rule the guide and tune apply to each slot). Every
// refusal is ErrNotFound, the same answer as a channel that does not exist.
// window is the server's timeshift window.
//
// It answers from memory while live channels are not offered, and for a
// profile and channel asked about within liveAccessFresh before at. Otherwise
// it reads the profile, the channel, the channel's grant and the guide
// around at in one snapshot.
func (p *Projector) LiveAccess(ctx context.Context, scope access.Scope, channelID string, at time.Time, window time.Duration) (LiveAccess, error) {
	if !liveChannelsOffered(ctx) || channelID == "" {
		return LiveAccess{}, ErrNotFound
	}
	key := liveAccessKey{userID: scope.UserID, profileID: scope.ProfileID, channelID: channelID, ceiling: scope.MaxContentRating,
		unrated: scope.AllowUnratedContent, advisoryAge: scope.MaxAdvisoryAge, requireAdvisory: scope.RequireAdvisoryAge, window: window}
	kept, ok, generation := liveAnswers.get(key, at, time.Now())
	if ok {
		return kept.answer, kept.err
	}
	var answer LiveAccess
	err := p.repo.snapshot(ctx, func(tx *Repository) (err error) {
		answer, err = tx.liveAccess(ctx, scope, channelID, at, window)
		return err
	})
	if err == nil || errors.Is(err, ErrNotFound) {
		liveAnswers.put(key, answer, err, at, time.Now(), generation)
	}
	return answer, err
}

func (r *Repository) liveAccess(ctx context.Context, scope access.Scope, channelID string, at time.Time, window time.Duration) (LiveAccess, error) {
	v, ok, err := r.loadViewer(ctx, scope)
	if err != nil {
		return LiveAccess{}, err
	}
	if !ok {
		return LiveAccess{}, ErrNotFound
	}
	found, err := r.ListChannels(ctx, ChannelFilter{IDs: []string{channelID}, EnabledOnly: true})
	if err != nil {
		return LiveAccess{}, err
	}
	var channel Channel
	if len(found) == 1 && found[0].isLive() {
		channel = found[0]
	}
	// Rules 3 to 5, as the lineup applies them, on this one channel and the
	// collections that hold it. They are asked for also when there is no such
	// channel, so that the statements don't tell it from one that is denied.
	members, err := queryAll(ctx, r.db, scanCollectionChannel, collectionMembersSQL+` WHERE m.channel_id = $1`, channel.ID)
	if err != nil {
		return LiveAccess{}, err
	}
	if channel.ID == "" {
		return LiveAccess{}, ErrNotFound
	}
	held := make(map[string]liveaccess.Members, len(members))
	for _, m := range members {
		in := liveaccess.Members{All: []int32{0}}
		if m.Waiting {
			in.Waiting = in.All
		}
		held[m.CollectionID] = in
	}
	has := v.access(liveaccess.IndexOf([]liveaccess.Channel{accessChannel(&channel)}, map[string]int32{channel.ID: 0}, held))
	if !has.Channels.Has(0) {
		return LiveAccess{}, ErrNotFound
	}
	granted := has.Granted.Has(0)
	onAir, until, err := r.programAt(ctx, channelID, at)
	if err != nil {
		return LiveAccess{}, err
	}
	// What is on air, as the guide and tune decide each slot: by its rated
	// program, else the channel's rating, and a missing guide row by the
	// channel alone (admitsOnAir).
	if !v.admitsOnAir(channel, granted, onAir) {
		return LiveAccess{}, ErrNotFound
	}
	answer := LiveAccess{SourceID: channel.SourceID, Until: until, AccessRevision: liveAccessRevision(v, channel, granted), NoStreams: v.noStreams}
	if v.timeshiftAllowed() {
		answer.Timeshift = window
	}
	if onAir != nil {
		answer.ProgramID = onAir.ID
	}
	return answer, nil
}

// programAt is the program on a live channel at at, nil when its guide has none,
// and until when that holds, at most liveAccessLookahead away.
func (r *Repository) programAt(ctx context.Context, channelID string, at time.Time) (*Program, time.Time, error) {
	programs, err := r.ListPrograms(ctx, ProgramFilter{ChannelIDs: []string{channelID}, From: at, To: at.Add(liveAccessLookahead)})
	if err != nil {
		return nil, time.Time{}, err
	}
	for i := range programs {
		program := &programs[i]
		if program.StartAt.After(at) {
			return nil, program.StartAt, nil
		}
		if program.EndAt.After(at) {
			return program, program.EndAt, nil
		}
	}
	return nil, at.Add(liveAccessLookahead), nil
}

// refusesNow reports that a session of the lineup's profile on a live channel
// it sees is refused at at, by the rule LiveAccess applies.
func (r *Repository) refusesNow(ctx context.Context, l lineup, channel Channel, at time.Time) (bool, error) {
	program, _, err := r.programAt(ctx, channel.ID, at)
	if err != nil {
		return false, err
	}
	_, granted := l.granted[channel.ID]
	return !l.viewer.admitsOnAir(channel, granted, program), nil
}

// liveAccessRevision hashes what decided a live access answer, so that a
// change to any of it gives another revision: the profile's limits, whether it
// has access of its own, whether its unrated programs are open to it, and the
// channel's source, group and rating.
func liveAccessRevision(v viewer, channel Channel, granted bool) string {
	h := sha256.New()
	_, _ = fmt.Fprintf(h, "%d\x00%s\x00%t\x00%t\x00%s\x00%t\x00%d\x00%t\x00%t\x00%s\x00%s\x00%s\x00%t\x00%s", v.userID, v.profileID, v.isChild, v.limited,
		v.limits.MaxContentRating, v.limits.AllowUnratedContent, v.limits.MaxAdvisoryAge, v.limits.HidesUnadvised(), granted,
		channel.ID, channel.SourceID, channel.ContentRating, v.admin, channel.SourceGroup)
	return "la3-" + hex.EncodeToString(h.Sum(nil)[:12])
}

// liveAccessKey is what an answer is cached under: the profile, every part
// of its scope the answer reads (the maturity limits; title allowances
// decide nothing for a channel), the channel and the window. What the answer
// reads from the database (the profile row, grants, the channel, the guide)
// is reused for liveAccessFresh at most.
type liveAccessKey struct {
	userID                        int
	profileID, channelID, ceiling string
	unrated, requireAdvisory      bool
	advisoryAge                   int
	window                        time.Duration
}

type liveAccessEntry struct {
	answer  LiveAccess
	err     error
	from    time.Time // the instant asked about
	expires time.Time // wall clock
}

// liveAnswers are the recent answers of every Projector of the process: an
// answer depends on the database and the key alone.
var liveAnswers liveAccessCache

// liveAccessCache keeps recent answers. An answer is reused only for an
// instant in [from, Until) and until it expires, or until a cue drops them
// all (invalidate).
type liveAccessCache struct {
	mu      sync.Mutex
	entries map[liveAccessKey]liveAccessEntry
	// generation counts the invalidations: an answer read across one is
	// not kept.
	generation uint64
}

// get answers a kept answer, and the generation to put a new one under.
func (c *liveAccessCache) get(key liveAccessKey, at, now time.Time) (liveAccessEntry, bool, uint64) {
	c.mu.Lock()
	defer c.mu.Unlock()
	entry, ok := c.entries[key]
	if !ok || !now.Before(entry.expires) || at.Before(entry.from) || (entry.err == nil && !at.Before(entry.answer.Until)) {
		return liveAccessEntry{}, false, c.generation
	}
	return entry, true, c.generation
}

// invalidate drops every answer, and keeps none read before it.
func (c *liveAccessCache) invalidate() {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.generation++
	clear(c.entries)
}

func (c *liveAccessCache) put(key liveAccessKey, answer LiveAccess, err error, at, now time.Time, generation uint64) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if generation != c.generation {
		return
	}
	if c.entries == nil {
		c.entries = map[liveAccessKey]liveAccessEntry{}
	}
	if len(c.entries) >= liveAccessCacheMax {
		for k, e := range c.entries {
			if !now.Before(e.expires) {
				delete(c.entries, k)
			}
		}
		if len(c.entries) >= liveAccessCacheMax {
			clear(c.entries)
		}
	}
	c.entries[key] = liveAccessEntry{answer: answer, err: err, from: at, expires: now.Add(liveAccessFresh)}
}
