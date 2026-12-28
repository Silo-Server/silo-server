package apiv2

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"strconv"

	"github.com/Silo-Server/silo-server/internal/tv"
)

// AdminTVChannelDuplicateBody names a channel's copy.
type AdminTVChannelDuplicateBody struct {
	Name   *string `json:"name,omitempty" minLength:"1" maxLength:"200" doc:"The copy's name. Omitted, it is the original's with \" (copy)\" after it, the original's shortened first when the two would pass 200 characters"`
	Number *string `json:"number,omitempty" minLength:"1" maxLength:"16" doc:"The copy's number; the next free one when omitted"`
}
type AdminTVChannelDuplicateInput struct {
	RawBody   []byte
	ChannelID string `path:"channel_id" maxLength:"64" doc:"The channel to copy"`
	Body      AdminTVChannelDuplicateBody
}
type AdminTVChannelWrittenCreatedOutput struct {
	Location string `header:"Location"`
	ETag     string `header:"ETag"`
	Body     AdminTVChannelWritten
}

// AdminTVChannelBulkCreateBody creates several channels, or says what
// creating them would do.
type AdminTVChannelBulkCreateBody struct {
	DryRun      bool                   `json:"dry_run,omitempty" doc:"True writes nothing: each draft is checked as the write checks it and answers its number and how many titles its rule selects"`
	StartNumber *int                   `json:"start_number,omitempty" minimum:"1" maximum:"1000000" doc:"The number the drafts that name none count from: the first gets this number, or the first free one after it, and each following draft the next free one. Omitted, they count from the next free number (getAdminTVChannelNumbers)"`
	Items       []AdminTVChannelCreate `json:"items" minItems:"1" maxItems:"50" doc:"One draft per channel, each as createAdminTVChannel takes it. A draft that names no number gets the next free one unless it sends auto_number false"`
}
type AdminTVChannelBulkCreateInput struct {
	RawBody []byte
	Body    AdminTVChannelBulkCreateBody
}

// AdminTVChannelBulkCreateItem is what one draft became or would become.
type AdminTVChannelBulkCreateItem struct {
	Number       string                 `json:"number,omitempty" doc:"The number the channel has or would get; absent for none"`
	TitleCount   *int                   `json:"title_count,omitempty" minimum:"0" doc:"On a dry run of a draft with a rule: the movies and series the rule selects now, one with no file to play included. 0 means the channel would have nothing on air"`
	MovieCount   *int                   `json:"movie_count,omitempty" minimum:"0"`
	SeriesCount  *int                   `json:"series_count,omitempty" minimum:"0"`
	NumberInUse  bool                   `json:"number_in_use" doc:"True when another channel, or an earlier draft of this request, has the draft's number. Not a refusal"`
	NumberUsedBy []AdminTVChannelRef    `json:"number_used_by" maxItems:"20" doc:"With number_in_use: the channels that have the number now. On a dry run a clash with another draft of the same request names none. Empty otherwise, never null"`
	Warnings     []string               `json:"warnings" enum:"selector_matches_nothing,schedule_not_built,selector_truncated,schedule_capped" doc:"As AdminTVChannelWritten.warnings; empty on a dry run, never null"`
	Channel      *AdminTVChannelWritten `json:"channel,omitempty" doc:"The channel created; absent on a dry run"`
}
type AdminTVChannelBulkCreateResult struct {
	DryRun bool                           `json:"dry_run"`
	Items  []AdminTVChannelBulkCreateItem `json:"items" doc:"One per draft, in the order sent"`
}
type AdminTVChannelBulkCreateOutput struct {
	Body AdminTVChannelBulkCreateResult
}

// AdminTVChannelCollectionsBody replaces the set of collections that list a
// channel.
type AdminTVChannelCollectionsBody struct {
	CollectionIDs []AdminTVID `json:"collection_ids" maxItems:"200" doc:"The whole set; each collection once. Empty takes the channel out of every collection"`
}
type AdminTVChannelCollectionsInput struct {
	RawBody   []byte
	ChannelID string `path:"channel_id" maxLength:"64" doc:"A channel id from the admin channel list"`
	Body      AdminTVChannelCollectionsBody
}

