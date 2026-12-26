package apiv2

import (
	"context"
	"net/http"
	"strconv"

	"github.com/Silo-Server/silo-server/internal/api/handlers"
	"github.com/Silo-Server/silo-server/internal/tv"
)

// On Now rows on Home are not sections: the section routes never answer one.
// These routes read and write them, the administrator's and a profile's own;
// each stands right after one of the profile's Home sections, or at the top.

// TVHomeRowsService is what the On Now row routes answer from
// (*handlers.TVHomeRowsHandler).
type TVHomeRowsService interface {
	ProfileHomeRows(ctx context.Context, userID int, profileID string, editing bool) (views []handlers.TVHomeRowView, revision string, err error)
	SaveProfileHomeRows(ctx context.Context, userID int, profileID, revision string, rows []handlers.TVHomeRowWrite) error
	ResetProfileHomeRows(ctx context.Context, userID int, profileID, revision string) error
	ProfileHomeRowsRevision(ctx context.Context, userID int, profileID string) (stored, full string, err error)
	HasHomeRows(ctx context.Context, userID int, profileID string) (bool, error)
	AdminHomeRows(ctx context.Context) ([]tv.HomeRow, string, error)
	SaveAdminHomeRows(ctx context.Context, revision string, rows []tv.HomeRow) error
}

// TVHomeRow is an On Now row as the acting profile reads it.
type TVHomeRow struct {
	ID           string  `json:"id" example:"4f2a7c1e-0d6b-4e8f-9a51-3b2c7d9e1f00"`
	Title        string  `json:"title" doc:"The row's title; empty for the client's own name for an On Now row" example:"News now"`
	Source       string  `json:"source" enum:"favorites,collection,group" doc:"Where the row's channels come from: the profile's favorites, one TV collection, or one group"`
	CollectionID string  `json:"collection_id,omitempty" doc:"The collection, for the collection source"`
	Group        string  `json:"group,omitempty" doc:"The group as listTVGroups names it, for the group source"`
	ItemLimit    int     `json:"item_limit" minimum:"1" maximum:"50" doc:"The most channels the row shows" example:"20"`
	After        *string `json:"after" nullable:"true" doc:"The Home section (an id as getHomeLayout names it) the row stands right after; null for the top. Without editing, always a section the profile is shown: a row after one it hid stands after the nearest shown section before it, and a row after one that is gone stands at the top. With editing, the section it was put after, hidden or not, while that section is still on the page"`
	Own          bool    `json:"own" doc:"The profile added the row; otherwise it is the administrator's"`
	Hidden       bool    `json:"hidden" doc:"The profile hid this row; only with editing"`
	Available    bool    `json:"available" doc:"False for a row of the profile's own whose channels it is not shown now (live TV off, or a collection or group it is not shown); only with editing, and Home leaves it out"`
}

// TVHomeRowList is the acting profile's On Now rows, in display order.
type TVHomeRowList struct {
	Collection[TVHomeRow]
}

// TVHomeRowListInput is the listTVHomeRows query.
type TVHomeRowListInput struct {
	Editing bool `query:"editing" doc:"Answer the rows for the profile's Home editor: the administrator's rows it hid (hidden true), its own rows whose channels it is not shown now (available false), and each row's own section"`
}

// TVHomeRowListOutput is the listTVHomeRows response.
type TVHomeRowListOutput struct {
	ETag string `header:"ETag" doc:"The validator of all the profile is shown here: the administrator's rows, its own, and its choices. replaceTVHomeRows takes it in If-Match, so a change of the administrator's rows refuses a save made over the older list"`
	Body TVHomeRowList
}

// TVHomeRowWrite is one row of replaceTVHomeRows.
type TVHomeRowWrite struct {
	ID           string  `json:"id,omitempty" maxLength:"64" doc:"The row: one of the administrator's (own false), or one of the profile's own; omitted for a new row of its own"`
	Own          bool    `json:"own" doc:"A row of the profile's own; otherwise one of the administrator's, which the profile may hide or place"`
	Title        string  `json:"title,omitempty" maxLength:"200" doc:"The title of a row of the profile's own"`
	Source       string  `json:"source,omitempty" doc:"Where the channels of a row of the profile's own come from: favorites, collection or group"`
	CollectionID string  `json:"collection_id,omitempty" maxLength:"64"`
	Group        string  `json:"group,omitempty" maxLength:"200"`
	ItemLimit    int     `json:"item_limit,omitempty" minimum:"0" maximum:"50" doc:"The most channels a row of the profile's own shows; 0 or omitted for 20"`
	After        *string `json:"after" nullable:"true" minLength:"1" maxLength:"128" doc:"The Home section the row stands right after; null for the top"`
	Hidden       bool    `json:"hidden,omitempty" doc:"Hide this row: one of the administrator's, or one of the profile's own"`
}

