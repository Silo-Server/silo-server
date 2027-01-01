package handlers

import (
	"cmp"
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"maps"
	"math/rand/v2"
	"slices"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/Silo-Server/silo-server/internal/access"
	"github.com/Silo-Server/silo-server/internal/access/review"
	"github.com/Silo-Server/silo-server/internal/artworkurl"
	"github.com/Silo-Server/silo-server/internal/auditmutation"
	"github.com/Silo-Server/silo-server/internal/blobstore"
	"github.com/Silo-Server/silo-server/internal/tv"
)

// TVAdminHandler serves the admin's authoring of the server's lineup:
// scheduled channels and their rules, collections, and the collections
// granted to a profile. It works whether TV channels are turned on or not,
// so an administrator sets the lineup up first and turns it on after.
//
// Every write records its audit row in the transaction that makes it.
type TVAdminHandler struct {
	pool         *pgxpool.Pool
	repo         *tv.Repository
	materializer *tv.Materializer
	events       *tv.Events
	now          func() time.Time

	// What a request spends rebuilding timelines before it answers: per
	// channel, and in all for a write that turns several channels on.
	rebuildBudget     time.Duration
	bulkRebuildBudget time.Duration
	// rebuilds holds one place per request that may rebuild or preview a
	// timeline at a time.
	rebuilds chan struct{}
	// counts holds one place per count-only preview at a time, and
	// countBudget is how long one may take. A count is one statement, so it
	// has more places than a rebuild and waits for none of theirs; it is
	// still bounded, so a form that counts as it is edited cannot hold more
	// than this many catalog queries open.
	counts      chan struct{}
	countBudget time.Duration
	// startSchedules, when set, starts a background build of every
	// channel's timeline.
	startSchedules func()
	// liveTurnedOn, when set, is told of the channels an edit turned on.
	liveTurnedOn func(ctx context.Context, channelIDs []string)
	// channels reads the admin channel list from an index of the lineup;
	// the server's own, which its cues keep true (SetAdminChannels), or
	// one that holds nothing between reads.
	channels *tv.AdminChannels
	// liveSwitch, when set, turns channels of one live source on or off
	// (SetLiveChannelSwitch).
	liveSwitch TVLiveChannelSwitch
	// explainer and scopeOf explain a profile's Live TV access
	// (SetAccessExplainer).
	explainer *tv.Projector
	scopeOf   func(ctx context.Context, userID int, profileID string) (access.Scope, error)
	// accessFacts is set once live access is decided by settings
	// (SetLiveAccess). Until then nothing is reviewed and no setting written.
	accessFacts func(ctx context.Context) tv.AccessFacts
	// switchBudget is how long one switch by filter may run in all.
	switchBudget time.Duration

	// endPlay, when set, ends one playback session for an administrator, on
	// whichever server holds it (SetPlaybackEnder).
	endPlay func(ctx context.Context, sessionID string, actorID int) error
	// lateViewersAfter is how long after a program is replaced its plays are
	// looked for once more.
	lateViewersAfter time.Duration

	// artwork holds channel logos and logoURLs signs their URLs; see
	// tv_logo.go. Without the store a logo cannot be uploaded.
	artwork  blobstore.Store
	logoURLs artworkurl.Resolver
	// liveLogos signs the logos live sources name (SetLiveLogos).
	liveLogos func() TVLiveLogos
}

// NewTVAdminHandler authors the lineup stored in pool. materializer rebuilds
// a channel's timeline after a write that changes it.
func NewTVAdminHandler(pool *pgxpool.Pool, materializer *tv.Materializer) *TVAdminHandler {
	repo := tv.NewRepository(pool)
	return &TVAdminHandler{pool: pool, repo: repo, channels: tv.NewAdminChannels(repo), materializer: materializer, now: time.Now,
		rebuildBudget: tvRebuildBudget, bulkRebuildBudget: tvBulkRebuildBudget, rebuilds: make(chan struct{}, tvConcurrentRebuilds),
		counts: make(chan struct{}, tvConcurrentCounts), countBudget: tvCountBudget, switchBudget: tvSwitchBudget,
		lateViewersAfter: tvLateViewersAfter}
}

// SetEvents installs where the handler tells of what it changed, once the
// change is stored. Without it nothing is published.
func (h *TVAdminHandler) SetEvents(events *tv.Events) { h.events = events }

