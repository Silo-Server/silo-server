package corebackend

import (
	"context"
	"net/http"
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
func DownloadSlots(core TransferCore) func(downloadToken string) downloads.TransferSlot {
	return func(downloadToken string) downloads.TransferSlot {
		return &transferSlot{core: core, token: downloadToken}
	}
}

// transferSlot is one response's slot. SendHeld never makes two of its calls
// at once.
type transferSlot struct {
	core  TransferCore
	token string
	// id is the transfer once the core named it. The token expires before a
	// long download ends.
	id string
}

func (s *transferSlot) Hold(ctx context.Context) (downloads.TransferHold, error) {
	req := nodecontrol.DownloadTransferRequest{TransferID: s.id}
	if s.id == "" {
		req.DownloadToken = s.token
	}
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
		}
		if nodecontrol.Status(err) == http.StatusNotFound && s.id != "" {
			return downloads.TransferHold{}, downloads.ErrTransferSlotLost
		}
		return downloads.TransferHold{}, err //nolint:wrapcheck // Answered as 503.
	}
	s.id = held.TransferID
	return downloads.TransferHold{
		ID: held.TransferID, Until: asked.Add(time.Duration(held.HoldMillis) * time.Millisecond),
		Expires: time.UnixMicro(held.Version), Charged: held.Charged,
	}, nil
}

func (s *transferSlot) Release(ctx context.Context, hold downloads.TransferHold, sent bool) error {
	_, err := s.core.HoldDownloadTransfer(ctx, nodecontrol.DownloadTransferRequest{TransferID: hold.ID,
		Release: &nodecontrol.DownloadTransferRelease{Version: hold.Expires.UnixMicro(), Charged: hold.Charged, Sent: sent}})
	return err //nolint:wrapcheck // SendHeld logs it.
}
