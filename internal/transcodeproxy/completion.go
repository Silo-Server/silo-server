// Package transcodeproxy owns the private HTTP relay to transcode nodes shared
// by Silo's integrated API proxy and its dedicated proxy node: the node client
// and the segment completion contract.
package transcodeproxy

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/Silo-Server/silo-server/internal/nodeauth"
	"github.com/Silo-Server/silo-server/internal/telemetry"
)

const (
	// RequestHeader marks a segment hop whose immediate consumer is another
	// Silo server, not the playback client. The transcode node defers download
	// accounting until that server confirms downstream completion.
	RequestHeader = "X-Silo-Transcode-Proxy"
	// GenerationHeader carries an opaque session-incarnation and FFmpeg-timeline
	// token. It is private to Silo hops and must not be forwarded to the client.
	// It is the header a relay permit's signature covers on an
	// acknowledgement, so the two names are one.
	GenerationHeader = nodeauth.RelayGenerationHeader
)

var representationRequestHeaders = []string{
	"Range",
	"If-Range",
	"If-Match",
	"If-None-Match",
	"If-Modified-Since",
	"If-Unmodified-Since",
}

// PrepareRequest makes the upstream node serve the same byte representation
// requested by the downstream client and suppresses completion at this hop.
func PrepareRequest(upstream, downstream *http.Request) {
	upstream.Header.Set(RequestHeader, "1")
	for _, name := range representationRequestHeaders {
		for _, value := range downstream.Header.Values(name) {
			upstream.Header.Add(name, value)
		}
	}
}

// CopyResponseHeaders forwards public response metadata while retaining the
// generation token inside the trusted Silo hop.
func CopyResponseHeaders(dst, src http.Header) {
	for name, values := range src {
		if http.CanonicalHeaderKey(name) == GenerationHeader {
			continue
		}
		for _, value := range values {
			dst.Add(name, value)
		}
	}
}

// FullRepresentationSize resolves the total entity size needed to distinguish
// a whole-file 206 response from an ordinary partial range.
func FullRepresentationSize(resp *http.Response) int64 {
	if resp == nil {
		return -1
	}
	if resp.StatusCode == http.StatusOK {
		return resp.ContentLength
	}
	if resp.StatusCode != http.StatusPartialContent {
		return -1
	}
	_, total, ok := strings.Cut(resp.Header.Get("Content-Range"), "/")
	if !ok || total == "*" {
		return -1
	}
	size, err := strconv.ParseInt(total, 10, 64)
	if err != nil || size <= 0 {
		return -1
	}
	return size
}

// asyncAckSlots bounds concurrent post-response segment acknowledgements so a
// stalled transcode node cannot accumulate unbounded goroutines.
var asyncAckSlots = make(chan struct{}, 64)

// AcknowledgeAsync dispatches Acknowledge off the HTTP response path once the
// response bytes have already been flushed to the downstream client. If all
// async slots are occupied it falls back to a synchronous acknowledgement so
// backpressure stays bounded.
func AcknowledgeAsync(ctx context.Context, client *http.Client, nodeURL, segmentPath string, keys nodeauth.Keyring, generation string, onErr func(error)) {
	ackCtx := context.WithoutCancel(ctx)
	select {
	case asyncAckSlots <- struct{}{}:
		go func() {
			defer func() { <-asyncAckSlots }()
			if err := Acknowledge(ackCtx, client, nodeURL, segmentPath, keys, generation); err != nil && onErr != nil {
				onErr(err)
			}
		}()
	default:
		if err := Acknowledge(ackCtx, client, nodeURL, segmentPath, keys, generation); err != nil && onErr != nil {
			onErr(err)
		}
	}
}

// Acknowledge reports a completed downstream response to the transcode node at
// nodeURL for the segment at segmentPath. The opaque generation token makes
// delayed acknowledgements harmless after a restart or reconstruction. The
// request is signed with the node's own key from keys, or under the relay
// permit keys holds. A permit's signature covers the generation, so it is set
// before signing.
func Acknowledge(ctx context.Context, client *http.Client, nodeURL, segmentPath string, keys nodeauth.Keyring, generation string) error {
	if client == nil {
		client = http.DefaultClient
	}
	// The downstream request is commonly canceled as soon as its response body
	// reaches the client, while the handler is still issuing this acknowledgement.
	// Preserve request-scoped values, but give the post-response hop its own
	// bounded lifetime so a successful delivery is not mistaken for a disconnect.
	ackCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(ackCtx, http.MethodPost, nodeURL+segmentPath+"/downloaded", nil)
	if err != nil {
		return fmt.Errorf("build acknowledgement: %w", err)
	}
	req.Header.Set(GenerationHeader, generation)
	if err := nodeauth.SignTranscode(req, nodeURL, keys); err != nil {
		return fmt.Errorf("sign acknowledgement: %w", err)
	}
	resp, err := telemetry.DoTrustedNode(client, req, "stream_ack")
	if err != nil {
		return fmt.Errorf("send acknowledgement: %w", err)
	}
	defer func() { _ = resp.Body.Close() }()
	_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 4<<10))
	if resp.StatusCode < http.StatusOK || resp.StatusCode >= http.StatusMultipleChoices {
		return fmt.Errorf("acknowledgement status %d", resp.StatusCode)
	}
	return nil
}
