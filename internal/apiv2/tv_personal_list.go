package apiv2

import (
	"context"
	"errors"
	"net/http"
	"strconv"
	"strings"

	"github.com/danielgtaylor/huma/v2"

	"github.com/Silo-Server/silo-server/internal/access"
	"github.com/Silo-Server/silo-server/internal/tv"
)

const (
	opListPersonalChannels       = "listPersonalChannels"
	opListPersonalChannelOptions = "listPersonalChannelOptions"
)

type PersonalChannelListInput struct {
	Limit  int    `query:"limit" minimum:"1" maximum:"100" default:"25"`
	Cursor string `query:"cursor" doc:"Pass page.next_cursor from the previous page."`
}

type PersonalChannelListOutput struct {
	Body Collection[PersonalChannel]
}

type PersonalChannelOption struct {
	Kind           string `json:"kind" enum:"series,season,genre,decade,actor,director,writer,studio,library,library_collection,personal_collection"`
	Label          string `json:"label"`
	ID             ID     `json:"id,omitempty" doc:"Present for a series, library or collection."`
	CollectionType string `json:"collection_type,omitempty" enum:"manual,smart,synced"`
	Value          any    `json:"value,omitempty" doc:"A number for a season or decade, or the text to use in a filter rule."`
}

// Keep numeric choices (including season zero) numeric in generated clients.
func (PersonalChannelOption) TransformSchema(_ huma.Registry, s *huma.Schema) *huma.Schema {
	s.Properties["value"].OneOf = []*huma.Schema{{Type: huma.TypeString}, {Type: huma.TypeInteger, Minimum: new(0.0)}}
	return s
}

type PersonalChannelOptionsInput struct {
	PersonalChannelListInput
	Kind     string `query:"kind" required:"true" enum:"series,season,genre,decade,actor,director,writer,studio,library,library_collection,personal_collection"`
	Search   string `query:"q" maxLength:"200"`
	SeriesID string `query:"series_id" doc:"Required for season and omitted otherwise."`
}

type PersonalChannelOptionsOutput struct {
	Body Collection[PersonalChannelOption]
}

func registerPersonalChannelLists(reg *Registry) {
	cursors := NewCursors(reg.deps.CursorSecret)
	list := reg.personalChannelOperation(http.MethodGet, "", opListPersonalChannels,
		"List the acting profile's personal channels, newest first. If the definitions change between pages, restart from the first page.")
	Register(reg, list, func(ctx context.Context, in *PersonalChannelListInput) (*PersonalChannelListOutput, error) {
		svc, scope, p := reg.personalChannels(ctx)
		if p != nil {
			return nil, p
		}
		channels, err := svc.List(ctx, scope)
		if err != nil {
			return nil, personalChannelProblem(err)
		}

		// The list is capped per profile. Bind the cursor to the ordered
		// definitions without exposing any private IDs in its payload.
		var filter cursorFilter
		for _, ch := range channels {
			filter.add("id", ch.ID)
			filter.add("revision", strconv.FormatInt(ch.Revision, 10))
		}
		key := personalCursorScope(scope, opListPersonalChannels, filter, "-created_at,id")
		offset, p := decodeOffset(cursors, key, in.Cursor)
		if p != nil {
			return nil, p
		}
		if offset < 0 || offset > len(channels) {
			return nil, NewProblem(TypeInvalidCursor, "The channel list changed. Start again from the first page.")
		}
		rows, next, p := offsetPage(cursors, key, len(channels)-offset, in.Limit, offset, channels[offset:])
		if p != nil {
			return nil, p
		}
		items := make([]PersonalChannel, 0, len(rows))
		for _, ch := range rows {
			item, err := personalChannelOf(ch)
			if err != nil {
				return nil, serviceProblem(err)
			}
			items = append(items, item)
		}
		return &PersonalChannelListOutput{Body: Paginated(items, next)}, nil
	})

	options := reg.personalChannelOperation(http.MethodGet, "/options", opListPersonalChannelOptions,
		"Find sources and filter values available to the acting profile. Keep the same kind, search and series when continuing a page.")
	Register(reg, options, func(ctx context.Context, in *PersonalChannelOptionsInput) (*PersonalChannelOptionsOutput, error) {
		svc, scope, p := reg.personalChannels(ctx)
		if p != nil {
			return nil, p
		}
		if (in.Kind == "season") != (in.SeriesID != "") {
			return nil, validationProblem("query.series_id", codeInvalid, "Season options require series_id. Omit it for other options.")
		}
		key := personalOptionScope(scope, in)
		query, p := personalOptionQuery(cursors, key, in)
		if p != nil {
			return nil, p
		}
		rows, more, err := svc.Options(ctx, scope, query)
		if err != nil {
			if field, ok := errors.AsType[*tv.FieldError](err); ok {
				return nil, validationProblem("query."+field.Field, codeInvalid, field.Detail)
			}
			return nil, personalChannelProblem(err)
		}
		var next string
		if more {
			next, err = personalOptionNext(cursors, key, query, rows)
			if err != nil {
				return nil, serviceProblem(err)
			}
		}
		items := make([]PersonalChannelOption, 0, len(rows))
		for _, row := range rows {
			items = append(items, PersonalChannelOption{Kind: row.Kind, Label: row.Label, ID: ID(row.ID), CollectionType: row.CollectionType, Value: row.Value})
		}
		return &PersonalChannelOptionsOutput{Body: Paginated(items, next)}, nil
	})
}

