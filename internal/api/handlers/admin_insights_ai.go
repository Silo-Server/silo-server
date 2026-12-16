package handlers

import (
	"context"
	"fmt"
	"time"

	"github.com/Silo-Server/silo-server/internal/ai/usage"
	"github.com/Silo-Server/silo-server/internal/config"
)

// AdminInsightsAIQuery holds the time-range parameters for AI usage. Usage is
// kept per UTC day, so the timezone only places the window's calendar days.
type AdminInsightsAIQuery struct {
	Range    string
	FromDate string
	ToDate   string
	TZ       string
}

// AdminInsightsAIProvider names a provider usage was filed under.
type AdminInsightsAIProvider struct {
	Name string
	Type string
}

// AdminInsightsAI is AI usage over an Insights window.
type AdminInsightsAI struct {
	// From is the start of the first UTC day read; To is now, or the end
	// (exclusive) of the last day of a custom window.
	From time.Time
	To   time.Time
	// TrackingSince is the first UTC day usage was counted; nil when unknown.
	TrackingSince *time.Time
	Report        usage.Report
	// Providers names the provider IDs in Report.Models that the provider
	// registry still holds, plus a connected ChatGPT plan.
	Providers map[string]AdminInsightsAIProvider
}

// ReadAdminInsightsAI reads token and audio usage per model, feature and day.
// The table holds one small row per day, provider, model and feature, so the
// read is not cached.
func (h *AdminHandler) ReadAdminInsightsAI(ctx context.Context, q AdminInsightsAIQuery) (*AdminInsightsAI, error) {
	if h.pool == nil {
		return nil, ErrAdminDashboardUnavailable
	}
	// Read the provider names first: the report's transaction holds a pool
	// connection, and the settings read takes another.
	providers, err := h.aiUsageProviders(ctx)
	if err != nil {
		return nil, err
	}
	ctx, tx, done, err := beginAdminHistoryRead(ctx, h.pool, "")
	if err != nil {
		return nil, fmt.Errorf("beginning insights AI read: %w", err)
	}
	defer done()

	var dbNow time.Time
	if err := tx.QueryRow(ctx, `SELECT now()`).Scan(&dbNow); err != nil {
		return nil, fmt.Errorf("reading database time: %w", err)
	}
	win, err := resolveInsightsWindow(dbNow, q.Range, q.FromDate, q.ToDate, q.TZ)
	if err != nil {
		return nil, err
	}
	since, err := usage.TrackingSince(ctx, tx)
	if err != nil {
		return nil, err
	}
	fromDay, toDay, upper := metricDaySpanForWindow(win, dbNow)
	if win.AllTime {
		// All time starts on the first tracked UTC day, whatever the timezone.
		fromDay = dbNow.UTC().AddDate(0, 0, -29).Format(time.DateOnly)
		if since != nil {
			fromDay = since.Format(time.DateOnly)
		}
	}
	report, err := usage.Read(ctx, tx, fromDay, toDay)
	if err != nil {
		return nil, err
	}
	// Usage is kept per UTC day, so the window starts at the first UTC day read.
	from, err := time.Parse(time.DateOnly, fromDay)
	if err != nil {
		return nil, fmt.Errorf("parsing AI usage window start: %w", err)
	}
	return &AdminInsightsAI{From: from, To: upper, TrackingSince: since, Report: report, Providers: providers}, nil
}

func (h *AdminHandler) aiUsageProviders(ctx context.Context) (map[string]AdminInsightsAIProvider, error) {
	out := map[string]AdminInsightsAIProvider{
		usage.ChatGPTProviderID: {Name: "ChatGPT", Type: usage.ChatGPTProviderID},
	}
	if h.SettingsRepo == nil {
		return out, nil
	}
	raw, err := h.SettingsRepo.Get(ctx, config.AIProvidersSettingKey)
	if err != nil {
		return nil, fmt.Errorf("reading AI providers: %w", err)
	}
	registry, err := config.ParseAIProviderRegistry(raw)
	if err != nil {
		return nil, fmt.Errorf("reading AI providers: %w", err)
	}
	for _, p := range registry.Providers {
		out[p.ID] = AdminInsightsAIProvider{Name: p.Name, Type: string(p.Type)}
	}
	return out, nil
}
