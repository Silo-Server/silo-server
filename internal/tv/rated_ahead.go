package tv

import (
	"context"
	"errors"
	"log/slog"
	"sync"
	"sync/atomic"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/Silo-Server/silo-server/internal/access"
)

// A live channel on which a profile with a maturity limit may watch nothing,
// not what is on and nothing its guide lists, is out of that profile's lists,
// counts, search and guide. It still reads and tunes by id, as a channel of a
// hidden collection does, and its tune says there is no program.
//
// That needs the ratings of the programs ahead, for the channels that have
// no rating of their own: one small answer for the whole server, kept by
// ratedAheadHolder. It decides what is listed and never what may be watched,
// which is judged by the slot on air at each read (admitsLiveSlot).

const (
	// ratedAheadFresh is how long the ratings ahead are used before they are
	// read again: a guide's new ratings show in a limited profile's lists
	// soon after it.
	ratedAheadFresh = time.Minute
	// ratedAheadKept is how long they are used at most, while they are read
	// again or cannot be. After it a limited profile's lists fail: they are
	// never made of a guess.
	ratedAheadKept = 5 * time.Minute
	// ratedAheadPatience is how long the request that reads them again waits
	// before it uses those held.
	ratedAheadPatience = 2 * time.Second
	// ratedAheadTimeout bounds a read.
	ratedAheadTimeout = 20 * time.Second
)

// errRatingsNotRead is a lineup that needs ratings nobody asked for: the
// profile got its limit after the request read the profile.
var errRatingsNotRead = errors.New("tv: the ratings of the programs ahead were not read")

// ratedAhead is, by live channel, the mildest rating of the programs that
// had not ended at at. A channel with no rated program is not in it, nor one
// with ratings the server cannot read, which no limit allows.
type ratedAhead struct {
	at     time.Time
	rating map[string]string
}

// ratedAheadRead is a read others may wait for: rating and err are set once
// done is closed.
type ratedAheadRead struct {
	done   chan struct{}
	rating map[string]string
	err    error
}

// ratedAheadHolder keeps the last ratedAhead and reads the next, once for
// everyone who asks meanwhile and on a connection of its own.
type ratedAheadHolder struct {
	db   querier
	held atomic.Pointer[ratedAhead]
	// profiles are the ids of those whose row gave them a limit their scope
	// does not have (Repository.withRatings).
	profiles sync.Map

	mu      sync.Mutex
	reading *ratedAheadRead
}

// get answers the ratings ahead. The caller holds no database connection: it
// may wait for the read, which needs one. Only the request that starts a
// read waits for it while the ratings held may still be used, and it not
// for long.
func (h *ratedAheadHolder) get(ctx context.Context) (map[string]string, error) {
	h.mu.Lock()
	held, usable := h.held.Load(), false
	if held != nil {
		age := time.Since(held.at)
		if age < ratedAheadFresh {
			h.mu.Unlock()
			return held.rating, nil
		}
		usable = age < ratedAheadKept
	}
	read := h.reading
	if read != nil && usable {
		h.mu.Unlock()
		return held.rating, nil
	}
	if read == nil {
		read = h.readLocked(ctx)
	}
	h.mu.Unlock()

	var patience <-chan time.Time
	if usable {
		patience = time.After(ratedAheadPatience)
	}
	select {
	case <-read.done:
		if read.err == nil || !usable {
			return read.rating, read.err
		}
	case <-patience:
	case <-ctx.Done():
		return nil, storeError(ctx.Err())
	}
	return held.rating, nil
}

// readLocked starts a read, on a context of its own: others may wait for it
// after the request that started it has ended. The caller holds h.mu.
func (h *ratedAheadHolder) readLocked(ctx context.Context) *ratedAheadRead {
	read := &ratedAheadRead{done: make(chan struct{})}
	h.reading = read
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), ratedAheadTimeout)
	go func() {
		defer cancel()
		at := time.Now()
		read.rating, read.err = readRatedAhead(ctx, h.db, at)
		if read.err != nil {
			slog.WarnContext(ctx, "the ratings of the TV guide could not be read", "component", "tv", "error", read.err)
		}
		h.mu.Lock()
		if read.err == nil {
			h.held.Store(&ratedAhead{at: at, rating: read.rating})
		}
		h.reading = nil
		h.mu.Unlock()
		close(read.done)
	}()
	return read
}

