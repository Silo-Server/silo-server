package apiv2

import (
	"time"

	"bytes"
	"encoding/json"
	"fmt"
	"net/http"
	"reflect"
	"slices"
	"sort"
	"strconv"
	"strings"

	"github.com/danielgtaylor/huma/v2"
)

// The OpenAPI document: how a registration is described, and how the
// committed artifact is generated from the registries alone.

// Operation extensions the generated document carries so a reader (the spec
// lint, a client generator) sees the declaration the registry enforced.
const (
	extClass          = "x-silo-class"
	extPermission     = "x-silo-permission"
	extDemoRestricted = "x-silo-demo-restricted"
	extServiceBacked  = "x-silo-service-backed"
	// extCapabilityFor lists the operations whose action a capability
	// read's permission answer describes (Operation.CapabilityFor).
	extCapabilityFor = "x-silo-capability-for"
	// extGuarded, extConditional and extCreateOnly record the
	// optimistic-concurrency declarations so a reader of the document can
	// enumerate the operations that require If-Match, honor If-None-Match on
	// a read, or honor If-None-Match: * on a create.
	extGuarded     = "x-silo-guarded"
	extConditional = "x-silo-conditional"
	extCreateOnly  = "x-silo-create-only"
	// extRetrySafety records the mutation retry-safety strategy so a reader
	// of the document can see how each mutation tolerates a duplicate
	// submission or a retry after a lost response.
	extRetrySafety = "x-silo-retry-safety"
	// extDeprecation documents a Deprecation next to `deprecated: true`:
	// {at, link, sunset?} with RFC 3339 UTC instants. The spec lint requires
	// the flag and the extension together (internal/contractspec).
	extDeprecation = "x-silo-deprecation"
	// extExtensionBag marks the one legitimate use of additionalProperties:
	// a named bag whose keys are not fixed by this contract. The spec lint
	// refuses any other additionalProperties.
	extExtensionBag = "x-silo-extension-bag"
)

// securitySchemeBearer is the account security scheme. Session tokens and API
// keys both travel in `Authorization: Bearer`; the v1 gate decides which one
// it holds.
const securitySchemeBearer = "bearerAuth"

// securitySchemeGuestPass is the pass of a Watch Party guest, who has no
// account. No other operation accepts it.
const securitySchemeGuestPass = "watchPartyGuestPass"

// bearerAuthDescription says how each credential is sent and, for an API
// key, which profile it acts as: what a script needs before its first call.
const bearerAuthDescription = "A session token or an API key in the Authorization header. The server decides which it holds. " +
	"An API key is sent as `Authorization: Bearer sa_…`. " +
	"A profile key (created with profile_id) always acts as its profile: the server supplies X-Profile-Id, and a request naming another profile is 403 permission_denied. " +
	"An account key chooses the profile per request with X-Profile-Id and needs no X-Profile-Token, even for a PIN-protected profile; GET /api/v2/profiles lists the IDs. " +
	"Most profile operations require the header and answer 422 validation_failed without it. The few that accept its absence, such as GET /api/v2/profiles and GET /api/v2/user/libraries, then answer for the account as a whole. " +
	"A key carrying scopes reaches only the operations those scopes admit and is 403 permission_denied everywhere else; GET /api/v2/api-keys/scopes lists them."

// profileHeader is the header every profile-resolving class reads;
// profileTokenHeader is the proof it reads alongside it for a PIN-locked
// profile.
const (
	profileHeader      = "X-Profile-Id"
	profileTokenHeader = "X-Profile-Token"
)

// paramInHeader is the OpenAPI parameter location of a request header.
const (
	paramInHeader = "header"
	paramInPath   = "path"
)

