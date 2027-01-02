package apiv2

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"reflect"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/Silo-Server/silo-server/internal/tv"
)

// fakeAdminTV is a lineup held in memory. Its writes are conditional on the
// revision the caller read, as the store's are.
type fakeAdminTV struct {
	channels    []tv.AdminChannel
	collections []tv.AdminCollection
	// profiles are the profiles that exist, each "user/profile".
	profiles []string
	// granted are the profiles each collection is granted to, by its id.
	granted map[string][]tv.GrantedProfile
	// warnings is what a rule write, and an edit that turns a channel on,
	// answer about the channel's timeline.
	warnings []tv.ScheduleWarning
	// busy makes a preview answer that the server has no room for it.
	busy bool
	// races is how many of the next writes find that another writer changed
	// the row after the route loaded it.
	races int
	// writes lists the service's write calls that got as far as the store.
	writes []string
	// idsAsked is every filter the ids of a list were asked with.
	idsAsked []tv.AdminChannelFilter
	// nextKey, when set, is where the store says a page was cut.
	nextKey *tv.AdminChannelKey
	// switched is every filter a switch was asked with, and switchErr what
	// the next switch answers instead of running.
	switched  []tv.AdminChannelFilter
	switchErr error
	// switchFails is what a switch by filter leaves undone: it changes
	// nothing and reports these.
	switchFails []tv.ChannelSwitchFailure
	// listed is every query the channel list was read with.
	listed []tv.AdminChannelQuery
	// logoErr is what a logo upload answers instead of storing.
	logoErr error
}

var fakeTVTime = time.Date(2026, 1, 2, 9, 0, 0, 0, time.UTC)

func newFakeAdminTV() *fakeAdminTV {
	rule := &tv.Rule{ChannelID: "ch-1", Selector: json.RawMessage(`{"library_ids":[3],"genres":["Comedy"]}`),
		Ordering: tv.RuleOrderingShuffle, Seed: 42, AnchorAt: fakeTVTime, Revision: 1}
	channel := func(id, number, name string, enabled bool) tv.Channel {
		return tv.Channel{ID: id, SourceID: tv.ScheduledSourceID, SourceChannelID: id, Number: number, Name: name,
			Enabled: enabled, Present: true, GuideMinSeconds: tv.DefaultGuideMinSeconds, Revision: 1, CreatedAt: fakeTVTime, UpdatedAt: fakeTVTime}
	}
	return &fakeAdminTV{
		channels: []tv.AdminChannel{
			{Channel: channel("ch-1", "1", "Comedy", true), Rule: rule},
			{Channel: channel("ch-2", "2", "Movies", true)},
			{Channel: channel("ch-3", "", "Late Night", false)},
		},
		collections: []tv.AdminCollection{{
			Collection: tv.Collection{ID: "col-1", Name: "Kids", ChannelOrder: tv.ChannelOrderManual, DefaultVisible: true,
				Revision: 1, CreatedAt: fakeTVTime, UpdatedAt: fakeTVTime},
			ChannelIDs: []string{"ch-1", "ch-2"}, ChannelCount: 2,
		}},
		profiles: []string{"7/p-child"},
		granted:  map[string][]tv.GrantedProfile{},
	}
}

func (f *fakeAdminTV) channel(id string) (*tv.AdminChannel, error) {
	for i := range f.channels {
		if f.channels[i].ID == id {
			return &f.channels[i], nil
		}
	}
	return nil, tv.ErrNotFound
}

func (f *fakeAdminTV) collection(id string) (*tv.AdminCollection, error) {
	for i := range f.collections {
		if f.collections[i].ID == id {
			return &f.collections[i], nil
		}
	}
	return nil, tv.ErrNotFound
}

// raced reports one simulated concurrent write, bumping the row's revision.
func (f *fakeAdminTV) raced(revision *int64) {
	if f.races > 0 {
		f.races--
		*revision++
	}
}

// keeps is the store's filter over the fake's lineup, as far as the routes'
// tests ask: on or off, kind, has_rule and a search of the name.
func (f *fakeAdminTV) keeps(filter tv.AdminChannelFilter) []tv.AdminChannel {
	var out []tv.AdminChannel
	for _, c := range f.channels {
		scheduled := c.SourceID == tv.ScheduledSourceID
		switch {
		case filter.Enabled != nil && c.Enabled != *filter.Enabled,
			filter.Available && (!c.Enabled || c.Live != nil && !c.Live.SourceEnabled),
			filter.Kind == tv.AdminChannelsScheduled && !scheduled, filter.Kind == tv.AdminChannelsLive && scheduled,
			filter.HasRule != nil && (!scheduled || (c.Rule != nil) != *filter.HasRule),
			filter.Search != "" && !strings.Contains(strings.ToLower(c.Name), strings.ToLower(filter.Search)),
			filter.IDs != nil && !slices.Contains(filter.IDs, c.ID):
			continue
		}
		out = append(out, c)
	}
	return out
}

func (f *fakeAdminTV) ListAdminTVChannels(_ context.Context, query tv.AdminChannelQuery) (tv.AdminChannelPage, error) {
	f.listed = append(f.listed, query)
	if query.CollectionID != "" && query.Uncollected {
		return tv.AdminChannelPage{}, &tv.FieldError{Field: "uncollected", Detail: "collection_id and uncollected cannot be sent together"}
	}
	kept := f.keeps(query.AdminChannelFilter)
	if query.Sort == tv.AdminChannelsByName {
		slices.SortFunc(kept, func(a, b tv.AdminChannel) int {
			return strings.Compare(strings.ToLower(a.Name), strings.ToLower(b.Name))
		})
	}
	on := 0
	for _, c := range f.channels {
		if c.Enabled {
			on++
		}
	}
	page := tv.AdminChannelPage{Counts: tv.AdminChannelCounts{Matching: len(kept), Total: len(f.channels), Enabled: on, Available: len(f.keeps(tv.AdminChannelFilter{Available: true}))}}
	from := 0
	if query.After != nil {
		from = slices.IndexFunc(kept, func(c tv.AdminChannel) bool { return c.ID == query.After.ID }) + 1
	}
	rest := kept[from:]
	if len(rest) > query.Limit {
		rest, page.More = rest[:query.Limit], true
		// Where the store cut the page: what f.nextKey says, when a test
		// sets it, as a store whose index is behind the row would.
		last := rest[len(rest)-1]
		page.Next = &tv.AdminChannelKey{CreatedAt: last.CreatedAt, ID: last.ID, Number: last.Number, Name: last.Name}
		if f.nextKey != nil {
			page.Next = f.nextKey
		}
	}
	page.Channels = slices.Clone(rest)
	return page, nil
}

func (f *fakeAdminTV) ListAdminTVChannelIDs(_ context.Context, filter tv.AdminChannelFilter, limit int) ([]string, int, error) {
	f.idsAsked = append(f.idsAsked, filter)
	kept := f.keeps(filter)
	ids := []string{}
	for _, c := range kept[:min(limit, len(kept))] {
		ids = append(ids, c.ID)
	}
	return ids, len(kept), nil
}

// PlanAdminTVChannelNumbers gives the channels asked for the numbers from
// place on, and has nothing make room: the rules are the store's.
func (f *fakeAdminTV) PlanAdminTVChannelNumbers(_ context.Context, ids []string, place tv.NumberPlacement) (tv.NumberPlan, error) {
	plan := tv.NumberPlan{Revision: "plan-1"}
	for i, id := range ids {
		at := slices.IndexFunc(f.channels, func(c tv.AdminChannel) bool { return c.ID == id })
		if at < 0 {
			return tv.NumberPlan{}, tv.ErrNotFound
		}
		plan.Changes = append(plan.Changes, tv.NumberChange{ID: id, Name: f.channels[at].Name, Before: f.channels[at].Number, After: strconv.FormatInt(place.Number+int64(i), 10), Moved: true})
	}
	return plan, nil
}

func (f *fakeAdminTV) PlaceAdminTVChannels(ctx context.Context, ids []string, place tv.NumberPlacement, revision string) (tv.NumberPlan, error) {
	plan, err := f.PlanAdminTVChannelNumbers(ctx, ids, place)
	if err == nil && revision != plan.Revision {
		err = tv.ErrNumbersChanged
	}
	if err != nil {
		return tv.NumberPlan{}, err
	}
	_, err = f.RestoreAdminTVChannelNumbers(ctx, plan.Changes)
	return plan, err
}

func (f *fakeAdminTV) RestoreAdminTVChannelNumbers(_ context.Context, changes []tv.NumberChange) ([]tv.NumberChange, error) {
	written := slices.Clone(changes)
	for i, change := range changes {
		at := slices.IndexFunc(f.channels, func(c tv.AdminChannel) bool { return c.ID == change.ID })
		if at < 0 || f.channels[at].Number != change.Before {
			return nil, tv.ErrNumbersChanged
		}
		f.channels[at].Number = change.After
		written[i].Name = f.channels[at].Name
	}
	f.writes = append(f.writes, "numbers")
	return written, nil
}

func (f *fakeAdminTV) DeleteAdminTVChannels(_ context.Context, filter tv.AdminChannelFilter, expected int) (tv.ChannelsDeleteResult, error) {
	if f.switchErr != nil {
		return tv.ChannelsDeleteResult{}, f.switchErr
	}
	kept := f.keeps(filter)
	if len(kept) != expected {
		return tv.ChannelsDeleteResult{}, tv.ErrSwitchCountChanged
	}
	f.channels = slices.DeleteFunc(f.channels, func(c tv.AdminChannel) bool {
		return slices.ContainsFunc(kept, func(k tv.AdminChannel) bool { return k.ID == c.ID })
	})
	f.writes = append(f.writes, "delete")
	return tv.ChannelsDeleteResult{Matched: len(kept), Deleted: len(kept)}, nil
}

func (f *fakeAdminTV) SwitchAdminTVChannels(_ context.Context, filter tv.AdminChannelFilter, enabled bool, expected *int) (tv.ChannelSwitchResult, error) {
	f.switched = append(f.switched, filter)
	if f.switchErr != nil {
		return tv.ChannelSwitchResult{}, f.switchErr
	}
	if expected != nil && *expected != len(f.keeps(filter)) {
		return tv.ChannelSwitchResult{}, tv.ErrSwitchCountChanged
	}
	if filter.CollectionID != "" && filter.Uncollected {
		return tv.ChannelSwitchResult{}, &tv.FieldError{Field: "uncollected", Detail: "collection_id and uncollected cannot be sent together"}
	}
	kept := f.keeps(filter)
	result := tv.ChannelSwitchResult{Matched: len(kept)}
	if f.switchFails != nil {
		result.Failures = f.switchFails
		for _, failure := range f.switchFails {
			result.Failed += failure.Count
		}
		f.writes = append(f.writes, "switch")
		return result, nil
	}
	for _, c := range kept {
		if channel, _ := f.channel(c.ID); channel.Enabled != enabled {
			channel.Enabled = enabled
			channel.Revision++
			result.Changed++
		}
	}
	if enabled && result.Changed > 0 {
		result.Warnings = f.warnings
	}
	f.writes = append(f.writes, "switch")
	return result, nil
}

func (f *fakeAdminTV) GetAdminTVChannel(_ context.Context, id string) (tv.AdminChannel, error) {
	channel, err := f.channel(id)
	if err != nil {
		return tv.AdminChannel{}, err
	}
	return *channel, nil
}

func (f *fakeAdminTV) CreateAdminTVChannels(_ context.Context, drafts []tv.ChannelDraft, dryRun bool) ([]tv.ChannelDraftResult, error) {
	out := make([]tv.ChannelDraftResult, len(drafts))
	used, next := []string{"5"}, 6
	for i, draft := range drafts {
		in := draft.Channel
		if err := tv.ValidateChannel(in); err != nil {
			return nil, &tv.BatchError{Index: i, Err: err}
		}
		var rule *tv.Rule
		if draft.Rule != nil {
			raw, err := fakeRuleContent(*draft.Rule)
			if err != nil {
				if field, ok := errors.AsType[*tv.FieldError](err); ok {
					err = &tv.FieldError{Field: "schedule_rule." + field.Field, Detail: field.Detail}
				}
				return nil, &tv.BatchError{Index: i, Err: err}
			}
			rule = &tv.Rule{Selector: raw, Ordering: draft.Rule.Ordering, Seed: 7, AnchorAt: fakeTVTime, Revision: 1}
			out[i].Counted, out[i].Movies, out[i].Series = dryRun, 2, 1
		}
		for _, id := range draft.CollectionIDs {
			if _, err := f.collection(id); err != nil {
				return nil, &tv.BatchError{Index: i, Err: &tv.FieldError{Field: "collection_ids", Detail: "names a collection that does not exist"}}
			}
		}
		switch {
		case in.Number != "" && slices.Contains(used, in.Number):
			out[i].NumberInUse, out[i].NumberUsedBy = true, []tv.ChannelRef{{ID: "ch-1", Name: "One"}}
		case in.Number == "" && draft.AutoNumber:
			next = max(next, draft.NumberFrom)
			in.Number = strconv.Itoa(next)
			next++
		}
		used, out[i].Number = append(used, in.Number), in.Number
		if dryRun {
			continue
		}
		in.ID, in.SourceID, in.Present, in.Revision, in.CreatedAt, in.UpdatedAt = "ch-new", tv.ScheduledSourceID, true, 1, fakeTVTime, fakeTVTime
		if len(drafts) > 1 {
			in.ID += "-" + strconv.Itoa(i)
		}
		created := tv.AdminChannel{Channel: in, Rule: rule, CollectionIDs: draft.CollectionIDs}
		f.channels = append(f.channels, created)
		out[i].AdminChannel = created
		f.writes = append(f.writes, "create channel "+in.Name)
	}
	return out, nil
}

