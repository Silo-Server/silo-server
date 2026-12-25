package downloads

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"sync"
	"time"
)

// ErrTransferSlotLost ends a response whose concurrent slot ran out or went to
// another transfer.
var ErrTransferSlotLost = errors.New("the download lost its concurrent slot")

type transferClientContextKey struct{}

type transferClient struct{ profileID, key string }

// WithTransferClient names the profile and client a direct download is for.
// key is what TransferKey.ClientKey holds.
func WithTransferClient(ctx context.Context, profileID, key string) context.Context {
	return context.WithValue(ctx, transferClientContextKey{}, transferClient{profileID: profileID, key: key})
}

// directTransferKey is the key of the download ctx names the client of.
func directTransferKey(ctx context.Context, userID, fileID int) TransferKey {
	client, _ := ctx.Value(transferClientContextKey{}).(transferClient)
	return TransferKey{UserID: userID, ProfileID: client.profileID, ClientKey: client.key, MediaFileID: fileID}
}

// HoldTransfer is AdmitTransfer under the current settings.
func (s *Service) HoldTransfer(ctx context.Context, key TransferKey) (TransferHold, error) {
	if s.limiter == nil {
		return TransferHold{}, nil
	}
	s.loadConfig(ctx)
	return s.limiter.AdmitTransfer(ctx, key)
}

// ContinueTransfer renews the slot of a transfer another server sends.
func (s *Service) ContinueTransfer(ctx context.Context, id string) (TransferHold, error) {
	if s.limiter == nil {
		return TransferHold{}, nil
	}
	s.loadConfig(ctx)
	return s.limiter.ContinueTransfer(ctx, id)
}

// ReleaseTransfer gives a slot back; see Repository.ReleaseTransfer.
func (s *Service) ReleaseTransfer(ctx context.Context, hold TransferHold, sent bool) error {
	return s.repo.ReleaseTransfer(ctx, hold, sent)
}

// LimitsTransfers reports whether downloads are limited now, so a server that
// only sends them has to hold their slots.
func (s *Service) LimitsTransfers(ctx context.Context) bool {
	cfg := s.loadConfig(ctx)
	return s.limiter != nil && (cfg.MaxConcurrentPerUser > 0 || (cfg.MaxPerPeriod > 0 && cfg.PeriodDuration > 0))
}

// TransferSlot is one transfer's slot of its account's download limits.
type TransferSlot interface {
	// Hold takes the slot, or renews it. See QuantityLimiter.AdmitTransfer.
	Hold(ctx context.Context) (TransferHold, error)
	// Release gives it back. See Repository.ReleaseTransfer.
	Release(ctx context.Context, hold TransferHold, sent bool) error
}

type serviceSlot struct {
	*Service
	key TransferKey
}

func (s serviceSlot) Hold(ctx context.Context) (TransferHold, error) {
	return s.HoldTransfer(ctx, s.key)
}

func (s serviceSlot) Release(ctx context.Context, hold TransferHold, sent bool) error {
	return s.ReleaseTransfer(ctx, hold, sent)
}

func (s *Service) sendHeld(ctx context.Context, w http.ResponseWriter, r *http.Request, key TransferKey, send func(http.ResponseWriter) error) error {
	return SendHeld(ctx, w, r, serviceSlot{s, key}, send)
}

// SendHeld runs send, which answers r with a file, while slot is held. It
// returns the error that refused the slot with nothing written, and at least
// ErrTransferSlotLost for a response cut short because the slot went. A HEAD
// sends no file, so it needs no slot.
func SendHeld(ctx context.Context, w http.ResponseWriter, r *http.Request, slot TransferSlot, send func(http.ResponseWriter) error) error {
	if r.Method == http.MethodHead {
		return send(w)
	}
	hold, err := slot.Hold(ctx)
	if err != nil {
		return err
	}
	if hold.ID == "" {
		return send(w)
	}

	held := &heldResponse{observedDownloadResponse: observedDownloadResponse{ResponseWriter: w}, hold: hold}
	renewCtx, stop := context.WithCancel(ctx)
	var renewing sync.WaitGroup
	renewing.Go(func() { held.renew(renewCtx, slot) })
	// A panic aborts the response, and the slot then runs out by itself.
	defer func() { stop(); renewing.Wait() }()
	err = send(held)
	stop()
	renewing.Wait()
	if err == nil && errors.Is(held.err, ErrTransferSlotLost) {
		err = ErrTransferSlotLost
	}

	// A part of the file may be followed by the next request, so only a whole
	// file, or an answer without any of it, ends the transfer now.
	if sent := held.sentFile(); !sent || held.deliveredWholeFile(r) {
		releaseCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 10*time.Second)
		defer cancel()
		if releaseErr := slot.Release(releaseCtx, held.hold, sent); releaseErr != nil {
			slog.WarnContext(ctx, "failed to release a download's slot", "component", "downloads", "error", releaseErr)
		}
	}
	return err
}

// heldResponse sends a file only while its transfer holds a slot.
type heldResponse struct {
	observedDownloadResponse

	mu   sync.Mutex
	hold TransferHold
	lost bool
}

func (w *heldResponse) Write(p []byte) (int, error) {
	w.mu.Lock()
	lost := w.lost || !time.Now().Before(w.hold.Until)
	w.mu.Unlock()
	if lost {
		w.err = ErrTransferSlotLost
		return 0, ErrTransferSlotLost
	}
	return w.observedDownloadResponse.Write(p)
}

// sentFile reports whether any of the file went out, rather than an error or
// an answer without a body.
func (w *heldResponse) sentFile() bool {
	return w.written > 0 && (w.status == http.StatusOK || w.status == http.StatusPartialContent)
}

// renew keeps the slot until ctx ends. While the database cannot be asked the
// response goes on until the slot runs out.
func (w *heldResponse) renew(ctx context.Context, slot TransferSlot) {
	ticker := time.NewTicker(transferHoldRenewal)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		}
		hold, err := slot.Hold(ctx)
		if ctx.Err() != nil {
			return
		}
		refused := LimitRetryAfter(err) > 0 || errors.Is(err, ErrTransferSlotLost)
		if err != nil {
			slog.WarnContext(ctx, "failed to renew a download's slot", "component", "downloads", "error", fmt.Errorf("renew: %w", err))
		}
		w.mu.Lock()
		switch {
		case refused:
			w.lost = true
		case err == nil && hold.ID == "":
			// The limits were turned off: nothing to hold any more.
			w.hold.Until = time.Now().Add(100 * 365 * 24 * time.Hour)
		case err == nil:
			hold.Charged = hold.Charged || w.hold.Charged
			w.hold = hold
		}
		w.mu.Unlock()
		if refused {
			return
		}
	}
}