// documentDeclaration writes the class-implied documentation onto the Huma
// operation before registration: the security requirement, the profile
// header, the extensions, and the shared problem statuses. Every status
// listed here is one the listener really produces for that shape of
// operation; the spec lint checks the committed artifact against the same
// table (internal/contractspec).
func documentDeclaration(op *Operation, input reflect.Type) {
	if op.Extensions == nil {
		op.Extensions = map[string]any{}
	}
	op.Extensions[extClass] = string(op.Class)
	if op.Permission != "" {
		op.Extensions[extPermission] = op.Permission
	}
	if op.DemoRestricted {
		op.Extensions[extDemoRestricted] = true
	}
	if op.ServiceBacked {
		op.Extensions[extServiceBacked] = true
	}
	if len(op.CapabilityFor) > 0 {
		op.Extensions[extCapabilityFor] = op.CapabilityFor
	}
	if op.Guarded {
		op.Extensions[extGuarded] = true
		op.Parameters = append(op.Parameters, ifMatchParam())
	}
	if op.Conditional {
		op.Extensions[extConditional] = true
		op.Parameters = append(op.Parameters, ifMatchOptionalParam())
	}
	if op.Guarded {
		op.Parameters = append(op.Parameters, ifNoneMatchGuardedParam())
	}
	if op.CreateOnly {
		op.Extensions[extCreateOnly] = true
		op.Parameters = append(op.Parameters, ifMatchOptionalParam(), ifNoneMatchCreateParam())
	}
	if op.RetrySafety != "" {
		op.Extensions[extRetrySafety] = string(op.RetrySafety)
	}
	// Forward guard: the contract lets Idempotency-Key appear only on an
	// operation that implements and documents it, never as an advertised
	// field the server ignores.
	if declaresHeader(input, idempotencyKeyField) && op.RetrySafety != RetrySafetyIdempotencyKey {
		panic(fmt.Sprintf("apiv2: %s: input declares header %s but retry safety is %q, not %s", op.OperationID, idempotencyKeyField, op.RetrySafety, RetrySafetyIdempotencyKey))
	}
	if d := op.Deprecation; d != nil {
		op.Deprecated = true
		ext := map[string]any{"at": d.At.UTC().Format(time.RFC3339), "link": d.Link}
		if d.Sunset != nil {
			ext["sunset"] = d.Sunset.UTC().Format(time.RFC3339)
		}
		op.Extensions[extDeprecation] = ext
	}
	hasBody := declaresBody(input)
	hasPath := strings.Contains(op.Path, "{")
	for _, status := range ImpliedStatuses(op.Class, op.DemoRestricted || op.Origins.mayRefuse(), op.ServiceBacked, hasBody, hasPath, op.Guarded, op.Conditional, op.CreateOnly, op.RateLimitBucket != "") {
		if status < http.StatusBadRequest {
			// 304 is a success shape, documented with its headers by
			// documentConcurrencyResponses, not a problem.
			continue
		}
		op.Errors = appendUnique(op.Errors, status)
	}
	if op.SameOrigin {
		op.Errors = appendUnique(op.Errors, http.StatusForbidden)
	}
	if op.Class == ClassPublic {
		return
	}
	op.Security = []map[string][]string{{securitySchemeBearer: {}}}
	if op.Class == ClassWatchPartyGuest {
		op.Security = []map[string][]string{{securitySchemeGuestPass: {}}}
	}
	if resolvesProfile(op.Class) {
		op.Parameters = append(op.Parameters, profileHeaderFor(op), profileTokenHeaderParam())
	}
}

// profileHeaderFor documents X-Profile-Id for one profile-resolving
// operation, structured or raw: the class's rule (profileHeaderParam), with
// a profile-optional operation documented as optional, the household rule on
// an operation that runs the household profile gate, and exceptions for the
// Apple push display token and the profile-specific server invitation.
func profileHeaderFor(op *Operation) *huma.Param {
	class := op.Class
	if op.ProfileOptional {
		class = ClassAuthenticated // documented as optional
	}
	profile := profileHeaderParam(class)
	if op.HouseholdProfileGate {
		profile.Description = householdProfileHeaderDescription
	}
	if op.OperationID == notificationApplePushDisplayOperation {
		profile.Required = false
		profile.Description = "Required for access tokens and API keys. Display tokens bind the profile from their claims and ignore this header; a display token is accepted only by this operation."
	}
	if op.OperationID == opAdminWrappedInvitation {
		profile.Required = true
		profile.Description = "Verified primary profile ID of the authenticated admin account"
	}
	return profile
}

// profileTokenHeaderParam documents X-Profile-Token, which viewer access
// reads next to X-Profile-Id: a PIN-locked profile resolves only with it,
// and without it the gate answers profile_verification_required. It is never
// required, since an unlocked profile needs no proof.
func profileTokenHeaderParam() *huma.Param {
	return &huma.Param{
		Name:        profileTokenHeader,
		In:          paramInHeader,
		Description: "Verification proof for a PIN-locked profile, issued by POST /api/v2/profiles/{id}/verify-pin; required only when the declared profile is locked",
		Schema:      &huma.Schema{Type: "string", Examples: []any{"pvt_5f3a9c1e7b2d4e8fa0c6"}},
	}
}

// householdProfileHeaderDescription documents X-Profile-Id on an operation
// that runs the household profile gate (Operation.HouseholdProfileGate): the
// header is optional only while no profile on the account is limited.
const householdProfileHeaderDescription = "Optional while no profile on the authenticated account is PIN-protected or access-restricted (content-rating, advisory-age or library limits). Otherwise it is required: a request without it, or with an empty value, is refused with 422 validation_failed at header.x-profile-id. An API key, on an operation that admits one, is not held to this: a profile key's binding supplies the header and refuses any other profile, and an account key may name any profile on its account without X-Profile-Token, or send no header and act with the account's own access rather than one profile's limits and state. When present, it must name a profile of the authenticated account."

