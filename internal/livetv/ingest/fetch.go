package ingest

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"sync"
	"time"

	"github.com/Silo-Server/silo-server/internal/livetv"
)

// Timeouts of the requests an adapter makes.
const (
	// DocumentTimeout bounds one document request, the body included: a
	// playlist or a tuner's discovery or lineup document. A source that
	// sends its body slowly is cut off here, whatever its size. The web
	// admin's text for livetv.FailureDownloadTimedOut names this time.
	DocumentTimeout = 60 * time.Second
	// OpenTimeout bounds opening a stream: from the request to a validated
	// transport stream.
	OpenTimeout = 15 * time.Second
	// maxTunerDocumentBytes bounds a tuner's discovery and lineup documents.
	maxTunerDocumentBytes = 4 << 20
)

// clients holds a source's two clients: one that reads documents and one
// that reads streams, which has no overall timeout.
type clients struct {
	document, stream *http.Client
}

func (c clients) closeIdle() {
	c.document.CloseIdleConnections()
	c.stream.CloseIdleConnections()
}

// clientPool keeps one transport per source and config generation, so no
// connection is shared between sources and none outlives a config change.
type clientPool struct {
	// documentTimeout bounds a document request: DocumentTimeout, shorter
	// in tests.
	documentTimeout time.Duration

	mu   sync.Mutex
	byID map[poolKey]clients
}

type poolKey struct {
	ref    livetv.SourceRef
	policy livetv.AddressPolicy
}

func newClientPool() *clientPool {
	return &clientPool{documentTimeout: DocumentTimeout, byID: map[poolKey]clients{}}
}

// makeClients makes a source's clients under policy. A tuner's policy has
// DeviceHost set, which holds every connection, the first and each
// redirect's, to the device. Only a playlist's channels may be redirected
// from https to http (livetv.StreamClient).
func makeClients(policy livetv.AddressPolicy, documentTimeout time.Duration) clients {
	c := clients{document: oneShot(livetv.GuardedClient(policy, documentTimeout))}
	if policy.DeviceHost != "" {
		c.stream = livetv.GuardedClient(policy, 0)
	} else {
		c.stream = livetv.StreamClient(policy)
	}
	return c
}

// oneShot makes every request of the client close its connection after its
// answer. A source's documents are read seldom; a connection kept idle
// after one is one more a provider may count against the account's
// streams.
func oneShot(client *http.Client) *http.Client {
	client.Transport = closingTransport{next: client.Transport}
	return client
}

type closingTransport struct{ next http.RoundTripper }

func (t closingTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	// A copy, so the caller's request stays as it was.
	r := *req
	r.Close = true
	return t.next.RoundTrip(&r)
}

// CloseIdleConnections passes on to the guarded transport.
func (t closingTransport) CloseIdleConnections() {
	if c, ok := t.next.(interface{ CloseIdleConnections() }); ok {
		c.CloseIdleConnections()
	}
}

// errTimedOut is a source that did not begin to answer a document request in
// time, and errDownloadTimedOut one whose document had not all arrived.
var (
	errTimedOut         = fmt.Errorf("%w: no answer in time", livetv.ErrUpstreamUnavailable)
	errDownloadTimedOut = fmt.Errorf("%w: the document did not arrive in time", livetv.ErrUpstreamUnavailable)
)

// get returns the clients of a stored source. A draft (no id) gets clients
// of its own, which the caller closes when done.
func (p *clientPool) get(ref livetv.SourceRef, policy livetv.AddressPolicy) (c clients, draft bool) {
	if ref.ID == "" {
		return makeClients(policy, p.documentTimeout), true
	}
	key := poolKey{ref: ref, policy: policy}
	p.mu.Lock()
	defer p.mu.Unlock()
	if c, ok := p.byID[key]; ok {
		return c, false
	}
	c = makeClients(policy, p.documentTimeout)
	p.byID[key] = c
	return c, false
}

// forget closes and drops every client of a source's generation.
func (p *clientPool) forget(ref livetv.SourceRef) {
	p.mu.Lock()
	defer p.mu.Unlock()
	for key, c := range p.byID {
		if key.ref.ID == ref.ID && key.ref.ConfigGeneration <= ref.ConfigGeneration {
			c.closeIdle()
			delete(p.byID, key)
		}
	}
}

