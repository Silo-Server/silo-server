package apiv2

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"strconv"

	catalogpkg "github.com/Silo-Server/silo-server/internal/catalog"
	"github.com/Silo-Server/silo-server/internal/httpetag"
	"github.com/Silo-Server/silo-server/internal/tv"
)

// AdminTVScheduleSelector is the shape a rule's content had before sources
// and filter. Its members narrow each other: a file plays when its movie or
// series matches all the members that are set.
type AdminTVScheduleSelector struct {
	LibraryIDs          []ID     `json:"library_ids,omitempty" maxItems:"100" doc:"Keep movies and series of these libraries, and of each only the files stored in them"`
	Genres              []string `json:"genres,omitempty" maxItems:"50" doc:"Keep movies and series with any of these genres, spelled as the catalog stores them"`
	SeriesID            ID       `json:"series_id,omitempty" doc:"Keep the episodes of one series"`
	LibraryCollectionID ID       `json:"library_collection_id,omitempty" doc:"Keep the movies and series of one library collection. Not a TV collection, which groups channels"`
}

// AdminTVScheduleSources are the places a channel takes titles from.
type AdminTVScheduleSources struct {
	Match                string `json:"match,omitempty" enum:"any,all" doc:"any, the default: a title of any source plays. all: a title plays only when every source holds it"`
	LibraryCollectionIDs []ID   `json:"library_collection_ids,omitempty" maxItems:"20" doc:"Library collections of any kind: manual, smart, or synced from a list. Not TV collections, which group channels. A smart collection of anything but movies and series is refused, as is one that is different for each viewer"`
	SeriesIDs            []ID   `json:"series_ids,omitempty" maxItems:"50" doc:"Series whose episodes play"`
}

// AdminTVScheduleFilter narrows a channel's titles in the catalog's rule
// language: the one smart collections are written in, without sort or limit.
type AdminTVScheduleFilter struct {
	MediaScope string              `json:"media_scope,omitempty" enum:"movie,series,video" doc:"What plays of the titles kept, the sources' included: movie plays movies, series plays the episodes of series, video (the default) plays both"`
	LibraryIDs []ID                `json:"library_ids,omitempty" maxItems:"100" doc:"Keep titles of these libraries, and of each only the files stored in them"`
	Match      string              `json:"match,omitempty" enum:"all,any" doc:"Whether a title must pass every group (all, the default) or any one"`
	Groups     []CatalogQueryGroup `json:"groups,omitempty" maxItems:"10" doc:"At most 30 rules in all. A single group with match=any accepts up to 50 genres when every rule uses field=genre and op=is. A rule judges the movie or the series, never one episode. Its field, op and value are the ones a smart collection's rules take, and an exclusion is the op is_not; getCatalogFilters lists the values the catalog holds for genre, studio, network, country, original_language and content_rating. A field that is different for each viewer (watched, favorited, in_watchlist, in_progress, last_watched and the like) is refused, naming the rule"`
}

// AdminTVScheduleSourcesRead is a stored rule's sources.
type AdminTVScheduleSourcesRead struct {
	Match                string `json:"match" enum:"any,all"`
	LibraryCollectionIDs []ID   `json:"library_collection_ids" doc:"Empty, never null"`
	SeriesIDs            []ID   `json:"series_ids" doc:"Empty, never null"`
}

// AdminTVScheduleFilterRead is a stored rule's filter.
type AdminTVScheduleFilterRead struct {
	MediaScope string              `json:"media_scope" enum:"movie,series,video"`
	LibraryIDs []ID                `json:"library_ids" doc:"Empty, never null"`
	Match      string              `json:"match" enum:"all,any"`
	Groups     []CatalogQueryGroup `json:"groups" doc:"Empty, never null"`
}

// AdminTVScheduleEpisodes is which episodes of a channel's series play.
type AdminTVScheduleEpisodes struct {
	SkipSpecials bool                     `json:"skip_specials,omitempty" doc:"Leave out season 0, except of a series whose seasons name it"`
	Mentions     []string                 `json:"mentions,omitempty" maxItems:"10" doc:"Keep the episodes whose title or description has any of these words or phrases, whole and in any case. Movies are not affected"`
	Seasons      []AdminTVScheduleSeasons `json:"seasons,omitempty" maxItems:"50" doc:"The seasons that play of a series, which must be one of sources.series_ids. A series not named here plays all its seasons"`
}

