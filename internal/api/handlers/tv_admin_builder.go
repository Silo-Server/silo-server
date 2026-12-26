package handlers

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"slices"
	"unicode/utf8"

	"github.com/jackc/pgx/v5"

	"github.com/Silo-Server/silo-server/internal/auditmutation"
	"github.com/Silo-Server/silo-server/internal/tv"
)

// tvFieldRule is where a draft's rule sits in its body.
const tvFieldRule = "schedule_rule"

// preparedTVDraft is a draft checked and ready to store.
type preparedTVDraft struct {
	channel     tv.Channel
	rule        *tv.Rule
	collections []string
	inUse       bool
}

// CreateAdminTVChannels creates each draft as a scheduled channel with its
// rule and its place in the collections it names, all of them or none: the
// first draft that fails answers a *tv.BatchError naming it. A channel
// created enabled with a rule has its timeline built before the answer,
// within the budget a bulk edit has; what the build found, or that it was
// left to a background run, is in the channel's Warnings; NumberInUse says
// that another channel has its number.
//
// With dryRun nothing is written: each draft is checked as the write checks
// it and answers the number it would get and, when it has a rule, how many
// titles the rule selects now.
func (h *TVAdminHandler) CreateAdminTVChannels(ctx context.Context, drafts []tv.ChannelDraft, dryRun bool) ([]tv.ChannelDraftResult, error) {
	if len(drafts) == 0 || len(drafts) > tv.MaxChannelDrafts {
		return nil, &tv.FieldError{Field: "items", Detail: fmt.Sprintf("must have 1 to %d entries", tv.MaxChannelDrafts)}
	}
	if dryRun {
		// One budget for the whole dry run, its checks included.
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, h.bulkRebuildBudget)
		defer cancel()
	}
	prepared, err := h.prepareTVDrafts(ctx, drafts)
	if err != nil {
		if dryRun && ctx.Err() != nil {
			return nil, tv.ErrBusy
		}
		return nil, err
	}
	out := make([]tv.ChannelDraftResult, len(prepared))
	if dryRun {
		// The room the write would find, so a dry run does not promise
		// channels the server cannot hold: the first draft past the limit
		// is refused as the write refuses it.
		held, err := h.repo.CountScheduledChannels(ctx)
		if err != nil {
			return nil, err
		}
		if room := max(tv.MaxScheduledChannels-held, 0); len(prepared) > room {
			return nil, &tv.BatchError{Index: room, Err: tv.ErrLimitReached}
		}
		if err := numberTVDrafts(ctx, h.repo, drafts, prepared, out); err != nil {
			return nil, err
		}
		return out, h.countTVDrafts(ctx, prepared, out)
	}

	var collections []string
	err = h.write(ctx, func(repo *tv.Repository, tx pgx.Tx) ([]*auditmutation.Entry, error) {
		var entries []*auditmutation.Entry
		// Numbers are given under the lock every creation holds, so a
		// request that waited for another counts on from that one's
		// channels and says when it shares a number with one of them.
		if err := repo.LockScheduledChannels(ctx); err != nil {
			return nil, err
		}
		if err := numberTVDrafts(ctx, repo, drafts, prepared, out); err != nil {
			return nil, err
		}
		// Every collection any draft joins is locked before a channel is
		// made, in id order, so two requests wait for each other one way.
		var named []string
		for _, draft := range prepared {
			named = append(named, draft.collections...)
		}
		if _, err := repo.LockCollections(ctx, named); err != nil {
			return nil, err
		}
		before := map[string]tv.AdminCollection{}
		for i, draft := range prepared {
			created, recorded, err := storeTVDraft(ctx, repo, tx, draft, before)
			if err != nil {
				return nil, &tv.BatchError{Index: i, Err: err}
			}
			// What the write stored, whatever a later read finds.
			out[i].AdminChannel = created
			entries = append(entries, recorded...)
		}
		collections = slices.Sorted(func(yield func(string) bool) {
			for id := range before {
				if !yield(id) {
					return
				}
			}
		})
		for _, id := range collections {
			was := before[id]
			now, err := repo.GetAdminCollection(ctx, id)
			if err != nil {
				return nil, err
			}
			recorded, err := recordTVCollection(ctx, tx, &was, &now)
			if err != nil {
				return nil, err
			}
			entries = append(entries, recorded...)
		}
		return entries, nil
	})
	if err != nil {
		return nil, err
	}
	return h.finishTVDrafts(ctx, out, collections), nil
}