// SetLiveChannelsTurnedOn sets what is told, after the write, of channels
// an edit turned on, so that a live one gets its guide rows (a guide writes
// none for a channel that is off). It must return at once.
func (h *TVAdminHandler) SetLiveChannelsTurnedOn(told func(ctx context.Context, channelIDs []string)) {
	h.liveTurnedOn = told
}

// SetAdminChannels makes the handler read the channel list from the
// server's index of the lineup (Projector.AdminChannels), which the server's
// cues drop.
func (h *TVAdminHandler) SetAdminChannels(channels *tv.AdminChannels) {
	if channels != nil {
		h.channels = channels
	}
}

// TVLiveChannelSwitch turns channels of one live source on or off: every
// channel of the source (all), or the ones named. It answers how many it
// changed.
type TVLiveChannelSwitch func(ctx context.Context, sourceID string, all bool, channelIDs []string, enabled bool) (changed int, err error)

// SetLiveChannelSwitch sets how a switch by filter turns channels of one
// live source on or off: the source's own switch, which takes the source
// as a refresh does, records the change and starts the guide of what it
// turned on.
func (h *TVAdminHandler) SetLiveChannelSwitch(change TVLiveChannelSwitch) { h.liveSwitch = change }

// SetScheduleStarter installs what starts a background build of every
// scheduled channel's timeline. It is called when a write leaves a channel's
// timeline unbuilt, and must not block.
func (h *TVAdminHandler) SetScheduleStarter(start func()) { h.startSchedules = start }

// write runs fn in one transaction and publishes the audit rows it recorded
// once the transaction has committed.
func (h *TVAdminHandler) write(ctx context.Context, fn func(repo *tv.Repository, tx pgx.Tx) ([]*auditmutation.Entry, error)) error {
	return h.writeLocked(ctx, auditmutation.LockActors, fn)
}

// writeLocked is write with lock taking the acting accounts, for a write that
// locks another account too (auditmutation.LockAccountWithActors).
func (h *TVAdminHandler) writeLocked(ctx context.Context, lock func(context.Context, pgx.Tx) error,
	fn func(repo *tv.Repository, tx pgx.Tx) ([]*auditmutation.Entry, error)) error {
	tx, err := h.pool.Begin(ctx)
	if err != nil {
		return fmt.Errorf("tv: begin admin write: %w", err)
	}
	defer func() { _ = tx.Rollback(context.WithoutCancel(ctx)) }()
	if err := review.Lock(ctx, tx); err != nil {
		return err
	}
	// The acting accounts before any TV row, as every audited write locks them.
	if err := lock(ctx, tx); err != nil {
		return err
	}
	var entries []*auditmutation.Entry
	if err := review.Run(ctx, tx, func() (err error) {
		entries, err = fn(h.repo.WithTx(tx), tx)
		return err
	}); err != nil {
		return err
	}
	if err := tx.Commit(ctx); err != nil {
		return fmt.Errorf("tv: commit admin write: %w", err)
	}
	for _, entry := range entries {
		auditmutation.CommitMutation(ctx, entry)
	}
	return nil
}

// ListAdminTVChannels returns a page of every source's channels as the
// query filters and orders them, each with its rule; a first page carries
// the counts.
func (h *TVAdminHandler) ListAdminTVChannels(ctx context.Context, query tv.AdminChannelQuery) (tv.AdminChannelPage, error) {
	page, err := h.channels.List(ctx, query)
	if err != nil {
		return tv.AdminChannelPage{}, err
	}
	h.signAdminLogos(ctx, page.Channels)
	return page, nil
}

// ListAdminTVChannelIDs returns the ids of the channels the filter keeps,
// in lineup order, up to limit, and how many it keeps in all.
func (h *TVAdminHandler) ListAdminTVChannelIDs(ctx context.Context, filter tv.AdminChannelFilter, limit int) ([]string, int, error) {
	return h.channels.ListIDs(ctx, filter, limit)
}

// GetAdminTVChannel reads one channel with its rule.
func (h *TVAdminHandler) GetAdminTVChannel(ctx context.Context, id string) (tv.AdminChannel, error) {
	channel, err := h.repo.GetAdminChannel(ctx, id)
	if err != nil {
		return tv.AdminChannel{}, err
	}
	return h.withAdminLogo(ctx, channel), nil
}