// AdminTVScheduleSeasons is the seasons of one series that play.
type AdminTVScheduleSeasons struct {
	SeriesID ID    `json:"series_id"`
	Seasons  []int `json:"seasons" minItems:"1" maxItems:"200" doc:"Season numbers; 0 is the specials"`
}

// AdminTVScheduleRotation is how a shuffled channel takes turns.
type AdminTVScheduleRotation struct {
	Balance         string `json:"balance,omitempty" enum:"equal,by_length" doc:"For shuffle_shows. equal, the default: every series gets one turn a round, and the movies together one between them. by_length: a series comes up in proportion to its number of episodes"`
	EpisodesPerTurn int    `json:"episodes_per_turn,omitempty" minimum:"1" maximum:"10" doc:"For shuffle_shows: how many episodes of a series play in a row. Omitted, 1. The parts of one story play together whatever this says"`
	Start           string `json:"start,omitempty" enum:"first,random" doc:"For shuffle_shows: where a series that has not aired on the channel starts, and goes on in order from there. Omitted, first"`
}

func adminTVEpisodesOf(choice *tv.EpisodeChoice) *AdminTVScheduleEpisodes {
	if choice == nil {
		return nil
	}
	out := &AdminTVScheduleEpisodes{SkipSpecials: choice.SkipSpecials, Mentions: choice.Mentions}
	for _, show := range choice.Seasons {
		out.Seasons = append(out.Seasons, AdminTVScheduleSeasons{SeriesID: ID(show.SeriesID), Seasons: show.Seasons})
	}
	return out
}

func (e *AdminTVScheduleEpisodes) choice() *tv.EpisodeChoice {
	if e == nil {
		return nil
	}
	out := &tv.EpisodeChoice{SkipSpecials: e.SkipSpecials, Mentions: e.Mentions}
	for _, show := range e.Seasons {
		out.Seasons = append(out.Seasons, tv.SeasonChoice{SeriesID: string(show.SeriesID), Seasons: show.Seasons})
	}
	return out
}

const adminTVOrderingDoc = "shuffle: every file in one fixed order per seed, repeated. shuffle_shows: movies and series shuffled per seed, each series' episodes in order and spread evenly through one pass, so a series comes up one episode at a time; every file plays once a pass. oldest_first: oldest release or air date first. newest_first: newest first. added: newest file first. collection_order: the order of the one manual or synced library collection that is the rule's only source"

// AdminTVScheduleRule is what a scheduled channel plays and in what order.
// The channel plays the titles of its sources, or of the whole catalog when
// it names none, that its filter keeps.
type AdminTVScheduleRule struct {
	Sources  AdminTVScheduleSourcesRead `json:"sources"`
	Filter   AdminTVScheduleFilterRead  `json:"filter"`
	Episodes *AdminTVScheduleEpisodes   `json:"episodes,omitempty" doc:"Which episodes play; absent, all"`
	Versions string                     `json:"versions,omitempty" enum:"any,skip_4k_only,has_4k" doc:"Which movies and episodes play by the versions they have; absent, any"`
	Rotation *AdminTVScheduleRotation   `json:"rotation,omitempty" doc:"How a shuffle takes turns. Absent from a rule that repeats one fixed order, as every rule stored before rotations does, and from one that is not shuffled"`
	Selector AdminTVScheduleSelector    `json:"selector" doc:"Deprecated: the rule as it was written before sources and filter, for a rule stored that way; empty for any other. sources and filter say the same for every rule"`
	Ordering string                     `json:"ordering" enum:"shuffle,shuffle_shows,oldest_first,newest_first,added,collection_order"`
	Seed     int64                      `json:"seed" minimum:"0" maximum:"9007199254740991" doc:"Fixes the shuffled orders; the same seed over the same files gives the same order"`
	AnchorAt Instant                    `json:"anchor_at" doc:"When the timeline starts counting from. Read only while the channel has no slot from the last 48 hours"`
}