// AdminTVChannelRef names a channel.
type AdminTVChannelRef struct {
	ID   ID     `json:"id"`
	Name string `json:"name"`
}

// AdminTVChannelNumbers answers what number a new channel can take.
type AdminTVChannelNumbers struct {
	NextNumber string              `json:"next_number,omitempty" doc:"The first free whole number after the scheduled channels' own: one no channel's number starts with, live channels included, so 5.2 takes 5; 1 on a server with no numbered channel. Numbers are compared by value. Absent when no number that fits (up to 9999999999999999) is free: a channel created with auto_number is then left without one" example:"12"`
	Number     string              `json:"number,omitempty" doc:"The number asked about, when one was"`
	UsedBy     []AdminTVChannelRef `json:"used_by" maxItems:"20" doc:"The channels that have it, oldest first, at most 20; empty, never null"`
}
type AdminTVChannelNumbersInput struct {
	Number string `query:"number" maxLength:"16" doc:"A number to check for a clash"`
}
type AdminTVChannelNumbersOutput struct {
	Body AdminTVChannelNumbers
}

// AdminTVProfileRef names one profile of one account.
type AdminTVProfileRef struct {
	UserID    ID `json:"user_id" doc:"The account that owns the profile"`
	ProfileID ID `json:"profile_id"`
}

// AdminTVCollectionProfiles are the profiles a collection is granted to.
type AdminTVCollectionProfiles struct {
	CollectionID ID                      `json:"collection_id"`
	Profiles     []AdminTVGrantedProfile `json:"profiles" doc:"Every profile the collection is granted to, by account and then profile id; empty, never null"`
}
type AdminTVCollectionProfilesBody struct {
	Profiles []AdminTVProfileRef `json:"profiles" maxItems:"500" doc:"The whole set; each profile once. Empty takes the collection away from every profile"`
}
type AdminTVCollectionProfilesInput struct {
	CollectionID string `path:"collection_id" maxLength:"64" doc:"A collection id from the admin collection list"`
}
type AdminTVCollectionProfilesUpdateInput struct {
	RawBody      []byte
	CollectionID string `path:"collection_id" maxLength:"64" doc:"A collection id from the admin collection list"`
	Body         AdminTVCollectionProfilesBody
}
type AdminTVCollectionProfilesOutput struct {
	Body AdminTVCollectionProfiles
}

// draft is the body as the service creates it. raw is the body's own JSON,
// at is where it sits in the request, and autoNumber is what an omitted
// auto_number means.
func (c AdminTVChannelCreate) draft(raw json.RawMessage, at string, autoNumber bool) (tv.ChannelDraft, *Problem) {
	if p := rejectNullsAt(raw, at, nil); p != nil {
		return tv.ChannelDraft{}, p
	}
	channel := tv.Channel{Name: c.Name, Enabled: true, GuideMinSeconds: tv.DefaultGuideMinSeconds}
	draft := tv.ChannelDraft{AutoNumber: autoNumber, Channel: AdminTVChannelPatch{
		Number: c.Number, Callsign: c.Callsign, ContentRating: c.ContentRating, Tags: c.Tags, Enabled: c.Enabled,
		Color: c.Color, GuideMinDurationSeconds: c.GuideMinDurationSeconds, ProgramKind: c.ProgramKind,
		OnScreenLogo: c.OnScreenLogo,
	}.apply(channel, nil)}
	if c.AutoNumber != nil {
		draft.AutoNumber = *c.AutoNumber
	}
	if c.CollectionIDs != nil {
		draft.CollectionIDs = adminTVIDs(*c.CollectionIDs)
	}
	if c.ScheduleRule != nil {
		var members struct {
			Rule json.RawMessage `json:"schedule_rule"`
		}
		_ = json.Unmarshal(raw, &members) // the framework already judged the shape
		if p := adminTVRuleNulls(members.Rule, at+".schedule_rule"); p != nil {
			return tv.ChannelDraft{}, p
		}
		edit, p := c.ScheduleRule.edit(at + ".schedule_rule")
		if p != nil {
			return tv.ChannelDraft{}, p
		}
		draft.Rule = &edit
	}
	return draft, nil
}

