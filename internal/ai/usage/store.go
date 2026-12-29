package usage

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"log/slog"
	"slices"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
)

// recordTimeout bounds one usage write. A request's own cancellation does not
// stop it: the provider has already answered and billed the request.
const recordTimeout = 5 * time.Second

// Execer is the write side of a pool or transaction.
type Execer interface {
	Exec(ctx context.Context, sql string, args ...any) (pgconn.CommandTag, error)
}

// Querier is the read side of a pool or transaction.
type Querier interface {
	Query(ctx context.Context, sql string, args ...any) (pgx.Rows, error)
	QueryRow(ctx context.Context, sql string, args ...any) pgx.Row
}

var _ Recorder = (*Store)(nil)

// Store adds usage to the daily totals in ai_usage_daily. Every replica adds
// to the same rows, so totals stay correct however many servers run.
type Store struct {
	db     Execer
	logger *slog.Logger
	now    func() time.Time
}

// NewStore returns a store writing through db; a nil logger uses slog.Default.
func NewStore(db Execer, logger *slog.Logger) *Store {
	if logger == nil {
		logger = slog.Default()
	}
	return &Store{db: db, logger: logger, now: time.Now}
}

// Record adds u to today's UTC row for its provider, model and feature.
func (s *Store) Record(ctx context.Context, u Usage) {
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), recordTimeout)
	defer cancel()
	if u.Feature == "" {
		u.Feature = FeatureOther
	}
	_, err := s.db.Exec(ctx, `
		INSERT INTO ai_usage_daily AS d (day, provider_id, model, feature, requests,
			input_tokens, cached_input_tokens, output_tokens, audio_seconds)
		VALUES ($1, $2, $3, $4, 1, $5, $6, $7, $8)
		ON CONFLICT (day, provider_id, model, feature) DO UPDATE SET
			requests = d.requests + 1,
			input_tokens = d.input_tokens + EXCLUDED.input_tokens,
			cached_input_tokens = d.cached_input_tokens + EXCLUDED.cached_input_tokens,
			output_tokens = d.output_tokens + EXCLUDED.output_tokens,
			audio_seconds = d.audio_seconds + EXCLUDED.audio_seconds`,
		s.now().UTC().Format(time.DateOnly), u.ProviderID, u.Model, string(u.Feature),
		max(u.InputTokens, 0), max(u.CachedInputTokens, 0), max(u.OutputTokens, 0), max(u.AudioSeconds, 0))
	if err != nil {
		s.logger.WarnContext(ctx, "recording AI usage failed", "component", "ai", "provider", u.ProviderID, "model", u.Model, "error", err)
	}
}

// trackingMigration is the migration that created ai_usage_daily: usage is
// recorded from the day it was applied.
const trackingMigration = 20261203132749

// TrackingSince returns the first UTC day usage was recorded: the day the
// server started counting, or an earlier day a restored backup holds. Nil
// only when neither is known. goose_db_version.tstamp is a timestamp without
// time zone written by now() in the session's TimeZone, so it is read back in
// that zone before taking its UTC day.
func TrackingSince(ctx context.Context, db Querier) (*time.Time, error) {
	var day *time.Time
	if err := db.QueryRow(ctx, `
		SELECT least(
			(SELECT min(day) FROM ai_usage_daily),
			(SELECT min((tstamp::timestamptz AT TIME ZONE 'UTC')::date) FROM public.goose_db_version WHERE version_id = $1 AND is_applied))`,
		trackingMigration).Scan(&day); err != nil {
		return nil, fmt.Errorf("reading first AI usage day: %w", err)
	}
	return day, nil
}

// Totals is usage summed over some set of requests.
type Totals struct {
	Requests          int64
	InputTokens       int64
	CachedInputTokens int64
	OutputTokens      int64
	AudioSeconds      float64
}

func addTotals(t *Totals, o Totals) {
	t.Requests += o.Requests
	t.InputTokens += o.InputTokens
	t.CachedInputTokens += o.CachedInputTokens
	t.OutputTokens += o.OutputTokens
	t.AudioSeconds += o.AudioSeconds
}

// Tokens is input plus output; cached input is part of input.
func (t Totals) Tokens() int64 { return t.InputTokens + t.OutputTokens }

// ModelUsage is one provider's model over the report window.
type ModelUsage struct {
	ProviderID string
	Model      string
	Totals
}