func (f *fakeAdminTV) DuplicateAdminTVChannel(_ context.Context, id, name, number string) (tv.ChannelDraftResult, error) {
	source, err := f.channel(id)
	if err != nil {
		return tv.ChannelDraftResult{}, err
	}
	created := *source
	created.ID, created.Enabled, created.Number = "ch-copy", false, number
	if created.Name = name; name == "" {
		created.Name = source.Name + " (copy)"
	}
	if number == "" {
		created.Number = "6"
	}
	f.channels = append(f.channels, created)
	f.writes = append(f.writes, "duplicate channel "+id)
	return tv.ChannelDraftResult{ChannelWrite: tv.ChannelWrite{AdminChannel: created}, Number: created.Number}, nil
}

func (f *fakeAdminTV) ReplaceAdminTVChannelCollections(_ context.Context, channelID string, collectionIDs []string) (tv.AdminChannel, error) {
	stored, err := f.channel(channelID)
	if err != nil {
		return tv.AdminChannel{}, err
	}
	for _, id := range collectionIDs {
		if _, err := f.collection(id); err != nil {
			return tv.AdminChannel{}, &tv.FieldError{Field: "collection_ids", Detail: "names a collection that does not exist"}
		}
	}
	stored.CollectionIDs = collectionIDs
	f.writes = append(f.writes, "replace collections "+channelID+" "+strings.Join(collectionIDs, ","))
	return *stored, nil
}

func (f *fakeAdminTV) AdminTVChannelNumbers(_ context.Context, number string) (tv.ChannelNumbers, error) {
	out := tv.ChannelNumbers{Next: "6"}
	if number == "5" {
		out.UsedBy = []tv.ChannelRef{{ID: "ch-1", Name: "One"}}
	}
	return out, nil
}

func (f *fakeAdminTV) AdminTVCollectionProfiles(_ context.Context, collectionID string) ([]tv.GrantedProfile, error) {
	if _, err := f.collection(collectionID); err != nil {
		return nil, err
	}
	return f.granted[collectionID], nil
}

func (f *fakeAdminTV) ReplaceAdminTVCollectionProfiles(_ context.Context, collectionID string, profiles []tv.ProfileRef, grantedBy int) ([]tv.GrantedProfile, error) {
	stored, err := f.collection(collectionID)
	if err != nil {
		return nil, err
	}
	var granted []tv.GrantedProfile
	for _, profile := range profiles {
		if !slices.Contains(f.profiles, strconv.Itoa(profile.UserID)+"/"+profile.ProfileID) {
			return nil, &tv.FieldError{Field: "profiles", Detail: "names a profile that does not exist"}
		}
		granted = append(granted, tv.GrantedProfile{ProfileRef: profile, UserName: "sam", ProfileName: profile.ProfileID, IsChild: profile.ProfileID == "p-child"})
	}
	f.granted[collectionID], stored.GrantedProfileCount = granted, len(granted)
	f.writes = append(f.writes, fmt.Sprintf("grant %s to %d profiles by %d", collectionID, len(profiles), grantedBy))
	return granted, nil
}

func (f *fakeAdminTV) UpdateAdminTVChannels(_ context.Context, edits []tv.Channel) ([]tv.ChannelWrite, error) {
	// Every edit is checked before any is applied.
	for i, edit := range edits {
		if err := tv.ValidateChannel(edit); err != nil {
			return nil, &tv.BatchError{Index: i, Err: err}
		}
		stored, err := f.channel(edit.ID)
		if err != nil {
			return nil, &tv.BatchError{Index: i, Err: err}
		}
		f.raced(&stored.Revision)
		if stored.Revision != edit.Revision {
			return nil, &tv.BatchError{Index: i, Err: tv.ErrStaleRevision}
		}
	}
	out := make([]tv.ChannelWrite, len(edits))
	for i, edit := range edits {
		stored, _ := f.channel(edit.ID)
		turnedOn := edit.Enabled && !stored.Enabled
		edit.Revision++
		stored.Channel = edit
		out[i].AdminChannel = *stored
		if turnedOn {
			out[i].Warnings = f.warnings
		}
		f.writes = append(f.writes, "update channel "+edit.ID)
	}
	return out, nil
}

// fakeRuleContent is what the service would store for edit, of either shape.
func fakeRuleContent(edit tv.RuleEdit) (json.RawMessage, error) {
	if edit.Content != nil {
		content, err := tv.NormalizeContent(*edit.Content)
		if err != nil {
			return nil, err
		}
		if content.IsEmpty() {
			return nil, &tv.FieldError{Field: "sources", Detail: "a channel must select something"}
		}
		return tv.MarshalContent(content), nil
	}
	if edit.Selector.IsEmpty() {
		return nil, &tv.FieldError{Field: "selector", Detail: "must set at least one field"}
	}
	raw, _ := json.Marshal(edit.Selector)
	return raw, nil
}

func (f *fakeAdminTV) PreviewAdminTVScheduleRule(_ context.Context, edit tv.RuleEdit, opts tv.PreviewOptions) (tv.RulePreview, error) {
	if f.busy {
		return tv.RulePreview{}, tv.ErrBusy
	}
	raw, err := fakeRuleContent(edit)
	if err != nil {
		return tv.RulePreview{}, err
	}
	f.writes = append(f.writes, "preview "+string(raw)+" seeded "+strconv.FormatBool(edit.Seed != nil))
	if opts.CountOnly {
		return tv.RulePreview{CountOnly: true, Titles: 3, Movies: 2, Series: 1, From: fakeTVTime, To: fakeTVTime.Add(tv.PreviewWindow)}, nil
	}
	entry := func(startMinute, minutes int, title, subtitle string, season, episode *int) tv.PreviewEntry {
		start := fakeTVTime.Add(time.Duration(startMinute) * time.Minute)
		return tv.PreviewEntry{StartAt: start, EndAt: start.Add(time.Duration(minutes) * time.Minute), FileID: 1,
			ItemID: "item-" + title, Title: title, Subtitle: subtitle, SeasonNumber: season, EpisodeNumber: episode,
			Year: 1995, Rating: "R", Episode: season != nil}
	}
	out := tv.RulePreview{Candidates: 2, Titles: 2, Movies: 1, Series: 1, Episodes: 1, Runtime: 117 * time.Minute,
		From: fakeTVTime, To: fakeTVTime.Add(tv.PreviewWindow), Entries: []tv.PreviewEntry{
			entry(-10, 95, "Heat", "", nil, nil), entry(85, 22, "Cheers", "Pilot", new(1), new(1)),
		}}
	if opts.GuideMinimum > 0 {
		start := fakeTVTime.Add(107 * time.Minute)
		out.Entries = append(out.Entries, tv.PreviewEntry{StartAt: start, EndAt: start.Add(opts.GuideMinimum), Programs: 3})
	}
	return out, nil
}

func (f *fakeAdminTV) DeleteAdminTVChannel(_ context.Context, id string, revision int64) error {
	stored, err := f.channel(id)
	if err != nil {
		return err
	}
	if f.raced(&stored.Revision); stored.Revision != revision {
		return tv.ErrStaleRevision
	}
	f.channels = slices.DeleteFunc(f.channels, func(c tv.AdminChannel) bool { return c.ID == id })
	f.writes = append(f.writes, "delete channel "+id)
	return nil
}

// SetAdminTVChannelLogo records the upload's size and gives the channel a
// logo, as the handler does: under a key of the channel's own, at a new
// revision.
func (f *fakeAdminTV) SetAdminTVChannelLogo(_ context.Context, id string, revision int64, data []byte) (tv.AdminChannel, error) {
	if f.logoErr != nil {
		return tv.AdminChannel{}, f.logoErr
	}
	return f.logo(id, revision, "tv-channel-images/"+id+"/logo/original.r1.webp", "/api/v2/artwork/tv-channel-images/"+id+"/logo/w300.r1.webp?exp=1&sig=s",
		fmt.Sprintf("put logo %s %d bytes", id, len(data)))
}

func (f *fakeAdminTV) DeleteAdminTVChannelLogo(_ context.Context, id string, revision int64) (tv.AdminChannel, error) {
	return f.logo(id, revision, "", "", "delete logo "+id)
}

func (f *fakeAdminTV) SetAdminTVChannelOnScreenLogo(_ context.Context, id string, revision int64, _ []byte) (tv.AdminChannel, error) {
	return f.onScreenLogo(id, revision, "/api/v2/artwork/tv-channel-images/"+id+"/on-screen/w500.r1.webp?exp=1&sig=s", "put on-screen logo "+id)
}

func (f *fakeAdminTV) DeleteAdminTVChannelOnScreenLogo(_ context.Context, id string, revision int64) (tv.AdminChannel, error) {
	return f.onScreenLogo(id, revision, "", "delete on-screen logo "+id)
}

func (f *fakeAdminTV) onScreenLogo(id string, revision int64, url, write string) (tv.AdminChannel, error) {
	stored, err := f.channel(id)
	if err != nil {
		return tv.AdminChannel{}, err
	}
	kept, logo := stored.ArtworkRef, stored.LogoURL
	out, err := f.logo(id, revision, kept, logo, write)
	if err != nil {
		return out, err
	}
	stored.OnScreenLogoURL, out.OnScreenLogoURL = url, url
	return out, nil
}

func (f *fakeAdminTV) logo(id string, revision int64, ref, url, write string) (tv.AdminChannel, error) {
	stored, err := f.channel(id)
	if err != nil {
		return tv.AdminChannel{}, err
	}
	if f.raced(&stored.Revision); stored.Revision != revision {
		return tv.AdminChannel{}, tv.ErrStaleRevision
	}
	stored.ArtworkRef, stored.LogoURL = ref, url
	stored.Revision++
	f.writes = append(f.writes, write)
	return *stored, nil
}

func (f *fakeAdminTV) PutAdminTVScheduleRule(_ context.Context, channelID string, revision int64, edit tv.RuleEdit) (tv.AdminChannel, []tv.ScheduleWarning, error) {
	stored, err := f.channel(channelID)
	if err != nil {
		return tv.AdminChannel{}, nil, err
	}
	if f.raced(&stored.Revision); stored.Revision != revision {
		return tv.AdminChannel{}, nil, tv.ErrStaleRevision
	}
	raw, err := fakeRuleContent(edit)
	if err != nil {
		return tv.AdminChannel{}, nil, err
	}
	rule := tv.Rule{ChannelID: channelID, Selector: raw, Ordering: edit.Ordering, Seed: 7, AnchorAt: fakeTVTime, Revision: 1}
	if edit.Seed != nil {
		rule.Seed = *edit.Seed
	}
	if edit.AnchorAt != nil {
		rule.AnchorAt = *edit.AnchorAt
	}
	stored.Rule, stored.Revision = &rule, stored.Revision+1
	write := "put rule " + channelID + " " + string(raw)
	if edit.ReplaceProgramID != "" {
		write += fmt.Sprintf(" replacing %s by %d", edit.ReplaceProgramID, edit.ActorID)
	}
	f.writes = append(f.writes, write)
	return *stored, f.warnings, nil
}

func (f *fakeAdminTV) AdminTVChannelOnAir(_ context.Context, channelID string) (tv.ChannelOnAir, error) {
	if _, err := f.channel(channelID); err != nil {
		return tv.ChannelOnAir{}, err
	}
	return tv.ChannelOnAir{Program: &tv.Program{ID: "prog-1", Title: "The Long Voyage", StartAt: fakeTVTime, EndAt: fakeTVTime.Add(time.Hour)}, Viewers: 3}, nil
}

func (f *fakeAdminTV) ListAdminTVCollections(_ context.Context, after *tv.CollectionPageKey, limit int, summary bool) ([]tv.AdminCollection, bool, error) {
	from := 0
	if after != nil {
		from = slices.IndexFunc(f.collections, func(c tv.AdminCollection) bool { return c.ID == after.ID }) + 1
	}
	page := slices.Clone(f.collections[from:min(from+limit, len(f.collections))])
	if summary {
		for i := range page {
			page[i].ChannelIDs = nil
		}
	}
	return page, from+len(page) < len(f.collections), nil
}

func (f *fakeAdminTV) AdminTVCollectionOrder(context.Context) ([]string, error) {
	ids := make([]string, len(f.collections))
	for i, c := range f.collections {
		ids[i] = c.ID
	}
	return ids, nil
}

func (f *fakeAdminTV) ReplaceAdminTVCollectionOrder(_ context.Context, _ []string, ids []string) error {
	f.writes = append(f.writes, "order")
	ordered := make([]tv.AdminCollection, len(ids))
	for i, id := range ids {
		c, err := f.collection(id)
		if err != nil {
			return err
		}
		ordered[i] = *c
	}
	f.collections = ordered
	return nil
}

func (f *fakeAdminTV) GetAdminTVCollection(_ context.Context, id string) (tv.AdminCollection, error) {
	collection, err := f.collection(id)
	if err != nil {
		return tv.AdminCollection{}, err
	}
	return *collection, nil
}

func (f *fakeAdminTV) CreateAdminTVCollection(_ context.Context, in tv.Collection) (tv.AdminCollection, error) {
	if err := tv.ValidateCollection(in); err != nil {
		return tv.AdminCollection{}, err
	}
	in.ID, in.Revision, in.CreatedAt, in.UpdatedAt = "col-new", 1, fakeTVTime, fakeTVTime
	created := tv.AdminCollection{Collection: in}
	for _, group := range in.Groups {
		created.SyncedGroups = append(created.SyncedGroups, tv.AdminCollectionGroup{CollectionGroup: group, State: tv.FollowFollowing})
	}
	f.collections = append(f.collections, created)
	f.writes = append(f.writes, "create collection "+in.Name)
	return created, nil
}

