package nodecontrol

import (
	"maps"
	"net/http"
	"reflect"
	"strconv"

	"github.com/danielgtaylor/huma/v2"

	"github.com/Silo-Server/silo-server/internal/nodesource"
	"github.com/Silo-Server/silo-server/internal/workerprotocol"
)

// Protocol describes the node control routes for the x-silo-worker-protocols
// registry. They are served by the API listener, but only nodes call them,
// signing with their own key (RequireNode), so they have no /api/v2
// operation. Config, registration, report and logs are for both kinds of
// node. The routes under self/proxy/ are for proxies only and every other
// one for transcode nodes only (RequireNodeType), which answers the other
// kind's key 403. Failures are plain text unless a route says otherwise.
func Protocol(schemas huma.Registry) []workerprotocol.Operation {
	const (
		listener  = "api"
		authClass = "node_signed"
		jsonMedia = "application/json"
		textMedia = "text/plain"
		handler   = "(*internal/nodecontrol.Server)."
		inHeader  = "header"
	)
	jsonBody := func(t reflect.Type) *huma.RequestBody {
		return &huma.RequestBody{Required: true, Content: map[string]*huma.MediaType{jsonMedia: {Schema: schemas.Schema(t, true, "")}}}
	}
	text := func(status int) *huma.Response {
		return &huma.Response{Description: http.StatusText(status), Content: map[string]*huma.MediaType{textMedia: {Schema: &huma.Schema{Type: huma.TypeString}}}}
	}
	refusal := func(status int) *huma.Response {
		return &huma.Response{Description: http.StatusText(status), Content: map[string]*huma.MediaType{jsonMedia: {Schema: schemas.Schema(reflect.TypeFor[ResolveRefusal](), true, "")}}}
	}
	op := func(method, path, name, retry, description string, body *huma.RequestBody, ok map[string]*huma.Response, failures ...int) workerprotocol.Operation {
		responses := map[string]*huma.Response{}
		maps.Copy(responses, ok)
		// RequireNode answers 401 before any handler runs.
		for _, status := range append([]int{http.StatusUnauthorized}, failures...) {
			if key := strconv.Itoa(status); responses[key] == nil {
				responses[key] = text(status)
			}
		}
		return workerprotocol.Operation{Listener: listener, Method: method, Path: path, Handler: handler + name, AuthClass: authClass,
			RetrySafety: retry, Description: description, RequestBody: body, Responses: responses}
	}
	config := op(http.MethodGet, PathConfig, "HandleConfig", "",
		"The calling node's configuration document: the server settings it runs with, its own acceleration and download overrides applied. A proxy's document also has a proxy section (trusted proxies, local networks and download bandwidth caps), which a transcode node's never has. Revision, also the strong ETag, is the SHA-256 of the rest of the document. If-None-Match naming it answers 304. 404: the node row is gone, or is neither a transcode node nor a proxy. 503 is transient.",
		nil, map[string]*huma.Response{
			"200": {Description: "Configuration document.", Content: map[string]*huma.MediaType{jsonMedia: {Schema: schemas.Schema(reflect.TypeFor[NodeConfig](), true, "")}}},
			"304": {Description: "Revision unchanged."},
		}, http.StatusNotFound, http.StatusServiceUnavailable)
	config.Parameters = []*huma.Param{{Name: headerIfNoneMatch, In: inHeader, Schema: &huma.Schema{Type: huma.TypeString}}}
	sourceParams := []*huma.Param{
		{Name: nodesource.HeaderSourceGrant, In: inHeader, Required: true, Description: "The source grant, as sources/open last returned it. A header, so access logs never record it; the node's signature covers it.", Schema: &huma.Schema{Type: huma.TypeString}},
		{Name: headerRange, In: inHeader, Description: "One byte range or suffix range. Several ranges are refused with 416.", Schema: &huma.Schema{Type: huma.TypeString}},
		{Name: headerIfMatch, In: inHeader, Description: "The grant's entity tag; another answers 412. If-None-Match, If-Modified-Since, If-Unmodified-Since and If-Range are ignored.", Schema: &huma.Schema{Type: huma.TypeString}},
	}
	sourceBytesDescription := "The bytes of the source a grant approves, for a node that reads its sources through the core (source_access core). The grant must verify, be unexpired, be younger than its 24-hour whole life and name the calling node (403). No catalog read: the catalog is checked at open and every renewal. The core opens the granted path through fspath, fstats the descriptor and serves from it: gone or not a regular file is 410, another size or modification time (compared at microseconds) is 412, so a file replaced after the check is never served. Identity encoding, Accept-Ranges bytes, the grant's ETag; 206 with Content-Range for a range, 416 with Content-Range bytes */size and the ETag past the end. Every answer is Cache-Control no-store. Exempt from the per-node request budgets and from the request and activity logs; the write deadline rolls with progress. 429 with Retry-After: the node has 512 source responses in flight on this server. Responses in flight are cut when the server begins a graceful shutdown; the node resumes from its offset. 503: no grant key, or the server is shutting down."
	sourceBytes := op(http.MethodGet, PathSources, "HandleSource", "natural_idempotent", sourceBytesDescription, nil,
		map[string]*huma.Response{
			"200": {Description: "The whole source.", Content: map[string]*huma.MediaType{"application/octet-stream": {Schema: &huma.Schema{Type: huma.TypeString, Format: "binary"}}}},
			"206": {Description: "One range of the source.", Content: map[string]*huma.MediaType{"application/octet-stream": {Schema: &huma.Schema{Type: huma.TypeString, Format: "binary"}}}},
		}, http.StatusForbidden, http.StatusGone, http.StatusPreconditionFailed, http.StatusRequestedRangeNotSatisfiable, http.StatusTooManyRequests, http.StatusServiceUnavailable)
	sourceBytes.Parameters = sourceParams
	sourceHead := op(http.MethodHead, PathSources, "HandleSource", "natural_idempotent", sourceBytesDescription, nil,
		map[string]*huma.Response{"200": {Description: "The source's length and ETag, without a body."}},
		http.StatusForbidden, http.StatusGone, http.StatusPreconditionFailed, http.StatusRequestedRangeNotSatisfiable, http.StatusTooManyRequests, http.StatusServiceUnavailable)
	sourceHead.Parameters = sourceParams
	registrationRefusal := func(status int) *huma.Response {
		return &huma.Response{Description: http.StatusText(status), Content: map[string]*huma.MediaType{jsonMedia: {Schema: schemas.Schema(reflect.TypeFor[RegistrationRefusal](), true, "")}}}
	}
	registration := op(http.MethodPut, PathRegistration, "HandleRegistration", "natural_idempotent",
		"The configuration the calling node declares from its environment, sent at startup before its first configuration read and again every minute while the node runs, so a row or lock changed on the core is put back. The fields a node may declare follow its row's type: a transcode node declares name, url and its transcode fields; a proxy declares max_jobs and max_bandwidth_kbps, never its name or url. A proxy's public_url and group are set only by an administrator: ones a proxy sends are ignored before validation, so a malformed one refuses nothing. A proxy's cap is applied only when it does not raise the row's (0 or unset is unlimited): a key may lower its proxy's caps, never raise them. A value other than the row's is counted (silo_node_registration_ignored_total, by node and field) and logged with the node id and field names at most once a minute. The core validates the declared fields as an administrator update is validated, writes them to the node's row, and for a transcode node sets env_managed to exactly the declared field names, so a field the node no longer declares is unlocked; an empty body unlocks every field. A proxy's env_managed holds only the caps the row took (a raise is dropped and never locked); its public_url and group are never set or locked here, and a lock on them left from before proxies worked from their keys is released. changed in the answer reports whether the registration changed the row or its locks; an unchanged one commits no configuration revision and makes no API server reload its node pools. Administrator updates that would change a locked field are refused. A changed URL must be free among transcode nodes (409 url_taken). A refused value is 422 invalid naming its field. 404: the node row is gone. 429: the node exceeded its request budget on this server. 503 is transient.",
		jsonBody(reflect.TypeFor[Registration]()), map[string]*huma.Response{
			"200": {Description: "Applied.", Content: map[string]*huma.MediaType{jsonMedia: {Schema: schemas.Schema(reflect.TypeFor[RegistrationResult](), true, "")}}},
			"409": registrationRefusal(http.StatusConflict), "422": registrationRefusal(http.StatusUnprocessableEntity),
		}, http.StatusBadRequest, http.StatusNotFound, http.StatusTooManyRequests, http.StatusServiceUnavailable)
	addressState := func(description string) map[string]*huma.Response {
		return map[string]*huma.Response{"200": {Description: description, Content: map[string]*huma.MediaType{jsonMedia: {Schema: schemas.Schema(reflect.TypeFor[AddressState](), true, "")}}}}
	}
	address := op(http.MethodPost, PathAddress, "HandleAddress", "natural_idempotent",
		"The calling node's own address: http://<address>:<port>, the local address of its route to the core (host.docker.internal for a core on loopback). Sent at startup, when that address changes, again after 1, 2, 4 and 8 minutes while the answer says a check of a changed address started, every 10 minutes, and every 10 seconds while its pairing is unconfirmed. A node that cannot work out its address sends no url, and only while its pairing is unconfirmed. For an unconfirmed pairing the core checks the pairing's pinned URL, or the reported address when there is one, in the background: it sends GET /identify to the node signed with the node's key and accepts only the answer that key's holder can make. An automatic address must be a private (RFC 1918 or IPv6 unique local) or 100.64.0.0/10 address or host.docker.internal, checked again on the address dialed. On success the core gives the node that URL (refused while another row has it, unless that row is an automatic node that no longer answers there), reads its capabilities, and enables it once they show VideoToolbox. A confirmed automatic node that reports a new address moves only when its current URL no longer answers as that node. The answer is 202 with the state before the check; one check per node runs at a time on a server. 404: the node row is gone. 429: the node exceeded its registration-sized budget on this server. 503 is transient.",
		jsonBody(reflect.TypeFor[AddressReport]()), nil, http.StatusBadRequest, http.StatusNotFound, http.StatusTooManyRequests, http.StatusServiceUnavailable)
	address.Responses["202"] = addressState("Accepted; the state before the check.")["200"]
	pairing := op(http.MethodGet, PathPairing, "HandlePairing", "natural_idempotent",
		"The state of the pairing that created the calling node, which its installer waits on: redeemed, then confirmed or failed with a reason; expired or revoked when it closed unconfirmed. 401: the node's key is no longer accepted, because revoking the pairing deleted the node or the same install redeemed it again for a new key. 404: the node has no pairing, which a server that still holds a deleted node's key answers until it reloads its keys. 429: the node exceeded its request budget on this server. 503 is transient.",
		nil, addressState("Pairing state."), http.StatusNotFound, http.StatusTooManyRequests, http.StatusServiceUnavailable)
	return append([]workerprotocol.Operation{
		config,
		registration,
		address,
		pairing,
		sourceBytes,
		sourceHead,
		op(http.MethodPost, PathReport, "HandleReport", "non_retryable",
			"The node's sessions and stream telemetry, and a proxy's playback delivery records, posted every second. Fenced on (boot_id, seq): an older or repeated pair gets 409 and writes nothing. The core files the report under the authenticated node, with its own clock, and replaces the node's session records and telemetry snapshot as a whole. Each delivery record of a proxy (session_id, kind media or contact, age_ms; a transcode node's are ignored) for a session the same report lists is written with its window less its age as the remaining lifetime, so readers see the time of the delivery; a record is only extended, never shortened, and one older than its window writes nothing. Records of sessions the report does not list, and new keys past the node's budget (50 a second, bursts of 6,000, per API server), are dropped and counted. 400: a malformed report, session or delivery record. 413: more than 2,000 sessions or transfers, or 4,000 delivery records. 429: the node exceeded its request budget on this server.",
			jsonBody(reflect.TypeFor[Report]()), map[string]*huma.Response{
				"204": {Description: "Accepted, or dropped by a core without Redis."},
			},
			http.StatusBadRequest, http.StatusNotFound, http.StatusConflict, http.StatusRequestEntityTooLarge, http.StatusTooManyRequests, http.StatusServiceUnavailable),
		op(http.MethodPost, PathLogs, "HandleLogs", "non_retryable",
			"A batch of the node's operational and FFmpeg log entries. The core stamps them with the authenticated node (<name>#<id>), ignoring any node in the entries, clamps their timestamps to the last 24 hours and the next 30 seconds, and stores them for the admin log viewer and its live tail. A replayed batch can duplicate entries. 413: more than 100 entries. 429: the node exceeded its request budget, or its log byte budget (128 KiB a second, bursts of 4 MiB), on this server.",
			jsonBody(reflect.TypeFor[LogBatch]()), map[string]*huma.Response{"204": {Description: "Stored."}},
			http.StatusBadRequest, http.StatusNotFound, http.StatusRequestEntityTooLarge, http.StatusTooManyRequests, http.StatusServiceUnavailable),
		op(http.MethodPost, PathHealthChanged, "HandleHealthChanged", "natural_idempotent",
			"The node's drain state changed (an admin drain request, SIGTERM, or drained). The core publishes node_drain_changed so every API server health-checks the node at once. 429: the node exceeded its request budget on this server.",
			nil, map[string]*huma.Response{"204": {Description: "Published."}}, http.StatusTooManyRequests, http.StatusServiceUnavailable),
		op(http.MethodPost, PathRevokeRecipes, "HandleRevokeRecipes", "natural_idempotent",
			"The node, tearing its sessions down for a force reload, withdraws every recipe bound to it. The core revokes by the authenticated node id and then by the node's registered URL, never by anything in the body. 204 also from a core without Redis, which holds no recipes. 404: the node row is gone. 429: the node exceeded its request budget on this server. 503 is transient; the node retries the teardown.",
			nil, map[string]*huma.Response{"204": {Description: "Revoked."}}, http.StatusNotFound, http.StatusTooManyRequests, http.StatusServiceUnavailable),
		op(http.MethodPost, PathResolve, "HandleResolve", "natural_idempotent",
			"The recipe and playback identity of one transport the calling node serves, for rebuilding a lost HLS transcode (purpose hls) or serving one progressive remux request (purpose remux). stream_token is the token a relay forwarded, passed through unread. The core checks the deny markers of the transport and its playback session, verifies the token, picks the recipe (a complete stored card over a complete token card, for hls) and requires it to be bound to the calling node by execution node id or, without one, by canonical node URL. It then requires the catalog to still have the recipe's exact media file (by id, not missing, at exactly the recipe's path, a regular file) or its theme in an enabled library, and returns a fresh source_grant for it naming the calling node. An audiobook recipe (play_method audiobook_hls_v1) is checked and granted file by file instead: audiobook_source_grants holds one grant per audiobook_files entry, in order, and source_grant is empty. A refusal carries its reason as JSON: 404 not_found, 410 denied, stopped or source_changed, 403 invalid_token or wrong_route. 503 is transient: the core cannot verify tokens, mint grants, or read the recipe store, the catalog or the node's registration right now.",
			jsonBody(reflect.TypeFor[ResolveRequest]()), map[string]*huma.Response{
				"200": {Description: "Resolution.", Content: map[string]*huma.MediaType{jsonMedia: {Schema: schemas.Schema(reflect.TypeFor[Resolution](), true, "")}}},
				"403": refusal(http.StatusForbidden), "404": refusal(http.StatusNotFound), "410": refusal(http.StatusGone),
			}, http.StatusBadRequest, http.StatusServiceUnavailable),
		op(http.MethodPost, PathSourcesOpen, "HandleSourceOpen", "natural_idempotent",
			"Exchange a source grant for the source it approves, when a job's input opens and at every 20-minute renewal. The grant must verify, be unexpired and name the calling node (403). The catalog must still have the source: a media file by id, not missing, at exactly the granted path, or a theme by id at exactly that path in an enabled library (410). The core stats the path through fspath, following symlinks: gone or not a regular file is 410, another size or modification time (compared at microseconds) is 412. 200 returns the same claims as a grant valid for another hour, with the approved path, size, mtime_ns and etag, Cache-Control no-store. 400: no grant in the body. 503 is transient: no grant key, or the catalog cannot be read.",
			jsonBody(reflect.TypeFor[nodesource.OpenRequest]()), map[string]*huma.Response{
				"200": {Description: "Approved source and renewed grant.", Content: map[string]*huma.MediaType{jsonMedia: {Schema: schemas.Schema(reflect.TypeFor[nodesource.OpenResponse](), true, "")}}},
			}, http.StatusBadRequest, http.StatusForbidden, http.StatusGone, http.StatusPreconditionFailed, http.StatusServiceUnavailable),
	}, proxyProtocol(schemas, op, jsonBody)...)
}