func personalOptionScope(scope access.Scope, in *PersonalChannelOptionsInput) CursorScope {
	var filter cursorFilter
	filter.add("kind", in.Kind)
	filter.add("q", in.Search)
	filter.add("series_id", in.SeriesID)
	filter.add("quality", scope.MaxPlaybackQuality)
	key := personalCursorScope(scope, opListPersonalChannelOptions, filter, "option")
	if in.Kind == "library_collection" || in.Kind == "personal_collection" {
		key.Sort, key.Tiebreaker = "exact_id,name", "collection_id"
	}
	return key
}

func personalOptionQuery(c *Cursors, key CursorScope, in *PersonalChannelOptionsInput) (tv.PersonalOptionsQuery, *Problem) {
	q := tv.PersonalOptionsQuery{Kind: in.Kind, Search: in.Search, SeriesID: in.SeriesID, Limit: in.Limit}
	if in.Cursor == "" {
		return q, nil
	}
	if key.Tiebreaker == tiebreakerOffset {
		offset, p := decodeOffset(c, key, in.Cursor)
		q.Offset = offset
		return q, p
	}
	var sealed string
	if p := c.Decode(key, in.Cursor, &sealed); p != nil {
		return q, p
	}
	position, ok := c.open(sealed)
	id, name, found := strings.Cut(position, "\x00")
	if !ok || !found || id == "" {
		return q, NewProblem(TypeInvalidCursor, "The cursor is malformed, tampered with, or belongs to a different query.")
	}
	q.After.ID, q.After.Name = id, name
	return q, nil
}

func personalOptionNext(c *Cursors, key CursorScope, q tv.PersonalOptionsQuery, rows []tv.PersonalOption) (string, error) {
	if key.Tiebreaker == tiebreakerOffset {
		return c.Encode(key, offsetPosition{Offset: q.Offset + len(rows)})
	}
	// The cursor travels in request URLs. Keep a private collection's
	// name and ID out of logs and never include a count of skipped rows.
	last := rows[len(rows)-1]
	sealed, err := c.seal(last.ID + "\x00" + last.Label)
	if err != nil {
		return "", err
	}
	return c.Encode(key, sealed)
}

func personalCursorScope(scope access.Scope, op string, filter cursorFilter, sort string) CursorScope {
	return CursorScope{OperationID: op, Security: strconv.Itoa(scope.UserID) + "/" + scope.ProfileID + "/" + scopeDigest(scope),
		Filter: filter.String(), Sort: sort, Tiebreaker: tiebreakerOffset}
}