func (f *fakeAdminTV) CreateAdminTVCollectionFromGroup(ctx context.Context, in tv.Collection, sourceID, group string) (tv.AdminCollection, error) {
	created, err := f.CreateAdminTVCollection(ctx, in)
	if err != nil {
		return created, err
	}
	f.writes[len(f.writes)-1] += " from " + sourceID + "/" + group
	return created, nil
}

func (f *fakeAdminTV) ReplaceAdminTVCollectionContents(_ context.Context, id string, revision int64, contents tv.CollectionContents) (tv.AdminCollection, error) {
	stored, err := f.collection(id)
	if err != nil {
		return tv.AdminCollection{}, err
	}
	if f.raced(&stored.Revision); stored.Revision != revision {
		return tv.AdminCollection{}, tv.ErrStaleRevision
	}
	stored.ChannelIDs, stored.Groups, stored.LeftOut, stored.SyncedGroups = contents.ChannelIDs, contents.Groups, contents.LeftOut, nil
	stored.ChannelCount = len(contents.ChannelIDs)
	for _, group := range contents.Groups {
		stored.SyncedGroups = append(stored.SyncedGroups, tv.AdminCollectionGroup{CollectionGroup: group, State: tv.FollowFollowing, Channels: 18, LeftOut: len(contents.LeftOut)})
		stored.ChannelCount += 18
	}
	stored.Revision++
	f.writes = append(f.writes, "replace contents of "+id)
	return *stored, nil
}

func (f *fakeAdminTV) UnfollowAdminTVCollection(_ context.Context, id string, revision int64) (tv.AdminCollection, error) {
	stored, err := f.collection(id)
	if err != nil {
		return tv.AdminCollection{}, err
	}
	if f.raced(&stored.Revision); stored.Revision != revision {
		return tv.AdminCollection{}, tv.ErrStaleRevision
	}
	if !stored.Follows() {
		return tv.AdminCollection{}, tv.ErrCollectionNotLinked
	}
	if stored.Groups[0].Group == "Everything" {
		return tv.AdminCollection{}, tv.ErrLinkedGroupTooLarge
	}
	stored.Groups, stored.SyncedGroups, stored.LeftOut, stored.Revision = nil, nil, nil, stored.Revision+1
	f.writes = append(f.writes, "unfollow collection "+id)
	return *stored, nil
}

func (f *fakeAdminTV) UpdateAdminTVCollection(_ context.Context, in tv.Collection) (tv.AdminCollection, error) {
	stored, err := f.collection(in.ID)
	if err != nil {
		return tv.AdminCollection{}, err
	}
	if f.raced(&stored.Revision); stored.Revision != in.Revision {
		return tv.AdminCollection{}, tv.ErrStaleRevision
	}
	in.Revision++
	stored.Collection = in
	f.writes = append(f.writes, "update collection "+in.ID)
	return *stored, nil
}

func (f *fakeAdminTV) DeleteAdminTVCollection(_ context.Context, id string, revision int64) error {
	stored, err := f.collection(id)
	if err != nil {
		return err
	}
	if f.raced(&stored.Revision); stored.Revision != revision {
		return tv.ErrStaleRevision
	}
	f.collections = slices.DeleteFunc(f.collections, func(c tv.AdminCollection) bool { return c.ID == id })
	f.writes = append(f.writes, "delete collection "+id)
	return nil
}

func (f *fakeAdminTV) ReplaceAdminTVCollectionChannels(_ context.Context, id string, revision int64, channelIDs []string) (tv.AdminCollection, error) {
	stored, err := f.collection(id)
	if err != nil {
		return tv.AdminCollection{}, err
	}
	if f.raced(&stored.Revision); stored.Revision != revision {
		return tv.AdminCollection{}, tv.ErrStaleRevision
	}
	for _, channelID := range channelIDs {
		if _, err := f.channel(channelID); err != nil {
			return tv.AdminCollection{}, &tv.FieldError{Field: "channel_ids", Detail: "names a channel twice or one that does not exist"}
		}
	}
	stored.ChannelIDs, stored.ChannelCount, stored.Revision = channelIDs, len(channelIDs), stored.Revision+1
	f.writes = append(f.writes, "replace channels "+id+" "+strings.Join(channelIDs, ","))
	return *stored, nil
}

// adminTVTestHandler serves the admin TV routes from lineup on a server
// whose TV channels are turned off, the state an administrator authors in.
func adminTVTestHandler(t *testing.T, lineup *fakeAdminTV) http.Handler {
	t.Helper()
	deps := fixtureDeps()
	deps.AdminTV = lineup
	return newTestHandler(t, deps)
}

const adminTV = Prefix + "/admin/tv"

// adminTVOperations are the operations that author the lineup: everything
// under /api/v2/admin/tv.
func adminTVOperations() []Declared {
	var out []Declared
	for _, op := range DeclaredOperations() {
		if strings.HasPrefix(op.Path, adminTV+"/") {
			out = append(out, op)
		}
	}
	return out
}

// adminTVPath fills an admin TV operation's path with ids of the fake lineup.
func adminTVPath(op Declared) string {
	return strings.NewReplacer("{channel_id}", "ch-1", "{collection_id}", "col-1", "{user_id}", "7", "{profile_id}", "p-child",
		"{source_id}", "source-1", "{guide_source_id}", "guide-1", "{job_id}", "job-1", "{ingest_id}", "ingest-1").Replace(op.Path)
}

// adminTVTag reads the validator a route answered.
func adminTVTag(t *testing.T, rec *httptest.ResponseRecorder) string {
	t.Helper()
	tag := rec.Header().Get("ETag")
	if rec.Code >= 300 || tag == "" {
		t.Fatalf("no validator: %d %s", rec.Code, rec.Body.String())
	}
	return tag
}

// TestAdminTVRoutesRefuseNonAdministrators walks every operation that
// authors the lineup: an account that is not an administrator is refused, and
// the lineup is neither read nor written. A later admin TV route declared
// with a weaker class fails here.
func TestAdminTVRoutesRefuseNonAdministrators(t *testing.T) {
	lineup := newFakeAdminTV()
	before, _ := json.Marshal(lineup.channels)
	h := adminTVTestHandler(t, lineup)
	walked := 0
	for _, op := range adminTVOperations() {
		walked++
		if op.Class != ClassActingAdmin {
			t.Errorf("%s is class %s, want %s", op.OperationID, op.Class, ClassActingAdmin)
		}
		path := adminTVPath(op)
		body := ""
		if op.Method != http.MethodGet && op.Method != http.MethodDelete {
			body = "{}"
		}
		for name, headers := range map[string]map[string]string{
			"member":         with(with(bearer(memberToken), "X-Profile-Id", "p-owner"), "If-Match", "*"),
			"no credentials": {"If-Match": "*"},
		} {
			rec := do(t, h, op.Method, path, body, headers)
			if rec.Code != http.StatusForbidden && rec.Code != http.StatusUnauthorized {
				t.Errorf("%s as %s: status %d %s; want refused", op.OperationID, name, rec.Code, rec.Body.String())
			}
		}
	}
	// An operation removed from the declaration table would otherwise
	// also disappear from this check. Includes source group lookup.
	if walked != 77 {
		t.Errorf("walked %d admin TV operations, want 77", walked)
	}
	if after, _ := json.Marshal(lineup.channels); string(after) != string(before) || len(lineup.writes) != 0 {
		t.Errorf("a refused request reached the lineup: writes %q", lineup.writes)
	}
}

// TestAdminTVAuthoringWorksWhileTVIsOff pins that the admin routes are not
// behind the capability gate: with TV channels turned off, which is how a
// server starts, an administrator creates a channel, gives it a rule, groups
// it and grants the group, while a viewer route answers capability_disabled.
func TestAdminTVAuthoringWorksWhileTVIsOff(t *testing.T) {
	lineup := newFakeAdminTV()
	h := adminTVTestHandler(t, lineup)
	requireProblem(t, do(t, h, http.MethodGet, Prefix+"/tv/channels", "", tvTestViewer), TypeCapabilityDisabled)

	star := with(actingRequestAdmin, "If-Match", "*")
	for _, c := range []struct {
		method, path, body string
		headers            map[string]string
		status             int
	}{
		{http.MethodGet, adminTV + "/channels", "", actingRequestAdmin, http.StatusOK},
		{http.MethodPost, adminTV + "/channels", `{"name":"News"}`, actingRequestAdmin, http.StatusCreated},
		{http.MethodPut, adminTV + "/channels/ch-new/schedule-rule", `{"selector":{"genres":["News"]},"ordering":"added"}`, star, http.StatusOK},
		{http.MethodPatch, adminTV + "/channels/ch-new", `{"number":"9"}`, star, http.StatusOK},
		{http.MethodPost, adminTV + "/schedule-rule-preview", `{"selector":{"genres":["News"]},"ordering":"added"}`, actingRequestAdmin, http.StatusOK},
		{http.MethodPost, adminTV + "/collections", `{"name":"Grown-ups"}`, actingRequestAdmin, http.StatusCreated},
		{http.MethodPut, adminTV + "/collections/col-new/channels", `{"channel_ids":["ch-new"]}`, star, http.StatusOK},
		{http.MethodPut, adminTV + "/collections/col-new/profiles", `{"profiles":[{"user_id":"7","profile_id":"p-child"}]}`, actingRequestAdmin, http.StatusOK},
	} {
		if rec := do(t, h, c.method, c.path, c.body, c.headers); rec.Code != c.status {
			t.Fatalf("%s %s with TV channels off: %d %s; want %d", c.method, c.path, rec.Code, rec.Body.String(), c.status)
		}
	}
	want := []string{"create channel News", `put rule ch-new {"genres":["News"]}`, "update channel ch-new",
		`preview {"genres":["News"]} seeded false`, "create collection Grown-ups", "replace channels col-new ch-new", "grant col-new to 1 profiles by 2"}
	if !slices.Equal(lineup.writes, want) {
		t.Errorf("writes = %q\nwant     %q", lineup.writes, want)
	}
}

// TestAdminTVWritesNeedTheCurrentValidator pins optimistic concurrency on
// every guarded admin TV write: no If-Match is 428, a validator the row no
// longer has is 412 carrying the current one and changes nothing, and the
// current validator applies the write.
func TestAdminTVWritesNeedTheCurrentValidator(t *testing.T) {
	for _, c := range []struct {
		name, read, method, path, body string
	}{
		{"update channel", adminTV + "/channels/ch-2", http.MethodPatch, adminTV + "/channels/ch-2", `{"name":"Films"}`},
		{"delete channel", adminTV + "/channels/ch-2", http.MethodDelete, adminTV + "/channels/ch-2", ""},
		{"put rule", adminTV + "/channels/ch-2", http.MethodPut, adminTV + "/channels/ch-2/schedule-rule", `{"selector":{"library_ids":["3"]},"ordering":"aired"}`},
		{"update collection", adminTV + "/collections/col-1", http.MethodPatch, adminTV + "/collections/col-1", `{"sort_order":5}`},
		{"delete collection", adminTV + "/collections/col-1", http.MethodDelete, adminTV + "/collections/col-1", ""},
		{"replace channels", adminTV + "/collections/col-1", http.MethodPut, adminTV + "/collections/col-1/channels", `{"channel_ids":["ch-3"]}`},
	} {
		t.Run(c.name, func(t *testing.T) {
			lineup := newFakeAdminTV()
			h := adminTVTestHandler(t, lineup)
			current := adminTVTag(t, do(t, h, http.MethodGet, c.read, "", actingRequestAdmin))

			requireProblem(t, do(t, h, c.method, c.path, c.body, actingRequestAdmin), TypePreconditionRequired)
			stale := do(t, h, c.method, c.path, c.body, with(actingRequestAdmin, "If-Match", `"0123456789abcdef01234567.zz"`))
			requireProblem(t, stale, TypePreconditionFailed)
			if got := stale.Header().Get("ETag"); got != current {
				t.Errorf("412 carries validator %q, want the current %q", got, current)
			}
			if len(lineup.writes) != 0 {
				t.Fatalf("a refused write reached the store: %q", lineup.writes)
			}

			rec := do(t, h, c.method, c.path, c.body, with(actingRequestAdmin, "If-Match", current))
			if rec.Code >= 300 || len(lineup.writes) != 1 {
				t.Fatalf("with the current validator: %d %s, writes %q; want applied once", rec.Code, rec.Body.String(), lineup.writes)
			}
			// The validator a write answers is the row's new one: the one
			// just used no longer applies.
			if c.method != http.MethodDelete && rec.Header().Get("ETag") == current {
				t.Errorf("the write answered the validator it was sent, %q", current)
			}
		})
	}
}

