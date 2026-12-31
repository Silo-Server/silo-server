package apiv2

import (
	"fmt"
	"net/http"
	"reflect"
	"slices"
	"strconv"
	"strings"

	"github.com/danielgtaylor/huma/v2"
	"github.com/danielgtaylor/huma/v2/adapters/humachi"
)

// RawOperation describes a finite raw HTTP handshake in the native OpenAPI
// artifact. The owning transport enforces its declared path/query/header
// constraints and range, HEAD, conditional, and media authorization semantics.
// Structured JSON operations must use Register instead.
type RawOperation struct {
	Operation
	Protocol string
	Reason   string
	// WildcardParam names a terminal path parameter that captures nested paths.
	// OpenAPI retains {name}; Chi receives its corresponding /* route.
	WildcardParam string
	// TimingAllowOrigin lets a player page on another origin read the
	// connection's protocol from Resource Timing, so it does not send parallel
	// ranges over HTTP/2 or HTTP/3. CORS itself covers every route (cors.go).
	TimingAllowOrigin bool
	// QuietLog writes the request's access line at debug level unless the
	// answer is a refusal for the rate limit (429) or a server fault (5xx
	// other than 503) or its body was cut short (cutShort). For images a page
	// asks for by the dozen, which the request metrics still count. A handler
	// keeps the line of another refusal at info level with unquiet.
	QuietLog bool
}

// exposeTiming runs outside the authorization gate, so a refusal carries the
// header too.
func exposeTiming(ctx huma.Context, next func(huma.Context)) {
	ctx.SetHeader("Timing-Allow-Origin", "*")
	next(ctx)
}

// RawImpliedStatuses lists only failures of the shared authorization gates.
// Raw handlers declare their own protocol statuses; JSON negotiation and Huma
// input validation do not run on byte streams. A public operation naming a
// rate-limit bucket adds 429, as in ImpliedStatuses.
func RawImpliedStatuses(class Class, serviceBacked, rateLimited bool) []int {
	if class == ClassPublic {
		var statuses []int
		if rateLimited {
			statuses = append(statuses, http.StatusTooManyRequests)
		}
		if serviceBacked {
			statuses = append(statuses, http.StatusServiceUnavailable)
		}
		return statuses
	}
	statuses := []int{http.StatusUnauthorized, http.StatusForbidden, http.StatusTooManyRequests, http.StatusInternalServerError, http.StatusServiceUnavailable}
	if resolvesProfile(class) {
		statuses = append(statuses, http.StatusNotFound, http.StatusUnprocessableEntity)
	}
	slices.Sort(statuses)
	return statuses
}

// RawSuccessStatus identifies a completed raw HTTP exchange. A redirect or a
// WebSocket upgrade does not need a fabricated 2xx response in its contract.
func RawSuccessStatus(method, protocol string, status int) bool {
	if status >= 200 && status < 300 {
		return true
	}
	switch status {
	case http.StatusMovedPermanently, http.StatusFound, http.StatusSeeOther, http.StatusTemporaryRedirect, http.StatusPermanentRedirect:
		return true
	case http.StatusSwitchingProtocols:
		return method == http.MethodGet && protocol == "websocket"
	}
	return false
}