// adminTVDraftProblem renders a creation's failure. With several drafts it
// names the one that failed.
func adminTVDraftProblem(err error, several bool) *Problem {
	at := locationBody
	if batch, ok := errors.AsType[*tv.BatchError](err); ok {
		if err = batch.Err; several {
			at += ".items[" + strconv.Itoa(batch.Index) + "]"
		}
	}
	return adminTVProblem(err, adminTVChannelNoun, at)
}

func adminTVChannelRefs(channels []tv.ChannelRef) []AdminTVChannelRef {
	out := make([]AdminTVChannelRef, 0, len(channels))
	for _, channel := range channels {
		out = append(out, AdminTVChannelRef{ID: ID(channel.ID), Name: channel.Name})
	}
	return out
}

func adminTVCollectionProfilesOf(collectionID string, profiles []tv.GrantedProfile) AdminTVCollectionProfiles {
	out := AdminTVCollectionProfiles{CollectionID: ID(collectionID), Profiles: make([]AdminTVGrantedProfile, 0, len(profiles))}
	for _, profile := range profiles {
		out.Profiles = append(out.Profiles, adminTVGrantedProfileOf(profile))
	}
	return out
}

func adminTVGrantedProfileOf(profile tv.GrantedProfile) AdminTVGrantedProfile {
	return AdminTVGrantedProfile{
		UserID: IDFromInt(int64(profile.UserID)), ProfileID: ID(profile.ProfileID),
		UserName: profile.UserName, ProfileName: profile.ProfileName, IsChild: profile.IsChild,
	}
}

func registerAdminTVBuilder(reg *Registry) {
	registerAdminTVChannelCopies(reg)
	registerAdminTVChannelPlaces(reg)
	registerAdminTVCollectionProfiles(reg)
}