// profileHeaderParam documents X-Profile-Id the way the class's gate chain
// really reads it. Only ClassProfileScoped runs RequireProfile, so only it
// requires the header. The acting-admin and permission gates accept an
// absent header exactly as v1's RequireActingAdmin does, and judge a present
// one: it must name a profile of the caller's account, and for acting_admin
// the account's primary profile.
func profileHeaderParam(class Class) *huma.Param {
	p := &huma.Param{
		Name:   profileHeader,
		In:     paramInHeader,
		Schema: &huma.Schema{Type: "string", Examples: []any{"1"}},
	}
	switch class {
	case ClassProfileScoped:
		p.Required = true
		p.Description = "The household profile acting for this request; it must belong to the authenticated account."
	case ClassActingAdmin:
		p.Description = "Optional. When present, it must name the authenticated account's primary profile; an absent header is accepted."
	default:
		p.Description = "Optional. When present, it must name a profile of the authenticated account."
	}
	return p
}

// ifMatchParam documents the precondition a guarded operation requires. The
// handler binds the same header through its input struct; declaring the
// parameter here, before Huma sees the input, is what marks it required in
// the document without Huma refusing the request itself (a missing field is
// the 428 problem, not a 422).
func ifMatchParam() *huma.Param {
	return &huma.Param{
		Name:        ifMatchField,
		In:          paramInHeader,
		Required:    true,
		Description: "The resource's current ETag, or \"*\" to overwrite deliberately. A missing field is 428 precondition_required; a stale tag is 412 precondition_failed with the current ETag.",
		Schema:      &huma.Schema{Type: "string"},
	}
}

// ifNoneMatchCreateParam documents the optional create-only precondition:
// "*" refuses to overwrite an existing resource at the client-selected id.
// ifNoneMatchGuardedParam documents the optional second precondition a
// guarded mutation may bind: evaluated after If-Match succeeds, per RFC 9110
// 13.2.2.
func ifNoneMatchGuardedParam() *huma.Param {
	return &huma.Param{
		Name:        ifNoneMatchField,
		In:          paramInHeader,
		Required:    false,
		Description: "Optional second precondition, evaluated after If-Match succeeds: \"*\" or any tag matching the current representation is 412 precondition_failed with the current ETag.",
		Schema:      &huma.Schema{Type: "string"},
	}
}

// ifMatchOptionalParam documents the optional first precondition on a
// conditional read or a create-only write: evaluated before If-None-Match,
// per RFC 9110 13.2.2; a tag that does not match the current representation
// (or any tag against a missing resource) is 412.
func ifMatchOptionalParam() *huma.Param {
	return &huma.Param{
		Name:        ifMatchField,
		In:          paramInHeader,
		Required:    false,
		Description: "Optional first precondition, evaluated before If-None-Match: a tag that does not match the current representation is 412 precondition_failed.",
		Schema:      &huma.Schema{Type: "string"},
	}
}

func ifNoneMatchCreateParam() *huma.Param {
	return &huma.Param{
		Name:        ifNoneMatchField,
		In:          paramInHeader,
		Required:    false,
		Description: "\"*\" makes the request create-only: a resource already stored at this id is 412 precondition_failed with its current ETag. Absent, the request replaces or creates.",
		Schema:      &huma.Schema{Type: "string"},
	}
}