// AdminTVScheduleRuleBody replaces a channel's schedule rule.
type AdminTVScheduleRuleBody struct {
	Sources  *AdminTVScheduleSources  `json:"sources,omitempty" doc:"Where the titles come from; omitted, the whole catalog"`
	Filter   *AdminTVScheduleFilter   `json:"filter,omitempty" doc:"Which of them play; omitted, all"`
	Episodes *AdminTVScheduleEpisodes `json:"episodes,omitempty" doc:"Which episodes of the series play; omitted, all"`
	Versions string                   `json:"versions,omitempty" enum:"any,skip_4k_only,has_4k" doc:"Which movies and episodes play by the versions they have in the libraries kept, judged for each movie and each episode. any, the default: all. skip_4k_only: leave out those that exist only in 4K. has_4k: only those with a version in 4K. It chooses what is scheduled, not the version a viewer gets"`
	Rotation *AdminTVScheduleRotation `json:"rotation,omitempty" doc:"Take turns: a new order each round, the parts of one story together, and each series going on from its last episode aired. Its members are for shuffle_shows; send an empty object with shuffle. Omitted, the shuffle repeats one fixed order. Refused with any other ordering"`
	Selector *AdminTVScheduleSelector `json:"selector,omitempty" doc:"Deprecated: the earlier shape, still stored and played as it was. Refused together with sources, filter, episodes, versions or rotation"`
	Ordering string                   `json:"ordering" enum:"shuffle,shuffle_shows,oldest_first,newest_first,added,collection_order,aired" doc:"aired is the earlier name of oldest_first and is stored as it"`
	Seed     *int64                   `json:"seed,omitempty" minimum:"0" maximum:"9007199254740991" doc:"Omitted, the rule keeps its seed; a channel's first rule gets a random one. A new seed reshuffles"`
	AnchorAt *Instant                 `json:"anchor_at,omitempty" doc:"Omitted, the rule keeps its anchor; a channel's first rule is anchored at the time of the write"`
}

// AdminTVScheduleRulePutBody is a rule and what becomes of the program on air.
type AdminTVScheduleRulePutBody struct {
	AdminTVScheduleRuleBody
	ReplaceProgramID ID `json:"replace_program_id,omitempty" doc:"The program on air, as getAdminTVChannelOnAir names it, to end now. The new rule's first program starts in its place, and the playback of everyone watching it is ended as by terminateAdminPlaybackSession; they can open the channel again. Omitted, the program on air plays to its end and the new rule follows it. So does one other than the program named: a request sent again, or answered after that program ended, ends nothing else"`
}

// AdminTVScheduleRuleResult is the channel after a rule write, and what the
// write found that is not an error.
type AdminTVScheduleRuleResult struct {
	Channel  AdminTVChannel `json:"channel"`
	Warnings []string       `json:"warnings" enum:"selector_matches_nothing,schedule_not_built,selector_truncated,schedule_capped,on_air_kept" doc:"What the write found about the channel's timeline that is not an error; empty, never null. selector_matches_nothing: no file in the library matches the rule now, so the channel has nothing on air. schedule_not_built: the timeline was not rebuilt before the answer, because the rebuild failed, ran out of time, or the server was already rebuilding as many timelines as it does at once; a background run builds it once TV channels and the channel are turned on. selector_truncated: the rule matches more than 50,000 files, and the rest are left out. schedule_capped: the files are so short that the timeline stops 20,000 slots ahead, before the end of its 14-day window; later runs move it on. on_air_kept: replace_program_id was sent and the program on air stays until it ends, because the rule matches nothing to follow it, the timeline was not rebuilt, another program is on by now, or another administrator wrote the rule meanwhile; nobody's playback was ended"`
}

type AdminTVScheduleRuleInput struct {
	RawBody     []byte
	ChannelID   string `path:"channel_id" maxLength:"64" doc:"A channel id from the admin channel list"`
	IfMatch     string `header:"If-Match"`
	IfNoneMatch string `header:"If-None-Match"`
	Body        AdminTVScheduleRulePutBody
}
type AdminTVScheduleRuleOutput struct {
	ETag string `header:"ETag"`
	Body AdminTVScheduleRuleResult
}

