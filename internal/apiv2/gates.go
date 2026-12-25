package apiv2

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"mime"
	"net/http"
	"os"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/Silo-Server/silo-server/internal/models"

	"github.com/danielgtaylor/huma/v2"
	"github.com/danielgtaylor/huma/v2/adapters/humachi"

	apimw "github.com/Silo-Server/silo-server/internal/api/middleware"
)

// metaAttachSession marks a public operation whose answer depends on
// whether a signed-in person asks: after its limiter, the gate chain attaches
// the claims of a valid login session (AttachSession) and never refuses.
const metaAttachSession = "silo.attach_session"

// metaOptionalViewerScope marks a public operation that also attaches the
// session and then resolves its viewer scope when it can
// (ViewerAccessMiddleware.ResolveIfPresent): a session's profile proof is
// read, and a missing or unproven one never refuses the request.
const metaOptionalViewerScope = "silo.optional_viewer_scope"

// gateViewerAccess names the viewer access gate when the wiring lacks it.
const gateViewerAccess = "viewer access"

// Legacy v1 error codes the gates translate that have no v2 problem type of
// their own (the others reuse the matching ProblemType's ID).
const (
	legacyForbiddenCode      = "forbidden"
	legacyDemoRestrictedCode = "demo_restricted"
	legacyBadRequestCode     = "bad_request"
)

// classGate composes the existing chi-style gates onto a Huma operation from
// the class it declared. It runs first among the API middlewares so nothing
// about an operation (media type, parameters, body) is judged before the
// caller is.
func classGate(deps Dependencies) func(huma.Context, func(huma.Context)) {
	return func(ctx huma.Context, next func(huma.Context)) {
		op := ctx.Operation()
		class, _ := op.Metadata[metaClass].(Class)
		permission, _ := op.Metadata[metaPermission].(string)
		libraryScoped, _ := op.Metadata[metaLibraryScoped].(bool)
		demoRestricted, _ := op.Metadata[metaDemoRestricted].(bool)
		profileOptional, _ := op.Metadata[metaProfileOptional].(bool)
		household, _ := op.Metadata[metaHouseholdGate].(bool)
		bucket, _ := op.Metadata[metaRateLimitBucket].(string)
		origins, _ := op.Metadata[metaOriginDecisions].(OriginDecisions)
		mediaDelivery := streamReferenceOperations[op.OperationID]
		chain, missing := buildGateChain(deps, class, permission, origins, libraryScoped, demoRestricted, profileOptional, household, bucket, mediaDelivery)
		if op.OperationID == notificationApplePushDisplayOperation {
			chain, missing = notificationDisplayGateChain(deps, origins)
		}
		if op.OperationID == leaveWatchPartyGuestOperation && missing == "" {
			chain[len(chain)-1] = deps.PartyGuestAuth.RequireEvenEnded
		}
		if link, _ := op.Metadata[metaDirectDownloadLink].(bool); link && missing == "" {
			chain = directDownloadGateChain(deps, chain)
		}
		if mediaDelivery && missing == "" {
			chain = streamReferenceGateChain(deps, chain)
		}
		if attach, _ := op.Metadata[metaAttachSession].(bool); attach && class == ClassPublic && deps.Auth != nil {
			chain = append(chain, deps.Auth.AttachSession)
			if scoped, _ := op.Metadata[metaOptionalViewerScope].(bool); scoped {
				if deps.ViewerAccess == nil {
					missing = gateViewerAccess
				} else {
					chain = append(chain, deps.ViewerAccess.ResolveIfPresent)
				}
			}
		}
		r, w := humachi.Unwrap(ctx)
		if sameOrigin, _ := op.Metadata[metaSameOrigin].(bool); sameOrigin && fetchedCrossSite(r) {
			writeProblem(w, r, NewProblem(TypePermissionDenied, "A page on another origin cannot make this request."))
			return
		}
		if missing != "" {
			// A gate the class needs is not wired. Fail closed with a typed
			// problem rather than serving the operation ungated.
			writeProblem(w, r, NewProblem(TypeDependencyUnavailable,
				"The server is not wired to authorize this operation ("+missing+" unavailable)."))
			return
		}
		runChain(ctx, next, chain)
	}
}