// UpdateAdminTVChannels writes each edit's number, name, callsign, enabled
// flag, tags and content rating to the channel it names, if that channel
// still has the edit's Revision. All of them are written or none: the first
// edit that fails answers a *tv.BatchError naming it. A channel that an edit
// turns on has its timeline rebuilt before the answer, since the hourly run
// skipped it while it was off; what the rebuild found, or that it was left to
// a background run, is in that channel's Warnings.
func (h *TVAdminHandler) UpdateAdminTVChannels(ctx context.Context, edits []tv.Channel) ([]tv.ChannelWrite, error) {
	return h.updateAdminTVChannels(ctx, edits, h.bulkRebuildBudget)
}

// updateAdminTVChannels is UpdateAdminTVChannels with what it may spend
// rebuilding the timelines of the channels it turns on.
func (h *TVAdminHandler) updateAdminTVChannels(ctx context.Context, edits []tv.Channel, rebuildBudget time.Duration) ([]tv.ChannelWrite, error) {
	if len(edits) > tv.MaxBulkChannelEdits {
		return nil, &tv.FieldError{Field: "items", Detail: fmt.Sprintf("must have at most %d entries", tv.MaxBulkChannelEdits)}
	}
	for i, edit := range edits {
		if err := tv.ValidateChannel(edit); err != nil {
			return nil, &tv.BatchError{Index: i, Err: err}
		}
	}
	// Rows are locked in id order whatever order the edits came in, so two
	// batches over the same channels cannot deadlock.
	order := make([]int, len(edits))
	for i := range order {
		order[i] = i
	}
	slices.SortFunc(order, func(a, b int) int { return cmp.Compare(edits[a].ID, edits[b].ID) })

	out := make([]tv.ChannelWrite, len(edits))
	var turnedOn []string
	// The edits that gave their channel another number, to say when another
	// channel has it.
	renumbered := map[int]string{}
	ids, numbers := make([]string, len(edits)), make([]string, len(edits))
	for i, edit := range edits {
		ids[i], numbers[i] = edit.ID, edit.Number
	}
	err := h.write(ctx, func(repo *tv.Repository, tx pgx.Tx) ([]*auditmutation.Entry, error) {
		// A live source that numbers its channels is taken before any of
		// them, as its refreshes and renumbers take it.
		if err := repo.HoldSourcesOfNumberEdits(ctx, ids, numbers); err != nil {
			return nil, err
		}
		var entries []*auditmutation.Entry
		for _, i := range order {
			edit := edits[i]
			before, err := repo.GetChannel(ctx, edit.ID)
			if err != nil {
				return nil, &tv.BatchError{Index: i, Err: err}
			}
			if edit.Number != before.Number {
				if err := tv.ValidateChannelNumber(edit.Number); err != nil {
					return nil, &tv.BatchError{Index: i, Err: err}
				}
			}
			// Only what an administrator authors is taken from the edit.
			next := before
			next.Revision = edit.Revision
			next.Number, next.Name, next.Callsign = edit.Number, edit.Name, edit.Callsign
			next.Enabled, next.Tags, next.ContentRating = edit.Enabled, edit.Tags, edit.ContentRating
			next.Color, next.GuideMinSeconds, next.ProgramKind = edit.Color, edit.GuideMinSeconds, edit.ProgramKind
			next.OnScreenLogo = edit.OnScreenLogo
			if next.OnScreenLogo != nil && next.SourceID != tv.ScheduledSourceID {
				return nil, &tv.BatchError{Index: i, Err: &tv.FieldError{Field: "on_screen_logo", Detail: "is only for a scheduled channel"}}
			}
			after, err := repo.UpdateChannel(ctx, next)
			if err != nil {
				return nil, &tv.BatchError{Index: i, Err: err}
			}
			recorded, err := recordTVChannel(ctx, tx, &before, &after)
			if err != nil {
				return nil, err
			}
			entries = append(entries, recorded...)
			if out[i].AdminChannel, err = repo.GetAdminChannel(ctx, after.ID); err != nil {
				return nil, err
			}
			if after.Enabled && !before.Enabled {
				turnedOn = append(turnedOn, after.ID)
			}
			if after.Number != before.Number {
				renumbered[i] = after.Number
			}
		}
		return entries, nil
	})
	if err != nil {
		return nil, err
	}
	edited := make([]string, 0, len(out))
	for _, channel := range out {
		slog.InfoContext(ctx, "TV channel updated", "component", "tv", "tv_channel_id", channel.ID)
		edited = append(edited, channel.ID)
	}
	h.events.ChannelsChanged(ctx, edited...)
	if h.liveTurnedOn != nil && len(turnedOn) > 0 {
		h.liveTurnedOn(ctx, turnedOn)
	}
	rebuilt := h.rebuildAll(ctx, turnedOn, rebuildBudget)
	h.events.ScheduleChanged(ctx, changedTVSchedules(turnedOn, rebuilt))
	for i := range out {
		outcome, ok := rebuilt[out[i].ID]
		if !ok {
			// Not turned on by this write.
			continue
		}
		out[i].Warnings = outcome.warnings()
		// The build changed what the channel's representation reports. A
		// channel deleted since keeps the one the write answered with.
		if fresh, err := h.repo.GetAdminChannel(ctx, out[i].ID); err == nil {
			out[i].AdminChannel = fresh
		}
	}
	// A number is a label, not a key: an edit that gives one another channel
	// has is stored, and says so. It is the number the edit stored, whatever
	// a later read found. A read that fails says nothing.
	holders, _ := h.repo.ChannelsNumbered(ctx, slices.Collect(maps.Values(renumbered))...)
	for i := range out {
		out[i].AdminChannel = h.withAdminLogo(ctx, out[i].AdminChannel)
		if others := holders.Of(renumbered[i], out[i].ID); len(others) > 0 {
			out[i].NumberInUse, out[i].NumberUsedBy = true, others
		}
	}
	return out, nil
}