// TestAdminTVWriteThatLosesARace pins what a guarded write answers when
// another administrator's write lands between the route's read and its own:
// with an exact validator, 412 carrying the row's new validator and nothing
// written; with `If-Match: *`, which asks for an overwrite, the write is
// made against the latest row.
func TestAdminTVWriteThatLosesARace(t *testing.T) {
	lineup := newFakeAdminTV()
	h := adminTVTestHandler(t, lineup)
	path := adminTV + "/channels/ch-2"
	current := adminTVTag(t, do(t, h, http.MethodGet, path, "", actingRequestAdmin))

	lineup.races = 1
	lost := do(t, h, http.MethodPatch, path, `{"name":"Films"}`, with(actingRequestAdmin, "If-Match", current))
	requireProblem(t, lost, TypePreconditionFailed)
	latest := adminTVTag(t, do(t, h, http.MethodGet, path, "", actingRequestAdmin))
	if got := lost.Header().Get("ETag"); got != latest || latest == current || len(lineup.writes) != 0 {
		t.Fatalf("lost race: 412 validator %q, latest %q, was %q, writes %q", got, latest, current, lineup.writes)
	}

	lineup.races = 1
	if rec := do(t, h, http.MethodPatch, path, `{"name":"Films"}`, with(actingRequestAdmin, "If-Match", "*")); rec.Code != http.StatusOK {
		t.Fatalf("overwrite through a race: %d %s", rec.Code, rec.Body.String())
	}
	if channel, _ := lineup.channel("ch-2"); channel.Name != "Films" {
		t.Errorf("overwrite did not land: name %q", channel.Name)
	}

	// An overwrite is tried against the latest row three times and no more:
	// a row that every attempt finds changed answers 412, not a request
	// that never ends.
	lineup.races, lineup.writes = 10, nil
	requireProblem(t, do(t, h, http.MethodPatch, path, `{"name":"Cinema"}`, with(actingRequestAdmin, "If-Match", "*")), TypePreconditionFailed)
	if tried := 10 - lineup.races; tried != adminTVWriteAttempts || len(lineup.writes) != 0 {
		t.Fatalf("an overwrite that keeps losing was tried %d times with writes %q, want %d tries and none", tried, lineup.writes, adminTVWriteAttempts)
	}
}

// TestAdminTVChannelPatch pins what a channel edit changes: members it
// carries, an explicit null clearing the three optional ones, everything
// else kept; and that null is refused for a member that cannot be cleared.
func TestAdminTVChannelPatch(t *testing.T) {
	lineup := newFakeAdminTV()
	h := adminTVTestHandler(t, lineup)
	star := with(actingRequestAdmin, "If-Match", "*")

	rec := do(t, h, http.MethodPatch, adminTV+"/channels/ch-1", `{"number":null,"callsign":"CMDY","tags":["funny"],"enabled":false}`, star)
	var got AdminTVChannel
	decodeBody(t, rec.Body, &got)
	if rec.Code != http.StatusOK || got.Number != "" || got.Callsign != "CMDY" || got.Name != "Comedy" || got.Enabled ||
		!slices.Equal(got.Tags, []string{"funny"}) || got.ScheduleRule == nil || got.ScheduleRule.Selector.LibraryIDs[0] != "3" {
		t.Fatalf("patched channel = %d %s", rec.Code, rec.Body.String())
	}

	writes := len(lineup.writes)
	for body, location := range map[string]string{
		`{"name":null}`:                  "body.name",
		`{"enabled":null}`:               "body.enabled",
		`{"name":"  padded "}`:           "body.name",
		`{"tags":["a","a"]}`:             "body.tags",
		`{"number":"12345678901234567"}`: "body.number",
	} {
		problem := requireProblem(t, do(t, h, http.MethodPatch, adminTV+"/channels/ch-1", body, star), TypeValidationFailed)
		if len(problem.Errors) == 0 || !strings.HasPrefix(problem.Errors[0].Location, location) {
			t.Errorf("%s: errors %+v, want one at %s", body, problem.Errors, location)
		}
	}
	if len(lineup.writes) != writes {
		t.Errorf("a refused edit reached the store: %q", lineup.writes[writes:])
	}
	requireProblem(t, do(t, h, http.MethodPatch, adminTV+"/channels/ch-404", `{"name":"x"}`, star), TypeNotFound)
}

// TestAdminTVBulkEdit pins the bulk edit at the route: each item is judged
// by the validator it carries, and one item that is stale, unknown, repeated
// or invalid refuses the request, naming the item, before anything is
// written.
func TestAdminTVBulkEdit(t *testing.T) {
	lineup := newFakeAdminTV()
	h := adminTVTestHandler(t, lineup)
	tag := func(id string) string {
		return adminTVTag(t, do(t, h, http.MethodGet, adminTV+"/channels/"+id, "", actingRequestAdmin))
	}
	item := func(id, etag, patch string) string {
		raw, _ := json.Marshal(map[string]string{"id": id, "etag": etag})
		return strings.TrimSuffix(string(raw), "}") + "," + patch + "}"
	}
	bulk := func(items ...string) *httptest.ResponseRecorder {
		return do(t, h, http.MethodPatch, adminTV+"/channels/bulk", `{"items":[`+strings.Join(items, ",")+`]}`, actingRequestAdmin)
	}
	one, two := tag("ch-1"), tag("ch-2")

	for name, c := range map[string]struct {
		items    []string
		want     ProblemType
		location string
	}{
		"stale validator": {[]string{item("ch-1", one, `"enabled":false`), item("ch-2", one, `"enabled":false`)}, TypePreconditionFailed, "body.items[1].etag"},
		"wildcard":        {[]string{item("ch-1", "*", `"enabled":false`)}, TypePreconditionFailed, "body.items[0].etag"},
		"unknown channel": {[]string{item("ch-1", one, `"enabled":false`), item("ch-404", two, `"enabled":false`)}, TypeNotFound, "body.items[1].id"},
		"repeated":        {[]string{item("ch-1", one, `"enabled":false`), item("ch-1", one, `"name":"x"`)}, TypeValidationFailed, "body.items[1].id"},
		"invalid member":  {[]string{item("ch-1", one, `"enabled":false`), item("ch-2", two, `"name":" x"`)}, TypeValidationFailed, "body.items[1].name"},
		"null member":     {[]string{item("ch-1", one, `"enabled":false`), item("ch-2", two, `"name":null`)}, TypeValidationFailed, "body.items[1].name"},
	} {
		problem := requireProblem(t, bulk(c.items...), c.want)
		if len(problem.Errors) != 1 || problem.Errors[0].Location != c.location {
			t.Errorf("%s: errors %+v, want one at %s", name, problem.Errors, c.location)
		}
	}
	if len(lineup.writes) != 0 {
		t.Fatalf("a refused bulk edit reached the store: %q", lineup.writes)
	}

	rec := bulk(item("ch-2", two, `"number":null`), item("ch-1", one, `"enabled":false`))
	var got Collection[AdminTVChannel]
	decodeBody(t, rec.Body, &got)
	if rec.Code != http.StatusOK || len(got.Items) != 2 || got.Items[0].ID != "ch-2" || got.Items[0].Number != "" ||
		got.Items[1].ID != "ch-1" || got.Items[1].Enabled || got.Items[1].ETag == one {
		t.Fatalf("bulk edit = %d %s", rec.Code, rec.Body.String())
	}
	items := make([]string, 201)
	for i := range items {
		items[i] = item("ch-"+strconv.Itoa(i), one, `"enabled":false`)
	}
	requireProblem(t, bulk(items...), TypeValidationFailed)
}

// TestAdminTVScheduleRuleBody pins what the rule route passes on and
// refuses: library ids cross as strings and must be positive integers, an
// unknown selector member or ordering is refused before the service runs,
// and the service's warnings are reported with the stored rule.
func TestAdminTVScheduleRuleBody(t *testing.T) {
	lineup := newFakeAdminTV()
	lineup.warnings = []tv.ScheduleWarning{tv.WarningSelectorMatchesNothing}
	h := adminTVTestHandler(t, lineup)
	star := with(actingRequestAdmin, "If-Match", "*")
	put := func(body string) *httptest.ResponseRecorder {
		return do(t, h, http.MethodPut, adminTV+"/channels/ch-2/schedule-rule", body, star)
	}

	rec := put(`{"selector":{"library_ids":["3","4"],"series_id":"series-9"},"ordering":"aired","seed":11,"anchor_at":"2026-01-01T00:00:00Z"}`)
	var got AdminTVScheduleRuleResult
	decodeBody(t, rec.Body, &got)
	rule := got.Channel.ScheduleRule
	if rec.Code != http.StatusOK || !slices.Equal(got.Warnings, []string{"selector_matches_nothing"}) || rule == nil ||
		!slices.Equal(rule.Selector.LibraryIDs, []ID{"3", "4"}) || rule.Selector.SeriesID != "series-9" || rule.Ordering != "oldest_first" ||
		rule.Seed != 11 || !rule.AnchorAt.Equal(time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)) || rec.Header().Get("ETag") != got.Channel.ETag {
		t.Fatalf("rule write = %d %s", rec.Code, rec.Body.String())
	}
	if want := `put rule ch-2 {"library_ids":[3,4],"series_id":"series-9"}`; !slices.Equal(lineup.writes, []string{want}) {
		t.Fatalf("the service was given %q, want %q", lineup.writes, want)
	}
	lineup.writes = nil
	put(`{"selector":{"series_id":"series-9"},"ordering":"aired","replace_program_id":"prog-1"}`)
	if want := `put rule ch-2 {"series_id":"series-9"} replacing prog-1 by 2`; !slices.Equal(lineup.writes, []string{want}) {
		t.Fatalf("replacing what is on, the service was given %q, want %q", lineup.writes, want)
	}

	for name, body := range map[string]string{
		"unknown selector member": `{"selector":{"studio":"x"},"ordering":"aired"}`,
		"library id not a number": `{"selector":{"library_ids":["three"]},"ordering":"aired"}`,
		"library id zero":         `{"selector":{"library_ids":["0"]},"ordering":"aired"}`,
		"null selector member":    `{"selector":{"genres":null,"series_id":"series-9"},"ordering":"aired"}`,
		"unknown ordering":        `{"selector":{"genres":["x"]},"ordering":"random"}`,
		"no ordering":             `{"selector":{"genres":["x"]}}`,
		"negative seed":           `{"selector":{"genres":["x"]},"ordering":"aired","seed":-1}`,
		"seed past 2^53":          `{"selector":{"genres":["x"]},"ordering":"aired","seed":9007199254740992}`,
		"empty selector":          `{"selector":{},"ordering":"aired"}`,
	} {
		if rec := put(body); rec.Code != http.StatusUnprocessableEntity {
			t.Errorf("%s: %d %s; want 422", name, rec.Code, rec.Body.String())
		}
	}
	if len(lineup.writes) != 1 {
		t.Errorf("a refused rule reached the store: %q", lineup.writes[1:])
	}
	// The stored selector is also read as sources and a filter.
	if rule.Sources.Match != "any" || !slices.Equal(rule.Sources.SeriesIDs, []ID{"series-9"}) || len(rule.Sources.LibraryCollectionIDs) != 0 ||
		!slices.Equal(rule.Filter.LibraryIDs, []ID{"3", "4"}) || rule.Filter.MediaScope != "video" || rule.Filter.Groups == nil {
		t.Fatalf("a stored selector read as sources and filter = %+v / %+v", rule.Sources, rule.Filter)
	}

}

// TestAdminTVScheduleRuleOfSourcesAndFilter pins a rule write in the shape of
// sources and a filter: it is stored as content and read back, and what it
// may not hold is refused at the member.
func TestAdminTVScheduleRuleOfSourcesAndFilter(t *testing.T) {
	lineup := newFakeAdminTV()
	h := adminTVTestHandler(t, lineup)
	put := func(body string) *httptest.ResponseRecorder {
		return do(t, h, http.MethodPut, adminTV+"/channels/ch-2/schedule-rule", body, with(actingRequestAdmin, "If-Match", "*"))
	}
	var got AdminTVScheduleRuleResult
	// A rule of sources and a filter is stored as content and read back.
	rec := put(`{"sources":{"library_collection_ids":["col-1","col-2"]},` +
		`"filter":{"media_scope":"movie","groups":[{"match":"any","rules":[{"field":"genre","op":"is","value":"Comedy"},{"field":"year","op":"lt","value":1990}]}]},` +
		`"ordering":"newest_first"}`)
	decodeBody(t, rec.Body, &got)
	rule := got.Channel.ScheduleRule
	if rec.Code != http.StatusOK || rule == nil || rule.Ordering != "newest_first" ||
		!slices.Equal(rule.Sources.LibraryCollectionIDs, []ID{"col-1", "col-2"}) || rule.Sources.SeriesIDs == nil || rule.Filter.MediaScope != "movie" ||
		rule.Filter.Match != "all" || len(rule.Filter.Groups) != 1 || rule.Filter.Groups[0].Match != "any" || len(rule.Filter.Groups[0].Rules) != 2 ||
		rule.Filter.Groups[0].Rules[1].Field != "year" || rule.Selector.SeriesID != "" || len(rule.Selector.LibraryIDs) != 0 {
		t.Fatalf("a content rule write = %d %s", rec.Code, rec.Body.String())
	}
	for name, tc := range map[string]struct{ body, location string }{
		"a per-viewer field":    {`{"filter":{"groups":[{"match":"all","rules":[{"field":"in_watchlist","op":"is","value":true}]}]},"ordering":"shuffle"}`, "body.filter.groups[0].rules[0].field"},
		"selector with filter":  {`{"selector":{"genres":["x"]},"filter":{"library_ids":["3"]},"ordering":"shuffle"}`, "body.selector"},
		"nothing selected":      {`{"sources":{},"ordering":"shuffle"}`, "body.sources"},
		"neither shape":         {`{"ordering":"shuffle"}`, "body.sources"},
		"an op the field lacks": {`{"filter":{"groups":[{"match":"all","rules":[{"field":"genre","op":"gt","value":"x"}]}]},"ordering":"shuffle"}`, "body.filter.groups[0].rules[0]"},
	} {
		rec := put(tc.body)
		var problem Problem
		decodeBody(t, rec.Body, &problem)
		if rec.Code != http.StatusUnprocessableEntity || len(problem.Errors) == 0 || !strings.HasPrefix(problem.Errors[0].Location, tc.location) {
			t.Errorf("%s: %d %s; want 422 at %s", name, rec.Code, rec.Body.String(), tc.location)
		}
	}
}