// storeTVDraft stores one prepared draft and records it. before collects,
// once each, the collections the draft joins as they were.
func storeTVDraft(ctx context.Context, repo *tv.Repository, tx pgx.Tx, draft preparedTVDraft, before map[string]tv.AdminCollection) (tv.AdminChannel, []*auditmutation.Entry, error) {
	var none tv.AdminChannel
	created, err := repo.CreateScheduledChannel(ctx, draft.channel)
	if err != nil {
		return none, nil, err
	}
	out := tv.AdminChannel{Channel: created, CollectionIDs: slices.Sorted(slices.Values(draft.collections))}
	entries, err := recordTVChannel(ctx, tx, nil, &created)
	if err != nil {
		return none, nil, err
	}
	if draft.rule != nil {
		rule := *draft.rule
		rule.ChannelID = created.ID
		stored, err := repo.CreateRule(ctx, rule)
		if err != nil {
			return none, nil, err
		}
		out.Rule = &stored
		recorded, err := recordTVRule(ctx, tx, created.ID, nil, &stored)
		if err != nil {
			return none, nil, err
		}
		entries = append(entries, recorded...)
	}
	for _, id := range draft.collections {
		if _, seen := before[id]; seen {
			continue
		}
		was, err := repo.GetAdminCollection(ctx, id)
		if errors.Is(err, tv.ErrNotFound) {
			return none, nil, &tv.FieldError{Field: tvFieldCollectionIDs, Detail: "names a collection that does not exist"}
		}
		if err != nil {
			return none, nil, err
		}
		before[id] = was
	}
	if _, err := repo.SetChannelCollections(ctx, created.ID, draft.collections); err != nil {
		return none, nil, err
	}
	return out, entries, nil
}

// numberTVDrafts gives each prepared draft its number, read through repo:
// the one it names, or for a draft that asks, the next free one
// (tv.NumbersInUse.Next) that no draft names either. It fills out with each number and, for a
// number another channel has, the channels that have it now. A clash with
// another draft of the same request names none: it has no id yet.
func numberTVDrafts(ctx context.Context, repo *tv.Repository, drafts []tv.ChannelDraft, prepared []preparedTVDraft, out []tv.ChannelDraftResult) error {
	used, err := repo.NumbersInUse(ctx)
	if err != nil {
		return err
	}
	for _, draft := range prepared {
		used.Reserve(draft.channel.Number)
	}
	var taken []string
	for i := range prepared {
		number := &prepared[i].channel.Number
		switch {
		case *number != "":
			prepared[i].inUse = used.Has(*number)
		case drafts[i].AutoNumber:
			*number = used.Next(drafts[i].NumberFrom)
		}
		if out[i].Number = *number; *number != "" {
			used.Give(*number)
		}
		if out[i].NumberInUse = prepared[i].inUse; prepared[i].inUse {
			taken = append(taken, *number)
		}
	}
	holders, err := repo.ChannelsNumbered(ctx, taken...)
	if err != nil {
		return err
	}
	for i := range out {
		if out[i].NumberInUse {
			out[i].NumberUsedBy = holders.Of(out[i].Number, "")
		}
	}
	return nil
}

