package corebackend

import (
	"context"
	"time"

	"github.com/Silo-Server/silo-server/internal/downloads"
	"github.com/Silo-Server/silo-server/internal/nodecontrol"
)

// transferCallTimeout bounds one call about a download's slot.
const transferCallTimeout = 5 * time.Second

// TransferCore is the part of nodecontrol.ProxyCore a download's slot needs.
type TransferCore interface {
	HoldDownloadTransfer(ctx context.Context, req nodecontrol.DownloadTransferRequest) (*nodecontrol.DownloadTransferResponse, error)
}

// DownloadSlots returns what proxy.Server.SetDownloadSlots takes: the slot of
// the download a client's token is for, held on the core.
func DownloadSlots(core TransferCore) func(downloadToken string) downloads.TransferSlots {
	return func(downloadToken string) downloads.TransferSlots {
		return transferSlots{core: core, token: downloadToken}
	}
}

type transferSlots struct {
	core  TransferCore
	token string
}

func (s transferSlots) Take(ctx context.Context) (downloads.TransferHold, error) {
	return s.ask(ctx, nodecontrol.DownloadTransferRequest{DownloadToken: s.token})
}

// Renew names the transfer: the token expires before a long download ends.
func (s transferSlots) Renew(ctx context.Context, id string) (downloads.TransferHold, error) {
	return s.ask(ctx, nodecontrol.DownloadTransferRequest{TransferID: id})
}

func (s transferSlots) Release(ctx context.Context, id string, end downloads.TransferEnd) error {
	ended := nodecontrol.DownloadTransferEnd(end)
	_, err := s.ask(ctx, nodecontrol.DownloadTransferRequest{TransferID: id, End: &ended})
	return err
}

func (s transferSlots) ask(ctx context.Context, req nodecontrol.DownloadTransferRequest) (downloads.TransferHold, error) {
	asked := time.Now()
	callCtx, cancel := context.WithTimeout(ctx, transferCallTimeout)
	defer cancel()
	held, err := s.core.HoldDownloadTransfer(callCtx, req)
	if err != nil {
		switch nodecontrol.Reason(err) {
		case nodecontrol.ProxyRefusalConcurrentLimit:
			return downloads.TransferHold{}, downloads.ErrConcurrentLimitReached
		case nodecontrol.ProxyRefusalPeriodLimit:
			return downloads.TransferHold{}, downloads.ErrPeriodLimitReached
		case nodecontrol.ProxyRefusalNotFound:
			return downloads.TransferHold{}, downloads.ErrTransferSlotLost
		}
		return downloads.TransferHold{}, err //nolint:wrapcheck // Answered as 503.
	}
	return downloads.TransferHold{ID: held.TransferID, Until: asked.Add(time.Duration(held.HoldMillis) * time.Millisecond)}, nil
}
