package corebackend_test

import (
	"context"
	"encoding/json"
	"errors"

	"github.com/Silo-Server/silo-server/internal/nodecontrol"
)

// wireCore is the core as a proxy reaches it: the core's
// authority, behind a JSON round trip of the frozen wire types, for the
// proxy whose key signed the call.
type wireCore struct {
	authority nodecontrol.ProxyGrantAuthority
	proxyID   int
}

func (c wireCore) AuthorizeProxyGrant(ctx context.Context, req nodecontrol.ProxyAuthorizeRequest) (*nodecontrol.ProxyAuthorizeResponse, error) {
	answer, err := c.authority.AuthorizeProxyGrant(ctx, c.proxyID, req)
	if err != nil {
		return nil, err
	}
	data, err := json.Marshal(answer)
	if err != nil {
		return nil, err
	}
	var decoded nodecontrol.ProxyAuthorizeResponse
	if err := json.Unmarshal(data, &decoded); err != nil {
		return nil, err
	}
	return &decoded, nil
}

func (wireCore) SyncProxy(context.Context, nodecontrol.ProxySyncRequest) (*nodecontrol.ProxySyncResponse, error) {
	return nil, errors.New("not served")
}

func (wireCore) RelayPermit(context.Context, nodecontrol.RelayPermitRequest) (*nodecontrol.RelayPermitResponse, error) {
	return nil, errors.New("not served")
}
func (wireCore) ReportArtifactMissing(context.Context, string) error { return errors.New("not served") }
func (wireCore) LeaseDownloadBudget(context.Context, nodecontrol.DownloadBudgetRequest) (*nodecontrol.DownloadBudgetResponse, error) {
	return nil, errors.New("not served")
}

func (wireCore) HoldDownloadTransfer(context.Context, nodecontrol.DownloadTransferRequest) (*nodecontrol.DownloadTransferResponse, error) {
	return nil, errors.New("not served")
}