// TVHomeRowReplace is the replaceTVHomeRows body.
type TVHomeRowReplace struct {
	Items []TVHomeRowWrite `json:"items" maxItems:"200" doc:"Every row, in display order: rows after the same section keep this order. A row of the administrator's the profile is not shown, or that is gone, is passed over"`
}

// TVHomeRowReplaceInput is the replaceTVHomeRows request.
type TVHomeRowReplaceInput struct {
	IfMatch     string `header:"If-Match"`
	IfNoneMatch string `header:"If-None-Match"`
	Body        TVHomeRowReplace
}

// TVHomeRowReplaceOutput is the replaceTVHomeRows response: no body, and the
// rows' validator after the write.
type TVHomeRowReplaceOutput struct {
	ETag string `header:"ETag"`
}

// AdminTVHomeRow is one of the administrator's On Now rows.
type AdminTVHomeRow struct {
	ID           string  `json:"id,omitempty" maxLength:"64" doc:"The row; omitted for a new one"`
	Title        string  `json:"title" maxLength:"200" doc:"The row's title; empty for each client's own name for an On Now row"`
	Source       string  `json:"source" enum:"favorites,collection,group"`
	CollectionID string  `json:"collection_id,omitempty" maxLength:"64"`
	Group        string  `json:"group,omitempty" maxLength:"200"`
	ItemLimit    int     `json:"item_limit" minimum:"1" maximum:"50"`
	After        *string `json:"after" nullable:"true" minLength:"1" maxLength:"128" doc:"The Home section (an admin section id) the row stands right after; null for the top"`
	Enabled      bool    `json:"enabled" doc:"The row reaches profiles"`
}

// AdminTVHomeRowList is the administrator's On Now rows, in their order.
type AdminTVHomeRowList struct {
	Collection[AdminTVHomeRow]
}

// AdminTVHomeRowListInput is the listAdminTVHomeRows request.
type AdminTVHomeRowListInput struct {
	IfMatch     string `header:"If-Match"`
	IfNoneMatch string `header:"If-None-Match"`
}

// AdminTVHomeRowListOutput is the listAdminTVHomeRows response.
type AdminTVHomeRowListOutput struct {
	Status int
	ETag   string `header:"ETag"`
	Body   AdminTVHomeRowList
}

// AdminTVHomeRowReplace is the replaceAdminTVHomeRows body.
type AdminTVHomeRowReplace struct {
	Items []AdminTVHomeRow `json:"items" maxItems:"50"`
}

// AdminTVHomeRowReplaceInput is the replaceAdminTVHomeRows request.
type AdminTVHomeRowReplaceInput struct {
	IfMatch     string `header:"If-Match"`
	IfNoneMatch string `header:"If-None-Match"`
	Body        AdminTVHomeRowReplace
}

// AdminTVHomeRowReplaceOutput is the replaceAdminTVHomeRows response.
type AdminTVHomeRowReplaceOutput struct {
	ETag string `header:"ETag"`
	Body AdminTVHomeRowList
}

func (reg *Registry) tvHomeRows() (TVHomeRowsService, *Problem) {
	if reg.deps.TVHomeRows == nil {
		return nil, unavailable(tvDomain)
	}
	return reg.deps.TVHomeRows, nil
}

// tvHomeRowsTag is the validator of the acting profile's rows at revision:
// the administrator's it is shown, its own, and its choices.
func tvHomeRowsTag(ctx context.Context, revision string) EntityTag {
	return RenderETag("tv-home-rows:"+strconv.Itoa(claimsFrom(ctx).UserID)+":"+profileFrom(ctx), revision, 1)
}

// adminTVHomeRowsTag is the validator of the administrator's rows at revision.
func adminTVHomeRowsTag(ctx context.Context, revision string) EntityTag {
	return RenderETag("admin-tv-home-rows:"+strconv.Itoa(claimsFrom(ctx).UserID)+":"+profileFrom(ctx)+":"+viewerScopeDigest(ctx), revision, 1)
}