func registerAdminTVChannelCopies(reg *Registry) {
	duplicate := adminTVOperation(http.MethodPost, "/channels/{channel_id}/duplicate", "duplicateAdminTVChannel",
		"Create a channel that is a copy of another: its callsign, tags, content rating, color, minimum guide duration, schedule rule (including seed and anchor) and the collections that list it. The copy starts turned off with no logo or timeline. Its first build continues the original's schedule if the rules still match. Editing the copy's rule before activation starts its own schedule. The copy gets the next free number unless one is sent. Answers the new channel as createAdminTVChannel does.")
	duplicate.DefaultStatus = http.StatusCreated
	duplicate.Errors = append(duplicate.Errors, http.StatusNotFound, http.StatusConflict)
	Register(reg, duplicate, func(ctx context.Context, in *AdminTVChannelDuplicateInput) (*AdminTVChannelWrittenCreatedOutput, error) {
		svc, p := reg.adminTV()
		if p != nil {
			return nil, p
		}
		if p := rejectNonNullableNulls(in.RawBody, nil); p != nil {
			return nil, p
		}
		var name, number string
		if in.Body.Name != nil {
			name = *in.Body.Name
		}
		if in.Body.Number != nil {
			number = *in.Body.Number
		}
		created, err := svc.DuplicateAdminTVChannel(ctx, in.ChannelID, name, number)
		if err != nil {
			return nil, adminTVProblem(err, adminTVChannelNoun, locationBody)
		}
		body := adminTVChannelWrittenOf(ctx, created.ChannelWrite)
		return &AdminTVChannelWrittenCreatedOutput{Location: Prefix + "/admin/tv/channels/" + created.ID, ETag: body.ETag, Body: body}, nil
	})

	bulk := adminTVOperation(http.MethodPost, "/channels/bulk-create", "bulkCreateAdminTVChannels",
		"Create up to 50 scheduled channels at once, each as createAdminTVChannel would, with its schedule rule and collections. Every draft is created or none is: one that does not validate answers 422 naming the item, and one past the server's 500 channels answers 409; nothing is created. A draft that names no number gets the next free one, the drafts counting on from each other, unless it sends auto_number false, which leaves it without one. Both the dry run and the write reject the first item that would take a manual collection past 10000 channels. With dry_run nothing is written and each item answers the number it would get and how many titles its rule selects now; a dry run past the 500 channels answers 409 as the write would, and one that takes longer than about 45 seconds answers 503. On a write, channels that are on and have a rule are built one after the other before the answer, within about 45 seconds in all; each item's warnings says what its build found, or that it was left to a background run.")
	bulk.DefaultStatus = http.StatusOK
	bulk.Errors = append(bulk.Errors, http.StatusConflict)
	Register(reg, bulk, func(ctx context.Context, in *AdminTVChannelBulkCreateInput) (*AdminTVChannelBulkCreateOutput, error) {
		svc, p := reg.adminTV()
		if p != nil {
			return nil, p
		}
		// A null dry_run must not read as false and write.
		if p := rejectNonNullableNulls(in.RawBody, nil); p != nil {
			return nil, p
		}
		var raw struct {
			Items []json.RawMessage `json:"items"`
		}
		_ = json.Unmarshal(in.RawBody, &raw) // the framework already judged the shape
		drafts := make([]tv.ChannelDraft, len(in.Body.Items))
		for i, item := range in.Body.Items {
			var itemRaw json.RawMessage
			if i < len(raw.Items) {
				itemRaw = raw.Items[i]
			}
			if drafts[i], p = item.draft(itemRaw, locationBody+".items["+strconv.Itoa(i)+"]", true); p != nil {
				return nil, p
			}
			if in.Body.StartNumber != nil {
				drafts[i].NumberFrom = *in.Body.StartNumber
			}
		}
		results, err := svc.CreateAdminTVChannels(ctx, drafts, in.Body.DryRun)
		if err != nil {
			return nil, adminTVDraftProblem(err, true)
		}
		body := AdminTVChannelBulkCreateResult{DryRun: in.Body.DryRun, Items: make([]AdminTVChannelBulkCreateItem, 0, len(results))}
		for _, result := range results {
			item := AdminTVChannelBulkCreateItem{Number: result.Number, Warnings: adminTVWarnings(result.Warnings),
				NumberInUse: result.NumberInUse, NumberUsedBy: adminTVChannelRefs(result.NumberUsedBy)}
			if result.Counted {
				item.TitleCount, item.MovieCount, item.SeriesCount = new(result.Movies+result.Series), new(result.Movies), new(result.Series)
			}
			if !in.Body.DryRun {
				item.Channel = new(adminTVChannelWrittenOf(ctx, result.ChannelWrite))
			}
			body.Items = append(body.Items, item)
		}
		return &AdminTVChannelBulkCreateOutput{Body: body}, nil
	})
}