// RegisterRaw registers a GET/HEAD/POST raw handshake and its actual wire
// documentation. No Huma JSON validation, negotiation, encoding, or buffering
// runs here. Missing authorization dependencies still fail closed.
func RegisterRaw(reg *Registry, raw RawOperation, handler http.Handler) {
	op := raw.Operation
	fail := func(message string) { panic(fmt.Sprintf("apiv2: %s: %s", op.OperationID, message)) }
	if !reg.runtimeOnly {
		if err := checkOperation(op); err != nil {
			fail(err.Error())
		}
		if handler == nil {
			fail("raw handler is required")
		}
		if op.Method != http.MethodGet && op.Method != http.MethodHead && op.Method != http.MethodPost {
			fail("raw registration currently supports GET, HEAD and POST handshakes")
		}
		if strings.TrimSpace(raw.Protocol) == "" || strings.TrimSpace(raw.Reason) == "" {
			fail("raw protocol and exclusion reason are required")
		}
		if op.MaxBodyBytes != 0 || op.BodyReadTimeout != 0 || op.RequestBody != nil || op.Guarded || op.CreateOnly || op.Conditional || op.WeakValidator || op.Deprecation != nil || len(op.Errors) != 0 {
			fail("raw handlers must explicitly document and enforce protocol controls; structured body/concurrency/deprecation options are unsupported")
		}
		if len(op.Responses) == 0 {
			fail("raw response statuses and media types are required")
		}
		if raw.Protocol == "websocket" && (op.Method != http.MethodGet || op.Responses["101"] == nil) {
			fail("websocket requires GET with an explicit 101 response")
		}
		success := false
		for status, response := range op.Responses {
			code, err := strconv.Atoi(status)
			if err != nil || code < 100 || code > 599 || response == nil || response.Description == "" {
				fail("raw responses require explicit statuses and descriptions")
			}
			if code == http.StatusSwitchingProtocols {
				if op.Method != http.MethodGet || raw.Protocol != "websocket" || len(response.Content) != 0 {
					fail("101 requires a bodyless GET websocket handshake")
				}
				for _, name := range []string{"Connection", "Upgrade", "Sec-WebSocket-Accept"} {
					if !rawResponseHeader(response, name) {
						fail("websocket response must document header " + name)
					}
				}
			}
			if RawSuccessStatus(op.Method, raw.Protocol, code) {
				success = true
				if code >= 300 && !rawResponseHeader(response, "Location") {
					fail("redirect response must document Location")
				}
				for media := range response.Content {
					media = strings.ToLower(strings.TrimSpace(strings.SplitN(media, ";", 2)[0]))
					if media == mediaTypeJSON || strings.HasSuffix(media, "+json") {
						fail("JSON success responses must use Huma Register")
					}
				}
				if op.Method != http.MethodHead && code >= 200 && code < 300 && code != http.StatusNoContent && len(response.Content) == 0 {
					fail("raw response body requires its media type")
				}
			}
		}
		if !success {
			fail("raw success response is required")
		}
		// Refuse missing path documentation instead of inventing parameter schemas.
		for _, part := range strings.Split(op.Path, "/") {
			if !strings.HasPrefix(part, "{") {
				continue
			}
			name := strings.TrimSuffix(strings.TrimPrefix(part, "{"), "}")
			if !slices.ContainsFunc(op.Parameters, func(p *huma.Param) bool {
				return p != nil && p.In == "path" && p.Name == name && p.Required && p.Schema != nil
			}) {
				fail("raw path parameter must be explicitly documented: " + name)
			}
		}
		if reg.hasDeclaredRoute(op.Method, rawRouterPath(op.Path, raw.WildcardParam)) {
			fail("duplicate raw route")
		}
		if op.SameOrigin {
			// Neither the CORS exclusion nor the Fetch Metadata gate covers raw
			// routes, so accepting the flag here would fail open.
			fail("SameOrigin is for structured operations")
		}
	}
	reg.recordOrigins(op.OperationID, op.Origins)
	meta := &operationMeta{
		class:           op.Class,
		permission:      op.Permission,
		rateLimitBucket: op.RateLimitBucket,
		origins:         op.Origins,
		demoRestricted:  op.DemoRestricted,
		profileOptional: op.ProfileOptional,
		householdGate:   op.HouseholdProfileGate,
		quietLog:        raw.QuietLog,
		// A WebSocket lasts as long as the client stays connected. A HEAD sends no
		// body, so its duration is the server's own.
		untimed: raw.Protocol == eventsRawProtocol || (op.Untimed && op.Method != http.MethodHead),
	}
	if op.Metadata != nil {
		meta.directDownloadLink, _ = op.Metadata[metaDirectDownloadLink].(bool)
		meta.attachSession, _ = op.Metadata[metaAttachSession].(bool)
		meta.optionalViewerScope, _ = op.Metadata[metaOptionalViewerScope].(bool)
	}
	op.Metadata = map[string]any{metaOp: meta}
	if !reg.runtimeOnly {
		recordOriginDecisions(&op)
		if op.Extensions == nil {
			op.Extensions = map[string]any{}
		}
		op.Extensions[extClass] = string(op.Class)
		if op.Permission != "" {
			op.Extensions[extPermission] = op.Permission
		}
		if op.ServiceBacked {
			op.Extensions[extServiceBacked] = true
		}
		if op.DemoRestricted {
			op.Extensions[extDemoRestricted] = true
		}
		op.Extensions["x-silo-raw-protocol"] = raw.Protocol
		op.Extensions["x-silo-raw-reason"] = raw.Reason
		if raw.WildcardParam != "" {
			if !strings.HasSuffix(op.Path, "/{"+raw.WildcardParam+"}") {
				fail("wildcard parameter must be the final path component")
			}
			op.Extensions["x-silo-wildcard-param"] = raw.WildcardParam
		}
		if op.RetrySafety != "" {
			op.Extensions[extRetrySafety] = string(op.RetrySafety)
		}
		if op.Class != ClassPublic {
			op.Security = []map[string][]string{{securitySchemeBearer: {}}}
		}
		if resolvesProfile(op.Class) {
			op.Parameters = append(op.Parameters, profileHeaderFor(&op), profileTokenHeaderParam())
		}
		for _, status := range RawImpliedStatuses(op.Class, op.ServiceBacked, op.RateLimitBucket != "") {
			key := strconv.Itoa(status)
			if _, exists := op.Responses[key]; !exists {
				op.Responses[key] = &huma.Response{Description: http.StatusText(status), Content: map[string]*huma.MediaType{
					problemContentType: {Schema: reg.api.OpenAPI().Components.Schemas.Schema(reflect.TypeFor[Problem](), true, "")},
				}}
			}
		}
		reg.api.OpenAPI().AddOperation(&op.Operation)
	}
	// The route's own copy needs what its middlewares read, the metadata, and
	// none of the documentation.
	routeOp := huma.Operation{
		Method:      op.Method,
		Path:        rawRouterPath(op.Path, raw.WildcardParam),
		OperationID: op.OperationID,
		Metadata:    op.Metadata,
	}
	reg.recordDeclared(Declared{Method: op.Method, Path: routeOp.Path, OperationID: op.OperationID, Class: op.Class, RetrySafety: op.RetrySafety})
	serve := func(ctx huma.Context) {
		r, w := humachi.Unwrap(ctx)
		handler.ServeHTTP(w, r.WithContext(ctx.Context()))
	}
	middlewares := []func(huma.Context, func(huma.Context)){observeIdentity, classGate(reg.deps), observeOperation}
	if raw.TimingAllowOrigin {
		// Last wraps outermost.
		middlewares = append(middlewares, exposeTiming)
	}
	for _, middleware := range middlewares {
		next := serve
		serve = func(ctx huma.Context) { middleware(ctx, next) }
	}
	reg.api.Adapter().Handle(&routeOp, serve)
}

func rawRouterPath(documentPath, wildcard string) string {
	if wildcard == "" {
		return documentPath
	}
	return strings.TrimSuffix(documentPath, "{"+wildcard+"}") + "*"
}

func rawResponseHeader(response *huma.Response, name string) bool {
	for key, header := range response.Headers {
		if strings.EqualFold(key, name) && header != nil && header.Schema != nil {
			return true
		}
	}
	return false
}