// FeatureUsage is one feature over the report window.
type FeatureUsage struct {
	Feature Feature
	// Models lists the models that served the feature, most tokens first.
	Models []string
	Totals
}

// DayUsage is one UTC day's tokens.
type DayUsage struct {
	Date            string
	InputTokens     int64
	OutputTokens    int64
	TokensByModel   map[string]int64
	TokensByFeature map[Feature]int64
}

// Report is usage between two UTC days, inclusive. Models and features are
// ordered by tokens, then audio, then name; points by date, days without
// usage omitted.
type Report struct {
	Summary  Totals
	Models   []ModelUsage
	Features []FeatureUsage
	Points   []DayUsage
}

// ModelKey identifies a provider's model in DayUsage.TokensByModel.
func ModelKey(providerID, model string) string { return providerID + "/" + model }

// Read summarizes usage from fromDay through toDay (YYYY-MM-DD, UTC).
func Read(ctx context.Context, db Querier, fromDay, toDay string) (Report, error) {
	rows, err := db.Query(ctx, `
		SELECT day, provider_id, model, feature, requests, input_tokens,
			cached_input_tokens, output_tokens, audio_seconds
		FROM ai_usage_daily
		WHERE day BETWEEN $1::date AND $2::date
		ORDER BY day`, fromDay, toDay)
	if err != nil {
		return Report{}, fmt.Errorf("reading AI usage: %w", err)
	}
	defer rows.Close()

	var report Report
	models := map[string]*ModelUsage{}
	type featureAcc struct {
		FeatureUsage
		modelTokens map[string]int64
	}
	features := map[Feature]*featureAcc{}
	for rows.Next() {
		var (
			day                        time.Time
			providerID, model, feature string
			t                          Totals
		)
		if err := rows.Scan(&day, &providerID, &model, &feature, &t.Requests, &t.InputTokens,
			&t.CachedInputTokens, &t.OutputTokens, &t.AudioSeconds); err != nil {
			return Report{}, fmt.Errorf("scanning AI usage: %w", err)
		}
		f := Feature(feature)
		key := ModelKey(providerID, model)
		addTotals(&report.Summary, t)

		m := models[key]
		if m == nil {
			m = &ModelUsage{ProviderID: providerID, Model: model}
			models[key] = m
		}
		addTotals(&m.Totals, t)

		fu := features[f]
		if fu == nil {
			fu = &featureAcc{FeatureUsage: FeatureUsage{Feature: f}, modelTokens: map[string]int64{}}
			features[f] = fu
		}
		addTotals(&fu.Totals, t)
		fu.modelTokens[model] += t.Tokens()

		date := day.Format(time.DateOnly)
		if n := len(report.Points); n == 0 || report.Points[n-1].Date != date {
			report.Points = append(report.Points, DayUsage{Date: date, TokensByModel: map[string]int64{}, TokensByFeature: map[Feature]int64{}})
		}
		p := &report.Points[len(report.Points)-1]
		p.InputTokens += t.InputTokens
		p.OutputTokens += t.OutputTokens
		p.TokensByModel[key] += t.Tokens()
		p.TokensByFeature[f] += t.Tokens()
	}
	if err := rows.Err(); err != nil {
		return Report{}, errors.Join(errors.New("reading AI usage"), err)
	}

	for _, m := range models {
		report.Models = append(report.Models, *m)
	}
	slices.SortFunc(report.Models, func(a, b ModelUsage) int {
		return cmp.Or(byUsage(a.Totals, b.Totals), cmp.Compare(a.Model, b.Model), cmp.Compare(a.ProviderID, b.ProviderID))
	})
	for _, fu := range features {
		for model := range fu.modelTokens {
			fu.Models = append(fu.Models, model)
		}
		slices.SortFunc(fu.Models, func(a, b string) int {
			return cmp.Or(cmp.Compare(fu.modelTokens[b], fu.modelTokens[a]), cmp.Compare(a, b))
		})
		report.Features = append(report.Features, fu.FeatureUsage)
	}
	slices.SortFunc(report.Features, func(a, b FeatureUsage) int {
		return cmp.Or(byUsage(a.Totals, b.Totals), cmp.Compare(a.Feature, b.Feature))
	})
	return report, nil
}

// byUsage orders most tokens first, then most audio.
func byUsage(a, b Totals) int {
	return cmp.Or(cmp.Compare(b.Tokens(), a.Tokens()), cmp.Compare(b.AudioSeconds, a.AudioSeconds))
}
