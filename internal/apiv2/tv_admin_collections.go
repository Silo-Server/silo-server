package apiv2

import (
	"context"
	"net/http"

	"github.com/Silo-Server/silo-server/internal/tv"
)

// AdminTVGrantedProfile names one profile a collection is granted to.
type AdminTVGrantedProfile struct {
	UserID      ID     `json:"user_id" doc:"The account that owns the profile"`
	ProfileID   ID     `json:"profile_id"`
	UserName    string `json:"user_name" doc:"The account's sign-in name; data, not translated. Empty when the account has none" example:"sam"`
	ProfileName string `json:"profile_name" doc:"The profile's display name; data, not translated" example:"Kids"`
	IsChild     bool   `json:"is_child" doc:"Whether it is a child profile, which sees only the channels of collections granted to it"`
}

// AdminTVCollection is a collection as an administrator edits it: a named
// group of channels, and the unit granted to a profile. Its etag validates
// the collection together with its channel list, and nothing else: who the
// collection is granted to is read with it and changes without it.
type AdminTVCollection struct {
	ID                  ID                        `json:"id"`
	ETag                string                    `json:"etag" doc:"Validator of the collection and its channel list; send it as If-Match"`
	Name                string                    `json:"name" doc:"Display name; data, not translated" example:"Kids"`
	SortOrder           int                       `json:"sort_order" doc:"Places the collection among the others; lower comes first, ties oldest first"`
	ChannelOrder        string                    `json:"channel_order" enum:"manual,number,name" doc:"How the collection orders its channels: manual follows channel_ids, the others sort by each channel's number or name"`
	DefaultVisible      bool                      `json:"default_visible" doc:"Whether a profile that was granted nothing is shown the collection. It grants nothing: a child profile sees a collection only when it is granted"`
	ChannelIDs          []ID                      `json:"channel_ids" doc:"The collection's own channels in manual order; empty, never null, and empty on summary pages. The channels of the groups it keeps in sync are the sources', read a page at a time with listAdminTVSourceChannels (group, enabled=true, present=true)"`
	ChannelCount        int                       `json:"channel_count" minimum:"0" doc:"How many channels the collection holds: its own, and its groups' switched-on channels as they are now, less those left out"`
	Groups              []AdminTVCollectionGroup  `json:"groups" doc:"The source groups the collection keeps in sync; empty, never null"`
	LeftOutChannelIDs   []ID                      `json:"left_out_channel_ids" doc:"Channels of those groups the collection does not hold; empty, never null, and empty on summary pages"`
	Follows             *AdminTVCollectionFollows `json:"follows,omitempty" doc:"Deprecated: read groups. Present when the collection keeps one group in sync and holds nothing else"`
	GrantedProfileCount int                       `json:"granted_profile_count" minimum:"0" doc:"How many profiles the collection is granted to; listAdminTVCollectionProfiles lists them. Not covered by etag"`
	CreatedAt           Instant                   `json:"created_at"`
	UpdatedAt           Instant                   `json:"updated_at"`
}

// AdminTVCollectionBody creates a collection, or changes the members it
// carries.
type AdminTVCollectionBody struct {
	Name           *string `json:"name,omitempty" minLength:"1" maxLength:"200" doc:"Required to create"`
	SortOrder      *int    `json:"sort_order,omitempty" minimum:"-1000000" maximum:"1000000" doc:"0 when a new collection omits it"`
	ChannelOrder   *string `json:"channel_order,omitempty" enum:"manual,number,name" doc:"manual when a new collection omits it"`
	DefaultVisible *bool   `json:"default_visible,omitempty" doc:"True when a new collection omits it"`
}