// parseAddress parses an address to fetch and applies the contract's first
// check; the error names nothing of it.
func parseAddress(address livetv.Secret) (*url.URL, error) {
	if address.IsZero() {
		return nil, livetv.ErrBlockedAddress
	}
	u, err := url.Parse(address.Reveal())
	if err != nil {
		return nil, livetv.ErrBlockedAddress
	}
	if err := livetv.CheckURL(u); err != nil {
		return nil, err
	}
	return u, nil
}

// get sends a GET to u with headers and answers the response of a 2xx. Every
// error is one of the contract's, without the address: a refusal (401, 403)
// is ErrUpstreamDenied, any other status ErrUpstreamUnavailable, a request
// not answered in time errTimedOut, and any other failed request what
// livetv.RequestFailure makes of it.
func get(ctx context.Context, client *http.Client, u *url.URL, headers map[string]livetv.Secret) (*http.Response, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, u.String(), nil)
	if err != nil {
		return nil, livetv.ErrBlockedAddress
	}
	setSourceHeaders(req, headers)
	resp, err := client.Do(req)
	if errors.Is(err, context.DeadlineExceeded) {
		return nil, errTimedOut
	}
	if err != nil {
		return nil, livetv.RequestFailure(err)
	}
	if err := statusError(resp); err != nil {
		drain(resp.Body)
		return nil, err
	}
	return resp, nil
}

// setSourceHeaders puts a source's configured headers on a request. An
// Accept-Encoding among them is left out: the client asks for a compressed
// answer and decodes it itself, and decodes none it did not ask for, which
// would reach the parser as bytes it cannot read.
func setSourceHeaders(req *http.Request, headers map[string]livetv.Secret) {
	for name, value := range headers {
		if http.CanonicalHeaderKey(name) == "Accept-Encoding" {
			continue
		}
		req.Header.Set(name, value.Reveal())
	}
}

func statusError(resp *http.Response) error {
	switch status := resp.StatusCode; {
	case status >= 200 && status < 300:
		return nil
	case status == http.StatusUnauthorized, status == http.StatusForbidden:
		return livetv.ErrUpstreamDenied
	}
	return livetv.ErrUpstreamUnavailable
}

// drain reads a little of a body that is thrown away, so its connection can
// be reused, and closes it.
func drain(body io.ReadCloser) {
	_, _ = io.CopyN(io.Discard, body, 4<<10)
	_ = body.Close()
}

// readFailure maps an error from reading a body to the contract's: the
// contract's own errors pass, and anything else (a cut connection, a timeout)
// is ErrUpstreamUnavailable without its text.
func readFailure(err error) error {
	for _, known := range []error{ErrTooLarge, livetv.ErrUnsupportedSource, livetv.ErrBlockedAddress, livetv.ErrImportFile,
		livetv.ErrUpstreamDenied, livetv.ErrUpstreamUnavailable, livetv.ErrInvalid} {
		if errors.Is(err, known) {
			return known
		}
	}
	if err == nil {
		return nil
	}
	return livetv.ErrUpstreamUnavailable
}

// documentFailure is readFailure for a document's body: one cut off by the
// time a document has is errDownloadTimedOut.
func documentFailure(err error) error {
	if errors.Is(err, context.DeadlineExceeded) {
		return errDownloadTimedOut
	}
	return readFailure(err)
}

// FailureCode is the refresh and test failure code of an adapter's error:
// what an administrator is shown, never the error's text.
func FailureCode(err error) string {
	switch {
	case errors.Is(err, livetv.ErrBlockedAddress):
		return livetv.FailureBlockedAddress
	case errors.Is(err, livetv.ErrImportFile):
		return livetv.FailureFileNotFound
	case errors.Is(err, ErrTooLarge):
		return livetv.FailureTooLarge
	case errors.Is(err, ErrNoChannels):
		return livetv.FailureNoChannels
	case errors.Is(err, livetv.ErrUnsupportedSource):
		return livetv.FailureUnsupportedFormat
	case errors.Is(err, livetv.ErrUpstreamDenied):
		return livetv.FailureDenied
	case errors.Is(err, errTimedOut):
		return livetv.FailureTimedOut
	case errors.Is(err, errDownloadTimedOut):
		return livetv.FailureDownloadTimedOut
	}
	return livetv.FailureUnreachable
}

// ErrNoChannels is a lineup that lists no channel the server can keep.
var ErrNoChannels = errors.New("ingest: the source lists no channels")
