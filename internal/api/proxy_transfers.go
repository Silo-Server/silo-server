package api

import (
	"context"
	"errors"
	"net/http"
	"time"

	"github.com/Silo-Server/silo-server/internal/downloads"
	"github.com/Silo-Server/silo-server/internal/nodecontrol"
	"github.com/Silo-Server/silo-server/internal/streamtoken"
)

// downloadTransfers holds the slots of an account's download limits
// (*downloads.Service).
type downloadTransfers interface {
	HoldTransfer(ctx context.Context, key downloads.TransferKey) (downloads.TransferHold, error)
	ContinueTransfer(ctx context.Context, id string) (downloads.TransferHold, error)
	ReleaseTransfer(ctx context.Context, hold downloads.TransferHold, sent bool) error
}

// proxyDownloadTransfers is the core's authority of POST
// self/proxy/download-transfers.
type proxyDownloadTransfers struct {
	tokens    streamtoken.Verifier
	transfers downloadTransfers
}

var _ nodecontrol.ProxyTransferAuthority = (*proxyDownloadTransfers)(nil)

// HoldDownloadTransfer implements nodecontrol.ProxyTransferAuthority.
func (a *proxyDownloadTransfers) HoldDownloadTransfer(ctx context.Context, proxyID int, req nodecontrol.DownloadTransferRequest) (*nodecontrol.DownloadTransferResponse, error) {
	if release := req.Release; release != nil {
		hold := downloads.TransferHold{ID: req.TransferID, Expires: time.UnixMicro(release.Version), Charged: release.Charged}
		return &nodecontrol.DownloadTransferResponse{}, a.transfers.ReleaseTransfer(ctx, hold, release.Sent) //nolint:wrapcheck // Answered as 503.
	}
	var hold downloads.TransferHold
	var err error
	if req.TransferID != "" {
		hold, err = a.transfers.ContinueTransfer(ctx, req.TransferID)
	} else {
		var claims *streamtoken.Claims
		if claims, err = nodecontrol.VerifyDownloadToken(a.tokens, proxyID, req.DownloadToken); err != nil {
			return nil, err
		}
		hold, err = a.transfers.HoldTransfer(ctx, downloads.TransferKey{
			UserID: claims.UserID, ProfileID: claims.ProfileID, ClientKey: claims.DownloadClient,
			MediaFileID: claims.MediaFileID, DownloadID: claims.DownloadID,
		})
	}
	switch {
	case errors.Is(err, downloads.ErrConcurrentLimitReached):
		return nil, &nodecontrol.ProxyRouteError{Status: http.StatusConflict, Reason: nodecontrol.ProxyRefusalConcurrentLimit, RetryAfter: downloads.LimitRetryAfter(err)}
	case errors.Is(err, downloads.ErrPeriodLimitReached):
		return nil, &nodecontrol.ProxyRouteError{Status: http.StatusConflict, Reason: nodecontrol.ProxyRefusalPeriodLimit, RetryAfter: downloads.LimitRetryAfter(err)}
	case errors.Is(err, downloads.ErrTransferSlotLost):
		return nil, &nodecontrol.ProxyRouteError{Status: http.StatusNotFound, Reason: nodecontrol.ProxyRefusalNotFound}
	case err != nil:
		return nil, err //nolint:wrapcheck // Answered as 503.
	case hold.ID == "":
		return &nodecontrol.DownloadTransferResponse{}, nil
	}
	return &nodecontrol.DownloadTransferResponse{
		TransferID: hold.ID, HoldMillis: int(time.Until(hold.Until) / time.Millisecond),
		Version: hold.Expires.UnixMicro(), Charged: hold.Charged,
	}, nil
}
