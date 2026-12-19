package historyimport

import (
	"context"
	"errors"
	"log/slog"
	"time"

	"github.com/Silo-Server/silo-server/internal/logredact"
	"github.com/Silo-Server/silo-server/internal/workmetrics"
)

const (
	historyImportQueueBasePoll    = time.Second
	historyImportQueueMaxIdlePoll = 15 * time.Second
)

func (s *Service) wakeImportQueue() {
	select {
	case s.queueWake <- struct{}{}:
	default:
	}
}

func (s *Service) startImportQueue() {
	go func() {
		interval := historyImportQueueBasePoll
		woken := true
		timer := time.NewTimer(interval)
		timer.Stop()
		defer timer.Stop()

		for {
			if s.bgContext.Err() != nil {
				return
			}
			if err := s.repo.reconcileUndispatchedRuns(s.bgContext); err != nil {
				if s.bgContext.Err() != nil {
					return
				}
				slog.WarnContext(s.bgContext, "history import: queued reconciliation failed", "error", err)
			}
			claimed := s.dispatchQueuedRuns()
			if claimed || woken {
				interval = historyImportQueueBasePoll
			} else {
				interval = min(interval*2, historyImportQueueMaxIdlePoll)
			}
			woken = false
			timer.Reset(interval)
			select {
			case <-s.bgContext.Done():
				return
			case <-s.queueWake:
				timer.Stop()
				interval = historyImportQueueBasePoll
				woken = true
			case <-timer.C:
			}
		}
	}()
}

// Capacity is held before touching a queued row, so another node can claim it
// while this node is busy. Queued work has no process-local goroutine/provider.
func (s *Service) dispatchQueuedRuns() bool {
	claimedAny := false
	for {
		if s.bgContext.Err() != nil {
			return claimedAny
		}
		select {
		case s.runSemaphore <- struct{}{}:
		default:
			return claimedAny
		}
		run, claim, err := s.repo.claimQueuedRun(s.bgContext)
		if err != nil || run == nil {
			<-s.runSemaphore
			if err != nil {
				slog.WarnContext(s.bgContext, "history import: queue claim failed", "error", err)
			}
			return claimedAny
		}
		claimedAny = true
		if run.Status != RunStatusRunning {
			// The claimer can quarantine structurally invalid credentials without
			// starting work; continue so one damaged row cannot starve the queue.
			<-s.runSemaphore
			s.notifyRun(run)
			continue
		}
		go func() {
			defer func() { <-s.runSemaphore; s.wakeImportQueue() }()
			provider, err := s.providerForClaim(s.bgContext, run, claim)
			if err != nil {
				s.failClaim(s.bgContext, claim, ExecutionSummary{}, err)
				return
			}
			s.executeRunWithClaim(run, provider, claim, true)
		}()
	}
}

func (s *Service) startClaimHeartbeat(ctx context.Context, claim RunClaim, cancel context.CancelCauseFunc) context.CancelFunc {
	hbCtx, stop := context.WithCancel(ctx)
	go heartbeatLoop(hbCtx, historyImportHeartbeatInterval, func(ctx context.Context) error {
		err := s.repo.touchClaimHeartbeat(ctx, claim)
		if err != nil {
			cancel(err)
		}
		return err
	})
	return stop
}

func (s *Service) failClaim(ctx context.Context, claim RunClaim, summary ExecutionSummary, cause error) {
	if cancelledCause := context.Cause(ctx); cancelledCause != nil {
		cause = cancelledCause
	}
	finishCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
	defer cancel()
	// Cancellation is durable: worker acknowledgement wins over a simultaneous
	// provider error, and no summary/terminal write may erase the request.
	if err := s.repo.acknowledgeRunCancellation(finishCtx, claim); err == nil {
		workmetrics.FinishContext(ctx, "canceled")
		s.notifyRunByID(finishCtx, claim.RunID)
		return
	}
	if errors.Is(cause, ErrRunClaimLost) {
		return
	}
	message := userFacingRunError(summary, cause)
	if errors.Is(cause, ErrRunConfigurationChanged) {
		message = ErrRunConfigurationChanged.Error()
	}
	if err := s.repo.failRun(finishCtx, claim, summary, message); err != nil {
		if !errors.Is(err, ErrRunNotFound) {
			slog.WarnContext(finishCtx, "history import: terminal write failed", "run_id", claim.RunID, "error", err, "cause", runFailureCause(cause))
		}
		return
	}
	logRunFailure(finishCtx, slog.Default(), claim, cause)
	workmetrics.FinishContext(ctx, "error")
	s.notifyRunByID(finishCtx, claim.RunID)
}

