package apiv2

import (
	"context"
	"errors"
	"net/http"

	"github.com/Silo-Server/silo-server/internal/api/handlers"
	"github.com/Silo-Server/silo-server/internal/imagesize"
)

type WrappedService interface {
	Available(context.Context, int) (bool, error)
	Read(context.Context, handlers.PersonalListViewer, int, string) (handlers.WrappedReport, error)
}

type WrappedCapabilities struct {
	Capability
}

type WrappedCapabilitiesOutput struct {
	Status       int
	ETag         string `header:"ETag"`
	CacheControl string `header:"Cache-Control"`
	Body         WrappedCapabilities
}

type WrappedInput struct {
	Year int    `query:"year" required:"true" minimum:"1" maximum:"9999" doc:"Calendar year in the selected time zone, up to the current year"`
	TZ   string `query:"tz" default:"UTC" maxLength:"128" doc:"IANA time zone for the calendar year and viewing days"`
}

type WrappedImport struct {
	Source      string  `json:"source" doc:"Service that supplied the history"`
	CompletedAt Instant `json:"completed_at" doc:"Completion time of the first recorded successful import from this service that added watch history"`
}

type WrappedReport struct {
	Year              int             `json:"year"`
	TZ                string          `json:"tz"`
	WatchSeconds      float64         `json:"watch_seconds" minimum:"0" doc:"Seconds streamed in visible movie and episode sessions that started in the selected year"`
	Estimated         bool            `json:"estimated" doc:"At least one counted session in the selected year uses estimated watch time because it predates measurement or lacked progress samples"`
	ActiveDays        int             `json:"active_days" minimum:"0" maximum:"366"`
	BusiestDay        string          `json:"busiest_day,omitempty" format:"date" doc:"Local date with the most watch time, earliest on ties"`
	BusiestDaySeconds float64         `json:"busiest_day_seconds" minimum:"0"`
	Months            []float64       `json:"months" minItems:"12" maxItems:"12" doc:"Watch seconds from January through December, including zeroes"`
	Movies            int             `json:"movies" doc:"Distinct movies completed or streamed for at least 30 seconds in the year"`
	Episodes          int             `json:"episodes" doc:"Distinct episodes counted by the same rule as movies"`
	FirstWatchedAt    *Instant        `json:"first_watched_at,omitempty" doc:"Start of the earliest visible movie or episode stream with recorded watch time across all years"`
	Imports           []WrappedImport `json:"imports" doc:"First recorded imports by service across all years, earliest first"`
}

type WrappedOutput struct {
	CacheControl string `header:"Cache-Control"`
	Body         WrappedReport
}

func registerWrapped(reg *Registry) {
	const path = Prefix + "/history/wrapped"
	Register(reg, Operation{
		Operation: humaOp(http.MethodGet, path+"/capabilities", "getWrappedCapabilities", "history", "Check whether this profile can open Silo Wrapped."),
		Class:     ClassProfileScoped, ServiceBacked: true, Origins: grantedCapability,
	}, func(ctx context.Context, _ *CapabilityInput) (*WrappedCapabilitiesOutput, error) {
		userID, _, p := viewerIdentity(ctx)
		if p != nil {
			return nil, p
		}
		state := StateNotConfigured
		if svc := reg.deps.Wrapped; svc != nil {
			available, err := svc.Available(ctx, userID)
			if err != nil {
				return nil, serviceProblem(err)
			}
			state = StateUnsupported
			if available {
				state = StateAvailable
			}
		}
		return &WrappedCapabilitiesOutput{Body: WrappedCapabilities{Capability{State: state}}}, nil
	})
	// The report includes import milestones, so it follows the stricter
	// origin policy of history-imports/runs even when a profile has none.
	Register(reg, Operation{
		Operation: humaOp(http.MethodGet, path, "getWrapped", "history", "Read the active profile's year of streaming and recorded milestones."),
		Class:     ClassProfileScoped, ServiceBacked: true, Origins: grantedRefusedExternalReads,
	}, reg.getWrapped)
}

func (reg *Registry) getWrapped(ctx context.Context, in *WrappedInput) (*WrappedOutput, error) {
	viewer, p := personalListViewer(ctx, imagesize.Request{})
	if p != nil {
		return nil, p
	}
	if reg.deps.Wrapped == nil {
		return nil, unavailable("Silo Wrapped")
	}
	r, err := reg.deps.Wrapped.Read(ctx, viewer, in.Year, in.TZ)
	switch {
	case errors.Is(err, handlers.ErrInvalidInsightsQuery):
		return nil, NewProblem(TypeValidationFailed, "Use a current or past year and a valid IANA time zone.")
	case errors.Is(err, handlers.ErrWrappedUnavailable):
		return nil, NewProblem(TypeCapabilityUnsupported, "The selected user storage does not support Silo Wrapped.")
	case err != nil:
		return nil, serviceProblem(err)
	}
	out := WrappedReport{
		Year: r.Year, TZ: r.TZ, WatchSeconds: r.WatchSeconds, Estimated: r.Estimated,
		ActiveDays: r.ActiveDays, BusiestDay: r.BusiestDay, BusiestDaySeconds: r.BusiestDaySeconds,
		Months: r.Months, Movies: r.Movies, Episodes: r.Episodes, FirstWatchedAt: instantPtr(r.FirstWatchedAt),
		Imports: make([]WrappedImport, len(r.Imports)),
	}
	for i, run := range r.Imports {
		out.Imports[i] = WrappedImport{Source: run.Source, CompletedAt: NewInstant(run.CompletedAt)}
	}
	return &WrappedOutput{CacheControl: "no-store", Body: out}, nil
}
