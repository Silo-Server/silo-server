package apiv2

import (
	"context"
	"net/http"
	"strings"
)

type AdminTVCollectionOrder struct {
	CollectionIDs []AdminTVID `json:"collection_ids" maxItems:"200" doc:"Every TV collection ID once, in display order"`
}

type AdminTVCollectionOrderInput struct {
	IfMatch     string `header:"If-Match"`
	IfNoneMatch string `header:"If-None-Match"`
}

type AdminTVCollectionOrderUpdateInput struct {
	IfMatch     string `header:"If-Match"`
	IfNoneMatch string `header:"If-None-Match"`
	RawBody     []byte
	Body        AdminTVCollectionOrder
}

type AdminTVCollectionOrderOutput struct {
	Status int
	ETag   string `header:"ETag"`
	Body   AdminTVCollectionOrder
}

func collectionOrderTag(ctx context.Context, ids []string) EntityTag {
	// Stored IDs are nonempty Postgres text, which cannot contain NUL.
	return RenderETag(adminTVScope(ctx, "admin-tv-collection-order"), strings.Join(ids, "\x00"), 1)
}

func registerAdminTVCollectionOrder(reg *Registry) {
	const path = "/collection-order"
	const noun = "TV collection order"
	get := adminTVOperation(http.MethodGet, path, "getAdminTVCollectionOrder",
		"Read all TV collection IDs in display order. The ETag covers membership and order.")
	get.Conditional = true
	Register(reg, get, func(ctx context.Context, in *AdminTVCollectionOrderInput) (*AdminTVCollectionOrderOutput, error) {
		svc, p := reg.adminTV()
		if p != nil {
			return nil, p
		}
		ids, err := svc.AdminTVCollectionOrder(ctx)
		if err != nil {
			return nil, adminTVProblem(err, noun, locationBody)
		}
		tag := collectionOrderTag(ctx, ids)
		out := &AdminTVCollectionOrderOutput{ETag: tag.String()}
		if unchanged, p := EvaluateReadPreconditions(in.IfMatch, in.IfNoneMatch, tag); p != nil {
			return nil, p
		} else if unchanged {
			return NotModified(out, tag), nil
		}
		out.Body.CollectionIDs = make([]AdminTVID, len(ids))
		for i, id := range ids {
			out.Body.CollectionIDs[i] = AdminTVID(id)
		}
		return out, nil
	})

	put := adminTVGuardedOperation(http.MethodPut, path, "replaceAdminTVCollectionOrder",
		"Reorder all TV collections together. A missing, repeated or unknown ID is refused. Channel order inside each collection is preserved.")
	Register(reg, put, func(ctx context.Context, in *AdminTVCollectionOrderUpdateInput) (*AdminTVCollectionOrderOutput, error) {
		svc, p := reg.adminTV()
		if p != nil {
			return nil, p
		}
		if p := rejectNonNullableNulls(in.RawBody, nil); p != nil {
			return nil, p
		}
		ids := adminTVIDs(in.Body.CollectionIDs)
		_, p = adminTVGuarded(in.IfMatch, in.IfNoneMatch, noun,
			func() ([]string, EntityTag, error) {
				current, err := svc.AdminTVCollectionOrder(ctx)
				return current, collectionOrderTag(ctx, current), err
			},
			func(current []string) (struct{}, error) {
				return struct{}{}, svc.ReplaceAdminTVCollectionOrder(ctx, current, ids)
			})
		if p != nil {
			return nil, p
		}
		return &AdminTVCollectionOrderOutput{ETag: collectionOrderTag(ctx, ids).String(), Body: in.Body}, nil
	})
}