// AdminTVCollectionGroup is a source group a collection keeps in sync.
type AdminTVCollectionGroup struct {
	SourceID     ID     `json:"source_id" doc:"The live source, as listAdminTVSources lists it"`
	Group        string `json:"group" doc:"The group, as listAdminTVSourceGroups names it; data, not translated" example:"News"`
	State        string `json:"state" enum:"following,group_missing,source_missing" doc:"following: the source lists channels in the group. group_missing: it lists none now (the group was renamed or removed). source_missing: the source is deleted. Either way it gives the collection nothing and is kept; a group that comes back does again"`
	ChannelCount int    `json:"channel_count" minimum:"0" doc:"How many channels it gives the collection: switched on, not left out, and not the collection's own already"`
	LeftOutCount int    `json:"left_out_count" minimum:"0" doc:"How many of its channels are left out"`
}

// AdminTVCollectionContentsBody is everything a collection holds.
type AdminTVCollectionContentsBody struct {
	ChannelIDs        []AdminTVID       `json:"channel_ids" maxItems:"10000" doc:"The collection's own channels, in manual order; each once"`
	Groups            []AdminTVGroupRef `json:"groups" maxItems:"100" doc:"The source groups it keeps in sync; each once"`
	LeftOutChannelIDs []AdminTVID       `json:"left_out_channel_ids,omitempty" maxItems:"10000" doc:"Channels it does not hold although a group has them. One that is also in channel_ids is held"`
}

type AdminTVCollectionContentsInput struct {
	RawBody      []byte
	CollectionID string `path:"collection_id" maxLength:"64" doc:"A collection id from the admin collection list"`
	IfMatch      string `header:"If-Match"`
	IfNoneMatch  string `header:"If-None-Match"`
	Body         AdminTVCollectionContentsBody
}

// AdminTVCollectionFollows is the source group a collection follows.
type AdminTVCollectionFollows struct {
	SourceID ID     `json:"source_id" doc:"The live source, as listAdminTVSources lists it"`
	Group    string `json:"group" doc:"The group, as listAdminTVSourceGroups names it; data, not translated" example:"News"`
	State    string `json:"state" enum:"following,group_missing,source_missing" doc:"following: the source lists channels in the group. group_missing: it lists none now (the group was renamed or removed): the collection is empty, is not shown to viewers, and is kept. source_missing: the source is deleted; likewise"`
}

// AdminTVGroupRef names a group of a live source.
type AdminTVGroupRef struct {
	SourceID AdminTVID `json:"source_id" doc:"A live source, as listAdminTVSources lists it"`
	Group    string    `json:"group" minLength:"1" maxLength:"1000" doc:"One of its groups, exactly as listAdminTVSourceGroups names it" example:"News"`
}

// AdminTVCollectionCreateBody is a new collection: an edit's members, and
// at most one of follows and from_group.
type AdminTVCollectionCreateBody struct {
	AdminTVCollectionBody
	Follows   *AdminTVGroupRef `json:"follows,omitempty" doc:"Make a collection that follows this source group: its channels are the group's switched-on channels at every read. Its channel_order is number when omitted"`
	FromGroup *AdminTVGroupRef `json:"from_group,omitempty" doc:"Make an ordinary collection that starts with the switched-on channels this source group holds now, in number order: a one-off copy, which the source's later changes do not touch. Not with follows"`
}

// AdminTVCollectionChannelsBody replaces a collection's channel list.
type AdminTVCollectionChannelsBody struct {
	ChannelIDs []AdminTVID `json:"channel_ids" maxItems:"10000" doc:"The whole list, in manual order; each channel once. At most 10000 (tv.MaxCollectionChannels), as many as a collection of its own holds"`
}

type AdminTVCollectionListInput struct {
	CursorListInput
	Summary bool `query:"summary" doc:"Return counts with an empty channel_ids array. Read a collection individually to edit its channels."`
}