// documentConcurrencyResponses runs after Huma has derived the success
// responses: it documents the ETag header on every 2xx response of a guarded,
// conditional or create-only operation and adds the 304 response of a
// conditional read.
func documentConcurrencyResponses(oapi *huma.OpenAPI, op Operation) {
	if !op.Guarded && !op.Conditional && !op.CreateOnly {
		return
	}
	registered := registeredOperation(oapi, op)
	if registered == nil {
		return
	}
	etag := func() *huma.Header {
		desc := "The strong, opaque validator of the representation; send it back in If-Match on a guarded mutation or If-None-Match on a conditional read."
		if op.WeakValidator {
			desc = "The weak, opaque validator of the representation; send it back in If-None-Match to revalidate. If-Match compares strongly and never matches a weak tag, so only If-Match: * passes."
		}
		return &huma.Header{
			Description: desc,
			Schema:      &huma.Schema{Type: "string"},
		}
	}
	if op.Conditional {
		// Merge into a 304 the registration already declares (with its
		// own description or headers, such as Retry-After on a polled
		// job) rather than replacing it.
		key := strconv.Itoa(http.StatusNotModified)
		resp := registered.Responses[key]
		if resp == nil {
			resp = &huma.Response{Description: "The representation named by If-None-Match is current; no body."}
			registered.Responses[key] = resp
		}
		// A 304 is bodyless by contract and bufferResponse drops any body,
		// so a predeclared representation would document what is never
		// sent.
		resp.Content = nil
		mergeETagHeader(resp, etag)
	}
	for status, resp := range registered.Responses {
		code, err := strconv.Atoi(status)
		if err != nil {
			if strings.EqualFold(status, "2XX") && !op.GuardedReceipt {
				// The OpenAPI range key is a success too; the runtime output
				// sends ETag on every one, so the range documents it.
				mergeETagHeader(resp, etag)
			}
			continue
		}
		if code == http.StatusNoContent {
			// A 204 is bodyless by contract and bufferResponse drops any
			// body, so a predeclared representation would document what is
			// never sent, whatever the method.
			resp.Content = nil
		}
		switch {
		case code == http.StatusNoContent && op.Guarded && op.Method == http.MethodDelete:
			// A guarded DELETE's 204 has no representation to validate and
			// Register refuses an ETag field on its output.
			continue
		case code >= 200 && code < 300 && op.GuardedReceipt:
			// The acknowledgement does not represent the guarded resource.
			continue
		case code >= 200 && code < 300:
			// Every other success, including a bodyless 204 from a PUT or
			// PATCH output that carries only ETag, sends the header.
		case code == http.StatusPreconditionFailed && (op.Guarded || op.CreateOnly || op.Conditional):
			// A stale If-Match, a refused create-only If-None-Match, and a
			// lost compare-and-update race all answer 412 with the current
			// validator when the caller may see it (EvaluateIfMatch,
			// EvaluateCreateOnly, StaleVersionProblem), so a client can
			// reload without a second round trip.
		default:
			continue
		}
		mergeETagHeader(resp, etag)
	}
}

// registeredOperation finds the operation Huma recorded for op's method and
// path in the document, or nil.
func registeredOperation(oapi *huma.OpenAPI, op Operation) *huma.Operation {
	item := oapi.Paths[op.Path]
	if item == nil {
		return nil
	}
	switch op.Method {
	case http.MethodGet:
		return item.Get
	case http.MethodHead:
		return item.Head
	case http.MethodPost:
		return item.Post
	case http.MethodPut:
		return item.Put
	case http.MethodPatch:
		return item.Patch
	case http.MethodDelete:
		return item.Delete
	}
	return nil
}

// declaredResponseDescriptions collects the description a registration
// declared on each response, keyed by status, before Huma rewrites the
// error statuses.
func declaredResponseDescriptions(op Operation) map[string]string {
	out := map[string]string{}
	for status, resp := range op.Responses {
		if resp != nil && resp.Description != "" {
			out[status] = resp.Description
		}
	}
	return out
}

// documentDeclaredResponseDescriptions restores the descriptions a
// registration declared on responses Huma's defineErrors rewrote with the
// bare status text (a status in Errors that the registration also described,
// such as the 409 updateNavigationShortcut answers when the compare-and-set
// retries are exhausted). Content and headers stay as Huma documented them.
func documentDeclaredResponseDescriptions(oapi *huma.OpenAPI, op Operation, descriptions map[string]string) {
	if len(descriptions) == 0 {
		return
	}
	registered := registeredOperation(oapi, op)
	if registered == nil {
		return
	}
	for status, description := range descriptions {
		if resp := registered.Responses[status]; resp != nil {
			resp.Description = description
		}
	}
}

// mergeETagHeader documents ETag on resp as one canonical entry. Every
// case-equivalent key a registration declared by hand is collapsed into it,
// the declared description is kept (the canonical key's first, else the
// first declared one in sorted-key order), and the schema is replaced by
// the contract's string schema: registration requires the runtime field to be a string and
// NotModified writes one, so a hand-declared integer schema would have
// generated clients deserialize the header with the wrong type.
func mergeETagHeader(resp *huma.Response, etag func() *huma.Header) {
	if resp.Headers == nil {
		resp.Headers = map[string]*huma.Header{}
	}
	var keys []string
	for name := range resp.Headers {
		if strings.EqualFold(name, etagField) {
			keys = append(keys, name)
		}
	}
	if len(keys) == 0 {
		resp.Headers[etagField] = etag()
		return
	}
	// Keep the canonical key's description when it has one, else the
	// first declared description in sorted-key order.
	sort.Strings(keys)
	description := ""
	if h := resp.Headers[etagField]; h != nil && h.Description != "" {
		description = h.Description
	}
	for _, name := range keys {
		if description == "" && resp.Headers[name] != nil && resp.Headers[name].Description != "" {
			description = resp.Headers[name].Description
		}
		delete(resp.Headers, name)
	}
	merged := etag()
	if description != "" {
		merged.Description = description
	}
	resp.Headers[etagField] = merged
}

// resolvesProfile reports whether the class runs viewer access and so needs
// the profile header.
func resolvesProfile(class Class) bool {
	return class == ClassProfileScoped || class == ClassActingAdmin || class == ClassPermissionGated
}