func registerAdminTVChannelPlaces(reg *Registry) {
	numbers := adminTVOperation(http.MethodGet, "/channel-numbers", "getAdminTVChannelNumbers",
		"Read the next free channel number and, with number, whether a channel already has that number and which. Numbers are labels: two channels may share one, so a clash is something to warn about, never a refusal.")
	Register(reg, numbers, func(ctx context.Context, in *AdminTVChannelNumbersInput) (*AdminTVChannelNumbersOutput, error) {
		svc, p := reg.adminTV()
		if p != nil {
			return nil, p
		}
		answer, err := svc.AdminTVChannelNumbers(ctx, in.Number)
		if err != nil {
			return nil, adminTVProblem(err, adminTVChannelNoun, locationBody)
		}
		body := AdminTVChannelNumbers{NextNumber: answer.Next, Number: in.Number, UsedBy: adminTVChannelRefs(answer.UsedBy)}
		return &AdminTVChannelNumbersOutput{Body: body}, nil
	})

	collections := adminTVOperation(http.MethodPut, "/channels/{channel_id}/collections", "replaceAdminTVChannelCollections",
		"Replace the whole set of TV collections that list a channel. The channel leaves the collections not named and joins each new one at its end; a collection it stays in keeps its order. Every collection changed gets a new validator, as replaceAdminTVCollectionChannels gives it. It takes no If-Match: the channel's validator does not cover collection_ids. A collection named twice or one that does not exist is refused and nothing changes. Answers the channel.")
	collections.Errors = append(collections.Errors, http.StatusNotFound)
	Register(reg, collections, func(ctx context.Context, in *AdminTVChannelCollectionsInput) (*AdminTVChannelOutput, error) {
		svc, p := reg.adminTV()
		if p != nil {
			return nil, p
		}
		if p := rejectNonNullableNulls(in.RawBody, nil); p != nil {
			return nil, p
		}
		channel, err := svc.ReplaceAdminTVChannelCollections(ctx, in.ChannelID, adminTVIDs(in.Body.CollectionIDs))
		if err != nil {
			return nil, adminTVProblem(err, adminTVChannelNoun, locationBody)
		}
		body := adminTVChannelOf(ctx, channel)
		return &AdminTVChannelOutput{ETag: body.ETag, Body: body}, nil
	})
}

func registerAdminTVCollectionProfiles(reg *Registry) {
	list := adminTVOperation(http.MethodGet, "/collections/{collection_id}/profiles", "listAdminTVCollectionProfiles",
		"List every profile a TV collection is granted to, each with its account's name, its own name and whether it is a child profile. getAdminTVCollection lists the first 200 of them; this lists all.")
	list.Errors = append(list.Errors, http.StatusNotFound)
	Register(reg, list, func(ctx context.Context, in *AdminTVCollectionProfilesInput) (*AdminTVCollectionProfilesOutput, error) {
		svc, p := reg.adminTV()
		if p != nil {
			return nil, p
		}
		profiles, err := svc.AdminTVCollectionProfiles(ctx, in.CollectionID)
		if err != nil {
			return nil, adminTVProblem(err, adminTVCollectionNoun, locationBody)
		}
		return &AdminTVCollectionProfilesOutput{Body: adminTVCollectionProfilesOf(in.CollectionID, profiles)}, nil
	})

	replace := adminTVOperation(http.MethodPut, "/collections/{collection_id}/profiles", "replaceAdminTVCollectionProfiles",
		"Replace the whole set of profiles a TV collection is granted to. A grant is the profile's own collection allowance, as replaceAdminTVProfileAccess writes it. A profile left out loses this collection and keeps its other grants; one that already holds it keeps who gave it and when. A grant lifts no library restriction and no rating ceiling. A profile named twice or one that does not exist is refused and nothing changes. It takes no If-Match: the collection's validator does not cover who it is granted to. Works while TV channels are turned off.")
	replace.Errors = append(replace.Errors, http.StatusNotFound)
	Register(reg, replace, func(ctx context.Context, in *AdminTVCollectionProfilesUpdateInput) (*AdminTVCollectionProfilesOutput, error) {
		svc, p := reg.adminTV()
		if p != nil {
			return nil, p
		}
		if p := rejectNonNullableNulls(in.RawBody, nil); p != nil {
			return nil, p
		}
		profiles := make([]tv.ProfileRef, len(in.Body.Profiles))
		for i, profile := range in.Body.Profiles {
			userID, p := profile.UserID.positive(locationBody + ".profiles[" + strconv.Itoa(i) + "].user_id")
			if p != nil {
				return nil, p
			}
			profiles[i] = tv.ProfileRef{UserID: userID, ProfileID: string(profile.ProfileID)}
		}
		granted, err := svc.ReplaceAdminTVCollectionProfiles(ctx, in.CollectionID, profiles, claimsFrom(ctx).UserID)
		if err != nil {
			return nil, adminTVProblem(err, adminTVCollectionNoun, locationBody)
		}
		return &AdminTVCollectionProfilesOutput{Body: adminTVCollectionProfilesOf(in.CollectionID, granted)}, nil
	})
}