// buildGateChain is the ordered gate list for a class. The order is the v1
// router's authenticated group (internal/api/router.go): auth, then the
// origin gate (what a session another app's key opened may do, from the
// operation's OriginDecisions; it has no v1 counterpart), then the demo
// guard, then the rate limiter, then viewer access, then the class gate. Demo
// mode denies before the limiter so a refused request never spends
// rate-limit budget, exactly as on v1. Viewer access runs for every class v1
// runs it for, so a PIN-locked or unknown profile is judged the same way on
// both surfaces. An operation naming a rate-limit bucket runs v1's
// per-endpoint limiter (AuthEndpointHandler) in the limiter's slot; see
// rateLimiter. An operation declaring the household profile gate runs it
// right after viewer access, where v1 mounts HouseholdProfileGate, so a
// request without X-Profile-Id on a household with a limited profile is
// refused before any permission gate or handler sees it. The second result
// names the first gate the wiring lacks.
func buildGateChain(deps Dependencies, class Class, permission string, origins OriginDecisions, libraryScoped, demoRestricted, profileOptional, household bool, bucket string, mediaDelivery bool) ([]func(http.Handler) http.Handler, string) {
	if class == ClassPublic {
		// A public operation with a named budget runs the per-endpoint
		// limiter and nothing else; a missing limiter leaves it unlimited,
		// as on v1.
		if bucket != "" && deps.BucketRateLimit != nil {
			return []func(http.Handler) http.Handler{deps.BucketRateLimit(bucket)}, ""
		}
		return nil, ""
	}
	if class == ClassWatchPartyGuest {
		if deps.PartyGuestAuth == nil {
			return nil, "watch party guests"
		}
		var chain []func(http.Handler) http.Handler
		if deps.BucketRateLimit != nil {
			chain = append(chain, deps.BucketRateLimit(bucket))
		}
		return append(chain, deps.PartyGuestAuth.Require), ""
	}
	if deps.Auth == nil {
		return nil, "auth"
	}
	chain := []func(http.Handler) http.Handler{deps.Auth.RequireAuth, originGate(origins)}
	if demoRestricted {
		chain = append(chain, demoGate(deps.DemoSettings))
	}
	if limiter := rateLimiter(deps, bucket); limiter != nil {
		chain = append(chain, limiter)
	}
	if class == ClassAuthenticated {
		// The v1 account-scoped groups (diagnostics, compat connect-info) stop
		// here too: they must work before a profile is chosen.
		return chain, ""
	}
	if deps.ViewerAccess == nil {
		return nil, gateViewerAccess
	}
	if household && deps.HouseholdProfile == nil {
		return nil, "household profile gate"
	}
	viewerAccessGate := deps.ViewerAccess.RequireViewerAccess
	if mediaDelivery {
		viewerAccessGate = deps.ViewerAccess.RequireMediaViewerAccess
	}
	switch class {
	case ClassProfileScoped:
		chain = append(chain, viewerAccessGate)
		if !profileOptional {
			chain = append(chain, apimw.RequireProfile)
		} else if household {
			chain = append(chain, deps.HouseholdProfile)
		}
	case ClassActingAdmin:
		if deps.ActingAdmin == nil {
			return nil, "acting admin"
		}
		chain = append(chain, viewerAccessGate, apimw.RequireActingAdminWith(deps.ActingAdmin))
	case ClassPermissionGated:
		gate := deps.PermissionGates[permission]
		if libraryScoped {
			gate = deps.PermissionLibraryGates[permission]
		}
		if gate == nil {
			return nil, "permission " + permission
		}
		chain = append(chain, viewerAccessGate)
		if household {
			chain = append(chain, deps.HouseholdProfile)
		}
		chain = append(chain, gate)
	}
	return chain, ""
}

// directDownloadGateChain swaps the account authentication at the head of a
// direct-download route's chain for RequireDirectDownloadAuth, which accepts a
// `dl` link token as well. Every later gate is unchanged: the link rewrites
// X-Profile-Id to its own profile, so viewer access resolves that profile's
// limits and the household gate passes on a named profile.
func directDownloadGateChain(deps Dependencies, chain []func(http.Handler) http.Handler) []func(http.Handler) http.Handler {
	out := slices.Clone(chain)
	out[0] = deps.Auth.RequireDirectDownloadAuth
	return out
}