// TestAdminTVCollectionCreateNeedsAName pins the one member a new collection
// must carry: the body is shared with the edit, where every member is
// optional, and a creation without a name is still refused naming it.
func TestAdminTVCollectionCreateNeedsAName(t *testing.T) {
	lineup := newFakeAdminTV()
	h := adminTVTestHandler(t, lineup)
	problem := requireProblem(t, do(t, h, http.MethodPost, adminTV+"/collections", `{"sort_order":3}`, actingRequestAdmin), TypeValidationFailed)
	if len(problem.Errors) != 1 || problem.Errors[0].Location != "body.name" || len(lineup.writes) != 0 {
		t.Fatalf("creation without a name: errors %+v, writes %q", problem.Errors, lineup.writes)
	}
}

// TestAdminTVListsArePaged pins that the two admin lists are cut at limit
// and continue from the cursor, so a lineup of any size is read in bounded
// answers.
func TestAdminTVListsArePaged(t *testing.T) {
	service := newFakeAdminTV()
	service.collections = append(service.collections, tv.AdminCollection{Collection: tv.Collection{ID: "col-2", CreatedAt: fakeTVTime}})
	h := adminTVTestHandler(t, service)
	var cards Collection[AdminTVCollection]
	decodeBody(t, do(t, h, http.MethodGet, adminTV+"/collections?summary=true&limit=1", "", actingRequestAdmin).Body, &cards)
	if len(cards.Items) != 1 || cards.Items[0].ChannelCount != 2 || len(cards.Items[0].ChannelIDs) != 0 || cards.Page == nil || !cards.Page.HasMore {
		t.Fatalf("first collection summary page = %+v", cards)
	}
	requireProblem(t, do(t, h, http.MethodGet, adminTV+"/collections?cursor="+cards.Page.NextCursor, "", actingRequestAdmin), TypeInvalidCursor)

	var first, second AdminTVChannelList
	decodeBody(t, do(t, h, http.MethodGet, adminTV+"/channels?limit=2", "", actingRequestAdmin).Body, &first)
	if len(first.Items) != 2 || first.Page == nil || !first.Page.HasMore {
		t.Fatalf("first page = %+v", first)
	}
	// Every page says how many channels there are, of the moment its rows are of.
	if first.Counts != (AdminTVChannelCounts{Matching: 3, Total: 3, Enabled: 2, Available: 2}) {
		t.Errorf("first page counts = %+v; want 3 matching, 3 in all, 2 on", first.Counts)
	}
	decodeBody(t, do(t, h, http.MethodGet, adminTV+"/channels?limit=2&cursor="+first.Page.NextCursor, "", actingRequestAdmin).Body, &second)
	if len(second.Items) != 1 || second.Items[0].ID != "ch-3" || second.Page.HasMore || second.Counts != first.Counts {
		t.Fatalf("second page = %+v", second)
	}
	if rec := do(t, h, http.MethodGet, adminTV+"/channels?limit=201", "", actingRequestAdmin); rec.Code != http.StatusUnprocessableEntity {
		t.Errorf("limit 201: %d; want 422", rec.Code)
	}
	// A cursor belongs to the list that minted it,
	requireProblem(t, do(t, h, http.MethodGet, adminTV+"/collections?cursor="+first.Page.NextCursor, "", actingRequestAdmin), TypeInvalidCursor)
	// and to the filters and the sort it was minted under.
	for _, other := range []string{"&enabled=true", "&sort=name", "&q=co", "&kind=scheduled", "&has_rule=false", "&source_enabled=false", "&available=true", "&shares_number=true", "&uncollected=true", "&source_id=s", "&source_id=s&source_group=g", "&collection_id=c", "&ids=ch-1&ids=ch-2"} {
		requireProblem(t, do(t, h, http.MethodGet, adminTV+"/channels?limit=2"+other+"&cursor="+first.Page.NextCursor, "", actingRequestAdmin), TypeInvalidCursor)
	}
	// The ids a list was asked for are filters too: a cursor of one set of
	// ids continues that set, not another and not the list without ids.
	var byID AdminTVChannelList
	decodeBody(t, do(t, h, http.MethodGet, adminTV+"/channels?limit=1&ids=ch-1&ids=ch-2&ids=ch-3", "", actingRequestAdmin).Body, &byID)
	if len(byID.Items) != 1 || byID.Page == nil || !byID.Page.HasMore {
		t.Fatalf("first page by id = %+v", byID)
	}
	for _, other := range []string{"&ids=ch-1&ids=ch-2", "&ids=ch-3&ids=ch-2&ids=ch-1", ""} {
		requireProblem(t, do(t, h, http.MethodGet, adminTV+"/channels?limit=1"+other+"&cursor="+byID.Page.NextCursor, "", actingRequestAdmin), TypeInvalidCursor)
	}
	var next AdminTVChannelList
	decodeBody(t, do(t, h, http.MethodGet, adminTV+"/channels?limit=1&ids=ch-1&ids=ch-2&ids=ch-3&cursor="+byID.Page.NextCursor, "", actingRequestAdmin).Body, &next)
	if len(next.Items) != 1 || next.Items[0].ID == byID.Items[0].ID {
		t.Errorf("the page after, by the same ids = %+v", next)
	}
}

// TestAdminTVChannelListIsFilteredByTheServer pins that every filter and the
// sort reach the store exactly as sent, whatever the store then answers, and
// that a filter the store refuses names its parameter.
func TestAdminTVChannelListIsFilteredByTheServer(t *testing.T) {
	lineup := newFakeAdminTV()
	h := adminTVTestHandler(t, lineup)
	off := false
	for _, tc := range []struct {
		query string
		want  tv.AdminChannelQuery
	}{
		{"q=Late+Night", tv.AdminChannelQuery{AdminChannelFilter: tv.AdminChannelFilter{Search: "Late Night"}}},
		{"enabled=false", tv.AdminChannelQuery{AdminChannelFilter: tv.AdminChannelFilter{Enabled: &off}}},
		{"kind=live", tv.AdminChannelQuery{AdminChannelFilter: tv.AdminChannelFilter{Kind: tv.AdminChannelsLive}}},
		{"source_id=src-9", tv.AdminChannelQuery{AdminChannelFilter: tv.AdminChannelFilter{SourceID: "src-9"}}},
		{"source_id=src-9&source_group=News", tv.AdminChannelQuery{AdminChannelFilter: tv.AdminChannelFilter{SourceID: "src-9", SourceGroup: "News"}}},
		{"collection_id=col-1", tv.AdminChannelQuery{AdminChannelFilter: tv.AdminChannelFilter{CollectionID: "col-1"}}},
		{"uncollected=true", tv.AdminChannelQuery{AdminChannelFilter: tv.AdminChannelFilter{Uncollected: true}}},
		{"has_rule=false", tv.AdminChannelQuery{AdminChannelFilter: tv.AdminChannelFilter{HasRule: &off}}},
		{"available=true", tv.AdminChannelQuery{AdminChannelFilter: tv.AdminChannelFilter{Available: true}}},
		{"shares_number=true", tv.AdminChannelQuery{AdminChannelFilter: tv.AdminChannelFilter{SharesNumber: true}}},
		{"source_enabled=false", tv.AdminChannelQuery{AdminChannelFilter: tv.AdminChannelFilter{SourceEnabled: &off}}},
		{"ids=ch-1&ids=ch-3", tv.AdminChannelQuery{AdminChannelFilter: tv.AdminChannelFilter{IDs: []string{"ch-1", "ch-3"}}}},
		{"sort=-created_at", tv.AdminChannelQuery{Sort: tv.AdminChannelsNewest}},
		{"sort=number&limit=7", tv.AdminChannelQuery{Sort: tv.AdminChannelsByNumber, Limit: 7}},
		{"", tv.AdminChannelQuery{}},
	} {
		if tc.want.Sort == "" {
			tc.want.Sort = tv.AdminChannelsOldest
		}
		if tc.want.Limit == 0 {
			tc.want.Limit = DefaultLimit
		}
		if rec := do(t, h, http.MethodGet, adminTV+"/channels?"+tc.query, "", actingRequestAdmin); rec.Code != http.StatusOK {
			t.Errorf("%s: %d %s", tc.query, rec.Code, rec.Body.String())
			continue
		}
		if got := lineup.listed[len(lineup.listed)-1]; !reflect.DeepEqual(got, tc.want) {
			t.Errorf("%s: the store was asked %+v; want %+v", tc.query, got, tc.want)
		}
	}
	for _, bad := range []string{"sort=rating", "kind=tuner", "enabled=maybe", "has_rule=1", "source_enabled=1"} {
		if rec := do(t, h, http.MethodGet, adminTV+"/channels?"+bad, "", actingRequestAdmin); rec.Code != http.StatusUnprocessableEntity {
			t.Errorf("%s: %d; want 422", bad, rec.Code)
		}
	}
	refused := requireProblem(t, do(t, h, http.MethodGet, adminTV+"/channels?collection_id=col-1&uncollected=true", "", actingRequestAdmin), TypeValidationFailed)
	if len(refused.Errors) != 1 || refused.Errors[0].Location != "query.uncollected" {
		t.Errorf("refused filter names %+v; want query.uncollected", refused.Errors)
	}
}

// TestAdminTVChannelIDsAreListedByFilter pins the ids-only read: the list's
// filters reach the store as sent, the answer is the ids with the count of
// all the filter keeps, cut at the limit, and it holds no channel.
func TestAdminTVChannelIDsAreListedByFilter(t *testing.T) {
	lineup := newFakeAdminTV()
	h := adminTVTestHandler(t, lineup)
	var got AdminTVChannelIDs
	rec := do(t, h, http.MethodGet, adminTV+"/channel-ids?enabled=true&q=o", "", actingRequestAdmin)
	decodeBody(t, rec.Body, &got)
	on := true
	if rec.Code != http.StatusOK || !slices.Equal(got.IDs, []ID{"ch-1", "ch-2"}) || got.Matching != 2 ||
		!reflect.DeepEqual(lineup.idsAsked[0], tv.AdminChannelFilter{Search: "o", Enabled: &on}) {
		t.Errorf("ids of what is on = %d %+v, asked %+v", rec.Code, got, lineup.idsAsked)
	}
	if strings.Contains(rec.Body.String(), "Comedy") {
		t.Errorf("the ids read carries channels: %s", rec.Body.String())
	}
	decodeBody(t, do(t, h, http.MethodGet, adminTV+"/channel-ids?limit=1", "", actingRequestAdmin).Body, &got)
	if len(got.IDs) != 1 || got.Matching != 3 {
		t.Errorf("cut at one = %+v; want 1 id of 3", got)
	}
	decodeBody(t, do(t, h, http.MethodGet, adminTV+"/channel-ids?q=zzz", "", actingRequestAdmin).Body, &got)
	if got.IDs == nil || len(got.IDs) != 0 || got.Matching != 0 {
		t.Errorf("no match = %+v; want an empty list", got)
	}
	for _, bad := range []string{"limit=0", "limit=10001", "kind=tuner"} {
		if rec := do(t, h, http.MethodGet, adminTV+"/channel-ids?"+bad, "", actingRequestAdmin); rec.Code != http.StatusUnprocessableEntity {
			t.Errorf("%s: %d; want 422", bad, rec.Code)
		}
	}
}

// TestAdminTVChannelIDsSentEmptyKeepNothing pins the ids filter against the
// way a list widens by accident: ids that is sent with nothing in it is a
// list of no channels asked for, never "no filter", which would answer the
// whole lineup to a page that asked for the rows of an empty list.
func TestAdminTVChannelIDsSentEmptyKeepNothing(t *testing.T) {
	lineup := newFakeAdminTV()
	h := adminTVTestHandler(t, lineup)
	for _, path := range []string{
		"/channels?ids=", "/channels?ids=&enabled=true", "/channels?enabled=true&ids", "/channels?ids=ch-1&ids=&ids=ch-2",
		"/channel-ids?ids=", "/channel-ids?q=o&ids=",
	} {
		rec := do(t, h, http.MethodGet, adminTV+path, "", actingRequestAdmin)
		if rec.Code != http.StatusUnprocessableEntity {
			t.Errorf("%s: %d %s; want 422", path, rec.Code, rec.Body.String())
			continue
		}
		if refused := requireProblem(t, rec, TypeValidationFailed); len(refused.Errors) == 0 || !strings.HasPrefix(refused.Errors[0].Location, "query.ids") {
			t.Errorf("%s names %+v; want query.ids", path, refused.Errors)
		}
	}
	// More ids than a read takes are refused the same way, repeated ones counted.
	many := strings.Repeat("&ids=ch-1", tv.MaxAdminChannelIDs+1)
	for _, path := range []string{"/channels?" + many, "/channel-ids?" + many} {
		rec := do(t, h, http.MethodGet, adminTV+path, "", actingRequestAdmin)
		if rec.Code != http.StatusUnprocessableEntity {
			t.Errorf("%d ids on %s: %d; want 422", tv.MaxAdminChannelIDs+1, path[:12], rec.Code)
			continue
		}
		if refused := requireProblem(t, rec, TypeValidationFailed); len(refused.Errors) == 0 || refused.Errors[0].Location != "query.ids" {
			t.Errorf("%d ids on %s name %+v; want query.ids", tv.MaxAdminChannelIDs+1, path[:12], refused.Errors)
		}
	}
	if len(lineup.idsAsked) != 0 || len(lineup.listed) != 0 {
		t.Errorf("a refused read reached the store: %+v %+v", lineup.idsAsked, lineup.listed)
	}
	// As many as it takes are read.
	most := strings.Repeat("&ids=ch-1", tv.MaxAdminChannelIDs)
	if rec := do(t, h, http.MethodGet, adminTV+"/channels?"+most, "", actingRequestAdmin); rec.Code != http.StatusOK {
		t.Errorf("%d ids: %d %s; want 200", tv.MaxAdminChannelIDs, rec.Code, rec.Body.String())
	}
	// Left out, it is no filter; sent with ids, it is those.
	var page AdminTVChannelList
	decodeBody(t, do(t, h, http.MethodGet, adminTV+"/channels", "", actingRequestAdmin).Body, &page)
	if len(page.Items) != 3 {
		t.Errorf("no ids named lists %d channels; want all 3", len(page.Items))
	}
	decodeBody(t, do(t, h, http.MethodGet, adminTV+"/channels?ids=ch-2", "", actingRequestAdmin).Body, &page)
	if len(page.Items) != 1 || page.Items[0].ID != "ch-2" {
		t.Errorf("ids=ch-2 lists %+v; want ch-2 alone", page.Items)
	}
}