// logRunFailure records why this worker marked a run failed. The run stores
// only fixed text for its monitor, so this log line is the only place an
// operator can see the underlying error, such as an upstream timeout or HTTP
// status.
func logRunFailure(ctx context.Context, logger *slog.Logger, claim RunClaim, cause error) {
	if cause == nil {
		return
	}
	logger.WarnContext(ctx, "history import: run failed",
		"component", "historyimport",
		"run_id", claim.RunID,
		"dispatch_kind", claim.DispatchKind,
		"error", runFailureCause(cause),
		"limit", exceededLimit(cause),
	)
}

// runFailureCause returns the error text with request URL queries removed and
// credential assignments masked.
func runFailureCause(cause error) string {
	if cause == nil {
		return ""
	}
	return logredact.SanitizeText(logredact.SanitizeURLError(cause).Error())
}

func (s *Service) ListAdminRunsPage(ctx context.Context, sourceID *int, after *RunKey, limit int) ([]Run, bool, error) {
	return s.repo.ListAdminRunsPage(ctx, sourceID, after, limit)
}

// A run-scoped personal credential is loaded only under its exact claim. The
// execution loop validates again before Fetch and each user-state effect.
func (s *Service) providerForClaim(ctx context.Context, run *Run, claim RunClaim) (Provider, error) {
	if err := s.repo.validateRunClaim(ctx, claim); err != nil {
		return nil, err
	}
	if claim.DispatchKind == dispatchKindPersonal {
		// The policy is read again now, so restricting personal imports also
		// stops runs already queued.
		if err := s.admitPersonal(ctx, run.ConnectionMode == ConnectionModePredefined); err != nil {
			return nil, err
		}
		// So is the profile: one made a child profile since the run was
		// queued gets no personal import.
		if err := s.AdmitPersonalProfile(ctx, run.UserID, run.ProfileID); err != nil {
			return nil, err
		}
		credential, err := s.repo.readPersonalRunCredentials(ctx, claim)
		if err != nil {
			return nil, err
		}
		var provider Provider
		switch run.SourceType {
		case SourceTypeEmby:
			provider = NewEmbyProvider(s.emby, embyLocalAuth{BaseURL: credential.BaseURL, UserID: credential.ExternalUserID, AccessToken: credential.ServerToken})
		case SourceTypeJellyfin:
			provider = NewJellyfinProvider(s.jellyfin, jellyfinLocalAuth{BaseURL: credential.BaseURL, UserID: credential.ExternalUserID, AccessToken: credential.ServerToken})
		case SourceTypePlex:
			provider = NewPlexServerProvider(s.plex, credential.candidates(), credential.ServerToken).WithAccountToken(credential.AccountToken)
		default:
			return nil, ErrPersonalCredentialsUnavailable
		}
		// A predefined server was configured by an admin. Any other address
		// came from the user, so the policy is read again now: turning the
		// setting off or demoting the account also stops queued runs.
		if run.ConnectionMode == ConnectionModePredefined || s.localNetwork.Allowed(ctx, run.UserID) {
			return privateNetworkProvider{provider}, nil
		}
		return provider, nil
	}
	source, token, err := s.repo.GetSourceWithAdminToken(ctx, claim.SourceID)
	if err != nil {
		return nil, err
	}
	if source.Revision != claim.SourceRevision {
		return nil, ErrRunConfigurationChanged
	}
	provider, err := s.buildAdminProvider(source, token, claim.ExternalUserID, run.PlayedSince)
	if err != nil {
		return nil, err
	}
	return privateNetworkProvider{provider}, nil
}