// rateLimiter is the limiter a gated operation runs: the per-endpoint budget
// it names (v1's AuthEndpointHandler, which spends the shared per-IP counter
// and then the endpoint's own, keyed by client IP), else the generic
// authenticated limiter. An operation with a bucket never also runs the
// generic limiter: v1 mounts one or the other on a route (POST
// /auth/account/password runs only AuthEndpointHandler("password_change")),
// and both spend the same per-IP counter, so stacking them would charge a
// request twice. A bucket without a wired bucket limiter falls back to the
// generic one rather than leaving the operation unlimited.
func rateLimiter(deps Dependencies, bucket string) func(http.Handler) http.Handler {
	if bucket != "" && deps.BucketRateLimit != nil {
		return deps.BucketRateLimit(bucket)
	}
	return deps.RateLimit
}

// runChain runs chi-style middleware in front of the Huma continuation. A
// gate that denies writes the v1 JSON error shape; denialWriter captures it
// and re-renders it as the matching Problem Details document, so the gate's
// decision is reused verbatim and only the wire form changes.
func runChain(ctx huma.Context, next func(huma.Context), chain []func(http.Handler) http.Handler) {
	r, w := humachi.Unwrap(ctx)
	var h http.Handler = http.HandlerFunc(func(_ http.ResponseWriter, r2 *http.Request) {
		next(huma.WithContext(ctx, r2.Context()))
	})
	for i := len(chain) - 1; i >= 0; i-- {
		h = chain[i](h)
	}
	dw := &denialWriter{header: http.Header{}}
	h.ServeHTTP(dw, r)
	if dw.status != 0 {
		writeProblem(w, r, dw.problem())
	}
}

// demoGate is the v2 demo-mode rule: with demo.enabled set, a non-admin may
// not run an operation declared DemoRestricted. Read-only methods always
// pass, as in v1. A nil settings reader means demo mode cannot be on. A
// setting that can't be read refuses the non-admin's mutation as an internal
// failure, not as a demo refusal: the server may not be a demo.
func demoGate(settings apimw.DemoSettingsReader) func(http.Handler) http.Handler {
	return func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.Method == http.MethodGet || r.Method == http.MethodHead || r.Method == http.MethodOptions {
				next.ServeHTTP(w, r)
				return
			}
			restricted, err := demoRestricted(r.Context(), settings)
			if err == nil && !restricted {
				next.ServeHTTP(w, r)
				return
			}
			w.Header().Set("Content-Type", mediaTypeJSON)
			if err != nil {
				w.WriteHeader(http.StatusInternalServerError)
				_, _ = w.Write([]byte(`{"error":"internal_error","message":"An unexpected error occurred."}`))
				return
			}
			w.WriteHeader(http.StatusForbidden)
			_, _ = w.Write([]byte(`{"error":"demo_restricted","message":"This action is not available in demo mode."}`))
		})
	}
}

// demoMode reports whether the server runs as a public demo, whoever is
// asking: every visitor shares one account there, so nothing that leaves a
// lasting credential of a visitor's on it may run.
// A setting that can't be read is an error, not "no": the callers close what
// they guard.
func demoMode(ctx context.Context, settings apimw.DemoSettingsReader) (bool, error) {
	if settings == nil {
		return false, nil
	}
	enabled, err := settings.Get(ctx, "demo.enabled")
	if err != nil {
		return false, err
	}
	return enabled == "true", nil
}

// demoRestricted reports whether demo mode restricts the caller: demo mode
// is on and the caller is not an administrator. It is shared by mutation
// admission and capability discovery. An administrator is never restricted,
// so the setting is not read for one. In production settings is the shared
// demomode.Setting, which logs a failed read and answers the last value it
// read; it returns an error only when this process has never read the
// setting, and then callers refuse the mutation and answer capabilities
// with the restricted value.
func demoRestricted(ctx context.Context, settings apimw.DemoSettingsReader) (bool, error) {
	if claims := claimsFrom(ctx); claims != nil && claims.Role == models.RoleAdmin {
		return false, nil
	}
	demo, err := demoMode(ctx, settings)
	if err != nil {
		return true, err
	}
	return demo, nil
}

// demoAllows is a capability's answer to "may the caller do this restricted
// thing": false while demo mode restricts the caller, and false when the
// setting can't be read, so a client hides an action the server would refuse.
func demoAllows(ctx context.Context, settings apimw.DemoSettingsReader) bool {
	restricted, err := demoRestricted(ctx, settings)
	return err == nil && !restricted
}