// TestAdminTVChannelCursorCarriesTheSortKey pins what a cursor holds: the
// last row's creation time, number, name and id, which is what every order
// continues from, and two spellings of one search share it.
func TestAdminTVChannelCursorCarriesTheSortKey(t *testing.T) {
	lineup := newFakeAdminTV()
	h := adminTVTestHandler(t, lineup)
	var first AdminTVChannelList
	decodeBody(t, do(t, h, http.MethodGet, adminTV+"/channels?limit=1&sort=number&q=o", "", actingRequestAdmin).Body, &first)
	if len(first.Items) != 1 || first.Items[0].ID != "ch-1" || first.Page == nil || first.Page.NextCursor == "" {
		t.Fatalf("first page = %+v", first)
	}
	// The same search with spaces about it is the same list.
	if rec := do(t, h, http.MethodGet, adminTV+"/channels?limit=1&sort=number&q=%20o%20&cursor="+first.Page.NextCursor, "", actingRequestAdmin); rec.Code != http.StatusOK {
		t.Fatalf("the cursor with the search spelled with spaces: %d %s", rec.Code, rec.Body.String())
	}
	got := lineup.listed[len(lineup.listed)-1].After
	want := &tv.AdminChannelKey{CreatedAt: fakeTVTime, ID: "ch-1", Number: "1", Name: "Comedy"}
	if got == nil || !got.CreatedAt.Equal(want.CreatedAt) || got.ID != want.ID || got.Number != want.Number || got.Name != want.Name {
		t.Errorf("the next page continues from %+v; want %+v", got, want)
	}
	// In another case it is the same search too.
	if rec := do(t, h, http.MethodGet, adminTV+"/channels?limit=1&sort=number&q=O&cursor="+first.Page.NextCursor, "", actingRequestAdmin); rec.Code != http.StatusOK {
		t.Errorf("the cursor with the search in another case: %d %s", rec.Code, rec.Body.String())
	}

	// The cursor is the place the store cut the page at, not the last row:
	// a store whose index calls the row "Comedy" while it is stored as
	// something else hands back the index's key, and that is what returns.
	lineup.nextKey = &tv.AdminChannelKey{CreatedAt: fakeTVTime, ID: "ch-1", Number: "77", Name: "As the index had it"}
	decodeBody(t, do(t, h, http.MethodGet, adminTV+"/channels?limit=1&sort=name", "", actingRequestAdmin).Body, &first)
	do(t, h, http.MethodGet, adminTV+"/channels?limit=1&sort=name&cursor="+first.Page.NextCursor, "", actingRequestAdmin)
	if got := lineup.listed[len(lineup.listed)-1].After; got == nil || got.Name != "As the index had it" || got.Number != "77" {
		t.Errorf("the next page continues from %+v; want the store's own key", got)
	}
}

// TestAdminTVChannelSwitchByFilter pins the switch: it hands the store the
// filter and never a list of ids, and answers what the store did.
func TestAdminTVChannelSwitchByFilter(t *testing.T) {
	lineup := newFakeAdminTV()
	lineup.warnings = []tv.ScheduleWarning{"no_playable_titles"}
	h := adminTVTestHandler(t, lineup)
	post := func(body string) *httptest.ResponseRecorder {
		return do(t, h, http.MethodPost, adminTV+"/channels/switch", body, actingRequestAdmin)
	}
	var result AdminTVChannelSwitchResult
	rec := post(`{"enabled":true,"filter":{"kind":"scheduled","enabled":false},"expected_matched":1}`)
	decodeBody(t, rec.Body, &result)
	if rec.Code != http.StatusOK || result.Matched != 1 || result.Changed != 1 || !slices.Equal(result.Warnings, []string{"no_playable_titles"}) {
		t.Fatalf("switch = %d %+v", rec.Code, result)
	}
	if channel, _ := lineup.channel("ch-3"); !channel.Enabled {
		t.Error("the channel that was off is still off")
	}
	// Every channel is asked for by name; the ones already off are matched and not changed.
	decodeBody(t, post(`{"enabled":false,"all":true}`).Body, &result)
	if result.Matched != 3 || result.Changed != 3 || result.Failed != 0 || result.Failures == nil || len(result.Failures) != 0 || len(result.Warnings) != 0 {
		t.Errorf("turning everything off = %+v; want 3 matched, 3 changed", result)
	}
	decodeBody(t, post(`{"enabled":false,"filter":{"q":"comedy"}}`).Body, &result)
	if result.Matched != 1 || result.Changed != 0 {
		t.Errorf("turning off what is off = %+v; want 1 matched, 0 changed", result)
	}

	// A switch that could not do all of it is answered, not refused: the
	// counts and the reasons are the answer, and nothing reads as done.
	lineup.switchFails = []tv.ChannelSwitchFailure{{Count: 2, Reason: tv.SwitchFailedChanged}, {SourceID: "src-9", Count: 40, Reason: tv.SwitchFailedSourceGone}}
	rec = post(`{"enabled":true,"all":true}`)
	decodeBody(t, rec.Body, &result)
	src := ID("src-9")
	if rec.Code != http.StatusOK || result.Matched != 3 || result.Changed != 0 || result.Failed != 42 || len(result.Failures) != 2 ||
		result.Failures[0] != (AdminTVChannelSwitchFailure{Kind: "scheduled", Count: 2, Reason: "changed_meanwhile"}) ||
		result.Failures[1].Kind != "live" || result.Failures[1].SourceID == nil || *result.Failures[1].SourceID != src ||
		result.Failures[1].Count != 40 || result.Failures[1].Reason != "source_gone" {
		t.Errorf("a switch that failed in part = %d %+v", rec.Code, result)
	}
	lineup.switchFails = nil

	// The list the caller was shown is not the list any more: nothing is switched.
	before := len(lineup.writes)
	requireProblem(t, post(`{"enabled":true,"filter":{"q":"comedy"},"expected_matched":7}`), TypeConflict)
	// Another switch is running.
	lineup.switchErr = tv.ErrSwitchRunning
	requireProblem(t, post(`{"enabled":true,"all":true}`), TypeConflict)
	lineup.switchErr = nil
	if len(lineup.writes) != before {
		t.Errorf("a refused switch wrote: %q", lineup.writes[before:])
	}
}

// TestAdminTVChannelSwitchNeverWidensByAccident pins the switch's body: a
// filter member that is null or empty, a filter with nothing in it, and no
// filter at all are each refused before the store is asked, so none of them
// reads as "every channel". Every channel is asked for with all.
func TestAdminTVChannelSwitchNeverWidensByAccident(t *testing.T) {
	lineup := newFakeAdminTV()
	h := adminTVTestHandler(t, lineup)
	for _, body := range []string{
		`{"enabled":false}`,
		`{"enabled":false,"filter":{}}`,
		`{"enabled":false,"filter":null}`,
		`{"enabled":false,"filter":{"q":""}}`,
		`{"enabled":false,"filter":{"q":"   "}}`,
		`{"enabled":false,"filter":{"q":null}}`,
		// Nothing once read as a search is read: invisible, control and
		// combining characters, alone or beside another filter.
		`{"enabled":false,"filter":{"q":"\u200b"}}`,
		`{"enabled":false,"filter":{"q":"\u0301"}}`,
		`{"enabled":false,"filter":{"q":"\ufeff"}}`,
		`{"enabled":false,"filter":{"q":"\u0000"}}`,
		`{"enabled":false,"filter":{"q":"\u00ad\u200d "}}`,
		`{"enabled":false,"filter":{"source_id":"src-1","q":"   "}}`,
		`{"enabled":false,"filter":{"source_id":"src-1","q":"\u200b"}}`,
		`{"enabled":false,"filter":{"enabled":true,"q":"\u0301"}}`,
		`{"enabled":false,"filter":{"enabled":null}}`,
		`{"enabled":false,"filter":{"kind":""}}`,
		`{"enabled":false,"filter":{"kind":null}}`,
		`{"enabled":false,"filter":{"kind":"tuner"}}`,
		`{"enabled":false,"filter":{"source_id":""}}`,
		`{"enabled":false,"filter":{"source_id":null}}`,
		`{"enabled":false,"filter":{"collection_id":""}}`,
		`{"enabled":false,"filter":{"collection_id":null}}`,
		`{"enabled":false,"filter":{"uncollected":false}}`,
		`{"enabled":false,"filter":{"uncollected":null}}`,
		`{"enabled":false,"filter":{"has_rule":null}}`,
		`{"enabled":false,"filter":{"source_enabled":null}}`,
		`{"enabled":false,"filter":{"q":"news","source_id":null}}`,
		`{"enabled":false,"all":false}`,
		`{"enabled":false,"all":null}`,
		`{"enabled":false,"all":true,"filter":{"q":"news"}}`,
		`{"enabled":false,"all":true,"filter":{}}`,
		`{"filter":{"q":"news"}}`,
		`{"enabled":false,"filter":{"q":"news"},"channel_ids":["ch-1"]}`,
		`{"enabled":false,"filter":{"q":"news"},"expected_matched":-1}`,
	} {
		if rec := do(t, h, http.MethodPost, adminTV+"/channels/switch", body, actingRequestAdmin); rec.Code != http.StatusUnprocessableEntity {
			t.Errorf("%s: %d %s; want 422", body, rec.Code, rec.Body.String())
		}
	}
	if len(lineup.switched) != 0 || len(lineup.writes) != 0 {
		t.Errorf("a refused body reached the store: %+v", lineup.switched)
	}
	if channel, _ := lineup.channel("ch-1"); !channel.Enabled {
		t.Error("a refused body turned a channel off")
	}
	// A null names its place in the filter.
	refused := requireProblem(t, do(t, h, http.MethodPost, adminTV+"/channels/switch", `{"enabled":false,"filter":{"q":"news","source_id":null}}`, actingRequestAdmin), TypeValidationFailed)
	if len(refused.Errors) == 0 || refused.Errors[0].Location != "body.filter.source_id" {
		t.Errorf("a null in the filter names %+v; want body.filter.source_id", refused.Errors)
	}
	refused = requireProblem(t, do(t, h, http.MethodPost, adminTV+"/channels/switch", `{"enabled":false,"filter":{"source_id":"src-1","q":"\u200b"}}`, actingRequestAdmin), TypeValidationFailed)
	if len(refused.Errors) != 1 || refused.Errors[0].Location != "body.filter.q" {
		t.Errorf("a search of nothing names %+v; want body.filter.q", refused.Errors)
	}
	refused = requireProblem(t, do(t, h, http.MethodPost, adminTV+"/channels/switch", `{"enabled":true,"filter":{"collection_id":"col-1","uncollected":true}}`, actingRequestAdmin), TypeValidationFailed)
	if len(refused.Errors) != 1 || refused.Errors[0].Location != "body.filter.uncollected" {
		t.Errorf("refused filter names %+v; want body.filter.uncollected", refused.Errors)
	}
}

