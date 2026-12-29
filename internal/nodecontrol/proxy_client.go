package nodecontrol

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
)

// ProxyCore is a proxy's side of the routes only a proxy calls. *Client
// implements it; a proxy's core-backed backends take it, so their tests need
// no HTTP.
//
// A refused request is a *StatusError whose Reason is one of the
// ProxyRefusal* reasons. A core that does not serve a route answers 404
// (from before the route) or 501 with no reason. Any other failure, the
// core's or the network's, is worth retrying, except where a method says not to.
type ProxyCore interface {
	// AuthorizeProxyGrant asks for the decision on one header-authenticated
	// media request. A refused viewer is a response with Allow false, not an
	// error.
	AuthorizeProxyGrant(ctx context.Context, req ProxyAuthorizeRequest) (*ProxyAuthorizeResponse, error)
	// SyncProxy asks what of the authority this proxy serves under no longer
	// stands.
	SyncProxy(ctx context.Context, req ProxySyncRequest) (*ProxySyncResponse, error)
	// RelayPermit asks for the credential of one relay to a transcode node.
	RelayPermit(ctx context.Context, req RelayPermitRequest) (*RelayPermitResponse, error)
	// ReportArtifactMissing reports the artifact a download token names as
	// gone from its origin node.
	ReportArtifactMissing(ctx context.Context, downloadToken string) error
	// LeaseDownloadBudget reserves download bytes.
	LeaseDownloadBudget(ctx context.Context, req DownloadBudgetRequest) (*DownloadBudgetResponse, error)
	// HoldDownloadTransfer takes, renews or gives back a download's slot. Only a
	// renewal may be sent again when its answer is lost: the core would count a
	// repeated take or release as another response's.
	HoldDownloadTransfer(ctx context.Context, req DownloadTransferRequest) (*DownloadTransferResponse, error)
}

var _ ProxyCore = (*Client)(nil)

// maxProxyAnswerBytes bounds the answer a proxy route call reads. A grant
// carries a whole recipe, far more than the 4 KiB a plain post keeps, so
// these calls read up to the bound and refuse a longer answer instead of
// decoding a cut one.
const maxProxyAnswerBytes = 1 << 20

// postProxy sends req to a proxy route and decodes its 200 answer into
// answer; a nil answer expects any 2xx and reads nothing.
func (c *Client) postProxy(ctx context.Context, path string, req, answer any) error {
	body, err := json.Marshal(req)
	if err != nil {
		return err
	}
	if len(body) > MaxBodyBytes {
		return fmt.Errorf("request to %s is %d bytes, over the %d the core reads", path, len(body), MaxBodyBytes)
	}
	resp, err := c.do(ctx, http.MethodPost, path, body, nil)
	if err != nil {
		return err
	}
	defer func() { _ = resp.Body.Close() }()
	if (answer != nil && resp.StatusCode != http.StatusOK) || resp.StatusCode < 200 || resp.StatusCode > 299 {
		var refusal ProxyRefusal
		_ = json.NewDecoder(io.LimitReader(resp.Body, 4096)).Decode(&refusal)
		return &StatusError{Path: path, Status: resp.StatusCode, Reason: refusal.Reason, RetryAfter: retryAfter(resp.Header)}
	}
	if answer == nil {
		_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 4096))
		return nil
	}
	encoded, err := io.ReadAll(io.LimitReader(resp.Body, maxProxyAnswerBytes+1))
	if err != nil {
		return fmt.Errorf("read the answer of %s: %w", path, err)
	}
	if len(encoded) > maxProxyAnswerBytes {
		return fmt.Errorf("the answer of %s is over %d bytes", path, maxProxyAnswerBytes)
	}
	if err := json.Unmarshal(encoded, answer); err != nil {
		return fmt.Errorf("decode the answer of %s: %w", path, err)
	}
	return nil
}

// AuthorizeProxyGrant implements ProxyCore. It refuses an answer that is
// neither a grant nor a refusal, so a caller never serves from half of one.
func (c *Client) AuthorizeProxyGrant(ctx context.Context, req ProxyAuthorizeRequest) (*ProxyAuthorizeResponse, error) {
	var decision ProxyAuthorizeResponse
	if err := c.postProxy(ctx, PathProxyAuthorize, req, &decision); err != nil {
		return nil, err
	}
	if decision.Allow == (decision.Grant == nil) || decision.Allow == (decision.Refusal != nil) {
		return nil, errors.New("the core's authorize answer is neither a grant nor a refusal")
	}
	return &decision, nil
}

// SyncProxy implements ProxyCore.
func (c *Client) SyncProxy(ctx context.Context, req ProxySyncRequest) (*ProxySyncResponse, error) {
	var answer ProxySyncResponse
	if err := c.postProxy(ctx, PathProxySync, req, &answer); err != nil {
		return nil, err
	}
	return &answer, nil
}

// RelayPermit implements ProxyCore.
func (c *Client) RelayPermit(ctx context.Context, req RelayPermitRequest) (*RelayPermitResponse, error) {
	var permit RelayPermitResponse
	if err := c.postProxy(ctx, PathProxyRelayPermits, req, &permit); err != nil {
		return nil, err
	}
	return &permit, nil
}

// ReportArtifactMissing implements ProxyCore.
func (c *Client) ReportArtifactMissing(ctx context.Context, downloadToken string) error {
	return c.postProxy(ctx, PathProxyArtifactMissing, ArtifactMissingRequest{DownloadToken: downloadToken}, nil)
}

// LeaseDownloadBudget implements ProxyCore.
func (c *Client) LeaseDownloadBudget(ctx context.Context, req DownloadBudgetRequest) (*DownloadBudgetResponse, error) {
	var lease DownloadBudgetResponse
	if err := c.postProxy(ctx, PathProxyDownloadBudget, req, &lease); err != nil {
		return nil, err
	}
	return &lease, nil
}

// HoldDownloadTransfer implements ProxyCore.
func (c *Client) HoldDownloadTransfer(ctx context.Context, req DownloadTransferRequest) (*DownloadTransferResponse, error) {
	var held DownloadTransferResponse
	if err := c.postProxy(ctx, PathProxyDownloadTransfers, req, &held); err != nil {
		return nil, err
	}
	return &held, nil
}