func registerTVHomeRows(reg *Registry) {
	Register(reg, reg.tvReadOperation("/tv/home-rows", "listTVHomeRows",
		"List the acting profile's On Now rows on Home, in display order: the administrator's and its own, without any whose channels it is not shown (live TV off, live TV not allowed it, or a collection or group it is not shown). Each stands right after a Home section (after) or at the top; a client lays them among getHomeLayout's sections by it. They are not sections: no section route answers them.", false),
		func(ctx context.Context, in *TVHomeRowListInput) (*TVHomeRowListOutput, error) {
			svc, p := reg.tvHomeRows()
			if p != nil {
				return nil, p
			}
			rows, revision, err := svc.ProfileHomeRows(ctx, claimsFrom(ctx).UserID, profileFrom(ctx), in.Editing)
			if err != nil {
				return nil, serviceProblem(err)
			}
			items := make([]TVHomeRow, len(rows))
			for i, row := range rows {
				items[i] = TVHomeRow{ID: row.ID, Title: row.Title, Source: row.Source.Source, CollectionID: row.Source.CollectionID,
					Group: row.Source.Group, ItemLimit: row.ItemLimit, After: row.After, Own: row.Own, Hidden: row.Hidden, Available: row.Available}
			}
			return &TVHomeRowListOutput{ETag: tvHomeRowsTag(ctx, revision).String(), Body: TVHomeRowList{Collection: NewCollection(items)}}, nil
		})

	replace := humaOp(http.MethodPut, Prefix+"/tv/home-rows", "replaceTVHomeRows", "tv",
		"Replace the acting profile's On Now rows over the rows it read (If-Match, listTVHomeRows' ETag): its own rows as written, and its choices about the administrator's rows (hidden, and where each stands). Rows after the same section keep the order they are sent in. A row of its own names channels the profile is shown (a row it kept as it was stays as it is); a profile that may not watch live TV writes nothing (403).")
	replace.DefaultStatus = http.StatusNoContent
	replaceOp := withOrigins(reg.tvOperation(replace), grantedRefusedOtherDevicesShow)
	replaceOp.DemoRestricted, replaceOp.RetrySafety, replaceOp.Guarded = true, RetrySafetyNaturalIdempotent, true
	replaceOp.Errors = append(replaceOp.Errors, http.StatusForbidden)
	Register(reg, replaceOp,
		func(ctx context.Context, in *TVHomeRowReplaceInput) (*TVHomeRowReplaceOutput, error) {
			svc, p := reg.tvHomeRows()
			if p != nil {
				return nil, p
			}
			rows := make([]handlers.TVHomeRowWrite, len(in.Body.Items))
			for i, item := range in.Body.Items {
				limit := item.ItemLimit
				if limit == 0 {
					limit = tv.DefaultHomeRowItems
				}
				rows[i] = handlers.TVHomeRowWrite{ID: item.ID, Own: item.Own, Title: item.Title, ItemLimit: limit, After: item.After, Hidden: item.Hidden,
					Source: tv.HomeRowSource{Source: item.Source, CollectionID: item.CollectionID, Group: item.Group}}
			}
			userID, profileID := claimsFrom(ctx).UserID, profileFrom(ctx)
			_, p = adminTVGuarded(in.IfMatch, in.IfNoneMatch, "On Now rows",
				func() (string, EntityTag, error) {
					stored, full, err := svc.ProfileHomeRowsRevision(ctx, userID, profileID)
					return stored, tvHomeRowsTag(ctx, full), err
				},
				func(revision string) (struct{}, error) {
					return struct{}{}, svc.SaveProfileHomeRows(ctx, userID, profileID, revision, rows)
				})
			if p != nil {
				return nil, p
			}
			_, full, err := svc.ProfileHomeRowsRevision(ctx, userID, profileID)
			if err != nil {
				return nil, serviceProblem(err)
			}
			return &TVHomeRowReplaceOutput{ETag: tvHomeRowsTag(ctx, full).String()}, nil
		})

	reset := humaOp(http.MethodDelete, Prefix+"/tv/home-rows", "resetTVHomeRows", "tv",
		"Delete the acting profile's own On Now rows and its choices about the administrator's: it is shown the administrator's rows where the administrator put them.")
	reset.DefaultStatus = http.StatusNoContent
	resetOp := withOrigins(reg.tvOperation(reset), grantedRefusedOtherDevicesShow)
	resetOp.DemoRestricted, resetOp.RetrySafety = true, RetrySafetyNaturalIdempotent
	resetOp.Errors = append(resetOp.Errors, http.StatusForbidden)
	Register(reg, resetOp,
		func(ctx context.Context, _ *struct{}) (*struct{}, error) {
			svc, p := reg.tvHomeRows()
			if p != nil {
				return nil, p
			}
			if err := svc.ResetProfileHomeRows(ctx, claimsFrom(ctx).UserID, profileFrom(ctx), ""); err != nil {
				return nil, adminTVProblem(err, "On Now rows", "body")
			}
			return nil, nil
		})

	registerAdminTVHomeRows(reg)
}