// ImpliedStatuses lists the problem statuses an operation of the given shape
// documents, in ascending order. Shared by every operation: 400 (malformed
// request), 406 (negotiation), 422 (undeclared query parameter), 500. A body
// adds 408 (the body-read deadline), 413 and 415; a path parameter adds 404,
// as does a profile-resolving class (viewer access answers 404 for an unknown
// X-Profile-Id before the handler runs); a service-backed handler adds 503
// (its service is not wired); every gated class adds 401, 429 and 503 (a
// gate the wiring lacks fails closed); a Watch Party guest's adds 410 (the
// guest's seat has ended); an operation naming a rate-limit
// bucket adds 429 on any class, public included (buildGateChain runs its
// limiter); a class that resolves a profile or a demo-restricted mutation
// adds 403; a guarded mutation adds 412 and 428; a conditional read adds
// 304; a create-only PUT adds 412. Statuses an operation produces on its own
// (409 for a name conflict, say) are declared on that operation's Errors,
// not here.
func ImpliedStatuses(class Class, demoRestricted, serviceBacked, hasBody, hasPath, guarded, conditional, createOnly, rateLimited bool) []int {
	set := map[int]bool{
		http.StatusBadRequest: true, http.StatusNotAcceptable: true,
		http.StatusUnprocessableEntity: true, http.StatusInternalServerError: true,
	}
	if guarded {
		set[http.StatusPreconditionFailed] = true
		set[http.StatusPreconditionRequired] = true
	}
	if conditional {
		set[http.StatusNotModified] = true
		set[http.StatusPreconditionFailed] = true
	}
	if createOnly {
		set[http.StatusPreconditionFailed] = true
	}
	if hasBody {
		set[http.StatusRequestTimeout] = true
		set[http.StatusRequestEntityTooLarge] = true
		set[http.StatusUnsupportedMediaType] = true
	}
	if hasPath || resolvesProfile(class) {
		set[http.StatusNotFound] = true
	}
	if serviceBacked {
		set[http.StatusServiceUnavailable] = true
	}
	if rateLimited {
		set[http.StatusTooManyRequests] = true
	}
	if class == ClassWatchPartyGuest {
		set[http.StatusGone] = true
	}
	if class != ClassPublic {
		set[http.StatusUnauthorized] = true
		set[http.StatusTooManyRequests] = true
		set[http.StatusServiceUnavailable] = true
		if demoRestricted || resolvesProfile(class) {
			set[http.StatusForbidden] = true
		}
	}
	out := make([]int, 0, len(set))
	for s := range set {
		out = append(out, s)
	}
	sortInts(out)
	return out
}

func sortInts(s []int) {
	for i := 1; i < len(s); i++ {
		for j := i; j > 0 && s[j-1] > s[j]; j-- {
			s[j-1], s[j] = s[j], s[j-1]
		}
	}
}

func appendUnique(s []int, v int) []int {
	for _, x := range s {
		if x == v {
			return s
		}
	}
	return append(s, v)
}

// declaresBody reports whether the input type carries a structured or raw
// body, the way Huma decides it.
func declaresBody(t reflect.Type) bool {
	if t == nil || t.Kind() != reflect.Struct {
		return false
	}
	_, body := t.FieldByName("Body")
	_, raw := t.FieldByName("RawBody")
	return body || raw
}