// DeleteAdminTVChannel removes the channel if it still has revision, and with
// it its rule, its slots, its place in collections and profiles' favorites.
func (h *TVAdminHandler) DeleteAdminTVChannel(ctx context.Context, id string, revision int64) error {
	err := h.write(ctx, func(repo *tv.Repository, tx pgx.Tx) ([]*auditmutation.Entry, error) {
		before, err := repo.GetChannel(ctx, id)
		if err != nil {
			return nil, err
		}
		if err := repo.DeleteChannel(ctx, id, revision); err != nil {
			return nil, err
		}
		return recordTVChannel(ctx, tx, &before, nil)
	})
	if err == nil {
		slog.InfoContext(ctx, "TV channel deleted", "component", "tv", "tv_channel_id", id)
		h.events.ChannelsChanged(ctx, id)
		// The row is gone, so its images are too: every revision of each.
		if h.artwork != nil {
			cleanup, cancel := context.WithTimeout(context.WithoutCancel(ctx), collectionImageCleanupTimeout)
			defer cancel()
			dir := tvChannelImagePrefix + "/" + id
			if _, err := h.artwork.DeletePrefix(cleanup, dir+"/"); err != nil {
				slog.WarnContext(ctx, "TV logo cleanup failed", "component", "tv", "tv_channel_id", id, "error", err)
			}
		}
	}
	return err
}

// PutAdminTVScheduleRule makes edit the rule of a scheduled channel that still
// has revision, then rebuilds the channel's timeline: slots that already
// started stay, later ones follow the new rule. A selector that is malformed,
// sets no field, or names a library, series or library collection that does
// not exist is refused. One that matches no file is stored, and answers
// tv.WarningSelectorMatchesNothing. A channel deleted before its timeline was
// rebuilt answers tv.ErrNotFound.
//
// When edit.ReplaceProgramID is on air it ends for the new rule's first one,
// and so do the plays of it; tv.WarningOnAirKept says when it stayed on.
func (h *TVAdminHandler) PutAdminTVScheduleRule(ctx context.Context, channelID string, revision int64, edit tv.RuleEdit) (tv.AdminChannel, []tv.ScheduleWarning, error) {
	current, err := h.repo.GetAdminChannel(ctx, channelID)
	if err != nil {
		return tv.AdminChannel{}, nil, err
	}
	if current.SourceID != tv.ScheduledSourceID {
		return tv.AdminChannel{}, nil, fmt.Errorf("%w: only a scheduled channel has a schedule rule", tv.ErrInvalidInput)
	}
	rule, err := h.ruleOf(ctx, channelID, edit, current.Rule)
	if err != nil {
		return tv.AdminChannel{}, nil, err
	}

	var replacement tv.OnAirReplacement
	if current.Enabled { // one that is off has nothing on air: its timeline starts over
		replacement.ProgramID = edit.ReplaceProgramID
	}
	err = h.write(ctx, func(repo *tv.Repository, tx pgx.Tx) ([]*auditmutation.Entry, error) {
		_, stored, err := repo.PutRule(ctx, revision, rule)
		if err != nil {
			return nil, err
		}
		replacement.RuleRevision = stored.Revision
		return recordTVRule(ctx, tx, channelID, current.Rule, &stored)
	})
	if err != nil {
		return tv.AdminChannel{}, nil, err
	}
	slog.InfoContext(ctx, "TV channel schedule rule saved", "component", "tv", "tv_channel_id", channelID)

	rebuilt := h.rebuildReplacing(ctx, []string{channelID}, h.rebuildBudget, replacement)
	outcome := rebuilt[channelID]
	h.events.ScheduleChanged(ctx, changedTVSchedules([]string{channelID}, rebuilt))
	warnings := outcome.warnings()
	if replacement.ProgramID != "" && slices.Contains(warnings, tv.WarningScheduleNotBuilt) {
		if _, err := h.repo.ProgramOnAir(ctx, channelID, h.now()); err == nil {
			warnings = append(warnings, tv.WarningOnAirKept)
		}
	}
	if outcome.result.Replaced != nil {
		h.endViewers(ctx, *outcome.result.Replaced, edit.ActorID)
	}
	// Read after the build, whose facts the representation reports. A
	// channel deleted since the rule was stored is not found here: the write
	// does not answer for a channel that is gone, least of all that its rule
	// matches nothing.
	out, err := h.repo.GetAdminChannel(ctx, channelID)
	if err != nil {
		return tv.AdminChannel{}, nil, err
	}
	return h.withAdminLogo(ctx, out), warnings, nil
}