// TestAdminTVChannelSwitchReadsItsBodyExactly is the switch against what a
// lenient reading of JSON would let through: a member named in another case
// is read into the same field, and of a member sent twice only one is seen
// by a check and both by the reading. Each widens what is switched, so a
// body's members are the known names exactly, each at most once.
func TestAdminTVChannelSwitchReadsItsBodyExactly(t *testing.T) {
	lineup := newFakeAdminTV()
	h := adminTVTestHandler(t, lineup)
	type refusal struct{ body, location string }
	var cases []refusal
	// Every member of the body and of the filter under another case, with a
	// value its own name would be allowed and beside a filter that narrows.
	upper := func(name string) []string {
		return []string{strings.ToUpper(name), strings.ToUpper(name[:1]) + name[1:], name[:1] + strings.ToUpper(name[1:])}
	}
	for name, value := range map[string]string{"enabled": "false", "all": "false", "expected_matched": "2", "filter": `{"source_id":"src-1"}`} {
		for _, variant := range upper(name) {
			body := `{"enabled":false,"filter":{"q":"news"},"` + variant + `":` + value + `}`
			if name == "enabled" {
				body = `{"` + variant + `":false,"filter":{"q":"news"}}`
			}
			cases = append(cases, refusal{body, "body." + variant})
		}
	}
	for name, value := range map[string]string{"q": `"   "`, "enabled": "true", "kind": `"live"`, "source_id": `"src-1"`,
		"collection_id": `"col-1"`, "uncollected": "true", "has_rule": "true", "source_enabled": "false"} {
		for _, variant := range upper(name) {
			if variant == name {
				continue
			}
			cases = append(cases,
				refusal{`{"enabled":false,"filter":{"source_id":"src-1","` + variant + `":` + value + `}}`, "body.filter." + variant},
				refusal{`{"enabled":false,"filter":{"` + variant + `":` + value + `}}`, "body.filter." + variant})
		}
	}
	cases = append(cases,
		// A search of nothing, its name in another case.
		refusal{`{"enabled":false,"filter":{"source_id":"src-1","Q":"\u200b"}}`, "body.filter.Q"},
		// A member twice in the body, whichever is the valid one.
		refusal{`{"enabled":false,"filter":{"q":"   "},"filter":{"source_id":"src-1"}}`, "body.filter"},
		refusal{`{"enabled":false,"filter":{"source_id":"src-1"},"filter":{"q":"   "}}`, "body.filter"},
		refusal{`{"enabled":false,"filter":{"q":"\u200b"},"filter":{"source_id":"src-1"}}`, "body.filter"},
		refusal{`{"enabled":false,"filter":{"enabled":null},"filter":{"source_id":"src-1"}}`, "body.filter"},
		refusal{`{"enabled":false,"filter":{"has_rule":null},"filter":{"source_id":"src-1"}}`, "body.filter"},
		refusal{`{"enabled":false,"filter":{"q":"news"},"filter":{"q":"news"}}`, "body.filter"},
		refusal{`{"enabled":true,"enabled":false,"filter":{"q":"news"}}`, "body.enabled"},
		refusal{`{"enabled":false,"all":false,"all":true}`, "body.all"},
		refusal{`{"enabled":false,"all":true,"all":false,"filter":{"q":"news"}}`, "body.all"},
		refusal{`{"enabled":false,"filter":{"q":"news"},"expected_matched":2,"expected_matched":9}`, "body.expected_matched"},
		// A member twice in the filter: valid then empty, and the reverse.
		refusal{`{"enabled":false,"filter":{"q":"news","q":""}}`, "body.filter.q"},
		refusal{`{"enabled":false,"filter":{"q":"","q":"news"}}`, "body.filter.q"},
		refusal{`{"enabled":false,"filter":{"q":"news","q":"   "}}`, "body.filter.q"},
		refusal{`{"enabled":false,"filter":{"q":"\u200b","q":"news"}}`, "body.filter.q"},
		refusal{`{"enabled":false,"filter":{"q":"news","q":null}}`, "body.filter.q"},
		refusal{`{"enabled":false,"filter":{"source_id":"src-1","source_id":"src-2"}}`, "body.filter.source_id"},
		refusal{`{"enabled":false,"filter":{"source_id":"src-1","q":"news","source_id":"src-1"}}`, "body.filter.source_id"},
		refusal{`{"enabled":false,"filter":{"enabled":true,"enabled":false}}`, "body.filter.enabled"},
		refusal{`{"enabled":false,"filter":{"uncollected":true,"uncollected":false,"q":"news"}}`, "body.filter.uncollected"},
		refusal{`{"enabled":false,"filter":{"has_rule":true,"has_rule":null}}`, "body.filter.has_rule"},
		// A name spelt with an escape is the same name.
		refusal{`{"enabled":false,"filter":{"q":"news","\u0071":"   "}}`, "body.filter.q"},
		refusal{`{"enabled":false,"filter":{"source_id":"src-1"},"\u0066ilter":{"q":"news"}}`, "body.filter"},
		// A name this body does not have.
		refusal{`{"enabled":false,"filter":{"source_id":"src-1","search":"news"}}`, "body.filter.search"},
		refusal{`{"enabled":false,"filter":{"source_id":"src-1","q ":"news"}}`, "body.filter.q "},
	)
	for _, c := range cases {
		rec := do(t, h, http.MethodPost, adminTV+"/channels/switch", c.body, actingRequestAdmin)
		if rec.Code != http.StatusUnprocessableEntity {
			t.Errorf("%s: %d %s; want 422", c.body, rec.Code, rec.Body.String())
			continue
		}
		var problem Problem
		if err := json.Unmarshal(rec.Body.Bytes(), &problem); err != nil {
			t.Fatalf("%s: %v", c.body, err)
		}
		named := false
		for _, e := range problem.Errors {
			named = named || e.Location == c.location
		}
		if !named {
			t.Errorf("%s names %+v; want %s", c.body, problem.Errors, c.location)
		}
	}
	if len(lineup.switched) != 0 || len(lineup.writes) != 0 {
		t.Errorf("a refused body reached the store: %+v", lineup.switched)
	}
	// What is read exactly still switches: every member once, a name spelt
	// with an escape, and a search that reads as words.
	for _, body := range []string{
		`{"enabled":false,"filter":{"q":"news","enabled":true,"kind":"live","source_id":"src-1","has_rule":false},"expected_matched":0}`,
		`{"enabled":false,"filter":{"\u0071":"news"}}`,
		`{ "filter" : { "source_id" : "src-1" } , "enabled" : true }`,
		`{"enabled":true,"all":true}`,
	} {
		if rec := do(t, h, http.MethodPost, adminTV+"/channels/switch", body, actingRequestAdmin); rec.Code != http.StatusOK {
			t.Errorf("%s: %d %s; want 200", body, rec.Code, rec.Body.String())
		}
	}
	if len(lineup.switched) != 4 {
		t.Errorf("%d switches reached the store; want 4", len(lineup.switched))
	}
}

// adminTVFixtureCases are the admin TV operations against a small lineup on
// a server whose TV channels are turned off. Each case gets a lineup of its
// own, and they are appended last in fixtureCases: a case placed earlier
// would renumber the request id of every later problem.
// adminTVFixtureCase is one admin TV request against a fresh lineup.
func adminTVFixtureCase(name, operationID, method, path, body string, headers map[string]string, status int, bodySchema, scenario string) fixtureCase {
	schema := "#/components/schemas/"
	out := fixtureCase{name: name, operationID: operationID, method: method, path: Prefix + "/admin" + path, headers: headers, body: body,
		status: status, scenario: scenario, assertHeaders: []string{"Content-Type"},
		deps: func(_ *testing.T, deps *Dependencies) { deps.AdminTV = newFakeAdminTV() }}
	switch {
	case status == http.StatusNoContent:
		out.assertHeaders = []string{"Cache-Control"}
	case status >= 400:
		out.schema = schema + "Problem"
	default:
		out.schema = schema + bodySchema
	}
	return out
}

// adminTVChannelListFixtureCases are the fixtures of the filtered channel
// list and the switch by filter. They are the last group of all, so adding
// to them renumbers no earlier fixture's request.
func adminTVChannelListFixtureCases() []fixtureCase {
	c := adminTVFixtureCase
	return []fixtureCase{
		c("admin_tv_channels_filtered", "listAdminTVChannels", http.MethodGet, "/tv/channels?kind=scheduled&has_rule=false&sort=name&limit=1", "", actingRequestAdmin, http.StatusOK, "AdminTVChannelList",
			"The first page of the scheduled channels with nothing to play, by name: one channel, a cursor for the next, and the counts of what the filters keep and of the whole lineup."),
		c("admin_tv_channel_ids", "listAdminTVChannelIDs", http.MethodGet, "/tv/channel-ids?enabled=false", "", actingRequestAdmin, http.StatusOK, "AdminTVChannelIDs",
			"The ids of every channel that is off, for a page that builds a list of its own: ids and a count, no channel."),
		c("admin_tv_channels_switched", "switchAdminTVChannels", http.MethodPost, "/tv/channels/switch", `{"enabled":true,"filter":{"enabled":false},"expected_matched":1}`, actingRequestAdmin, http.StatusOK, "AdminTVChannelSwitchResult",
			"Every channel that is off turned on by filter, with no id sent: how many the filter kept and how many changed."),
	}
}

// adminTVBuilderFixtureCases are the fixtures of the channel builder's
// routes. They are a group of their own, listed after every other, so adding
// to them renumbers no earlier fixture's request.
func adminTVBuilderFixtureCases() []fixtureCase {
	c := adminTVFixtureCase
	star := with(actingRequestAdmin, "If-Match", "*")
	return []fixtureCase{
		c("admin_tv_schedule_rule_preview_draft", "previewAdminTVScheduleRule", http.MethodPost, "/tv/schedule-rule-preview",
			`{"sources":{"library_collection_ids":["col-1"],"series_ids":["series-9"]},"filter":{"media_scope":"video","groups":[{"match":"all","rules":[{"field":"genre","op":"is_not","value":"Horror"}]}]},"ordering":"shuffle_shows","seed":42,"guide_min_duration_seconds":600}`,
			actingRequestAdmin, http.StatusOK, "AdminTVSchedulePreview",
			"A draft of sources narrowed by a filter with an exclusion, previewed with a guide minimum: the counts, the runtime, and a guide row of a movie, an episode and a block of short programs."),
		c("admin_tv_schedule_rule_preview_count", "previewAdminTVScheduleRule", http.MethodPost, "/tv/schedule-rule-preview",
			`{"sources":{"series_ids":["series-9"]},"ordering":"shuffle","count_only":true}`, actingRequestAdmin, http.StatusOK, "AdminTVSchedulePreview",
			"The count a form shows while it is edited: the titles the rule selects, and nothing laid out."),
		c("admin_tv_schedule_rule_per_viewer_field", "putAdminTVScheduleRule", http.MethodPut, "/tv/channels/ch-2/schedule-rule",
			`{"filter":{"groups":[{"match":"all","rules":[{"field":"watched","op":"is","value":true}]}]},"ordering":"shuffle"}`, star, http.StatusUnprocessableEntity, "",
			"A filter rule on a field that is different for each viewer: refused, naming the rule and the field."),
		c("admin_tv_channel_created_with_rule", "createAdminTVChannel", http.MethodPost, "/tv/channels",
			`{"name":"Comedy","number":"5","collection_ids":["col-1"],"schedule_rule":{"filter":{"library_ids":["3"],"groups":[{"match":"all","rules":[{"field":"genre","op":"is","value":"Comedy"}]}]},"ordering":"shuffle_shows"}}`,
			actingRequestAdmin, http.StatusCreated, "AdminTVChannelWritten",
			"A channel created in one request with its rule and a collection, given a number another channel has: stored, with the warning and the channel that holds the number."),
		c("admin_tv_channel_duplicated", "duplicateAdminTVChannel", http.MethodPost, "/tv/channels/ch-2/duplicate", `{}`, actingRequestAdmin, http.StatusCreated, "AdminTVChannelWritten",
			"A copy of a channel: turned off, named as a copy, with the next free number."),
		c("admin_tv_channels_bulk_create_dry_run", "bulkCreateAdminTVChannels", http.MethodPost, "/tv/channels/bulk-create",
			`{"dry_run":true,"items":[{"name":"A","schedule_rule":{"sources":{"series_ids":["series-9"]},"ordering":"shuffle"}},{"name":"B"},{"name":"C","number":"5"}]}`,
			actingRequestAdmin, http.StatusOK, "AdminTVChannelBulkCreateResult",
			"A dry run of three drafts: the number each would get, the titles the first one's rule selects, and the clash of the third; nothing is written."),
		c("admin_tv_channels_bulk_created", "bulkCreateAdminTVChannels", http.MethodPost, "/tv/channels/bulk-create",
			`{"items":[{"name":"A","schedule_rule":{"sources":{"series_ids":["series-9"]},"ordering":"shuffle"}},{"name":"B"}]}`,
			actingRequestAdmin, http.StatusOK, "AdminTVChannelBulkCreateResult",
			"Two channels created at once, each with the next free number."),
		c("admin_tv_channel_numbers", "getAdminTVChannelNumbers", http.MethodGet, "/tv/channel-numbers?number=5", "", actingRequestAdmin, http.StatusOK, "AdminTVChannelNumbers",
			"The next free number, and the channel that already has the number asked about."),
		c("admin_tv_channel_collections_replaced", "replaceAdminTVChannelCollections", http.MethodPut, "/tv/channels/ch-2/collections", `{"collection_ids":["col-1"]}`, actingRequestAdmin, http.StatusOK, "AdminTVChannel",
			"A channel's collections set from the channel."),
		c("admin_tv_collection_profiles_replaced", "replaceAdminTVCollectionProfiles", http.MethodPut, "/tv/collections/col-1/profiles", `{"profiles":[{"user_id":"7","profile_id":"p-child"}]}`, actingRequestAdmin, http.StatusOK, "AdminTVCollectionProfiles",
			"A collection granted to a set of profiles from the collection's side."),
		c("admin_tv_collection_profiles_read", "listAdminTVCollectionProfiles", http.MethodGet, "/tv/collections/col-1/profiles", "", actingRequestAdmin, http.StatusOK, "AdminTVCollectionProfiles",
			"Every profile a collection is granted to."),
	}
}