// prepareTVDrafts checks every draft. A failure is a *tv.BatchError naming
// the draft.
func (h *TVAdminHandler) prepareTVDrafts(ctx context.Context, drafts []tv.ChannelDraft) ([]preparedTVDraft, error) {
	var named []string
	for _, draft := range drafts {
		if len(draft.CollectionIDs) <= tv.MaxCollections {
			named = append(named, draft.CollectionIDs...)
		}
	}
	room, err := h.repo.CollectionRoom(ctx, named)
	if err != nil {
		return nil, err
	}
	out := make([]preparedTVDraft, len(drafts))
	for i, draft := range drafts {
		prepared := preparedTVDraft{channel: draft.Channel, collections: draft.CollectionIDs, rule: draft.StoredRule}
		fail := func(err error) ([]preparedTVDraft, error) { return nil, &tv.BatchError{Index: i, Err: err} }
		if err := cmp.Or(tv.ValidateChannel(prepared.channel), tv.ValidateChannelNumber(prepared.channel.Number)); err != nil {
			return fail(err)
		}
		if len(prepared.collections) > tv.MaxCollections {
			return fail(&tv.FieldError{Field: tvFieldCollectionIDs, Detail: fmt.Sprintf("must have at most %d entries", tv.MaxCollections)})
		}
		// Reserve places in request order so a dry run names the first
		// draft that would overfill a collection, just as the write does.
		for j, id := range prepared.collections {
			remaining, known := room[id]
			if !known || slices.Contains(prepared.collections[:j], id) {
				return fail(&tv.FieldError{Field: tvFieldCollectionIDs, Detail: "names a collection twice or one that does not exist"})
			}
			if remaining <= 0 {
				return fail(&tv.FieldError{Field: tvFieldCollectionIDs, Detail: fmt.Sprintf("would give a collection more than %d channels", tv.MaxCollectionChannels)})
			}
			room[id]--
		}
		if prepared.rule == nil && draft.Rule != nil {
			rule, err := h.ruleOf(ctx, "", *draft.Rule, nil)
			if err != nil {
				if field, ok := err.(*tv.FieldError); ok { //nolint:errorlint // ruleOf returns it unwrapped
					err = &tv.FieldError{Field: tvFieldRule + "." + field.Field, Detail: field.Detail}
				}
				return fail(err)
			}
			prepared.rule = &rule
		}
		out[i] = prepared
	}
	return out, nil
}

// countTVDrafts fills, for a dry run, how many titles each draft's rule
// selects. The counts share the budget a bulk edit's rebuilds have, and a
// run that spends it answers tv.ErrBusy. They take one of the places the
// counts of admin forms take, once for the whole run, and wait for it within
// that budget: a form's count is over in moments, and a dry run that gave
// up at once would fail whenever a few forms were open.
func (h *TVAdminHandler) countTVDrafts(ctx context.Context, prepared []preparedTVDraft, out []tv.ChannelDraftResult) error {
	if !slices.ContainsFunc(prepared, func(draft preparedTVDraft) bool { return draft.rule != nil }) || h.materializer == nil {
		return nil
	}
	ctx, cancel := context.WithTimeout(ctx, h.bulkRebuildBudget)
	defer cancel()
	select {
	case h.counts <- struct{}{}:
		defer func() { <-h.counts }()
	case <-ctx.Done():
		return tv.ErrBusy
	}
	for i, draft := range prepared {
		if draft.rule == nil {
			continue
		}
		content, err := tv.ParseRuleContent(draft.rule.Selector)
		if err != nil {
			return err
		}
		count, err := h.countTVTitlesHeld(ctx, content.Content)
		if err != nil {
			if ctx.Err() != nil {
				return tv.ErrBusy
			}
			return err
		}
		out[i].Counted, out[i].Movies, out[i].Series = true, count.Movies, count.Series
	}
	return nil
}

// finishTVDrafts tells of the channels created, builds the timelines of
// those that are on and have a rule, and reads each channel as it now is.
func (h *TVAdminHandler) finishTVDrafts(ctx context.Context, out []tv.ChannelDraftResult, collections []string) []tv.ChannelDraftResult {
	ids := make([]string, len(out))
	var build []string
	for i := range out {
		ids[i] = out[i].ID
		slog.InfoContext(ctx, "TV channel created", "component", "tv", "tv_channel_id", ids[i])
	}
	h.events.ChannelsChanged(ctx, ids...)
	if len(collections) > 0 {
		h.events.CollectionsChanged(ctx, collections...)
	}
	// Now that the request's channels exist, each that shares a number can be
	// named, the earlier of two drafts that asked for the same one included.
	numbers := make([]string, len(out))
	for i := range out {
		numbers[i] = out[i].Number
	}
	holders, holdersErr := h.repo.ChannelsNumbered(ctx, numbers...)
	for i := range out {
		// Read for the rule and the collections stored with the channel.
		if fresh, err := h.repo.GetAdminChannel(ctx, ids[i]); err == nil {
			out[i].AdminChannel = fresh
		}
		if out[i].Number != "" && holdersErr == nil {
			others := holders.Of(out[i].Number, ids[i])
			out[i].NumberInUse, out[i].NumberUsedBy = len(others) > 0, others
		}
		if out[i].Enabled && out[i].Rule != nil {
			build = append(build, ids[i])
		}
	}
	budget := h.bulkRebuildBudget
	if len(out) == 1 {
		budget = h.rebuildBudget
	}
	rebuilt := h.rebuildAll(ctx, build, budget)
	h.events.ScheduleChanged(ctx, changedTVSchedules(build, rebuilt))
	for i := range out {
		if outcome, ok := rebuilt[ids[i]]; ok {
			out[i].Warnings = append(out[i].Warnings, outcome.warnings()...)
			if fresh, err := h.repo.GetAdminChannel(ctx, ids[i]); err == nil {
				out[i].AdminChannel = fresh
			}
		}
		out[i].AdminChannel = h.withAdminLogo(ctx, out[i].AdminChannel)
	}
	return out
}