// ruleContentOf is the stored form of what edit plays, validated. An edit
// with Content is stored as Content. One without is of the shape rules had
// before and is stored as it was, so a client that still sends it gets the
// channel it always got.
func (h *TVAdminHandler) ruleContentOf(ctx context.Context, edit tv.RuleEdit) (json.RawMessage, error) {
	if edit.Content != nil {
		content, err := tv.NormalizeContent(*edit.Content)
		if err != nil {
			return nil, err
		}
		if content.Rotation != nil && edit.Ordering != tv.RuleOrderingShuffle && edit.Ordering != tv.RuleOrderingShuffleShows {
			return nil, &tv.FieldError{Field: "rotation", Detail: "is for the orders shuffle and shuffle_shows"}
		}
		if content.IsEmpty() {
			return nil, &tv.FieldError{Field: "sources", Detail: "name a library collection or a series, or give filter a library or a complete rule: a channel must select something"}
		}
		if err := h.repo.CheckContentReferences(ctx, content, edit.Ordering); err != nil {
			return nil, err
		}
		return tv.MarshalContent(content), nil
	}
	// A selector is numbers and strings and always encodes. The stored form
	// is the one the parser reads back, so it is parsed as it will be stored.
	raw, _ := json.Marshal(edit.Selector)
	selector, err := tv.ParseSelector(raw)
	if err != nil {
		// The parser's message names the field and no value.
		return nil, &tv.FieldError{Field: "selector", Detail: strings.TrimPrefix(err.Error(), tv.ErrInvalidInput.Error()+": selector ")}
	}
	if selector.IsEmpty() {
		return nil, &tv.FieldError{Field: "selector", Detail: "must set at least one field"}
	}
	if err := h.repo.CheckSelectorReferences(ctx, selector); err != nil {
		return nil, err
	}
	if edit.Ordering == tv.RuleOrderingCollection {
		return nil, &tv.FieldError{Field: "ordering", Detail: "collection_order needs sources, not selector"}
	}
	return raw, nil
}

// ruleOf is the rule edit makes of a channel's current one, nil for a first
// rule, validated: a selector that is malformed, sets no field, or names a
// library, series or library collection that does not exist is refused.
func (h *TVAdminHandler) ruleOf(ctx context.Context, channelID string, edit tv.RuleEdit, current *tv.Rule) (tv.Rule, error) {
	raw, err := h.ruleContentOf(ctx, edit)
	if err != nil {
		return tv.Rule{}, err
	}
	rule := tv.Rule{ChannelID: channelID, Selector: raw, Ordering: edit.Ordering}
	switch {
	case edit.Seed != nil:
		rule.Seed = *edit.Seed
	case current != nil:
		rule.Seed = current.Seed
	default:
		rule.Seed = rand.Int64N(tv.MaxRuleSeed + 1) //nolint:gosec // a shuffle order, not a secret
	}
	switch {
	case edit.AnchorAt != nil:
		rule.AnchorAt = edit.AnchorAt.UTC()
	case current != nil:
		rule.AnchorAt = current.AnchorAt
	default:
		rule.AnchorAt = h.now().UTC().Truncate(time.Second)
	}
	if err := tv.ValidateRule(rule); err != nil {
		return tv.Rule{}, err
	}
	return rule, nil
}