type AdminTVCollectionListOutput struct {
	Body Collection[AdminTVCollection]
}
type AdminTVCollectionOutput struct {
	ETag string `header:"ETag"`
	Body AdminTVCollection
}
type AdminTVCollectionGetInput struct {
	CollectionID string `path:"collection_id" maxLength:"64" doc:"A collection id from the admin collection list"`
}
type AdminTVCollectionCreatedOutput struct {
	Location string `header:"Location"`
	ETag     string `header:"ETag"`
	Body     AdminTVCollection
}
type AdminTVCollectionIDInput struct {
	CollectionID string `path:"collection_id" maxLength:"64" doc:"A collection id from the admin collection list"`
	IfMatch      string `header:"If-Match"`
	IfNoneMatch  string `header:"If-None-Match"`
}
type AdminTVCollectionCreateInput struct {
	RawBody []byte
	Body    AdminTVCollectionCreateBody
}
type AdminTVCollectionUpdateInput struct {
	RawBody      []byte
	CollectionID string `path:"collection_id" maxLength:"64" doc:"A collection id from the admin collection list"`
	IfMatch      string `header:"If-Match"`
	IfNoneMatch  string `header:"If-None-Match"`
	Body         AdminTVCollectionBody
}
type AdminTVCollectionChannelsInput struct {
	RawBody      []byte
	CollectionID string `path:"collection_id" maxLength:"64" doc:"A collection id from the admin collection list"`
	IfMatch      string `header:"If-Match"`
	IfNoneMatch  string `header:"If-None-Match"`
	Body         AdminTVCollectionChannelsBody
}

func adminTVCollectionTag(ctx context.Context, collection tv.Collection) EntityTag {
	return RenderETag(adminTVScope(ctx, "admin-tv-collections"), collection.ID, collection.Revision)
}

func adminTVCollectionOf(ctx context.Context, c tv.AdminCollection) AdminTVCollection {
	out := AdminTVCollection{
		ID: ID(c.ID), ETag: adminTVCollectionTag(ctx, c.Collection).String(), Name: c.Name, SortOrder: c.SortOrder,
		ChannelOrder: string(c.ChannelOrder), DefaultVisible: c.DefaultVisible, ChannelIDs: adminTVIDList(c.ChannelIDs), ChannelCount: c.ChannelCount,
		GrantedProfileCount: c.GrantedProfileCount, CreatedAt: NewInstant(c.CreatedAt), UpdatedAt: NewInstant(c.UpdatedAt),
	}
	out.LeftOutChannelIDs = adminTVIDList(c.LeftOut)
	out.Groups = make([]AdminTVCollectionGroup, 0, len(c.SyncedGroups))
	held, leftOut := 0, 0
	for _, group := range c.SyncedGroups {
		out.Groups = append(out.Groups, AdminTVCollectionGroup{SourceID: ID(group.SourceID), Group: group.Group, State: group.State,
			ChannelCount: group.Channels, LeftOutCount: group.LeftOut})
		held, leftOut = held+group.Channels, leftOut+group.LeftOut
	}
	if len(c.SyncedGroups) == 1 && held == c.ChannelCount && leftOut == 0 && len(c.ChannelIDs) == 0 {
		group := c.SyncedGroups[0]
		out.Follows = &AdminTVCollectionFollows{SourceID: ID(group.SourceID), Group: group.Group, State: group.State}
	}
	return out
}

// apply returns collection with the body's members set.
func (b AdminTVCollectionBody) apply(collection tv.Collection) tv.Collection {
	if b.Name != nil {
		collection.Name = *b.Name
	}
	if b.SortOrder != nil {
		collection.SortOrder = *b.SortOrder
	}
	if b.ChannelOrder != nil {
		collection.ChannelOrder = tv.ChannelOrder(*b.ChannelOrder)
	}
	if b.DefaultVisible != nil {
		collection.DefaultVisible = *b.DefaultVisible
	}
	return collection
}

const (
	opListAdminTVCollections = "listAdminTVCollections"
	adminTVCollectionNoun    = "TV collection"
)

// loadAdminTVCollection is the load step of a guarded collection write.
func loadAdminTVCollection(ctx context.Context, svc AdminTVService, id string) func() (tv.AdminCollection, EntityTag, error) {
	return func() (tv.AdminCollection, EntityTag, error) {
		collection, err := svc.GetAdminTVCollection(ctx, id)
		if err != nil {
			return tv.AdminCollection{}, EntityTag{}, err
		}
		return collection, adminTVCollectionTag(ctx, collection.Collection), nil
	}
}

