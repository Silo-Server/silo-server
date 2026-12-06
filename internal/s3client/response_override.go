package s3client

import (
	"context"
	"errors"
	"io"
	"net"
	"net/http"
)

// PresignOptions are the per-link choices of PresignGetURLAtWith.
type PresignOptions struct {
	// ResponseCacheControl asks the storage to answer the link with this
	// Cache-Control. Only a SigV4 link can carry it; public and token links
	// ignore it.
	ResponseCacheControl string
	// Probe signs ResponseCacheControl whether or not the client's override
	// flag is on. Only the check that decides the flag sets it.
	Probe bool
}

// SigningIdentity is what a SigV4 link depends on besides the endpoint, the
// bucket and the key prefix, which have their own accessors. The secret key is
// not part of it.
type SigningIdentity struct {
	Region      string
	PathStyle   bool
	AccessKeyID string
}

// SigningIdentity returns the effective region (after the us-east-1 default),
// the path style and the access key ID the client signs with.
func (c *Client) SigningIdentity() SigningIdentity {
	return SigningIdentity{Region: c.region, PathStyle: c.pathStyle, AccessKeyID: c.accessKeyID}
}

// SetResponseOverride turns the signed response override on or off. While it
// is on, a SigV4 link minted with a ResponseCacheControl carries it.
func (c *Client) SetResponseOverride(on bool) { c.responseOverride.Store(on) }

// ResponseOverride reports whether the signed response override is on.
func (c *Client) ResponseOverride() bool { return c.responseOverride.Load() }

// Errors FetchDelivery returns. Neither quotes the URL, which carries a
// signature.
var (
	// ErrDeliveryTimeout means the fetch ran past its context's deadline.
	ErrDeliveryTimeout = errors.New("s3 delivery fetch timed out")
	// ErrDeliveryFailed means the fetch failed before a complete answer: a
	// refused or dropped connection, a canceled context, or a body read error.
	ErrDeliveryFailed = errors.New("s3 delivery fetch failed")
)

// DeliveryResponse is what FetchDelivery read.
type DeliveryResponse struct {
	Status int
	Header http.Header
	// Body holds at most the byte cap FetchDelivery was given.
	Body []byte
}

// noRedirectDeliveryHTTPClient shares the delivery transport and hands a
// redirect back as a response instead of following it. A check that reads a
// storage's own answer must not be sent elsewhere.
var noRedirectDeliveryHTTPClient = &http.Client{
	Transport:     sharedTransportValue,
	CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
}

// FetchDelivery GETs rawURL with no credentials but the link's own signature,
// on the delivery transport, and follows no redirect. It reads at most maxBody
// bytes of the body. An error never quotes the URL.
func (c *Client) FetchDelivery(ctx context.Context, rawURL string, maxBody int64) (DeliveryResponse, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, rawURL, nil)
	if err != nil {
		return DeliveryResponse{}, ErrDeliveryFailed
	}
	resp, err := observedHTTPClient{inner: noRedirectDeliveryHTTPClient, role: c.role}.Do(req)
	if err != nil {
		return DeliveryResponse{}, deliveryError(ctx, err)
	}
	defer func() { _ = resp.Body.Close() }()
	body, err := io.ReadAll(io.LimitReader(resp.Body, maxBody))
	if err != nil {
		return DeliveryResponse{}, deliveryError(ctx, err)
	}
	return DeliveryResponse{Status: resp.StatusCode, Header: resp.Header.Clone(), Body: body}, nil
}

func deliveryError(ctx context.Context, err error) error {
	var netErr net.Error
	if errors.Is(ctx.Err(), context.DeadlineExceeded) || errors.Is(err, context.DeadlineExceeded) || (errors.As(err, &netErr) && netErr.Timeout()) {
		return ErrDeliveryTimeout
	}
	return ErrDeliveryFailed
}