// proxyProtocol describes the routes only a proxy calls. Each description
// lives beside its handler (proxy_authorize.go, proxy_sync.go, proxy_relay.go
// and proxy_aux.go), so the package that serves a route also words it.
func proxyProtocol(
	schemas huma.Registry,
	op func(method, path, name, retry, description string, body *huma.RequestBody, ok map[string]*huma.Response, failures ...int) workerprotocol.Operation,
	jsonBody func(reflect.Type) *huma.RequestBody,
) []workerprotocol.Operation {
	const jsonMedia = "application/json"
	answer := func(description string, t reflect.Type) *huma.Response {
		return &huma.Response{Description: description, Content: map[string]*huma.MediaType{jsonMedia: {Schema: schemas.Schema(t, true, "")}}}
	}
	refusal := func(status int) *huma.Response {
		return answer(http.StatusText(status), reflect.TypeFor[ProxyRefusal]())
	}
	// RequireNodeType answers a transcode node's key 403 in plain text on
	// every route here; the routes that also refuse a request with 403
	// document the JSON body instead.
	return []workerprotocol.Operation{
		op(http.MethodPost, PathProxyAuthorize, "HandleProxyAuthorize", "natural_idempotent", proxyAuthorizeDescription,
			jsonBody(reflect.TypeFor[ProxyAuthorizeRequest]()), map[string]*huma.Response{
				"200": answer("The decision, allowed or refused.", reflect.TypeFor[ProxyAuthorizeResponse]()),
			}, http.StatusBadRequest, http.StatusForbidden, http.StatusTooManyRequests, http.StatusNotImplemented, http.StatusServiceUnavailable),
		op(http.MethodPost, PathProxySync, "HandleProxySync", "natural_idempotent", proxySyncDescription,
			jsonBody(reflect.TypeFor[ProxySyncRequest]()), map[string]*huma.Response{
				"200": answer("What no longer stands.", reflect.TypeFor[ProxySyncResponse]()),
			}, http.StatusBadRequest, http.StatusForbidden, http.StatusRequestEntityTooLarge, http.StatusTooManyRequests, http.StatusNotImplemented, http.StatusServiceUnavailable),
		op(http.MethodPost, PathProxyRelayPermits, "HandleProxyRelayPermit", "natural_idempotent", proxyRelayPermitDescription,
			jsonBody(reflect.TypeFor[RelayPermitRequest]()), map[string]*huma.Response{
				"200": answer("The permit.", reflect.TypeFor[RelayPermitResponse]()),
				"403": refusal(http.StatusForbidden), "404": refusal(http.StatusNotFound),
				"409": refusal(http.StatusConflict), "410": refusal(http.StatusGone),
			}, http.StatusBadRequest, http.StatusTooManyRequests, http.StatusNotImplemented, http.StatusServiceUnavailable),
		op(http.MethodPost, PathProxyArtifactMissing, "HandleProxyArtifactMissing", "natural_idempotent", proxyArtifactMissingDescription,
			jsonBody(reflect.TypeFor[ArtifactMissingRequest]()), map[string]*huma.Response{
				"204": {Description: "Reported."},
				"403": refusal(http.StatusForbidden), "404": refusal(http.StatusNotFound),
			}, http.StatusBadRequest, http.StatusTooManyRequests, http.StatusNotImplemented, http.StatusServiceUnavailable),
		op(http.MethodPost, PathProxyDownloadBudget, "HandleProxyDownloadBudget", "non_retryable", proxyDownloadBudgetDescription,
			jsonBody(reflect.TypeFor[DownloadBudgetRequest]()), map[string]*huma.Response{
				"200": answer("The lease.", reflect.TypeFor[DownloadBudgetResponse]()),
			}, http.StatusBadRequest, http.StatusForbidden, http.StatusTooManyRequests, http.StatusNotImplemented, http.StatusServiceUnavailable),
		op(http.MethodPost, PathProxyDownloadTransfers, "HandleProxyDownloadTransfers", "non_retryable", proxyDownloadTransfersDescription,
			jsonBody(reflect.TypeFor[DownloadTransferRequest]()), map[string]*huma.Response{
				"200": answer("The slot.", reflect.TypeFor[DownloadTransferResponse]()),
				"403": refusal(http.StatusForbidden), "404": refusal(http.StatusNotFound), "409": refusal(http.StatusConflict),
			}, http.StatusBadRequest, http.StatusTooManyRequests, http.StatusNotImplemented, http.StatusServiceUnavailable),
	}
}
