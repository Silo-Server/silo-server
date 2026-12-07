package handlers

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"syscall"
	"testing"

	"github.com/jackc/pgx/v5/pgconn"
	"github.com/redis/go-redis/v9"

	"github.com/Silo-Server/silo-server/internal/directconn"
	"github.com/Silo-Server/silo-server/internal/playback"
)

type failingPlanStoreV3 struct {
	playback.PlanStoreV3
	getErr  error
	saveErr error
}

func (s *failingPlanStoreV3) GetAttemptByPlaybackAttemptID(ctx context.Context, attemptID string) (*playback.AttemptRecordV3, error) {
	if s.getErr != nil {
		return nil, s.getErr
	}
	return s.PlanStoreV3.GetAttemptByPlaybackAttemptID(ctx, attemptID)
}

func (s *failingPlanStoreV3) SaveAttempt(ctx context.Context, record playback.AttemptRecordV3) error {
	if s.saveErr != nil {
		return s.saveErr
	}
	return s.PlanStoreV3.SaveAttempt(ctx, record)
}

func TestPlaybackPersistenceOperationErrorClassifiesOutagesVsBugs(t *testing.T) {
	transient := []struct {
		name string
		err  error
	}{
		{name: "context deadline", err: fmt.Errorf("save attempt: %w", context.DeadlineExceeded)},
		{name: "os deadline", err: os.ErrDeadlineExceeded},
		{name: "eof", err: io.EOF},
		{name: "bad conn", err: driver.ErrBadConn},
		{name: "sql conn done", err: sql.ErrConnDone},
		{name: "redis pool timeout", err: redis.ErrPoolTimeout},
		{name: "redis closed", err: redis.ErrClosed},
		{name: "connection refused", err: &net.OpError{Op: "dial", Net: "tcp", Err: os.NewSyscallError("connect", syscall.ECONNREFUSED)}},
		{name: "pgconn connect error", err: &pgconn.ConnectError{}},
		{name: "pg connection exception", err: &pgconn.PgError{Code: "08006"}},
		{name: "pg too many connections", err: &pgconn.PgError{Code: "53300"}},
		{name: "pg admin shutdown", err: &pgconn.PgError{Code: "57P01"}},
		{name: "pg serialization failure", err: &pgconn.PgError{Code: "40001"}},
	}
	for _, tc := range transient {
		t.Run("transient/"+tc.name, func(t *testing.T) {
			mapped := playbackPersistenceOperationError(tc.err)
			opErr, ok := errors.AsType[*PlaybackOperationError](mapped)
			if !ok || opErr.Status != http.StatusServiceUnavailable || opErr.Code != "dependency_unavailable" || opErr.RetryAfter != directconn.RetryAfterSeconds {
				t.Fatalf("mapped = %+v, want 503 dependency_unavailable with Retry-After %d", opErr, directconn.RetryAfterSeconds)
			}
		})
	}

	bugs := []struct {
		name string
		err  error
	}{
		{name: "plain error", err: errors.New("disk full")},
		{name: "pg undefined table", err: &pgconn.PgError{Code: "42P01"}},
		{name: "pg not null violation", err: &pgconn.PgError{Code: "23502"}},
		{name: "json syntax error", err: &json.SyntaxError{Offset: 4}},
		{name: "context canceled", err: context.Canceled},
	}
	for _, tc := range bugs {
		t.Run("bug/"+tc.name, func(t *testing.T) {
			mapped := playbackPersistenceOperationError(tc.err)
			opErr, ok := errors.AsType[*PlaybackOperationError](mapped)
			if !ok || opErr.Status != http.StatusInternalServerError || opErr.Code != "internal_error" || opErr.RetryAfter != 0 {
				t.Fatalf("mapped = %+v, want 500 internal_error without Retry-After", opErr)
			}
		})
	}
}

func TestStartPlaybackV2IdempotencyLookupAnswers503OnTransientFailure(t *testing.T) {
	for _, tc := range []struct {
		name       string
		lookupErr  error
		wantStatus int
		wantCode   string
		wantRetry  int
	}{
		{
			name:       "database timeout answers 503 with Retry-After",
			lookupErr:  fmt.Errorf("query attempt: %w", context.DeadlineExceeded),
			wantStatus: http.StatusServiceUnavailable,
			wantCode:   "dependency_unavailable",
			wantRetry:  directconn.RetryAfterSeconds,
		},
		{
			name:       "postgres shutdown answers 503 with Retry-After",
			lookupErr:  &pgconn.PgError{Code: "57P01"},
			wantStatus: http.StatusServiceUnavailable,
			wantCode:   "dependency_unavailable",
			wantRetry:  directconn.RetryAfterSeconds,
		},
		{
			name:       "schema bug keeps 500 internal_error",
			lookupErr:  &pgconn.PgError{Code: "42P01"},
			wantStatus: http.StatusInternalServerError,
			wantCode:   "internal_error",
			wantRetry:  0,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newDirectStartV3(t, &directStateV3{}, 1)
			f.handler.PlanStoreV3 = &failingPlanStoreV3{
				PlanStoreV3: f.handler.PlanStoreV3,
				getErr:      tc.lookupErr,
			}

			_, err := f.handler.StartPlaybackV2(newAuthorizedPlaybackContext(), f.caller, f.request)

			opErr, ok := errors.AsType[*PlaybackOperationError](err)
			if !ok || opErr.Status != tc.wantStatus || opErr.Code != tc.wantCode || opErr.RetryAfter != tc.wantRetry {
				t.Fatalf("err = %+v (raw: %v), want status=%d code=%q retryAfter=%d", opErr, err, tc.wantStatus, tc.wantCode, tc.wantRetry)
			}
		})
	}
}

func TestStartPlaybackV2PersistDecisionAnswers503OnTransientFailure(t *testing.T) {
	for _, tc := range []struct {
		name       string
		saveErr    error
		wantStatus int
		wantCode   string
		wantRetry  int
	}{
		{
			name:       "connection refused on save answers 503 with Retry-After",
			saveErr:    &net.OpError{Op: "dial", Net: "tcp", Err: os.NewSyscallError("connect", syscall.ECONNREFUSED)},
			wantStatus: http.StatusServiceUnavailable,
			wantCode:   "dependency_unavailable",
			wantRetry:  directconn.RetryAfterSeconds,
		},
		{
			name:       "unexpected bug on save keeps 500 internal_error",
			saveErr:    errors.New("unexpected marshal bug"),
			wantStatus: http.StatusInternalServerError,
			wantCode:   "internal_error",
			wantRetry:  0,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newDirectStartV3(t, &directStateV3{}, 1)
			f.handler.PlanStoreV3 = &failingPlanStoreV3{
				PlanStoreV3: f.handler.PlanStoreV3,
				saveErr:     tc.saveErr,
			}

			_, err := f.handler.StartPlaybackV2(newAuthorizedPlaybackContext(), f.caller, f.request)

			opErr, ok := errors.AsType[*PlaybackOperationError](err)
			if !ok || opErr.Status != tc.wantStatus || opErr.Code != tc.wantCode || opErr.RetryAfter != tc.wantRetry {
				t.Fatalf("err = %+v (raw: %v), want status=%d code=%q retryAfter=%d", opErr, err, tc.wantStatus, tc.wantCode, tc.wantRetry)
			}
		})
	}
}