func readRatedAhead(ctx context.Context, db querier, at time.Time) (map[string]string, error) {
	//nolint:rowserrcheck // pgx.ForEachRow answers the rows' error
	rows, err := db.Query(ctx, `
		SELECT channel_id, rating FROM tv_epg_programs
		WHERE origin = 'xmltv' AND rating <> '' AND end_at > $1 GROUP BY channel_id, rating`, at)
	if err != nil {
		return nil, storeError(err)
	}
	mildest := map[string]string{}
	var channelID, rating string
	if _, err := pgx.ForEachRow(rows, []any{&channelID, &rating}, func() error {
		age := access.StoredRating(rating)
		if age == nil || *age == access.UnrecognizedRatingAge {
			return nil
		}
		if known := access.StoredRating(mildest[channelID]); known == nil || *age < *known {
			mildest[channelID] = rating
		}
		return nil
	}); err != nil {
		return nil, storeError(err)
	}
	return mildest, nil
}

// ratings are the ratings ahead as one request read them, before it opened
// the snapshot its lineup is read in, or why it could not. Only a lineup that
// needs them fails for it (viewer.rated). The zero value is none read.
type ratings struct {
	ahead map[string]string
	err   error
}

// withRatings runs fn with the ratings a lineup of the scope's profile needs.
// The caller holds no database connection. Only the profile's row says that it
// is a child, which Live gives a limit when it has none (liveaccess.Ceiling):
// fn then fails with errRatingsNotRead before it has done anything, and runs
// again with the ratings. The profile is remembered, so only its first read
// on this server runs twice.
func (r *Repository) withRatings(ctx context.Context, scope access.Scope, fn func(read ratings) error) error {
	var read ratings
	_, remembered := r.rated.profiles.Load(scope.ProfileID)
	if remembered || needsRatedPrograms(scope.MaturityLimits) {
		read = r.readRatings(ctx)
	}
	err := fn(read)
	if errors.Is(err, errRatingsNotRead) {
		r.rated.profiles.Store(scope.ProfileID, struct{}{})
		return fn(r.readRatings(ctx))
	}
	return err
}

func (r *Repository) readRatings(ctx context.Context) ratings {
	ahead, err := r.rated.get(ctx)
	return ratings{ahead: ahead, err: err}
}

// rated is what of read decides what v lists: nil for a viewer it decides
// nothing for.
func (v viewer) rated(read ratings) (map[string]string, error) {
	switch {
	case !needsRatedPrograms(v.limits):
		return nil, nil
	case read.err != nil:
		return nil, read.err
	case read.ahead == nil:
		return nil, errRatingsNotRead
	}
	return read.ahead, nil
}

// needsRatedPrograms reports a profile that may watch a program with a
// rating on a channel without one, and not a program without: whether it
// has anything there is the guide's to say.
func needsRatedPrograms(limits access.MaturityLimits) bool {
	return access.HasCeiling(limits.MaxContentRating) && !limits.AllowUnratedContent && !limits.HidesUnadvised()
}

// hasSomethingOn reports whether the profile may watch anything on a channel
// it sees: anything at all of a scheduled one, which its slots decide; and
// of a live one either the time its guide says nothing of a rating for, or a
// program ahead, of which rating is the mildest, empty for none rated.
func (v viewer) hasSomethingOn(channel *Channel, granted bool, rating string) bool {
	if !channel.isLive() || v.admitsLiveSlot(*channel, granted, Program{Origin: ProgramOriginPlaceholder}) {
		return true
	}
	return rating != "" && v.admitsLiveSlot(*channel, granted, Program{Origin: ProgramOriginXMLTV, Rating: rating})
}