// demoRestrictedProblem is demoGate's refusal, for an operation that demo
// mode restricts only in part (deleteSession may still end the caller's own
// session), so its handler decides.
func demoRestrictedProblem() *Problem {
	return NewProblem(TypePermissionDenied, "This action is not available in demo mode.")
}

// denialWriter buffers what a gate writes on denial. Nothing reaches the
// client until problem() has translated it.
type denialWriter struct {
	header http.Header
	status int
	body   bytes.Buffer
	reason string
}

func (d *denialWriter) Header() http.Header { return d.header }

// RecordDenialReason satisfies apimw.DenialReasonRecorder: the gate names
// which denial this is, out of band, without changing its v1 response body.
func (d *denialWriter) RecordDenialReason(reason string) { d.reason = reason }

func (d *denialWriter) WriteHeader(status int) {
	if d.status == 0 {
		d.status = status
	}
}

func (d *denialWriter) Write(p []byte) (int, error) {
	if d.status == 0 {
		d.status = http.StatusOK
	}
	return d.body.Write(p)
}

// problem maps the v1 error body the gate wrote onto the Problem Details type
// with the same meaning. It switches on the body's machine-readable `error`
// code, and on the reason the gate recorded where one code covers denials v2
// must tell apart (internal/api/middleware, Reason* constants, pinned by
// TestGateDenialCodesThroughMiddleware). A human message is never parsed.
// Retry-After is carried over on 429 and 503; the legacy X-RateLimit-* fields
// are not part of v2 and are dropped.
func (d *denialWriter) problem() *Problem {
	var legacy struct {
		Error   string `json:"error"`
		Message string `json:"message"`
	}
	_ = json.Unmarshal(d.body.Bytes(), &legacy)
	var p *Problem
	switch legacy.Error {
	case "unauthorized":
		p = unauthorizedProblem(d.reason)
	case "profile_unverified":
		// silo-apple and silo-android branch on this to start PIN entry, so it
		// keeps a type of its own rather than collapsing into permission_denied.
		p = NewProblem(TypeProfileVerificationRequired,
			"The declared profile is locked; verify it and retry with X-Profile-Token.")
	case apimw.CodePasswordChangeRequired:
		// Clients route to the password change on this type rather than
		// treating the refusal as a missing permission.
		p = passwordChangeRequiredProblem()
	case legacyForbiddenCode, legacyDemoRestrictedCode:
		p = NewProblem(TypePermissionDenied, safeDetail(legacy.Message, "The caller is not permitted to perform this operation."))
	case TypeNotFound.ID:
		p = NewProblem(TypeNotFound, safeDetail(legacy.Message, "The requested resource does not exist."))
	case "rate_limit_exceeded":
		p = NewProblem(TypeRateLimited, "Too many requests; retry after the Retry-After delay.")
		if ra := d.header.Get("Retry-After"); ra != "" {
			p = p.WithHeader("Retry-After", ra)
		} else {
			p = p.WithRetryAfter(1)
		}
	case apimw.CodeServiceUnavailable:
		// The credential could not be checked (the session store did not
		// answer), or the viewer's access policy ran out of time. Not a 401
		// or 403: the client keeps its session and retries.
		detail := "The sign-in could not be checked right now; retry after the Retry-After delay."
		if d.reason == apimw.ReasonViewerAccessUnavailable {
			detail = "The viewer's access could not be resolved right now; retry after the Retry-After delay."
		}
		p = NewProblem(TypeDependencyUnavailable, detail)
		if ra := d.header.Get("Retry-After"); ra != "" {
			p = p.WithHeader("Retry-After", ra)
		} else {
			p = p.WithRetryAfter(apimw.CredentialCheckRetryAfterSeconds)
		}
	case apimw.CodePlaybackSessionEnded:
		// A stream reference whose session was stopped: the same answer the
		// delivery handlers give that session, not a sign-in problem.
		p = NewProblem(TypePlaybackSessionEnded, "The playback session has ended.")
	case apimw.CodePartyGuestEnded:
		p = NewProblem(TypeWatchPartyGuestEnded, "Your place in this party has ended.").WithReason(d.reason)
	case legacyBadRequestCode:
		p = badRequestProblem(d.reason)
	case TypeInternalError.ID:
		p = NewProblem(TypeInternalError, "An unexpected error occurred.")
	default:
		if d.status >= 500 || d.status == 0 {
			p = NewProblem(TypeInternalError, "An unexpected error occurred.")
		} else {
			p = NewProblem(TypeForStatus(d.status), http.StatusText(d.status))
		}
	}
	return p
}