func adminTVScheduleRuleOf(rule tv.Rule) *AdminTVScheduleRule {
	// A stored rule was validated when it was written; one that no longer
	// reads shows as empty rather than failing the channel's read.
	stored, _ := tv.ParseRuleContent(rule.Selector)
	content := stored.Content
	out := &AdminTVScheduleRule{
		Sources:  AdminTVScheduleSourcesRead{Match: "any", LibraryCollectionIDs: adminTVIDList(content.Sources.LibraryCollectionIDs), SeriesIDs: adminTVIDList(content.Sources.SeriesIDs)},
		Filter:   AdminTVScheduleFilterRead{MediaScope: content.Scope(), LibraryIDs: adminTVLibraryIDs(content.LibraryIDs()), Match: "all", Groups: []CatalogQueryGroup{}},
		Ordering: string(rule.Ordering), Seed: rule.Seed, AnchorAt: NewInstant(rule.AnchorAt),
	}
	if content.Sources.Match != "" {
		out.Sources.Match = content.Sources.Match
	}
	out.Episodes = adminTVEpisodesOf(content.Episodes)
	out.Versions = string(content.Versions)
	if r := content.Rotation; r != nil {
		out.Rotation = &AdminTVScheduleRotation{Balance: r.Balance, EpisodesPerTurn: r.EpisodesPerTurn, Start: r.Start}
	}
	if filter := content.Filter; filter != nil {
		if filter.Match != "" {
			out.Filter.Match = filter.Match
		}
		for _, group := range filter.Groups {
			rules := make([]CatalogQueryRule, 0, len(group.Rules))
			for _, r := range group.Rules {
				rules = append(rules, CatalogQueryRule{Field: r.Field, Op: r.Op, Value: r.Value})
			}
			out.Filter.Groups = append(out.Filter.Groups, CatalogQueryGroup{Match: group.Match, Rules: rules})
		}
	}
	if selector := stored.Legacy; selector != nil {
		out.Selector = AdminTVScheduleSelector{Genres: selector.Genres, SeriesID: ID(selector.SeriesID),
			LibraryCollectionID: ID(selector.LibraryCollectionID), LibraryIDs: adminTVLibraryIDs(selector.LibraryIDs)}
		if len(selector.LibraryIDs) == 0 {
			out.Selector.LibraryIDs = nil
		}
	}
	return out
}

func adminTVLibraryIDs(ids []int) []ID {
	out := make([]ID, len(ids))
	for i, id := range ids {
		out[i] = IDFromInt(int64(id))
	}
	return out
}

// adminTVLibraryNumbers reads library ids sent at location.
func adminTVLibraryNumbers(ids []ID, location string) ([]int, *Problem) {
	var out []int
	for i, id := range ids {
		n, p := id.positive(location + "[" + strconv.Itoa(i) + "]")
		if p != nil {
			return nil, p
		}
		out = append(out, n)
	}
	return out, nil
}

// edit is the rule as the service takes it. at is where the body sits in
// the request, for the location of a member it refuses.
func (b AdminTVScheduleRuleBody) edit(at string) (tv.RuleEdit, *Problem) {
	edit := tv.RuleEdit{Ordering: tv.RuleOrdering(b.Ordering), Seed: b.Seed}
	if ordering, ok := tv.ParseRuleOrdering(b.Ordering); ok {
		edit.Ordering = ordering
	}
	if b.AnchorAt != nil {
		edit.AnchorAt = &b.AnchorAt.Time
	}
	if b.Sources == nil && b.Filter == nil && b.Selector == nil && b.Episodes == nil && b.Versions == "" && b.Rotation == nil {
		// Neither shape: a rule of sources and a filter that names nothing,
		// refused as one.
		edit.Content = &tv.Content{}
		return edit, nil
	}
	if b.Sources == nil && b.Filter == nil && b.Episodes == nil && b.Versions == "" && b.Rotation == nil {
		edit.Selector = tv.Selector{Genres: b.Selector.Genres, SeriesID: string(b.Selector.SeriesID), LibraryCollectionID: string(b.Selector.LibraryCollectionID)}
		var p *Problem
		edit.Selector.LibraryIDs, p = adminTVLibraryNumbers(b.Selector.LibraryIDs, at+".selector.library_ids")
		return edit, p
	}
	if b.Selector != nil {
		return tv.RuleEdit{}, NewProblem(TypeValidationFailed, validationSummary).
			WithErrors(ProblemError{Location: at + ".selector", Code: codeInvalid, Detail: "send sources, filter, episodes, versions and rotation, or selector, not both"})
	}
	content := &tv.Content{Episodes: b.Episodes.choice(), Versions: tv.VersionChoice(b.Versions)}
	if r := b.Rotation; r != nil {
		content.Rotation = &tv.Rotation{Balance: r.Balance, EpisodesPerTurn: r.EpisodesPerTurn, Start: r.Start}
	}
	if b.Sources != nil {
		content.Sources = tv.ContentSources{Match: b.Sources.Match}
		for _, id := range b.Sources.LibraryCollectionIDs {
			content.Sources.LibraryCollectionIDs = append(content.Sources.LibraryCollectionIDs, string(id))
		}
		for _, id := range b.Sources.SeriesIDs {
			content.Sources.SeriesIDs = append(content.Sources.SeriesIDs, string(id))
		}
	}
	if b.Filter != nil {
		filter := &catalogpkg.QueryDefinition{MediaScope: b.Filter.MediaScope, Match: b.Filter.Match, Groups: []catalogpkg.QueryGroup{}}
		var p *Problem
		if filter.LibraryIDs, p = adminTVLibraryNumbers(b.Filter.LibraryIDs, at+".filter.library_ids"); p != nil {
			return tv.RuleEdit{}, p
		}
		for _, group := range b.Filter.Groups {
			rules := make([]catalogpkg.QueryRule, 0, len(group.Rules))
			for _, r := range group.Rules {
				rules = append(rules, catalogpkg.QueryRule{Field: r.Field, Op: r.Op, Value: r.Value})
			}
			filter.Groups = append(filter.Groups, catalogpkg.QueryGroup{Match: group.Match, Rules: rules})
		}
		content.Filter = filter
	}
	edit.Content = content
	return edit, nil
}