// registerAdminTVHomeRows registers the administrator's On Now row routes.
func registerAdminTVHomeRows(reg *Registry) {
	get := adminTVOperation(http.MethodGet, "/home-rows", "listAdminTVHomeRows",
		"List the administrator's On Now rows on Home, disabled ones included, in their order. Readable while TV channels are turned off.")
	get.Conditional = true
	Register(reg, get, func(ctx context.Context, in *AdminTVHomeRowListInput) (*AdminTVHomeRowListOutput, error) {
		svc, p := reg.tvHomeRows()
		if p != nil {
			return nil, p
		}
		rows, revision, err := svc.AdminHomeRows(ctx)
		if err != nil {
			return nil, serviceProblem(err)
		}
		tag := adminTVHomeRowsTag(ctx, revision)
		out := &AdminTVHomeRowListOutput{ETag: tag.String(), Body: AdminTVHomeRowList{Collection: NewCollection(adminTVHomeRowsOf(rows))}}
		if unchanged, p := EvaluateReadPreconditions(in.IfMatch, in.IfNoneMatch, tag); p != nil {
			return nil, p
		} else if unchanged {
			return NotModified(out, tag), nil
		}
		return out, nil
	})

	put := adminTVGuardedOperation(http.MethodPut, "/home-rows", "replaceAdminTVHomeRows",
		"Replace the administrator's On Now rows on Home, in their order: a row with a known id keeps it; a row left out is deleted, with every profile's choice about it.")
	Register(reg, put, func(ctx context.Context, in *AdminTVHomeRowReplaceInput) (*AdminTVHomeRowReplaceOutput, error) {
		svc, p := reg.tvHomeRows()
		if p != nil {
			return nil, p
		}
		rows := make([]tv.HomeRow, len(in.Body.Items))
		for i, item := range in.Body.Items {
			rows[i] = tv.HomeRow{ID: item.ID, Title: item.Title, ItemLimit: item.ItemLimit, After: item.After, Enabled: item.Enabled,
				Source: tv.HomeRowSource{Source: item.Source, CollectionID: item.CollectionID, Group: item.Group}}
		}
		_, p = adminTVGuarded(in.IfMatch, in.IfNoneMatch, "On Now rows",
			func() (string, EntityTag, error) {
				_, revision, err := svc.AdminHomeRows(ctx)
				return revision, adminTVHomeRowsTag(ctx, revision), err
			},
			func(revision string) (struct{}, error) { return struct{}{}, svc.SaveAdminHomeRows(ctx, revision, rows) })
		if p != nil {
			return nil, p
		}
		saved, revision, err := svc.AdminHomeRows(ctx)
		if err != nil {
			return nil, serviceProblem(err)
		}
		return &AdminTVHomeRowReplaceOutput{ETag: adminTVHomeRowsTag(ctx, revision).String(),
			Body: AdminTVHomeRowList{Collection: NewCollection(adminTVHomeRowsOf(saved))}}, nil
	})
}

func adminTVHomeRowsOf(rows []tv.HomeRow) []AdminTVHomeRow {
	out := make([]AdminTVHomeRow, len(rows))
	for i, row := range rows {
		out[i] = AdminTVHomeRow{ID: row.ID, Title: row.Title, Source: row.Source.Source, CollectionID: row.Source.CollectionID,
			Group: row.Source.Group, ItemLimit: row.ItemLimit, After: row.After, Enabled: row.Enabled}
	}
	return out
}