// unauthorizedProblem picks the 401 type from the v1 reason. An unrecognized
// or absent reason is the conservative "authenticate again" answer.
func unauthorizedProblem(reason string) *Problem {
	switch reason {
	case apimw.ReasonSessionInvalid:
		return NewProblem(TypeSessionExpired, "The session is no longer valid; sign in again.")
	case apimw.ReasonTokenRefreshRequired:
		// The session is still valid: the client refreshes it and retries
		// once, and must not sign out.
		return NewProblem(TypeTokenRefreshRequired, "The account's role changed; refresh the session and retry the request.")
	case apimw.ReasonInvalidCredential, apimw.ReasonAccountDisabled:
		// account_disabled shares invalid_token today: the credential no
		// longer authenticates anyone and the corrective action is the same.
		return NewProblem(TypeInvalidToken, "The credential is invalid or expired.")
	default:
		return NewProblem(TypeAuthenticationRequired, "Authentication is required.")
	}
}

// locationProfileHeader is the errors[].location of the profile header.
const locationProfileHeader = "header.x-profile-id"

// badRequestProblem translates a v1 400 by the reason the gate declared. It
// never invents an error the gate did not raise: an unnamed reason is reported
// as a bare malformed request at the v1 status, with no field-level entry.
func badRequestProblem(reason string) *Problem {
	switch reason {
	case apimw.ReasonProfileHeaderRequired:
		return NewProblem(TypeValidationFailed, "The request did not pass validation; see errors.").
			WithErrors(ProblemError{Location: locationProfileHeader, Code: codeRequired, Detail: "The X-Profile-Id header is required."})
	case apimw.ReasonItemIDRequired:
		return NewProblem(TypeValidationFailed, "The request did not pass validation; see errors.").
			WithErrors(ProblemError{Location: "path.id", Code: codeRequired, Detail: "The item id path parameter is required."})
	default:
		return NewProblem(TypeMalformedRequest, "The request could not be parsed.")
	}
}

// safeDetail keeps the gate's own explanation, falling back to a fixed
// sentence so every problem carries the detail the contract requires.
func safeDetail(message, fallback string) string {
	if strings.TrimSpace(message) == "" {
		return fallback
	}
	return message
}

// defaultHeaders applies the structured-response default: no-store unless the
// operation sets its own policy.
func defaultHeaders(ctx huma.Context, next func(huma.Context)) {
	ctx.SetHeader("Cache-Control", "no-store")
	next(ctx)
}

// succeedsWithGzip reports whether gzip is op's only success representation.
func succeedsWithGzip(op *huma.Operation) bool {
	response := op.Responses["200"]
	return response != nil && len(response.Content) == 1 && response.Content[mediaTypeCatalogGzip] != nil
}

// normalizeAccept implements the contract's negotiation rule in front of
// Huma's exact-match negotiation: a missing Accept, `*/*`, `application/*` or
// an explicit application/json select JSON. An operation declaring gzip as its
// sole success representation negotiates gzip instead. Refused media is 406.
// NoFormatFallback stays set so Huma agrees if a request reaches it anyway.
func normalizeAccept(ctx huma.Context, next func(huma.Context)) {
	r, w := humachi.Unwrap(ctx)
	accept := r.Header.Get("Accept")
	representation := mediaTypeJSON
	// A declared gzip success is written directly by the export callback.
	// Errors still use Problem JSON; every other operation keeps JSON negotiation.
	if succeedsWithGzip(ctx.Operation()) {
		representation = mediaTypeCatalogGzip
	}
	if accept != "" && !acceptsRepresentation(accept, representation) {
		writeProblem(w, r, NewProblem(TypeNotAcceptable, "No acceptable representation is available for this operation."))
		return
	}
	r.Header.Set("Accept", representation)
	next(ctx)
}