// registerAll is the one list of domain registrations. The listener and the
// generator both call it, so the served router and the committed artifact
// describe the same operations.
func registerAll(reg *Registry) {
	registerSubtitleAIReads(reg)
	registerWatchTogetherSuggestions(reg)
	registerWatchTogetherSuggestionDelete(reg)
	registerWatchTogetherSuggestionCreate(reg)
	registerWatchTogetherSuggestionPromote(reg)
	registerWatchTogetherClose(reg)
	registerWatchTogetherRoomRead(reg)
	registerWatchTogetherPolicy(reg)
	registerWatchTogetherJoin(reg)
	registerWatchTogetherSelection(reg)
	registerWatchTogetherSourceFallback(reg)
	registerWatchTogetherStage(reg)
	registerWatchTogetherStart(reg)
	registerWatchTogetherStop(reg)
	registerWatchTogetherSelectionMode(reg)
	registerWatchTogetherMemberState(reg)
	registerWatchTogetherPicker(reg)
	registerWatchTogetherCapabilities(reg)
	registerTVCapabilities(reg)
	registerAdminTVSettings(reg)
	registerTVCollections(reg)
	registerTVGroups(reg)
	registerTVChannels(reg)
	registerTVGuide(reg)
	registerTVOnNow(reg)
	registerTVPrograms(reg)
	registerTVTune(reg)
	registerTVLive(reg)
	registerTVLiveDelivery(reg)
	registerTVChannelLogos(reg)
	registerTVProgramImages(reg)
	registerTVFavorites(reg)
	registerTVHomeRows(reg)
	registerTVHiddenCollections(reg)
	registerAdminTVChannels(reg)
	registerAdminTVSchedule(reg)
	registerAdminTVCollections(reg)
	registerAdminTVAccess(reg)
	registerAdminTVSchedulePreview(reg)
	registerAdminTVBuilder(reg)
	registerAdminTVLive(reg)
	registerWatchTogetherCreate(reg)
	registerWatchTogetherSocket(reg)
	registerWatchTogetherGuests(reg)
	registerWatchPartyGuest(reg)
	registerWatchPartyGuestPlayback(reg)
	registerOrderedAndroidPush(reg)
	registerOrderedApplePush(reg)
	registerEmailVerification(reg)
	registerEventsCapability(reg)
	registerNetworkAccess(reg)
	registerDirectConnections(reg)
	registerEventsSocket(reg)
	registerAdminLogsSocket(reg)
	registerPlaybackControlSocket(reg)
	registerPluginLaunch(reg)
	registerPluginContent(reg)
	// Alphabetical by domain file; registration order is deterministic.
	registerOperationalDiscovery(reg)
	registerDiagnosticsIngress(reg)
	registerDiagnosticsChunks(reg)
	registerAutoscanDelivery(reg)
	registerScanControls(reg)
	registerAccount(reg)
	registerAuth(reg)
	registerOAuthHandshakes(reg)
	registerAuthSessions(reg)
	registerDeviceLogin(reg)
	registerDevicePreapprovals(reg)
	registerAppKeys(reg)
	registerAdminAppKeys(reg)
	registerAdminUsers(reg)
	registerAdminPlaybackHistory(reg)
	registerAdminAccounts(reg)
	registerAdminPolicyDefaults(reg)
	registerExternalSignIn(reg)
	registerNotificationInbox(reg)
	registerNotificationSeries(reg)
	registerAdminNotificationPush(reg)
	registerAdminNotificationDiscord(reg)
	registerNotificationRelay(reg)
	registerNotificationChannels(reg)
	registerNotificationEmailLinks(reg)
	registerNotificationDiscordLinks(reg)
	registerNotificationDestinations(reg)
	registerNotificationPluginDestinations(reg)
	registerIssues(reg)
	registerAdminIssues(reg)
	registerAdminIssueTrackers(reg)
	registerNotificationDestinationTests(reg)
	registerNotificationDestinationCreate(reg)
	registerAdminUserAPIKeys(reg)
	registerAdminAccountActivity(reg)
	registerAdminAccountInsights(reg)
	registerAdminAccountDownloads(reg)
	registerAdminRequestUsage(reg)
	registerAdminAccountSettings(reg)
	registerAdminProfileSections(reg)
	registerAdminProfiles(reg)
	registerAdminProfileSetEdits(reg)
	registerAdminProfileCatalog(reg)
	registerAdminAccessGroups(reg)
	registerPreferences(reg)
	registerHome(reg)
	registerAdminHomeDismissals(reg)
	registerFavorites(reg)
	registerNotInterested(reg)
	registerTitleAllowances(reg)
	registerAdminTitleAllowances(reg)
	registerHistory(reg)
	registerDeviceSettings(reg)
	registerLibraries(reg)
	registerLibraryMonitoring(reg)
	registerLibraryJobs(reg)
	registerLibraryViews(reg)
	registerPersonalCollections(reg)
	registerAdminProfileCollections(reg)
	registerAdminCollections(reg)
	registerAdminSections(reg)
	registerAdminPolicy(reg)
	registerAdminTasks(reg)
	registerAdminSubtitleJobs(reg)
	registerAdminSystem(reg)
	registerAdminHardwareAcceleration(reg)
	registerAdminPluginRepositories(reg)
	registerAdminPluginRepositoryCreate(reg)
	registerAdminPluginRepositoryUpdate(reg)
	registerAdminPluginRepositoryDelete(reg)
	registerAdminPluginInventory(reg)
	registerAdminPluginProvisioning(reg)
	registerAdminPluginConfiguration(reg)
	registerAdminPluginGroupMapping(reg)
	registerAdminPluginLifecycle(reg)
	registerAdminPluginUploads(reg)
	registerAdminTelemetryParity(reg)
	registerAdminSettingsInspection(reg)
	registerAdminSettingsWrite(reg)
	registerAdminSignInRisk(reg)
	registerAdminSettingsChecks(reg)
	registerChatGPT(reg)
	registerAdminAIProviders(reg)
	registerAdminStorageTransition(reg)
	registerAdminPluginCatalogSettings(reg)
	registerAdminDiagnosticDownload(reg)
	registerAdminJobArtifactDownload(reg)
	registerAdminJobArtifactCapabilities(reg)
	registerAdminBackups(reg)
	registerProfileTransfer(reg)
	registerAdminDiagnosticReads(reg)
	registerAdminDiagnosticDelete(reg)
	registerAdminDashboardInsights(reg)
	registerAdminInsights(reg)
	registerAdminAPIClients(reg)
	registerAdminDashboardCapabilities(reg)
	registerAdminDashboardLayout(reg)
	registerAdminDashboardLayoutReset(reg)
	registerAdminDashboardLayoutSave(reg)
	registerAdminOperationalLogs(reg)
	registerAdminAuditLogs(reg)
	registerAdminDashboardStats(reg)
	registerAdminNodesRead(reg)
	registerAdminNodeCommands(reg)
	registerAdminNodeDrain(reg)
	registerAdminNodeReload(reg)
	registerAdminNodeKey(reg)
	registerNodePairings(reg)
	registerAdminNodeConfiguration(reg)
	registerAdminServerStatus(reg)
	registerAdminBrandingAssets(reg)
	registerOverlayImages(reg)
	registerAdminOverlays(reg)
	registerAdminJellyfinCompatWeb(reg)
	registerAdminServerRestart(reg)
	registerAdminEmailTest(reg)
	registerAdminRateLimitReads(reg)
	registerAdminRateLimitWrite(reg)
	registerAdminSettingsDiscovery(reg)

	registerAdminJellyfinCompatStatus(reg)
	registerAdminJellyfinCompatSettings(reg)
	registerAdminAutoscanSources(reg)
	registerAdminAutoscanConnections(reg)
	registerAdminAutoscanAvailableSources(reg)
	registerAdminAutoscanRewrites(reg)
	registerAdminAutoscanConnectionTest(reg)
	registerAdminAutoscanConnectionCreate(reg)
	registerAdminAutoscanConnectionUpdate(reg)
	registerAdminAutoscanConnectionDelete(reg)
	registerAdminAutoscanSourceDelete(reg)
	registerAdminAutoscanSourceWrites(reg)
	registerAdminSourceWebhookLifecycle(reg)
	registerAdminAutoscanTrigger(reg)
	registerAdminAutoscanScans(reg)
	registerAdminAutoscanEvents(reg)
	registerAdminAutoscanSettingsUpdate(reg)
	registerAdminAutoscanInspection(reg)
	registerAdminTaskJobs(reg)
	registerAdminCatalogSources(reg)
	registerAdminCatalogTransfer(reg)
	registerAdminCatalogSearch(reg)
	registerAdminCatalogLiterary(reg)
	registerAdminRecommendations(reg)
	registerAdminRatingSources(reg)
	registerAdminCatalogPeople(reg)
	registerAdminCatalogTranslation(reg)
	registerAdminCatalogItemMetadata(reg)
	registerCatalogCustomTags(reg)
	registerAdminEpisodeOrder(reg)
	registerAdminCustomSeasons(reg)
	registerAdminCatalogIntro(reg)
	registerAdminCatalogMarkerHistory(reg)
	registerAdminCatalogMarkerProviders(reg)
	registerAdminCatalogMarkerContributions(reg)
	registerAdminCatalogSplit(reg)
	registerAdminCatalogMatch(reg)
	registerAdminCatalogUnmatched(reg)
	registerAdminCatalogItems(reg)
	registerAdminMetadataItems(reg)
	registerAdminCatalogImages(reg)
	registerProfileSections(reg)
	registerCatalogItems(reg)
	registerMarkers(reg)
	registerSubtitleCapabilities(reg)
	registerSubtitleAICancel(reg)
	registerSubtitleAICreate(reg)
	registerSubtitleReads(reg)
	registerViewerSubtitleDeletion(reg)
	registerSubtitleSync(reg)
	registerShuffles(reg)
	registerSubtitleSyncTargets(reg)
	registerDirectDownloads(reg)
	registerSubtitleDownloads(reg)
	registerSubtitleUploads(reg)
	registerPlayback(reg)
	registerPlaybackConnection(reg)
	registerPlaybackDelivery(reg)
	registerSubtitleFonts(reg)
	registerPlaybackBandwidthProbe(reg)
	registerProfiles(reg)
	registerProfileSet(reg)
	registerEbookAnnotations(reg)
	registerDownloadRegistry(reg)
	registerDownloadDelivery(reg)
	registerDownloadManifests(reg)
	registerDownloadSubscriptions(reg)
	registerDownloadSubscriptionMutations(reg)
	registerDownloadSubscriptionSync(reg)
	registerDownloadCreation(reg)
	registerEbookFiles(reg)
	registerEbookConfig(reg)
	registerEbookProgress(reg)
	registerProgress(reg)
	registerProgressBootstrap(reg)
	registerSettings(reg)
	registerRatings(reg)
	registerRecommendations(reg)
	registerRequests(reg)
	registerAdminRequests(reg)
	registerAdminRequestRoutes(reg)
	registerAdminRequestDiscover(reg)
	registerAdminRequestQueue(reg)
	registerAdminRequestGroups(reg)
	registerRequestLifecycle(reg, reg.deps.RequestLifecycle, reg.deps.WatchProviders)
	registerHistoryImports(reg)
	registerAdminHistoryImports(reg)
	registerAdminSubtitleInspection(reg)
	registerAdminSubtitleProviderConfiguration(reg)
	registerAdminSubtitleList(reg)
	registerAdminSubtitleMetadata(reg)
	registerAdminSubtitleBytes(reg)
	registerAdminSubtitleDelete(reg)
	registerAdminAPIKeys(reg)
	registerPersonalAPIKeys(reg)
	registerAdminDevices(reg)
	registerAdminPlaybackSessions(reg)
	registerAdminDownloadPreparations(reg)
	registerAdminDownloadStorage(reg)
	registerAdminPlaybackCommands(reg)
	registerAdminPlaybackTerminate(reg)
	registerAdminNodeSessions(reg)
	registerAdminMediaTransfers(reg)
	registerUserLibraries(reg)
	registerPolicyCapability(reg)
	registerArtwork(reg)
	registerPresetAvatars(reg)
	registerItemPosters(reg)
	registerAdminRequestPoster(reg)
	registerBranding(reg)
	registerAdminInviteCodes(reg)
	registerInvitations(reg)
	registerPasswordResets(reg)
	registerSignInLinks(reg)
	registerWebhookSync(reg)
	registerWebhookReceiver(reg)
	registerOnboarding(reg)
	registerSystem(reg)
	registerServerIdentity(reg)
	registerWatchlist(reg)
	registerWatchlistTitles(reg)
	registerWatch(reg)
	registerWatchCompanion(reg)
	registerWatchTrickplay(reg)
	registerAdminTrickplay(reg)
	registerOpenAPIDocument(reg)
	registerAPIDocs(reg)
}