func registerAdminTVCollections(reg *Registry) {
	cursors := NewCursors(reg.deps.CursorSecret)
	Register(reg, adminTVOperation(http.MethodGet, "/collections", opListAdminTVCollections,
		"List the server's TV collections in lineup order. Use summary=true to read counts without the channel and profile lists. Readable while TV channels are turned off."),
		func(ctx context.Context, in *AdminTVCollectionListInput) (*AdminTVCollectionListOutput, error) {
			svc, p := reg.adminTV()
			if p != nil {
				return nil, p
			}
			scope := CursorScope{OperationID: opListAdminTVCollections, Security: adminTVScope(ctx, "collections"), Filter: "v1", Sort: "sort_order,created_at", Tiebreaker: "id"}
			if in.Summary {
				scope.Filter = "v1/summary"
			}
			var after *tv.CollectionPageKey
			if in.Cursor != "" {
				after = new(tv.CollectionPageKey)
				if p := cursors.Decode(scope, in.Cursor, after); p != nil {
					return nil, p
				}
			}
			collections, more, err := svc.ListAdminTVCollections(ctx, after, in.Limit, in.Summary)
			if err != nil {
				return nil, adminTVProblem(err, adminTVCollectionNoun, locationBody)
			}
			items := make([]AdminTVCollection, 0, len(collections))
			for _, collection := range collections {
				items = append(items, adminTVCollectionOf(ctx, collection))
			}
			next := ""
			if more && len(collections) > 0 {
				last := collections[len(collections)-1]
				if next, err = cursors.Encode(scope, tv.CollectionPageKey{SortOrder: last.SortOrder, CreatedAt: last.CreatedAt, ID: last.ID}); err != nil {
					return nil, serviceProblem(err)
				}
			}
			return &AdminTVCollectionListOutput{Body: Paginated(items, next)}, nil
		})

	// Not a conditional read, for the reason getAdminTVChannel is not: the
	// validator does not cover who the collection is granted to.
	get := adminTVOperation(http.MethodGet, "/collections/{collection_id}", "getAdminTVCollection",
		"Read one TV collection with its channels, how many profiles it is granted to, and the validator its writes take. The read is not conditional: the validator does not cover granted_profile_count.")
	get.Errors = append(get.Errors, http.StatusNotFound)
	Register(reg, get, func(ctx context.Context, in *AdminTVCollectionGetInput) (*AdminTVCollectionOutput, error) {
		svc, p := reg.adminTV()
		if p != nil {
			return nil, p
		}
		collection, tag, err := loadAdminTVCollection(ctx, svc, in.CollectionID)()
		if err != nil {
			return nil, adminTVProblem(err, adminTVCollectionNoun, locationBody)
		}
		return &AdminTVCollectionOutput{ETag: tag.String(), Body: adminTVCollectionOf(ctx, collection)}, nil
	})

	registerAdminTVCollectionOrder(reg)
	registerAdminTVCollectionWrites(reg)
}

