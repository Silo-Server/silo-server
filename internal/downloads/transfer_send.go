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

// errTransferSlotLost ends a response whose concurrent slot ran out or went to
// another transfer.
var errTransferSlotLost = errors.New("the download lost its concurrent slot")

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

// sendHeld runs send, which answers r with the file key names, while the
// transfer holds a slot of the account's download limits. It returns
// ErrConcurrentLimitReached or ErrPeriodLimitReached, with nothing written,
// when there is none. A HEAD sends no file, so it needs no slot.
func (s *Service) sendHeld(ctx context.Context, w http.ResponseWriter, r *http.Request, key TransferKey, send func(http.ResponseWriter) error) error {
	if s.limiter == nil || r.Method == http.MethodHead {
		return send(w)
	}
	hold, err := s.limiter.AdmitTransfer(ctx, key)
	if err != nil {
		return err
	}
	if hold.ID == "" {
		return send(w)
	}

	held := &heldResponse{observedDownloadResponse: observedDownloadResponse{ResponseWriter: w}, hold: hold}
	renewCtx, stop := context.WithCancel(ctx)
	var renewing sync.WaitGroup
	renewing.Go(func() { held.renew(renewCtx, s.limiter, key) })
	// A panic aborts the response, and the slot then runs out by itself.
	defer func() { stop(); renewing.Wait() }()
	err = send(held)
	stop()
	renewing.Wait()

	// A part of the file may be followed by the next request, so only a whole
	// file, or an answer without any of it, ends the transfer now.
	if sent := held.sentFile(); !sent || held.deliveredWholeFile(r) {
		releaseCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 10*time.Second)
		defer cancel()
		if releaseErr := s.repo.ReleaseTransfer(releaseCtx, held.hold, sent); releaseErr != nil {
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
		w.err = errTransferSlotLost
		return 0, errTransferSlotLost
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
func (w *heldResponse) renew(ctx context.Context, limiter *QuantityLimiter, key TransferKey) {
	ticker := time.NewTicker(transferHoldRenewal)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		}
		hold, err := limiter.AdmitTransfer(ctx, key)
		if ctx.Err() != nil {
			return
		}
		refused := errors.Is(err, ErrConcurrentLimitReached) || errors.Is(err, ErrPeriodLimitReached)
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