// tvCopySuffix marks a duplicate's name until the administrator renames it.
const tvCopySuffix = " (copy)"

// DuplicateAdminTVChannel creates a channel that is a copy of another: its
// callsign, tags, content rating, color, minimum guide duration, on-screen
// logo settings, rule and collections. Its first build continues the original's schedule while the
// rules still match.
// The copy is turned off, so no profile sees it before it is edited; it has
// no logo and no on-screen image; its name is name, or the original's marked as a copy; its number
// is number, or the next free one.
func (h *TVAdminHandler) DuplicateAdminTVChannel(ctx context.Context, id, name, number string) (tv.ChannelDraftResult, error) {
	source, err := h.repo.GetAdminChannel(ctx, id)
	if err != nil {
		return tv.ChannelDraftResult{}, err
	}
	if source.SourceID != tv.ScheduledSourceID {
		return tv.ChannelDraftResult{}, fmt.Errorf("%w: only a scheduled channel can be duplicated", tv.ErrInvalidInput)
	}
	if name == "" {
		name = source.Name
		// Room for the mark within the name's bound.
		for utf8.RuneCountInString(name)+len(tvCopySuffix) > tv.MaxChannelNameLen {
			_, size := utf8.DecodeLastRuneInString(name)
			name = name[:len(name)-size]
		}
		name += tvCopySuffix
	}
	draft := tv.ChannelDraft{
		Channel: tv.Channel{Name: name, Number: number, Callsign: source.Callsign, Tags: slices.Clone(source.Tags),
			ContentRating: source.ContentRating, Color: source.Color, GuideMinSeconds: source.GuideMinSeconds, ProgramKind: source.ProgramKind,
			OnScreenLogo: source.OnScreenLogo},
		AutoNumber: true, CollectionIDs: source.CollectionIDs,
	}
	if source.Rule != nil {
		draft.StoredRule = &tv.Rule{
			Selector: source.Rule.Selector, Ordering: source.Rule.Ordering, Seed: source.Rule.Seed,
			AnchorAt: source.Rule.AnchorAt, ContinueFromChannelID: source.ID,
		}
	}
	out, err := h.CreateAdminTVChannels(ctx, []tv.ChannelDraft{draft}, false)
	if err != nil {
		if batch, ok := err.(*tv.BatchError); ok { //nolint:errorlint // returned unwrapped above
			err = batch.Err
		}
		return tv.ChannelDraftResult{}, err
	}
	return out[0], nil
}

// ReplaceAdminTVChannelCollections makes collectionIDs the whole set of
// collections that list the channel. It joins each new one at its end and
// gives every collection it changes a new revision.
func (h *TVAdminHandler) ReplaceAdminTVChannelCollections(ctx context.Context, channelID string, collectionIDs []string) (tv.AdminChannel, error) {
	if len(collectionIDs) > tv.MaxCollections {
		return tv.AdminChannel{}, &tv.FieldError{Field: tvFieldCollectionIDs, Detail: fmt.Sprintf("must have at most %d entries", tv.MaxCollections)}
	}
	var changed []string
	err := h.write(ctx, func(repo *tv.Repository, tx pgx.Tx) ([]*auditmutation.Entry, error) {
		// The channel before its collections, as every write that takes both.
		if err := repo.LockChannelSet(ctx, channelID); err != nil {
			return nil, err
		}
		current, err := repo.GetAdminChannel(ctx, channelID)
		if err != nil {
			return nil, err
		}
		// As they were, read under their locks: the ones left and the ones joined.
		touched := slices.Compact(slices.Sorted(slices.Values(append(slices.Clone(current.CollectionIDs), collectionIDs...))))
		if _, err := repo.LockCollections(ctx, touched); err != nil {
			return nil, err
		}
		before := map[string]tv.AdminCollection{}
		for _, id := range touched {
			if was, err := repo.GetAdminCollection(ctx, id); err == nil {
				before[id] = was
			}
		}
		if changed, err = repo.SetChannelCollections(ctx, channelID, collectionIDs); err != nil {
			return nil, err
		}
		var entries []*auditmutation.Entry
		for _, id := range changed {
			was := before[id]
			now, err := repo.GetAdminCollection(ctx, id)
			if err != nil {
				return nil, err
			}
			recorded, err := recordTVCollection(ctx, tx, &was, &now)
			if err != nil {
				return nil, err
			}
			entries = append(entries, recorded...)
		}
		return entries, nil
	})
	if err != nil {
		return tv.AdminChannel{}, err
	}
	if len(changed) > 0 {
		slog.InfoContext(ctx, "TV channel collections replaced", "component", "tv", "tv_channel_id", channelID, "collections", len(changed))
		h.events.CollectionsChanged(ctx, changed...)
	}
	return h.GetAdminTVChannel(ctx, channelID)
}