// adminTVRuleNulls refuses a null where a rule body takes a value.
func adminTVRuleNulls(raw []byte, at string) *Problem {
	if p := rejectNullsAt(raw, at, nil); p != nil {
		return p
	}
	var members map[string]json.RawMessage
	_ = json.Unmarshal(raw, &members) // the framework already judged the shape
	for _, name := range []string{"selector", "sources", "filter", "episodes", "rotation"} {
		if p := rejectNullsAt(members[name], at+"."+name, nil); p != nil {
			return p
		}
	}
	return nil
}

// AdminTVChannelBulkItem is one channel's edit in a bulk edit.
type AdminTVChannelBulkItem struct {
	ID   AdminTVID `json:"id"`
	ETag string    `json:"etag" minLength:"1" maxLength:"128" doc:"The channel's etag as last read; the edit applies only while it is current"`
	AdminTVChannelPatch
}
type AdminTVChannelBulkBody struct {
	Items []AdminTVChannelBulkItem `json:"items" minItems:"1" maxItems:"200" doc:"One edit per channel"`
}
type AdminTVChannelBulkInput struct {
	RawBody []byte
	Body    AdminTVChannelBulkBody
}

func registerAdminTVSchedule(reg *Registry) {
	Register(reg, adminTVGuardedOperation(http.MethodPut, "/channels/{channel_id}/schedule-rule", "putAdminTVScheduleRule",
		"Give a scheduled channel its schedule rule, replacing the one it has, and rebuild its timeline before the answer, within about 20 seconds. An enabled channel keeps programs that already started, unless replace_program_id ends the one on air. Every later slot follows the new rule. A disabled channel starts a fresh timeline with the new rule. The channel plays the titles of its sources, or of the whole catalog when it names none, that its filter keeps. A rule that names no source, no library and no complete filter rule, or names a library, series or library collection that does not exist, is refused, as is a filter rule on a field that is different for each viewer. "+adminTVOrderingDoc+". A rule that matches no file is stored and reported in warnings, as is a rebuild left to a background run. A channel whose rule names a library collection synced from a list is rebuilt within about a minute of each sync; other changes to what a rule matches reach the channel with the hourly run. A channel deleted before its timeline was rebuilt answers 404. If-Match takes the channel's validator. Works while TV channels are turned off; previewAdminTVScheduleRule shows what a rule would schedule without storing it.", http.StatusNotFound),
		func(ctx context.Context, in *AdminTVScheduleRuleInput) (*AdminTVScheduleRuleOutput, error) {
			svc, p := reg.adminTV()
			if p != nil {
				return nil, p
			}
			if p := rejectNonNullableNulls(in.RawBody, nil); p != nil {
				return nil, p
			}
			if p := adminTVRuleNulls(in.RawBody, locationBody); p != nil {
				return nil, p
			}
			edit, p := in.Body.edit(locationBody)
			if p != nil {
				return nil, p
			}
			edit.ReplaceProgramID, edit.ActorID = string(in.Body.ReplaceProgramID), claimsFrom(ctx).UserID
			type written struct {
				channel  tv.AdminChannel
				warnings []tv.ScheduleWarning
			}
			out, p := adminTVGuarded(in.IfMatch, in.IfNoneMatch, adminTVChannelNoun, reg.loadAdminTVChannel(ctx, svc, in.ChannelID),
				func(current tv.AdminChannel) (written, error) {
					channel, warnings, err := svc.PutAdminTVScheduleRule(ctx, current.ID, current.Revision, edit)
					return written{channel, warnings}, err
				})
			if p != nil {
				return nil, p
			}
			body := AdminTVScheduleRuleResult{Channel: adminTVChannelOf(ctx, out.channel), Warnings: adminTVWarnings(out.warnings)}
			return &AdminTVScheduleRuleOutput{ETag: body.Channel.ETag, Body: body}, nil
		})

	bulk := adminTVOperation(http.MethodPatch, "/channels/bulk", "bulkUpdateAdminTVChannels",
		"Change up to 200 TV channels at once, each as updateAdminTVChannel would. Every edit is applied or none is: an edit whose etag is no longer current answers 412, one that names no channel 404 and one that does not validate 422, each naming the item, and nothing is changed. It takes no If-Match; each item carries its channel's etag. Channels the edit turns on are rebuilt one after the other before the answer, within about 45 seconds in all; each item's warnings says what its rebuild found, or that it was left to a background run.")
	bulk.Errors = append(bulk.Errors, http.StatusNotFound, http.StatusPreconditionFailed)
	Register(reg, bulk, func(ctx context.Context, in *AdminTVChannelBulkInput) (*AdminTVChannelWrittenListOutput, error) {
		svc, p := reg.adminTV()
		if p != nil {
			return nil, p
		}
		var raw struct {
			Items []json.RawMessage `json:"items"`
		}
		_ = json.Unmarshal(in.RawBody, &raw) // the framework already judged the shape
		item := func(i int) string { return locationBody + ".items[" + strconv.Itoa(i) + "]" }
		edits := make([]tv.Channel, len(in.Body.Items))
		seen := map[AdminTVID]bool{}
		for i, edit := range in.Body.Items {
			if seen[edit.ID] {
				return nil, NewProblem(TypeValidationFailed, validationSummary).
					WithErrors(ProblemError{Location: item(i) + ".id", Code: codeInvalid, Detail: "a channel may be edited once in a request"})
			}
			seen[edit.ID] = true
			var nulls map[string]bool
			if i < len(raw.Items) {
				if nulls, p = adminTVNulls(raw.Items[i], item(i), adminTVChannelClearable...); p != nil {
					return nil, p
				}
			}
			current, err := svc.GetAdminTVChannel(ctx, string(edit.ID))
			if err != nil {
				return nil, adminTVBulkProblem(ctx, svc, &tv.BatchError{Index: i, Err: err}, in.Body.Items)
			}
			if sent, err := httpetag.Parse(edit.ETag); err != nil || !httpetag.StrongMatch(sent, adminTVChannelTag(ctx, current.Channel)) {
				return nil, adminTVBulkProblem(ctx, svc, &tv.BatchError{Index: i, Err: tv.ErrStaleRevision}, in.Body.Items)
			}
			edits[i] = edit.apply(current.Channel, nulls)
		}
		updated, err := svc.UpdateAdminTVChannels(ctx, edits)
		if err != nil {
			return nil, adminTVBulkProblem(ctx, svc, err, in.Body.Items)
		}
		items := make([]AdminTVChannelWritten, 0, len(updated))
		for _, channel := range updated {
			items = append(items, adminTVChannelWrittenOf(ctx, channel))
		}
		return &AdminTVChannelWrittenListOutput{Body: NewCollection(items)}, nil
	})
}