// acceptsRepresentation applies RFC 9110 section 12.5.1: the most specific
// matching media range decides, so "application/json;q=0, */*" refuses JSON.
func acceptsRepresentation(accept, representation string) bool {
	bestSpecificity, bestQ := 0, 0.0
	for _, part := range strings.Split(accept, ",") {
		fields := strings.Split(part, ";")
		mt := strings.ToLower(strings.TrimSpace(fields[0]))
		q := 1.0
		for _, param := range fields[1:] {
			param = strings.TrimSpace(param)
			if strings.HasPrefix(param, "q=") {
				if v, err := strconv.ParseFloat(param[2:], 64); err == nil {
					q = v
				}
			}
		}
		var specificity int
		switch mt {
		case representation:
			specificity = 3
		case "application/*":
			specificity = 2
		case "*/*":
			specificity = 1
		default:
			continue
		}
		if specificity > bestSpecificity {
			bestSpecificity, bestQ = specificity, q
		}
	}
	return bestSpecificity > 0 && bestQ > 0
}

// mediaTypeGuard is the structured-body media-type rule: exactly
// application/json, with charset=utf-8 as the only tolerated parameter.
// Missing, vendor (+json), other charsets and any other parameter are the
// unsupported_media_type problem, and so is any non-identity
// Content-Encoding: compressed request bodies are rejected by default
// (docs/architecture/api-contract.md, "HTTP representation and lifecycle
// conventions"), before the body is read. Huma alone would treat a missing
// Content-Type as JSON, accept +json suffixes and ignore Content-Encoding
// entirely. The accepted media type is rewritten to its canonical lowercase
// form so this guard, not Huma's case-sensitive format table, is the single
// authority for the 415.
func mediaTypeGuard(ctx huma.Context, next func(huma.Context)) {
	r, w := humachi.Unwrap(ctx)
	if !contentEncodingOK(r.Header.Get("Content-Encoding")) {
		writeProblem(w, r, NewProblem(TypeUnsupportedMediaType,
			"Compressed request bodies are not supported; send an unencoded application/json body."))
		return
	}
	op := ctx.Operation()
	if op.RequestBody == nil {
		next(ctx)
		return
	}
	ct := r.Header.Get("Content-Type")
	if ct == "" && r.ContentLength == 0 && !op.RequestBody.Required {
		next(ctx)
		return
	}
	if lacks, _ := op.Metadata[metaBodyNoMediaType].(bool); lacks && ct == "" {
		next(ctx)
		return
	}
	if blankOK, _ := op.Metadata[metaBlankBodyAbsent].(bool); blankOK && !op.RequestBody.Required {
		blank, problem := readBlankBody(ctx, r, op)
		if problem != nil {
			writeProblem(w, r, problem)
			return
		}
		if blank {
			next(ctx)
			return
		}
	}
	if op.RequestBody.Content[mediaTypeBinary] != nil && len(op.RequestBody.Content) == 1 {
		media, _, err := mime.ParseMediaType(ct)
		if err != nil || media != mediaTypeBinary {
			writeProblem(w, r, NewProblem(TypeUnsupportedMediaType, "The request media type is not supported; send application/octet-stream."))
			return
		}
		limit := operationBodyLimit(op)
		if r.ContentLength > limit {
			writeProblem(w, r, NewProblem(TypePayloadTooLarge, fmt.Sprintf("The request body exceeds the %d-byte limit.", limit)))
			return
		}
		r.Body = http.MaxBytesReader(w, r.Body, limit)
		next(ctx)
		return
	}
	if op.RequestBody.Content[mediaTypeMultipart] != nil {
		// A multipart operation takes the form and nothing else; the
		// boundary parameter is the framework's to parse.
		if !multipartMediaTypeOK(ct) {
			writeProblem(w, r, NewProblem(TypeUnsupportedMediaType, "The request media type is not supported; send multipart/form-data."))
			return
		}
		// The framework's body cap applies to bodies it reads itself; the
		// form parser reads the request directly, so the declared limit is
		// enforced here, before any part is parsed or stored.
		limit := operationBodyLimit(op)
		if r.ContentLength > limit {
			writeProblem(w, r, NewProblem(TypePayloadTooLarge, fmt.Sprintf("The request body exceeds the %d-byte limit.", limit)))
			return
		}
		r.Body = http.MaxBytesReader(w, r.Body, limit)
		defer func() {
			// Parts larger than the parser's memory threshold are spooled
			// to temp files; the response is complete once next returns.
			if r.MultipartForm != nil {
				_ = r.MultipartForm.RemoveAll()
			}
		}()
		next(ctx)
		return
	}
	if !structuredMediaTypeOK(ct) {
		writeProblem(w, r, NewProblem(TypeUnsupportedMediaType, "The request media type is not supported; send application/json."))
		return
	}
	// charset=utf-8 is JSON's only encoding, so the canonical form carries
	// everything the accepted header said.
	r.Header.Set("Content-Type", mediaTypeJSON)
	next(ctx)
}

