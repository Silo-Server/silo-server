package downloads

import (
	"context"
	"errors"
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

type unlimitedTransfersContextKey struct{}

// WithoutTransferLimits exempts the downloads ctx serves from the account's
// download limits. It is for a book, whose many files are one download to its
// app.
func WithoutTransferLimits(ctx context.Context) context.Context {
	return context.WithValue(ctx, unlimitedTransfersContextKey{}, true)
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

// ContinueTransfer renews a slot; see Repository.ContinueTransfer.
func (s *Service) ContinueTransfer(ctx context.Context, id string) (TransferHold, error) {
	return s.repo.ContinueTransfer(ctx, id)
}

// ReleaseTransfer ends one response; see Repository.ReleaseTransfer.
func (s *Service) ReleaseTransfer(ctx context.Context, id string, end TransferEnd) error {
	return s.repo.ReleaseTransfer(ctx, id, end)
}

// LimitsTransfers reports whether downloads are limited now, so a server that
// only sends them has to hold their slots.
func (s *Service) LimitsTransfers(ctx context.Context) bool {
	cfg := s.loadConfig(ctx)
	return s.limiter != nil && (cfg.MaxConcurrentPerUser > 0 || (cfg.MaxPerPeriod > 0 && cfg.PeriodDuration > 0))
}

// TransferSlots takes the slot of one transfer for a response and keeps it:
// see QuantityLimiter.AdmitTransfer, Repository.ContinueTransfer and
// Repository.ReleaseTransfer.
type TransferSlots interface {
	Take(ctx context.Context) (TransferHold, error)
	Renew(ctx context.Context, id string) (TransferHold, error)
	Release(ctx context.Context, id string, end TransferEnd) error
}

type serviceSlots struct {
	service *Service
	key     TransferKey
}

func (s serviceSlots) Take(ctx context.Context) (TransferHold, error) {
	return s.service.HoldTransfer(ctx, s.key)
}

func (s serviceSlots) Renew(ctx context.Context, id string) (TransferHold, error) {
	return s.service.ContinueTransfer(ctx, id)
}

func (s serviceSlots) Release(ctx context.Context, id string, end TransferEnd) error {
	return s.service.ReleaseTransfer(ctx, id, end)
}

func (s *Service) sendHeld(ctx context.Context, w http.ResponseWriter, r *http.Request, key TransferKey, send func(http.ResponseWriter) error) error {
	if ctx.Value(unlimitedTransfersContextKey{}) != nil {
		return send(w)
	}
	return SendHeld(ctx, w, r, serviceSlots{s, key}, send)
}

// SendHeld runs send, which answers r with a file, while it holds a slot. It
// returns the error that refused the slot with nothing written, and at least
// ErrTransferSlotLost for a response cut short because the slot went. A HEAD
// sends no file, so it needs no slot.
func SendHeld(ctx context.Context, w http.ResponseWriter, r *http.Request, slots TransferSlots, send func(http.ResponseWriter) error) error {
	if r.Method == http.MethodHead {
		return send(w)
	}
	hold, err := slots.Take(ctx)
	if err != nil {
		return err
	}
	if hold.ID == "" {
		return send(w)
	}

	held := &heldResponse{observedDownloadResponse: observedDownloadResponse{ResponseWriter: w}, until: hold.Until}
	renewCtx, stop := context.WithCancel(ctx)
	var renewing sync.WaitGroup
	renewing.Go(func() { held.renew(renewCtx, slots, hold.ID) })
	// A panic ends the response without a release, and the slot runs out.
	defer func() { stop(); renewing.Wait() }()
	err = send(held)
	stop()
	renewing.Wait()
	if err == nil && errors.Is(held.err, ErrTransferSlotLost) {
		err = ErrTransferSlotLost
	}

	releaseCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 10*time.Second)
	defer cancel()
	if releaseErr := slots.Release(releaseCtx, hold.ID, TransferEnd{Sent: held.sentFile(), Whole: held.deliveredWholeFile(r)}); releaseErr != nil {
		slog.WarnContext(ctx, "failed to release a download's slot", "component", "downloads", "error", releaseErr)
	}
	return err
}

// heldResponse sends a file only while its transfer holds a slot.
type heldResponse struct {
	observedDownloadResponse

	mu sync.Mutex
	// until is when the slot runs out, and zero once it is lost.
	until time.Time
}

func (w *heldResponse) Write(p []byte) (int, error) {
	w.mu.Lock()
	lost := !time.Now().Before(w.until)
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
func (w *heldResponse) renew(ctx context.Context, slots TransferSlots, id string) {
	ticker := time.NewTicker(transferHoldRenewal)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		}
		hold, err := slots.Renew(ctx, id)
		if ctx.Err() != nil {
			return
		}
		lost := errors.Is(err, ErrTransferSlotLost)
		if err == nil || lost {
			w.mu.Lock()
			w.until = hold.Until
			w.mu.Unlock()
		}
		if err != nil {
			slog.WarnContext(ctx, "failed to renew a download's slot", "component", "downloads", "error", err)
		}
		if lost {
			return
		}
	}
}
