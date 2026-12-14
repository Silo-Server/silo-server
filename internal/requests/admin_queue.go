package requests

import "context"

// Legacy orders have no durable verification state. Filter them after the
// batched catalog read, continuing from the last candidate when a page
// contains too few matches. The HTTP cursor still names the last emitted row.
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
			if !req.hasPlannedOrders() && ((req.State() == StateAvailable) != (filter.View == AdminViewAvailable)) {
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
	filter := ListFilter{View: adminViewLegacyPresence, Limit: maxRequestListLimit}
	for {
		page, err := s.adminPage(ctx, filter)
		if err != nil {
			return AdminViewCounts{}, err
		}
		for _, req := range page {
			if req.State() == StateAvailable {
				counts.Available++
				continue
			}
			for _, t := range req.Targets {
				if t.ExternalID != "" && t.Status != StatusFailed {
					counts.Queued++
					break
				}
			}
		}
		if len(page) < filter.Limit {
			return counts, nil
		}
		last := page[len(page)-1]
		filter.Before = &RequestPageKey{CreatedAt: last.CreatedAt, ID: last.ID}
	}
}
