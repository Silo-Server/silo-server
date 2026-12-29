package transcodenode

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strings"

	"github.com/Silo-Server/silo-server/internal/nodeauth"
	"github.com/Silo-Server/silo-server/internal/telemetry"

	"github.com/Silo-Server/silo-server/internal/logredact"
	"github.com/Silo-Server/silo-server/internal/playback"
	"github.com/Silo-Server/silo-server/internal/tonemap"
)

const maxHWCapabilitiesResponseBytes = 1 << 20

// Only readers that understand the live retry hint can use partial reports.
// Neither header changes the stored report or its hash.
const (
	acceptToneMapTimeoutsHeader = "X-Silo-Accept-Tone-Map-Timeouts"
	toneMapProbeTimeoutHeader   = "X-Silo-Tone-Map-Probe-Timeout"
)

// FetchHWCapabilities performs the authenticated capability request to the
// worker of kind target at nodeURL with redirect refusal and a bounded
// response. Proxies serve the same route, so the caller names the kind it
// holds the URL as: the keyring signs with that node's own key, and refuses
// a kind not registered there.
// The supplied client is shallow-cloned so its transport, timeout, and cookie
// jar remain available without mutating its redirect policy.
func FetchHWCapabilities(ctx context.Context, baseClient *http.Client, nodeURL string, target nodeauth.Target, keys nodeauth.Keyring) (playback.HWAccelInfo, int, error) {
	info, _, status, err := FetchHWCapabilitiesPayload(ctx, baseClient, nodeURL, target, keys)
	return info, status, err
}

// FetchHWCapabilitiesPayload is FetchHWCapabilities for a worker of kind
// target, with the node's own response bytes returned alongside the decoded
// report.
//
// A caller that *persists* the report must use this form. Re-marshaling the
// decoded struct instead drops every field this build does not know about, and
// during a rolling upgrade a node is routinely newer than the API server that
// reads it. The truncated payload would then be stored under the node's own
// hash, so after the API is upgraded the sweep still sees the hashes agree and
// never refetches: the durable inventory stays missing fields the new code
// reads, until some unrelated capability change or a manual re-probe moves the
// hash. The bytes are already bounded and parsed by the time they are returned,
// which is what makes storing them verbatim safe.
func FetchHWCapabilitiesPayload(ctx context.Context, baseClient *http.Client, nodeURL string, target nodeauth.Target, keys nodeauth.Keyring) (playback.HWAccelInfo, []byte, int, error) {
	request, err := http.NewRequestWithContext(ctx, http.MethodGet, strings.TrimRight(nodeURL, "/")+"/hw-capabilities", nil)
	if err != nil {
		return playback.HWAccelInfo{}, nil, 0, logredact.SanitizeURLError(err)
	}
	if target == nodeauth.TargetTranscode {
		request.Header.Set(acceptToneMapTimeoutsHeader, "1")
	}
	if err := nodeauth.SignWith(request, target, nodeURL, keys); err != nil {
		return playback.HWAccelInfo{}, nil, 0, err
	}

	if baseClient == nil {
		baseClient = http.DefaultClient
	}
	client := *baseClient
	client.CheckRedirect = func(*http.Request, []*http.Request) error {
		return http.ErrUseLastResponse
	}
	response, err := telemetry.DoTrustedNode(&client, request, "capabilities")
	if err != nil {
		return playback.HWAccelInfo{}, nil, 0, logredact.SanitizeURLError(err)
	}
	defer func() { _ = response.Body.Close() }()
	if response.StatusCode != http.StatusOK {
		// Drain the (small) error body so the transport can reuse the
		// connection instead of tearing it down on every failed probe.
		_, _ = io.Copy(io.Discard, io.LimitReader(response.Body, 4096))
		return playback.HWAccelInfo{}, nil, response.StatusCode, nil
	}

	data, err := io.ReadAll(io.LimitReader(response.Body, maxHWCapabilitiesResponseBytes+1))
	if err != nil {
		return playback.HWAccelInfo{}, nil, response.StatusCode, err
	}
	if len(data) > maxHWCapabilitiesResponseBytes {
		return playback.HWAccelInfo{}, nil, response.StatusCode, fmt.Errorf("node capability response exceeds %d bytes", maxHWCapabilitiesResponseBytes)
	}
	var info playback.HWAccelInfo
	if err := json.Unmarshal(data, &info); err != nil {
		return playback.HWAccelInfo{}, nil, response.StatusCode, err
	}
	// HTTP intermediaries can combine repeated fields into a single list.
	for _, value := range response.Header.Values(toneMapProbeTimeoutHeader) {
		for kind := range strings.SplitSeq(value, ",") {
			info.MarkVulkanTimeout(tonemap.SourceKind(strings.TrimSpace(kind)))
		}
	}
	return info, data, response.StatusCode, nil
}