// DeclaredOperations lists what the domain registrations declare, without a
// router, database or network: the same registrations GenerateOpenAPI
// documents. The migration ledger's reconcile test reads the Guarded set
// from it.
func DeclaredOperations() []Declared {
	return slices.Clone(sharedRuntimeSchemas().declared)
}

// GenerateOpenAPI renders the contract document from the registries alone:
// no database, network, credentials, optional providers or environmental
// branching reach it, and nothing in it varies between builds (no timestamps,
// hostnames, local paths, examples or server URLs). The output is
// canonical JSON: sorted object keys, two-space indentation, one trailing
// newline. cmd/apiv2-openapi writes it to contracts/api/v2/openapi.json.
func GenerateOpenAPI() ([]byte, error) {
	api := huma.NewAPI(humaConfig(), noopAdapter{})
	reg := &Registry{api: api}
	registerAll(reg)
	api.OpenAPI().Extensions = map[string]any{workerProtocolsExtension: describeWorkerProtocols(), pluginContentExtension: describePluginContent()}
	admitNullInNullableEnums(api.OpenAPI().Components.Schemas.Map())
	raw, err := api.OpenAPI().MarshalJSON()
	if err != nil {
		return nil, err
	}
	var buf bytes.Buffer
	if err := json.Indent(&buf, raw, "", "  "); err != nil {
		return nil, err
	}
	buf.WriteByte('\n')
	return buf.Bytes(), nil
}