func registerAdminTVCollectionWrites(reg *Registry) {
	create := adminTVOperation(http.MethodPost, "/collections", "createAdminTVCollection",
		"Create a TV collection: an empty one, which replaceAdminTVCollectionChannels fills; one that follows a live source's group (follows); or one that starts with a group's switched-on channels (from_group). A server holds at most 200 collections; one more answers 409. Works while TV channels are turned off.")
	create.DefaultStatus = http.StatusCreated
	create.Errors = append(create.Errors, http.StatusConflict)
	Register(reg, create, func(ctx context.Context, in *AdminTVCollectionCreateInput) (*AdminTVCollectionCreatedOutput, error) {
		svc, p := reg.adminTV()
		if p != nil {
			return nil, p
		}
		if p := rejectNonNullableNulls(in.RawBody, nil); p != nil {
			return nil, p
		}
		// The body is the edit's, where name is optional; a creation without
		// one is refused by the service, naming the member.
		collection := in.Body.apply(tv.Collection{ChannelOrder: tv.ChannelOrderManual, DefaultVisible: true})
		var created tv.AdminCollection
		var err error
		switch {
		case in.Body.Follows != nil && in.Body.FromGroup != nil:
			return nil, adminTVProblem(&tv.FieldError{Field: "from_group", Detail: "cannot be sent with follows"}, adminTVCollectionNoun, locationBody)
		case in.Body.Follows != nil:
			collection.Groups = []tv.CollectionGroup{{SourceID: string(in.Body.Follows.SourceID), Group: in.Body.Follows.Group}}
			if in.Body.ChannelOrder == nil {
				collection.ChannelOrder = tv.ChannelOrderNumber
			}
			created, err = svc.CreateAdminTVCollection(ctx, collection)
		case in.Body.FromGroup != nil:
			if in.Body.ChannelOrder == nil {
				collection.ChannelOrder = tv.ChannelOrderNumber
			}
			created, err = svc.CreateAdminTVCollectionFromGroup(ctx, collection, string(in.Body.FromGroup.SourceID), in.Body.FromGroup.Group)
		default:
			created, err = svc.CreateAdminTVCollection(ctx, collection)
		}
		if err != nil {
			return nil, adminTVProblem(err, adminTVCollectionNoun, locationBody)
		}
		body := adminTVCollectionOf(ctx, created)
		return &AdminTVCollectionCreatedOutput{Location: Prefix + "/admin/tv/collections/" + created.ID, ETag: body.ETag, Body: body}, nil
	})

	Register(reg, adminTVGuardedOperation(http.MethodPatch, "/collections/{collection_id}", "updateAdminTVCollection",
		"Change a TV collection; omitted members keep their values. Its channels are changed with replaceAdminTVCollectionChannels.", http.StatusNotFound),
		func(ctx context.Context, in *AdminTVCollectionUpdateInput) (*AdminTVCollectionOutput, error) {
			svc, p := reg.adminTV()
			if p != nil {
				return nil, p
			}
			if p := rejectNonNullableNulls(in.RawBody, nil); p != nil {
				return nil, p
			}
			updated, p := adminTVGuarded(in.IfMatch, in.IfNoneMatch, adminTVCollectionNoun, loadAdminTVCollection(ctx, svc, in.CollectionID),
				func(current tv.AdminCollection) (tv.AdminCollection, error) {
					return svc.UpdateAdminTVCollection(ctx, in.Body.apply(current.Collection))
				})
			if p != nil {
				return nil, p
			}
			body := adminTVCollectionOf(ctx, updated)
			return &AdminTVCollectionOutput{ETag: body.ETag, Body: body}, nil
		})

	Register(reg, adminTVGuardedOperation(http.MethodDelete, "/collections/{collection_id}", "deleteAdminTVCollection",
		"Delete a TV collection. Its channels stay; every profile's grant of it and hidden mark for it go with it, so a child profile that was granted only this collection sees no channel afterwards.", http.StatusNotFound),
		func(ctx context.Context, in *AdminTVCollectionIDInput) (*struct{}, error) {
			svc, p := reg.adminTV()
			if p != nil {
				return nil, p
			}
			_, p = adminTVGuarded(in.IfMatch, in.IfNoneMatch, adminTVCollectionNoun, loadAdminTVCollection(ctx, svc, in.CollectionID),
				func(current tv.AdminCollection) (struct{}, error) {
					return struct{}{}, svc.DeleteAdminTVCollection(ctx, current.ID, current.Revision)
				})
			if p != nil {
				return nil, p
			}
			return nil, nil
		})

	registerAdminTVCollectionUnfollow(reg)
	Register(reg, adminTVGuardedOperation(http.MethodPut, "/collections/{collection_id}/contents", "replaceAdminTVCollectionContents",
		"Replace everything a TV collection holds in one write: channels of its own, source groups it keeps in sync, and channels left out of those groups. A channel, group or source that does not exist, or one named twice, is refused and the collection stays as it was; a group it already keeps may have lost its source.", http.StatusNotFound),
		func(ctx context.Context, in *AdminTVCollectionContentsInput) (*AdminTVCollectionOutput, error) {
			svc, p := reg.adminTV()
			if p != nil {
				return nil, p
			}
			if p := rejectNonNullableNulls(in.RawBody, nil); p != nil {
				return nil, p
			}
			contents := tv.CollectionContents{ChannelIDs: adminTVIDs(in.Body.ChannelIDs), LeftOut: adminTVIDs(in.Body.LeftOutChannelIDs)}
			for _, group := range in.Body.Groups {
				contents.Groups = append(contents.Groups, tv.CollectionGroup{SourceID: string(group.SourceID), Group: group.Group})
			}
			updated, p := adminTVGuarded(in.IfMatch, in.IfNoneMatch, adminTVCollectionNoun, loadAdminTVCollection(ctx, svc, in.CollectionID),
				func(current tv.AdminCollection) (tv.AdminCollection, error) {
					return svc.ReplaceAdminTVCollectionContents(ctx, current.ID, current.Revision, contents)
				})
			if p != nil {
				return nil, p
			}
			body := adminTVCollectionOf(ctx, updated)
			return &AdminTVCollectionOutput{ETag: body.ETag, Body: body}, nil
		})

	Register(reg, adminTVGuardedOperation(http.MethodPut, "/collections/{collection_id}/channels", "replaceAdminTVCollectionChannels",
		"Replace a TV collection's own channels, in the order given. A channel named twice, or one that does not exist, is refused and the list stays as it was. The groups it keeps in sync are not touched: replaceAdminTVCollectionContents changes everything it holds.", http.StatusNotFound),
		func(ctx context.Context, in *AdminTVCollectionChannelsInput) (*AdminTVCollectionOutput, error) {
			svc, p := reg.adminTV()
			if p != nil {
				return nil, p
			}
			if p := rejectNonNullableNulls(in.RawBody, nil); p != nil {
				return nil, p
			}
			channelIDs := adminTVIDs(in.Body.ChannelIDs)
			updated, p := adminTVGuarded(in.IfMatch, in.IfNoneMatch, adminTVCollectionNoun, loadAdminTVCollection(ctx, svc, in.CollectionID),
				func(current tv.AdminCollection) (tv.AdminCollection, error) {
					return svc.ReplaceAdminTVCollectionChannels(ctx, current.ID, current.Revision, channelIDs)
				})
			if p != nil {
				return nil, p
			}
			body := adminTVCollectionOf(ctx, updated)
			return &AdminTVCollectionOutput{ETag: body.ETag, Body: body}, nil
		})
}

// registerAdminTVCollectionUnfollow registers making a following collection
// an ordinary one.
func registerAdminTVCollectionUnfollow(reg *Registry) {
	Register(reg, adminTVGuardedOperation(http.MethodDelete, "/collections/{collection_id}/follows", "unfollowAdminTVCollection",
		"Stop keeping a TV collection's groups in sync: it keeps the channels it holds now, as its own, and the sources' later changes no longer touch them; read it again for its new validator. A collection that keeps no group in sync answers 422.", http.StatusNotFound),
		func(ctx context.Context, in *AdminTVCollectionIDInput) (*struct{}, error) {
			svc, p := reg.adminTV()
			if p != nil {
				return nil, p
			}
			_, p = adminTVGuarded(in.IfMatch, in.IfNoneMatch, adminTVCollectionNoun, loadAdminTVCollection(ctx, svc, in.CollectionID),
				func(current tv.AdminCollection) (tv.AdminCollection, error) {
					return svc.UnfollowAdminTVCollection(ctx, current.ID, current.Revision)
				})
			if p != nil {
				return nil, p
			}
			return nil, nil
		})
}
