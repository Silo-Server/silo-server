package ai

import (
	"context"
	"errors"
	"fmt"
	"time"
)

// ErrQuotaExceeded is returned when a transcription request would exceed the
// per-user job quota, so handlers can map it to 429.
var ErrQuotaExceeded = errors.New("transcription quota exceeded")

// Quota period names, stored in subtitle_ai.transcribe_quota_period (day,
// week, month) plus the rolling hour window used by the built-in per-user
// subtitle translation rate cap. Periods are rolling windows ending now, not
// calendar buckets, so there is no reset moment to game.
const (
	QuotaPeriodHour  = "hour"
	QuotaPeriodDay   = "day"
	QuotaPeriodWeek  = "week"
	QuotaPeriodMonth = "month"

	// defaultTranslateQuotaJobs bounds how many new subtitle translation jobs a
	// non-exempt account can enqueue in a rolling hour, preventing one viewer
	// from cycling distinct target languages or files to create unbounded paid
	// LLM jobs.
	defaultTranslateQuotaJobs   = 20
	defaultTranslateQuotaWindow = time.Hour
)

// ValidQuotaPeriod reports whether period names a supported quota window.
// The settings write path and the config loader both validate against this,
// so the period vocabulary lives in one place.
func ValidQuotaPeriod(period string) bool {
	switch period {
	case QuotaPeriodDay, QuotaPeriodWeek, QuotaPeriodMonth:
		return true
	}
	return false
}

// QuotaPeriodWindow maps a period name to its rolling window length. Unknown
// values fall back to a day, matching the config loader's default.
func QuotaPeriodWindow(period string) time.Duration {
	switch period {
	case QuotaPeriodWeek:
		return 7 * 24 * time.Hour
	case QuotaPeriodMonth:
		return 30 * 24 * time.Hour
	default:
		return 24 * time.Hour
	}
}

// JobQuota is the per-user cap InsertJob enforces atomically with the insert,
// so concurrent requests cannot race past the limit. A nil *JobQuota means
// the insert is unconditional.
type JobQuota struct {
	UserID int
	Kind   JobKind // JobKindTranslate for the hourly translation cap; otherwise the transcription quota
	// CountsTranscribeTranslate makes the translation cap count
	// transcribe_translate jobs too, which it does when it also admits them.
	CountsTranscribeTranslate bool
	Limit                     int
	Since                     time.Time
	Period                    string // window name, carried into QuotaExceededError for messages
}

// QuotaExceededError carries the usage details behind ErrQuotaExceeded.
type QuotaExceededError struct {
	Kind   JobKind
	Limit  int
	Used   int
	Period string
}

func (e *QuotaExceededError) Error() string {
	if e.Kind == JobKindTranslate {
		return fmt.Sprintf("translation limit reached: %d jobs per %s", e.Limit, e.Period)
	}
	return fmt.Sprintf("transcription limit reached: %d jobs per %s", e.Limit, e.Period)
}

func (e *QuotaExceededError) Unwrap() error { return ErrQuotaExceeded }

// QuotaStatus reports a user's transcription quota usage. Limited is false
// when no quota applies to the caller (quota disabled, or an exempt
// requester); the remaining fields are only meaningful when it is true.
type QuotaStatus struct {
	Limited   bool   `json:"limited"`
	Limit     int    `json:"limit"`
	Used      int    `json:"used"`
	Remaining int    `json:"remaining"`
	Period    string `json:"period"`
}

// TranscribeQuota returns the transcription quota status for a user. Exempt
// callers always get an unlimited status. The count uses the same query the
// insert-time enforcement runs, so the number shown always matches the
// number enforced.
func (s *Service) TranscribeQuota(ctx context.Context, userID int, exempt bool) (QuotaStatus, error) {
	cfg := s.config()
	if exempt || cfg.TranscribeQuotaJobs <= 0 {
		return QuotaStatus{}, nil
	}
	used, err := s.repo.CountTranscribeJobsByUserSince(ctx, userID, quotaWindowStart(cfg))
	if err != nil {
		return QuotaStatus{}, err
	}
	remaining := cfg.TranscribeQuotaJobs - used
	if remaining < 0 {
		remaining = 0
	}
	return QuotaStatus{
		Limited:   true,
		Limit:     cfg.TranscribeQuotaJobs,
		Used:      used,
		Remaining: remaining,
		Period:    cfg.TranscribeQuotaPeriod,
	}, nil
}

// jobQuotaSpec returns the quota InsertJob must enforce for this request, or
// nil when none applies: exempt requesters and requests without an attributable
// user (internal callers) pass through. Transcription kinds use the configured
// transcription quota when an admin set one. Jobs that call the chat model
// (translate, and transcribe_translate without a transcription quota) use a
// built-in per-user hourly cap so one viewer cannot enqueue unbounded paid
// translation jobs; that cap counts transcribe_translate only while it also
// admits them.
func (s *Service) jobQuotaSpec(req JobRequest) *JobQuota {
	if req.QuotaExempt || req.RequestedBy == nil {
		return nil
	}
	cfg := s.config()
	if req.Kind.IsTranscribe() && cfg.TranscribeQuotaJobs > 0 {
		return &JobQuota{
			UserID: *req.RequestedBy,
			Kind:   JobKindTranscribe,
			Limit:  cfg.TranscribeQuotaJobs,
			Since:  quotaWindowStart(cfg),
			Period: cfg.TranscribeQuotaPeriod,
		}
	}
	if req.Kind == JobKindTranslate || req.Kind == JobKindTranscribeTranslate {
		return &JobQuota{
			UserID:                    *req.RequestedBy,
			Kind:                      JobKindTranslate,
			CountsTranscribeTranslate: cfg.TranscribeQuotaJobs <= 0,
			Limit:                     defaultTranslateQuotaJobs,
			Since:                     time.Now().Add(-defaultTranslateQuotaWindow),
			Period:                    QuotaPeriodHour,
		}
	}
	return nil
}

func quotaWindowStart(cfg Config) time.Time {
	return time.Now().Add(-QuotaPeriodWindow(cfg.TranscribeQuotaPeriod))
}