// admitNullInNullableEnums adds null to the enum of every nullable schema in
// the components. JSON Schema applies type and enum separately, so
// ["string", "null"] with an enum of strings alone still refuses null. The
// pass runs on the document only: Huma's request validator accepts null on
// a nullable schema before it checks the enum, and leaving the registered
// enum alone keeps null out of its 422 message.
func admitNullInNullableEnums(components map[string]*huma.Schema) {
	var walk func(s *huma.Schema)
	walk = func(s *huma.Schema) {
		if s == nil {
			return
		}
		if s.Nullable && len(s.Enum) > 0 && !slices.Contains(s.Enum, nil) {
			s.Enum = append(slices.Clip(s.Enum), nil)
		}
		for _, property := range s.Properties {
			walk(property)
		}
		walk(s.Items)
		if value, ok := s.AdditionalProperties.(*huma.Schema); ok {
			walk(value)
		}
		for _, sub := range slices.Concat(s.OneOf, s.AnyOf, s.AllOf) {
			walk(sub)
		}
	}
	for _, s := range components {
		walk(s)
	}
}

// noopAdapter lets the generator register operations without a router: the
// document is a property of the registrations, not of the transport.
type noopAdapter struct{}

func (noopAdapter) Handle(*huma.Operation, func(huma.Context))   {}
func (noopAdapter) ServeHTTP(http.ResponseWriter, *http.Request) {}
