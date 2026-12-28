package manual

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"time"

	v1 "github.com/Silo-Server/silo-plugin-sdk/pkg/pluginproto/silo/plugin/v1"
	contract "github.com/Silo-Server/silo-plugin-sdk/pkg/pluginsdk/requestsystem"

	"github.com/Silo-Server/silo-server/internal/requestsystem/library"
)

// Handle uses current library facts even when a delayed event is replayed.
// A record that raced a user action is retried by the host.
func (p *Plugin) Handle(ctx context.Context, events []*v1.RequestEvent) (*v1.HandleRequestEventsResponse, error) {
	out := &v1.HandleRequestEventsResponse{}
	var failed error
	for _, e := range events {
		if err := p.handle(ctx, e); err != nil {
			failed = err
			continue
		}
		out.HandledIds = append(out.HandledIds, e.GetId())
	}
	if len(out.HandledIds) == 0 && failed != nil {
		return nil, failed
	}
	return out, nil
}

func (p *Plugin) handle(ctx context.Context, e *v1.RequestEvent) error {
	if due := e.GetRecordDue(); due != nil {
		records, err := p.host.GetRecords(ctx, Owner, []string{due.Id})
		if err != nil || len(records) == 0 {
			return err
		}
		return p.advance(ctx, records[0], nil)
	}
	title := e.GetLibraryChanged()
	w := e.GetWatchlistRemoved()
	if w != nil {
		title = w.Title
	}
	if title == nil {
		return nil
	}
	req := &v1.FindRequestRecordsRequest{By: &v1.FindRequestRecordsRequest_Title{Title: title}, OpenOnly: w != nil}
	for {
		records, next, err := p.host.FindRecords(ctx, Owner, req)
		if err != nil {
			return err
		}
		for _, r := range records {
			if err := p.advance(ctx, r, w); err != nil {
				return err
			}
		}
		if next == "" {
			return nil
		}
		req.PageToken = next
	}
}

func (p *Plugin) facts(ctx context.Context, t *v1.RequestTitle, account, profile string) (*v1.LibraryTitleFacts, error) {
	resp, err := p.host.GetLibraryFacts(ctx, Owner, &v1.GetLibraryFactsRequest{
		Titles: []*v1.RequestTitle{t}, AccountId: account, ProfileId: profile,
	})
	if err != nil {
		return nil, err
	}
	if len(resp.GetTitles()) != 1 || resp.Titles[0] == nil {
		return nil, errors.New("manual requests: missing library facts")
	}
	return resp.Titles[0], nil
}

func (p *Plugin) advance(ctx context.Context, r *v1.RequestRecord, w *v1.RequestWatchlistRemoved) error {
	switch {
	case r.Phase == ended:
		return nil
	case w != nil:
		if !contract.OpenPhase(r.Phase) || w.AccountId != r.AccountId || w.ProfileId != r.ProfileId || !slices.Contains(r.UniqueKeys, "watchlist:"+r.Title.GetMediaType()+":tmdb:"+r.Title.GetExternalIds()["tmdb"]) {
			return nil
		}
		withdraw(r)
	case r.Phase == done:
		// A permission change or a newly aired episode cannot undo delivery.
		facts, err := p.facts(ctx, r.Title, "", "")
		if err != nil || facts.GetSettling() || hasCopy(facts, r.Seasons) {
			return err
		}
		r.Phase = removed
	default:
		facts, err := p.facts(ctx, r.Title, r.AccountId, r.ProfileId)
		if err != nil {
			return err
		}
		available, err := p.available(ctx, r.Title, r.Seasons, facts, time.Now().UTC().Format(time.DateOnly))
		if err != nil {
			return err
		}
		if available {
			r.Phase, r.Actions, r.DueAt, r.Label, r.Reason = done, nil, nil, "", ""
		} else if contract.OpenPhase(r.Phase) && (r.Approval == pending) != slices.ContainsFunc(r.Actions, func(a *v1.RequestAction) bool { return a.Kind == approve }) {
			r.Actions = actions(r.Approval == pending)
		} else {
			return nil
		}
	}
	saved, problem, err := p.save(ctx, r, "")
	if err != nil {
		return err
	}
	if problem != nil {
		return fmt.Errorf("manual requests: saving library update: %s", problem.Code)
	}
	if saved.Phase == done {
		p.notify(ctx, saved, "requester", "available", "is available.")
	}
	return nil
}

func (p *Plugin) available(ctx context.Context, title *v1.RequestTitle, seasons []int32, facts *v1.LibraryTitleFacts, today string) (bool, error) {
	if !facts.Present || title.MediaType == contract.MediaMovie {
		return facts.Present, nil
	}
	if !library.CompleteSeasons(facts, seasons, today) {
		return false, nil
	}
	if len(seasons) != 0 {
		return true, nil
	}
	// A viewer's episode list alone cannot reveal a gap in the catalog.
	return library.CompleteSeries(ctx, p.pool, title)
}

// A selected season only counts as removed once its last file is gone.
func hasCopy(facts *v1.LibraryTitleFacts, seasons []int32) bool {
	if len(seasons) == 0 {
		return facts.GetPresent()
	}
	for _, number := range seasons {
		if !slices.ContainsFunc(facts.GetSeasons(), func(s *v1.LibrarySeasonFacts) bool {
			return s.GetNumber() == number && slices.ContainsFunc(s.GetEpisodes(), func(e *v1.LibraryEpisodeFacts) bool { return len(e.GetFiles()) > 0 })
		}) {
			return false
		}
	}
	return true
}