// adminTVBulkProblem renders a bulk edit's failure, naming the item. A stale
// item answers 412 with the validator its channel has now.
func adminTVBulkProblem(ctx context.Context, svc AdminTVService, err error, items []AdminTVChannelBulkItem) *Problem {
	batch, ok := errors.AsType[*tv.BatchError](err)
	if !ok || batch.Index < 0 || batch.Index >= len(items) {
		return adminTVProblem(err, adminTVChannelNoun, locationBody)
	}
	at := locationBody + ".items[" + strconv.Itoa(batch.Index) + "]"
	switch {
	case errors.Is(batch.Err, tv.ErrNotFound):
		return NewProblem(TypeNotFound, "TV channel not found.").
			WithErrors(ProblemError{Location: at + ".id", Code: codeInvalid, Detail: "no channel has this identifier"})
	case errors.Is(batch.Err, tv.ErrStaleRevision):
		p := NewProblem(TypePreconditionFailed, "A channel changed since it was read; nothing was changed. Read it again and retry.")
		detail := "the channel has changed"
		if current, err := svc.GetAdminTVChannel(ctx, string(items[batch.Index].ID)); err == nil {
			detail += "; its etag is now " + adminTVChannelTag(ctx, current.Channel).String()
		}
		return p.WithErrors(ProblemError{Location: at + ".etag", Code: codeInvalid, Detail: detail})
	}
	return adminTVProblem(batch.Err, adminTVChannelNoun, at)
}
