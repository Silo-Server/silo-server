package requests

import (
	"context"
	"strconv"

	v1 "github.com/Silo-Server/silo-plugin-sdk/pkg/pluginproto/silo/plugin/v1"

	"github.com/Silo-Server/silo-server/internal/catalog"
)

// Keep the first page cheap when matches are plentiful. Totals and sparse
// results scan more history, so amortize the catalog round trips there.
const deliveryScanLimit = 500

// Filter after the batched catalog read, continuing from the last candidate
// when a page contains too few matches. A verified file can disappear.
// The HTTP cursor still names the last emitted row.
func (s *Service) listDeliveryView(ctx context.Context, filter ListFilter) ([]*Request, error) {
	limit, skip := filter.Limit, filter.Offset
	filter.Limit, filter.Offset = maxRequestListLimit, 0
	var out []*Request
	for {
		page, err := s.adminPage(ctx, filter)
		if err != nil {
			return nil, err
		}
		for _, req := range page {
			if req.hasPlannedOrders() {
				if filter.View == AdminViewAvailable && s.deliveryLookup() != nil && req.State() != StateAvailable {
					continue
				}
			} else if req.legacyDeliveryView() != filter.View {
				continue
			}
			if skip > 0 {
				skip--
				continue
			}
			out = append(out, req)
			if len(out) == limit {
				return out, nil
			}
		}
		if len(page) < filter.Limit {
			return out, nil
		}
		filter.Limit = deliveryScanLimit
		last := page[len(page)-1]
		filter.Before = &RequestPageKey{CreatedAt: last.CreatedAt, ID: last.ID}
	}
}

func (r *Request) hasPlannedOrders() bool {
	for _, t := range r.Targets {
		if t.OperationKey != "" {
			return true
		}
	}
	return false
}

// The sidebar and monitors skip this pass. Each page uses the existing
// batched catalog and season lookups, with no writes to the catalog.
func (s *Service) countLegacyDelivery(ctx context.Context, counts AdminViewCounts) (AdminViewCounts, error) {
	filter := ListFilter{View: adminViewLegacyPresence, Limit: deliveryScanLimit}
	if s.deliveryLookup() != nil {
		// Include completed plans in this same scan. SQL counts prior
		// confirmations, but the Available view requires current evidence.
		filter.View = AdminViewAvailable
		counts.Available = 0
	}
	for {
		page, err := s.adminPage(ctx, filter)
		if err != nil {
			return AdminViewCounts{}, err
		}
		for _, req := range page {
			if req.hasPlannedOrders() {
				if req.State() == StateAvailable {
					counts.Available++
				}
				continue
			}
			switch req.legacyDeliveryView() {
			case AdminViewAvailable:
				counts.Available++
			case AdminViewQueued:
				counts.Queued++
			}
		}
		if len(page) < filter.Limit {
			return counts, nil
		}
		last := page[len(page)-1]
		filter.Before = &RequestPageKey{CreatedAt: last.CreatedAt, ID: last.ID}
	}
}

// A title match cannot distinguish the HD and UHD orders on older routers.
// Reuse the page's title matches and require a matching file for each copy.
func (s *Service) attachLegacyCopies(ctx context.Context, reqs ...*Request) error {
	p, ok := s.presence.(*CatalogPresence)
	if !ok || p == nil {
		return nil
	}
	items, ok := p.items.(*catalog.ItemRepository)
	if !ok || items == nil {
		return nil
	}
	checks := map[MediaType][]deliveryCheck{}
	matches := map[MediaType]map[int]PresenceMatch{}
	targets := map[string]*Target{}
	for _, r := range reqs {
		if len(r.Targets) < 2 || r.hasPlannedOrders() {
			continue
		}
		if matches[r.MediaType] == nil {
			matches[r.MediaType] = map[int]PresenceMatch{}
		}
		matches[r.MediaType][r.TMDBID] = PresenceMatch{Available: r.LibraryContentID != "", ContentID: r.LibraryContentID}
		for i := range r.Targets {
			t := &r.Targets[i]
			t.LibraryVerified = new(bool)
			if t.Closed {
				continue
			}
			var height int32
			switch t.Quality {
			case Quality1080p:
				height = 1080
			case Quality2160p:
				height = 2160
			default:
				continue
			}
			key := strconv.FormatInt(t.ID, 10)
			targets[key] = t
			checks[r.MediaType] = append(checks[r.MediaType], deliveryCheck{req: r, key: key, attrs: &v1.FulfillmentAttributes{Height: height}})
		}
	}
	delivered := map[string]bool{}
	for media, group := range checks {
		if err := checkMatchedDeliveries(ctx, items, media, group, matches[media], delivered); err != nil {
			return err
		}
	}
	for key, t := range targets {
		*t.LibraryVerified = delivered[key]
	}
	return nil
}

func (r *Request) legacyDeliveryView() AdminView {
	if len(r.Targets) < 2 && r.State() == StateAvailable {
		return AdminViewAvailable
	}
	all := len(r.Targets) > 1
	for _, t := range r.Targets {
		if t.Closed || (t.LibraryVerified != nil && *t.LibraryVerified) {
			continue
		}
		all = false
		if t.ExternalID != "" && t.Status != StatusFailed {
			return AdminViewQueued
		}
	}
	if all {
		return AdminViewAvailable
	}
	return ""
}