// readBlankBody applies dropBlankBody under the operation's body-read
// deadline, turning a failed read into its problem.
func readBlankBody(ctx huma.Context, r *http.Request, op *huma.Operation) (bool, *Problem) {
	if op.BodyReadTimeout > 0 {
		_ = ctx.SetReadDeadline(time.Now().Add(op.BodyReadTimeout))
	}
	blank, err := dropBlankBody(r, operationBodyLimit(op))
	switch {
	case errors.Is(err, os.ErrDeadlineExceeded):
		return false, NewProblem(TypeRequestTimeout, "The request body was not received in time.")
	case err != nil:
		return false, NewProblem(TypeMalformedRequest, "The request body could not be read.")
	}
	return blank, nil
}

// dropBlankBody reads up to limit+1 bytes of r's body. A body that is empty
// or only JSON whitespace is replaced by no body at all, Content-Type
// included, and dropBlankBody reports true. Any other body is put back
// unchanged for the usual media-type and size rules.
func dropBlankBody(r *http.Request, limit int64) (bool, error) {
	if r.Body == nil || r.Body == http.NoBody {
		r.Header.Del("Content-Type")
		return true, nil
	}
	if r.ContentLength > limit {
		// Too large to be blank: leave it to the size check unread.
		return false, nil
	}
	head, err := io.ReadAll(io.LimitReader(r.Body, limit+1))
	if err != nil {
		return false, err
	}
	if len(bytes.Trim(head, " \t\r\n")) == 0 && int64(len(head)) <= limit {
		_ = r.Body.Close()
		r.Body = http.NoBody
		r.ContentLength = 0
		r.Header.Del("Content-Type")
		return true, nil
	}
	r.Body = struct {
		io.Reader
		io.Closer
	}{io.MultiReader(bytes.NewReader(head), r.Body), r.Body}
	return false, nil
}

// mediaTypeMultipart is accepted only on operations that declare a multipart
// form. Explicit streaming binary operations declare application/octet-stream.
const mediaTypeBinary = "application/octet-stream"

const mediaTypeMultipart = "multipart/form-data"

// multipartMediaTypeOK reports whether a Content-Type names a multipart
// form; its parameters (boundary) are left to the form parser.
func multipartMediaTypeOK(ct string) bool {
	return strings.ToLower(strings.TrimSpace(strings.Split(ct, ";")[0])) == mediaTypeMultipart
}

// requestMediaTypeOK reports whether the listener can accept a request media
// type on some operation: JSON everywhere, the multipart form where declared.
func requestMediaTypeOK(mediaType string) bool {
	return structuredMediaTypeOK(mediaType) || mediaType == mediaTypeMultipart
}

// contentEncodingOK reports whether a request body is unencoded. An absent
// header and an explicit `identity` (in any case, however many times) are the
// only accepted values.
func contentEncodingOK(enc string) bool {
	if strings.TrimSpace(enc) == "" {
		return true
	}
	for _, part := range strings.Split(enc, ",") {
		if strings.ToLower(strings.TrimSpace(part)) != "identity" {
			return false
		}
	}
	return true
}

func structuredMediaTypeOK(ct string) bool {
	parts := strings.Split(ct, ";")
	if strings.ToLower(strings.TrimSpace(parts[0])) != mediaTypeJSON {
		return false
	}
	for _, param := range parts[1:] {
		kv := strings.SplitN(strings.TrimSpace(param), "=", 2)
		if len(kv) != 2 || strings.ToLower(strings.TrimSpace(kv[0])) != "charset" || strings.ToLower(strings.Trim(kv[1], `"`)) != "utf-8" {
			return false
		}
	}
	return true
}

// passwordChangeRequiredProblem is the 403 for a session that must change its
// temporary password before anything else.
func passwordChangeRequiredProblem() *Problem {
	return NewProblem(TypePasswordChangeRequired,
		"The account holds a temporary password; change it, then refresh the session.")
}