func adminTVFixtureCases() []fixtureCase {
	star := with(actingRequestAdmin, "If-Match", "*")
	c := adminTVFixtureCase
	nothing := c("admin_tv_schedule_rule_matches_nothing", "putAdminTVScheduleRule", http.MethodPut, "/tv/channels/ch-2/schedule-rule",
		`{"selector":{"genres":["Opera"]},"ordering":"aired"}`, star, http.StatusOK, "AdminTVScheduleRuleResult",
		"A rule whose selector matches no file in the library is stored and reported as a warning, not refused.")
	nothing.deps = func(_ *testing.T, deps *Dependencies) {
		lineup := newFakeAdminTV()
		lineup.warnings = []tv.ScheduleWarning{tv.WarningSelectorMatchesNothing}
		deps.AdminTV = lineup
	}
	turnedOn := c("admin_tv_channel_turned_on_not_built", "updateAdminTVChannel", http.MethodPatch, "/tv/channels/ch-3", `{"enabled":true}`, star, http.StatusOK, "AdminTVChannelWritten",
		"Turning a channel on while the server is rebuilding as many timelines as it does at once: the edit is stored, and warnings says the timeline is left to a background run.")
	turnedOn.deps = func(_ *testing.T, deps *Dependencies) {
		lineup := newFakeAdminTV()
		lineup.warnings = []tv.ScheduleWarning{tv.WarningScheduleNotBuilt}
		deps.AdminTV = lineup
	}
	busy := c("admin_tv_schedule_rule_preview_busy", "previewAdminTVScheduleRule", http.MethodPost, "/tv/schedule-rule-preview",
		`{"selector":{"genres":["Comedy"]},"ordering":"shuffle"}`, actingRequestAdmin, http.StatusServiceUnavailable, "",
		"A preview asked for while the server computes as many as it does at once: 503 with Retry-After, and the same request can be sent again.")
	busy.deps = func(_ *testing.T, deps *Dependencies) {
		lineup := newFakeAdminTV()
		lineup.busy = true
		deps.AdminTV = lineup
	}
	busy.assertHeaders = append(busy.assertHeaders, "Retry-After")
	return []fixtureCase{
		c("admin_tv_channels_list", "listAdminTVChannels", http.MethodGet, "/tv/channels", "", actingRequestAdmin, http.StatusOK, "AdminTVChannelList",
			"The server's lineup as an administrator edits it, read while TV channels are turned off: a channel with a schedule rule, one without, and one turned off."),
		c("admin_tv_channel_read", "getAdminTVChannel", http.MethodGet, "/tv/channels/ch-1", "", actingRequestAdmin, http.StatusOK, "AdminTVChannel",
			"One channel with its schedule rule; the ETag header and the etag member are the same validator."),
		c("admin_tv_channel_on_air", "getAdminTVChannelOnAir", http.MethodGet, "/tv/channels/ch-1/on-air", "", actingRequestAdmin, http.StatusOK, "AdminTVChannelOnAir",
			"What a scheduled channel has on now and how many are watching it, read before a rule is saved with replace_program_id."),
		c("admin_tv_channel_created", "createAdminTVChannel", http.MethodPost, "/tv/channels", `{"name":"News","number":"9","tags":["live"]}`, actingRequestAdmin, http.StatusCreated, "AdminTVChannelWritten",
			"A new scheduled channel: enabled, with no schedule rule and so nothing on air yet."),
		c("admin_tv_channel_updated", "updateAdminTVChannel", http.MethodPatch, "/tv/channels/ch-1", `{"name":"Comedy Gold","number":null}`, star, http.StatusOK, "AdminTVChannelWritten",
			"Renaming a channel and clearing its number with an explicit null; the other members keep their values."),
		c("admin_tv_channel_stale", "updateAdminTVChannel", http.MethodPatch, "/tv/channels/ch-1", `{"name":"Comedy Gold"}`,
			with(actingRequestAdmin, "If-Match", `"0123456789abcdef01234567.zz"`), http.StatusPreconditionFailed, "",
			"An edit made against a validator the channel no longer has changes nothing and answers the current validator."),
		c("admin_tv_channel_deleted", "deleteAdminTVChannel", http.MethodDelete, "/tv/channels/ch-3", "", star, http.StatusNoContent, "",
			"Deleting a channel: no body. Its rule, timeline, collection memberships and favorites go with it."),
		c("admin_tv_channels_bulk_stale", "bulkUpdateAdminTVChannels", http.MethodPatch, "/tv/channels/bulk",
			`{"items":[{"id":"ch-1","etag":"\"0123456789abcdef01234567.zz\"","enabled":false}]}`, actingRequestAdmin, http.StatusPreconditionFailed, "",
			"A bulk edit with one item whose etag is no longer current: nothing is changed and the problem names the item."),
		c("admin_tv_schedule_rule_put", "putAdminTVScheduleRule", http.MethodPut, "/tv/channels/ch-2/schedule-rule",
			`{"selector":{"library_ids":["3"],"genres":["Drama"]},"ordering":"shuffle","seed":42}`, star, http.StatusOK, "AdminTVScheduleRuleResult",
			"Giving a channel its first schedule rule: the channel with the rule, its new validator, and no warnings."),
		nothing,
		c("admin_tv_schedule_rule_empty_selector", "putAdminTVScheduleRule", http.MethodPut, "/tv/channels/ch-2/schedule-rule",
			`{"selector":{},"ordering":"aired"}`, star, http.StatusUnprocessableEntity, "",
			"A selector that sets no member selects nothing and is refused, naming selector."),
		c("admin_tv_collections_list", "listAdminTVCollections", http.MethodGet, "/tv/collections", "", actingRequestAdmin, http.StatusOK, "CollectionAdminTVCollection",
			"The server's collections, each with its channels in manual order."),
		c("admin_tv_collection_read", "getAdminTVCollection", http.MethodGet, "/tv/collections/col-1", "", actingRequestAdmin, http.StatusOK, "AdminTVCollection",
			"One collection with its channels and its validator."),
		c("admin_tv_collection_created", "createAdminTVCollection", http.MethodPost, "/tv/collections", `{"name":"Grown-ups","default_visible":false}`, actingRequestAdmin, http.StatusCreated, "AdminTVCollection",
			"A new, empty collection that no profile is shown until it is granted."),
		c("admin_tv_collection_updated", "updateAdminTVCollection", http.MethodPatch, "/tv/collections/col-1", `{"sort_order":10,"channel_order":"name"}`, star, http.StatusOK, "AdminTVCollection",
			"Moving a collection down the lineup and ordering its channels by name."),
		c("admin_tv_collection_deleted", "deleteAdminTVCollection", http.MethodDelete, "/tv/collections/col-1", "", star, http.StatusNoContent, "",
			"Deleting a collection: no body. Its channels stay; grants and hidden marks for it go."),
		c("admin_tv_collection_channels_replaced", "replaceAdminTVCollectionChannels", http.MethodPut, "/tv/collections/col-1/channels", `{"channel_ids":["ch-2","ch-3","ch-1"]}`, star, http.StatusOK, "AdminTVCollection",
			"Replacing a collection's channel list: the whole list in its new order, with the collection's new validator."),
		c("admin_tv_collection_channels_unknown", "replaceAdminTVCollectionChannels", http.MethodPut, "/tv/collections/col-1/channels", `{"channel_ids":["ch-1","ch-404"]}`, star, http.StatusUnprocessableEntity, "",
			"A list naming a channel that does not exist is refused whole; the stored list is unchanged."),
		turnedOn,
		c("admin_tv_schedule_rule_preview", "previewAdminTVScheduleRule", http.MethodPost, "/tv/schedule-rule-preview",
			`{"selector":{"library_ids":["3"],"genres":["Comedy"]},"ordering":"shuffle","seed":42}`, actingRequestAdmin, http.StatusOK, "AdminTVSchedulePreview",
			"What a rule would play, without storing it: how many files it matches and the first slots from now on, a movie on air and an episode after it."),
		busy,
	}
}

// TestAdminTVChannelsDeleteByFilter pins the delete of a filtered list: it
// takes what the filter keeps, only when that is the number the caller was
// shown, and refuses a body that says neither what nor how many.
func TestAdminTVChannelsDeleteByFilter(t *testing.T) {
	lineup := newFakeAdminTV()
	h := adminTVTestHandler(t, lineup)
	send := func(body string) *httptest.ResponseRecorder {
		return do(t, h, http.MethodPost, adminTV+"/channels/delete", body, actingRequestAdmin)
	}
	before, kept := len(lineup.channels), len(lineup.keeps(tv.AdminChannelFilter{Kind: tv.AdminChannelsScheduled}))
	if kept == 0 {
		t.Fatal("the fixture has nothing to delete")
	}
	for _, body := range []string{`{}`, `{"expected_matched":1}`, `{"filter":{},"expected_matched":1}`, `{"filter":{"kind":"scheduled"}}`,
		`{"all":true}`, `{"filter":{"q":"\u200b"},"expected_matched":1}`, `{"filter":{"Kind":"scheduled"},"expected_matched":1}`} {
		requireProblem(t, send(body), TypeValidationFailed)
	}
	changed := requireProblem(t, send(fmt.Sprintf(`{"filter":{"kind":"scheduled"},"expected_matched":%d}`, kept+1)), TypeConflict)
	if len(changed.Errors) != 1 || changed.Errors[0].Code != "count_changed" || len(lineup.channels) != before {
		t.Fatalf("another count answered %+v and left %d of %d channels", changed.Errors, len(lineup.channels), before)
	}
	rec := send(fmt.Sprintf(`{"filter":{"kind":"scheduled"},"expected_matched":%d}`, kept))
	var result AdminTVChannelsDeleteResult
	if err := json.Unmarshal(rec.Body.Bytes(), &result); err != nil || rec.Code != http.StatusOK || result.Deleted != kept || len(lineup.channels) != before-kept {
		t.Errorf("delete = %d %s, %v; %d channels left of %d", rec.Code, rec.Body.String(), err, len(lineup.channels), before)
	}
}

// TestAdminTVChannelNumbering pins the request: it writes nothing until it is
// sent again with the plan it answered, refuses a plan that is not the one,
// and gives numbers back.
func TestAdminTVChannelNumbering(t *testing.T) {
	lineup := newFakeAdminTV()
	h := adminTVTestHandler(t, lineup)
	id, from := lineup.channels[0].ID, lineup.channels[0].Number
	send := func(body string) *httptest.ResponseRecorder {
		return do(t, h, http.MethodPost, adminTV+"/channels/numbers", body, actingRequestAdmin)
	}
	for _, body := range []string{`{}`, `{"channel_ids":["ch-1"]}`, `{"place":{"number":5}}`, `{"channel_ids":[],"place":{"number":5}}`,
		`{"channel_ids":["ch-1"],"place":{"number":0}}`, `{"channel_ids":["ch-1"],"place":{"number":5},"restore":[{"channel_id":"ch-1","number":"1","from":"2"}]}`,
		`{"restore":[{"channel_id":"ch-1","number":"1","from":"2"},{"channel_id":"ch-1","number":"3","from":"2"}]}`} {
		requireProblem(t, send(body), TypeValidationFailed)
	}
	ask := fmt.Sprintf(`{"channel_ids":[%q],"place":{"number":500}`, id)
	var shown, written AdminTVChannelNumberingResult
	decodeBody(t, send(ask+"}").Body, &shown)
	if shown.Written || shown.Plan == "" || len(shown.Changes) != 1 || shown.Changes[0].To != "500" || lineup.channels[0].Number != from {
		t.Fatalf("a plan = %+v; the channel has %q", shown, lineup.channels[0].Number)
	}
	refused := requireProblem(t, send(ask+`,"plan":"another"}`), TypeConflict)
	if len(refused.Errors) != 1 || refused.Errors[0].Code != "numbers_changed" || lineup.channels[0].Number != from {
		t.Errorf("another plan answered %+v", refused.Errors)
	}
	decodeBody(t, send(ask+fmt.Sprintf(`,"plan":%q}`, shown.Plan)).Body, &written)
	if !written.Written || lineup.channels[0].Number != "500" {
		t.Errorf("the plan written = %+v; the channel has %q", written, lineup.channels[0].Number)
	}
	rec := send(fmt.Sprintf(`{"restore":[{"channel_id":%q,"number":%q,"from":"500"}]}`, id, from))
	if rec.Code != http.StatusOK || lineup.channels[0].Number != from {
		t.Errorf("undone = %d %s; the channel has %q", rec.Code, rec.Body.String(), lineup.channels[0].Number)
	}
	var undone AdminTVChannelNumberingResult
	decodeBody(t, rec.Body, &undone)
	if len(undone.Changes) != 1 || undone.Changes[0].Name != lineup.channels[0].Name {
		t.Errorf("undone answered %+v; want the channel's name", undone.Changes)
	}
	// What a move of a whole large lineup changed fits in one request.
	var many strings.Builder
	for i := range 20000 {
		fmt.Fprintf(&many, `,{"channel_id":"no-such-channel-of-a-large-lineup-%d","number":"%d","from":"%d","follows_source":true}`, i, i, i+1)
	}
	requireProblem(t, send(`{"restore":[`+many.String()[1:]+`]}`), TypeConflict)
}

func adminTVCollectionOrderFixtureCases() []fixtureCase {
	c := adminTVFixtureCase
	star := with(actingRequestAdmin, "If-Match", "*")
	return []fixtureCase{
		c("admin_tv_collection_order", "getAdminTVCollectionOrder", http.MethodGet, "/tv/collection-order", "", actingRequestAdmin, http.StatusOK, "AdminTVCollectionOrder",
			"The whole collection order and its validator."),
		c("admin_tv_collection_order_replaced", "replaceAdminTVCollectionOrder", http.MethodPut, "/tv/collection-order", `{"collection_ids":["col-1"]}`, star, http.StatusOK, "AdminTVCollectionOrder",
			"Saving the full order keeps the channels of each collection in place."),
	}
}