// AdminTVChannelNumbers answers the next free channel number and, when
// number is not empty, which channels already have it.
func (h *TVAdminHandler) AdminTVChannelNumbers(ctx context.Context, number string) (tv.ChannelNumbers, error) {
	used, err := h.repo.NumbersInUse(ctx)
	if err != nil {
		return tv.ChannelNumbers{}, err
	}
	holders, err := h.repo.ChannelsNumbered(ctx, number)
	if err != nil {
		return tv.ChannelNumbers{}, err
	}
	return tv.ChannelNumbers{Next: used.Next(0), UsedBy: holders.Of(number, "")}, nil
}

// AdminTVCollectionProfiles lists the profiles a collection is granted to.
func (h *TVAdminHandler) AdminTVCollectionProfiles(ctx context.Context, collectionID string) ([]tv.GrantedProfile, error) {
	return h.repo.CollectionProfiles(ctx, collectionID)
}

// ReplaceAdminTVCollectionProfiles makes profiles the whole set of profiles
// a collection is granted to, and records the change on each profile whose
// grants it changed.
func (h *TVAdminHandler) ReplaceAdminTVCollectionProfiles(ctx context.Context, collectionID string, profiles []tv.ProfileRef, grantedByUserID int) ([]tv.GrantedProfile, error) {
	if len(profiles) > tv.MaxCollectionProfiles {
		return nil, &tv.FieldError{Field: "profiles", Detail: fmt.Sprintf("must have at most %d entries", tv.MaxCollectionProfiles)}
	}
	var (
		changed []tv.ProfileRef
		after   []tv.GrantedProfile
	)
	err := h.write(ctx, func(repo *tv.Repository, tx pgx.Tx) ([]*auditmutation.Entry, error) {
		var err error
		if changed, err = repo.ReplaceCollectionProfiles(ctx, collectionID, profiles, grantedByUserID); err != nil {
			return nil, err
		}
		var entries []*auditmutation.Entry
		for _, profile := range changed {
			now, err := repo.ListCollectionGrants(ctx, profile.UserID, profile.ProfileID)
			if err != nil {
				return nil, err
			}
			// What the profile held before is what it holds now, with this
			// collection taken away or put back.
			nowIDs := grantedTVCollectionIDs(now)
			wasIDs := slices.DeleteFunc(slices.Clone(nowIDs), func(id string) bool { return id == collectionID })
			if !slices.Contains(nowIDs, collectionID) {
				wasIDs = slices.Sorted(slices.Values(append(wasIDs, collectionID)))
			}
			entry, err := auditmutation.RecordMutation(ctx, tx, auditmutation.ActionProfileUpdated, auditmutation.TargetProfile, profile.ProfileID,
				http.StatusOK, auditmutation.Changes(map[string]any{tvAuditFieldGrants: wasIDs}, map[string]any{tvAuditFieldGrants: nowIDs}))
			if err != nil {
				return nil, err
			}
			if entry != nil {
				entries = append(entries, entry)
			}
		}
		after, err = repo.CollectionProfiles(ctx, collectionID)
		return entries, err
	})
	if err != nil {
		return nil, err
	}
	slog.InfoContext(ctx, "TV collection's profiles replaced", "component", "tv", "tv_collection_id", collectionID, "changed", len(changed))
	for _, profile := range changed {
		h.events.ProfileChanged(ctx, profile.UserID, profile.ProfileID)
	}
	return after, nil
}
