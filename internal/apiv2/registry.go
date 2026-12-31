package apiv2

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"reflect"
	"slices"
	"sort"
	"strconv"
	"strings"
	"sync"
	"unicode"

	"github.com/danielgtaylor/huma/v2"

	"github.com/Silo-Server/silo-server/internal/auditmutation"
	"github.com/Silo-Server/silo-server/internal/policy"
)

// Class is the authorization class an operation declares. The class selects
// which of the existing gates (internal/api/middleware) run in front of the
// handler; a handler never inspects credentials itself.
type Class string

const (
	// ClassPublic runs no gate; usable before login.
	ClassPublic Class = "public"
	// ClassAuthenticated requires a valid bearer token or API key with a
	// live session, then applies the rate limiter and the demo guard.
	ClassAuthenticated Class = "authenticated"
	// ClassProfileScoped is ClassAuthenticated plus a declared X-Profile-Id
	// that resolves, through viewer access, to a profile of the caller's
	// account that is verified (unlocked) for this request.
	ClassProfileScoped Class = "profile_scoped"
	// ClassActingAdmin is ClassAuthenticated plus the admin role; a declared
	// X-Profile-Id must be the account's primary profile, and an absent one
	// is accepted, exactly as v1's RequireActingAdmin decides.
	ClassActingAdmin Class = "acting_admin"
	// ClassPermissionGated is ClassAuthenticated plus one named permission
	// (Operation.Permission) decided by the policy engine.
	ClassPermissionGated Class = "permission_gated"
)

var classes = map[Class]bool{
	ClassPublic: true, ClassAuthenticated: true, ClassProfileScoped: true,
	ClassActingAdmin: true, ClassPermissionGated: true,
}

// metaOp is the sole key the registry stores on a Huma operation's Metadata
// map, holding a compact *operationMeta struct instead of ~20 per-key map
// entries per operation.
const metaOp = "silo.op"

// operationMeta holds the per-operation runtime declarations read by request
// middleware. Storing one typed struct under metaOp avoids ~20-entry map
// allocations per registered operation and eliminates repeated map hashing on
// the request hot path.
type operationMeta struct {
	class               Class
	permission          string
	rateLimitBucket     string
	formSchema          string
	origins             OriginDecisions
	deprecation         *Deprecation
	maxBodyBytes        int64
	queryParams         map[string]queryParam
	queryParamsReady    bool
	succeedsWithGzip    bool
	libraryScoped       bool
	demoRestricted      bool
	sameOrigin          bool
	profileOptional     bool
	householdGate       bool
	blankBodyAbsent     bool
	bodyNoMediaType     bool
	identityOnly        bool
	weakValidator       bool
	untimed             bool
	quietLog            bool
	directDownloadLink  bool
	attachSession       bool
	optionalViewerScope bool
}

func opMeta(op *huma.Operation) *operationMeta {
	if op == nil || op.Metadata == nil {
		return nil
	}
	m, _ := op.Metadata[metaOp].(*operationMeta)
	return m
}

// RetrySafety is the mutation retry-safety strategy an operation declares
// (docs/architecture/api-contract.md, "Mutation retry safety"): what keeps a
// duplicate submission, or a retry after a lost response, from doing harm.
// One value per contract bullet; the migration ledger's retry_safety field
// carries the same set and the reconcile test compares the two.
type RetrySafety string

const (
	// RetrySafetyNaturalIdempotent: repeating the same request converges on
	// one resource state without duplicating durable state or side effects,
	// regardless of HTTP method (including assignment PATCH and read-only POST).
	RetrySafetyNaturalIdempotent RetrySafety = "natural_idempotent"
	// RetrySafetyUniqueConstraint: a natural key or client-supplied resource
	// identity enforced by a database uniqueness constraint.
	RetrySafetyUniqueConstraint RetrySafety = "unique_constraint"
	// RetrySafetyDomainIdentity: a durable domain operation identity such as a
	// playback attempt, upload, job, or webhook delivery id.
	RetrySafetyDomainIdentity RetrySafety = "domain_identity"
	// RetrySafetyCoalescing: the command returns the already-active scan,
	// refresh, sync, or similar job.
	RetrySafetyCoalescing RetrySafety = "coalescing"
	// RetrySafetyDurableDispatch: durable state-gated or transactional-outbox
	// dispatch of an external side effect.
	RetrySafetyDurableDispatch RetrySafety = "durable_dispatch"
	// RetrySafetyIdempotencyKey: a generic Idempotency-Key, allowed only for an
	// operation that implements and documents its semantics. No durable
	// replay store exists yet, so Register refuses the declaration outright:
	// the store, the required header, and the replay contract land together
	// with the first operation the inventory proves needs them.
	RetrySafetyIdempotencyKey RetrySafety = "idempotency_key"
	// RetrySafetyNonRetryable: an explicitly documented exception that clients
	// never retry automatically after an uncertain response.
	RetrySafetyNonRetryable RetrySafety = "non_retryable"
)

// knownRetrySafety is the closed declaration set.
var knownRetrySafety = map[RetrySafety]bool{
	RetrySafetyNaturalIdempotent: true,
	RetrySafetyUniqueConstraint:  true,
	RetrySafetyDomainIdentity:    true,
	RetrySafetyCoalescing:        true,
	RetrySafetyDurableDispatch:   true,
	RetrySafetyIdempotencyKey:    true,
	RetrySafetyNonRetryable:      true,
}

// idempotencyKeyField is the request header the contract reserves for the
// generic strategy. It may be declared only by an operation whose
// RetrySafety is RetrySafetyIdempotencyKey.
const idempotencyKeyField = "Idempotency-Key"

// knownPermissions is the policy permission set an operation may name. It is
// the policy engine's own vocabulary: a name outside it decides nothing.
var knownPermissions = map[string]bool{
	policy.PermissionActingAdmin:      true,
	policy.PermissionMarkerEdit:       true,
	policy.PermissionMetadataCuration: true,
}

// Operation is a Huma operation plus Silo's declarations.
type Operation struct {
	huma.Operation
	// Class is required.
	Class Class
	// Permission names the policy permission a ClassPermissionGated
	// operation needs; empty otherwise. It must be one of the policy
	// engine's permissions. metadata_curation is item-scoped: its gate reads
	// the {id} path parameter, so an operation naming it must declare one.
	Permission string
	// LibraryScoped runs the permission's library gate instead of its item
	// gate, for an operation with no single target item, such as a listing.
	// The gate records the caller's library scope (for metadata_curation,
	// access.MetadataCurationScope) and the handler holds its results to it.
	LibraryScoped bool
	// DemoRestricted marks a mutation that demo mode refuses to non-admins.
	// It is refused on reads and on ClassPublic, where no gate runs.
	DemoRestricted bool
	// Origins is what a login session opened a given way may do with the
	// operation (origin_decisions.go). Every operation of class
	// authenticated, profile scoped or permission gated states a decision
	// for a session another app's key opened, reads included; the origin
	// gate enforces a refusal right after authentication. It is refused on
	// ClassPublic and ClassActingAdmin.
	Origins OriginDecisions
	// CapabilityFor, on a capability read, names the operations whose
	// action its permission answer (allowed) describes. The answer is false
	// for a session of a judged kind every one of those operations refuses;
	// documented as x-silo-capability-for.
	CapabilityFor []string
	// SameOrigin is for an operation that acts on what the request itself is
	// rather than on a credential it carries: its network identity, or a
	// server with no administrator yet. Its preflight is not granted and its
	// answers carry no CORS (cors.go), so a page on another origin can neither
	// send it JSON nor read the answer, and its gate refuses a request whose
	// Fetch Metadata names another site before any other gate, the rate
	// limiter included.
	SameOrigin bool
	// ProfileOptional, on a ClassProfileScoped operation, accepts an absent
	// X-Profile-Id: viewer access still resolves and judges a present header,
	// but the profile-required gate is not run, as on the v1 routes whose
	// group runs viewer access without RequireProfile (profiles, devices).
	// The handler then decides what an account-scoped caller may do.
	// An operation that reads or acts on catalog content also sets
	// HouseholdProfileGate; any other is listed as exempt, with its reason,
	// in TestHouseholdProfileGateCoversProfileOptionalOperations.
	ProfileOptional bool
	// HouseholdProfileGate narrows an absent X-Profile-Id on an operation
	// that serves catalog content: when any profile on the account is
	// PIN-protected or access-restricted (access.HouseholdRequiresProfile),
	// the request is refused with the missing-header validation problem
	// rather than answered at the account's own, broader limits. Accounts
	// whose profiles are all unrestricted, and API keys, keep account scope.
	// It is for a ProfileOptional ClassProfileScoped operation, or a
	// ClassPermissionGated one, whose gates also accept an absent header.
	// Capability probes, profile selection and account operations leave it
	// unset: they must work before a profile is chosen.
	HouseholdProfileGate bool
	// MaxBodyBytes lowers this operation's structured-body cap; 0 takes
	// MaxJSONBodyBytes. Set it here rather than on the embedded Huma
	// operation: Register applies the framework's off-by-one convention and
	// records the declared limit so the 413 names it.
	MaxBodyBytes int64
	// RateLimitBucket names the per-endpoint rate-limit budget the operation
	// spends (the v1 AuthEndpointHandler bucket, for example "login" or
	// "password_change"); it must match the ratelimit.auth.<bucket>.* settings
	// key. Empty on ClassPublic means no limiter runs, as on v1's unlimited
	// public routes; empty on a gated class means the generic authenticated
	// limiter. A gated class naming a bucket runs that budget in the
	// limiter's slot instead (gates.go, rateLimiter).
	RateLimitBucket string
	// Untimed counts the operation but leaves it out of the duration histogram,
	// because it lasts as long as the client takes or the server chooses to
	// wait: a body the client reads at its own pace, such as media or a file of
	// any size, or a long poll. RegisterRaw leaves out every WebSocket itself
	// and keeps timing HEAD.
	Untimed bool
	// ServiceBacked marks a handler that depends on a wired service and so
	// answers 503 dependency_unavailable when the wiring lacks it. Every
	// gated class already implies 503 (a missing gate fails closed); the
	// flag matters on ClassPublic, where only the handler can produce it.
	// The document and discovery operations answer from the build alone
	// and leave it unset.
	ServiceBacked bool
	// Guarded marks a PUT, PATCH or DELETE protected by optimistic
	// concurrency (docs/architecture/api-contract.md, "Optimistic
	// concurrency"): the input binds `header:"If-Match"` as a string, the
	// output carries `header:"ETag"`, and the handler evaluates the
	// precondition with EvaluateIfMatch after loading the resource. The
	// document gains 412 and 428, a required If-Match parameter, and the
	// ETag header on representation successes; DELETE and GuardedReceipt
	// successes omit it.
	Guarded bool
	// GuardedReceipt marks a guarded PUT or PATCH whose success body is an
	// acknowledgement, not the canonical representation. Success omits ETag;
	// precondition failures still carry the current representation's validator.
	GuardedReceipt bool
	// Conditional marks a GET or HEAD that honors If-None-Match: the input
	// binds `header:"If-None-Match"`, the output carries `header:"ETag"` and
	// an int Status so the handler can answer 304 through NotModified.
	Conditional bool
	// WeakValidator marks a Conditional read whose ETag is weak (`W/"..."`).
	// A weak tag names the representation in every content coding (RFC 9110
	// 8.8.1), so the response compresses instead of going out
	// identity-encoded. If-Match is still evaluated first, and its strong
	// comparison never passes a weak tag, so only `If-Match: *` gets past it.
	WeakValidator bool
	// CreateOnly marks a PUT with a client-selected resource ID that honors
	// `If-None-Match: *` as a create-only request: the input binds
	// `header:"If-None-Match"` as a string, the output carries
	// `header:"ETag"`, and the handler evaluates EvaluateCreateOnly against
	// the stored representation (nil when none). The document gains 412, an
	// optional If-None-Match parameter, and the ETag header on every success
	// response. Exclusive with Guarded: a guarded PUT already requires
	// If-Match and has no create path.
	CreateOnly bool
	// RetrySafety is required on every POST, PUT, PATCH and DELETE and
	// forbidden on GET and HEAD: the strategy that makes a duplicate
	// submission or a retry after a lost response safe. Documented as
	// x-silo-retry-safety.
	RetrySafety RetrySafety
	// Deprecation retires the operation through the RFC 9745 / RFC 8594
	// header flow (see Deprecation). Nil means not deprecated.
	Deprecation *Deprecation
	// BlankBodyIsAbsent, on an operation with an optional body, treats an
	// empty or whitespace-only body as no body whatever its Content-Type. It
	// is for an operation that gained an optional body after clients were
	// already calling it bodiless, so those calls keep working; only a
	// non-blank body must be application/json.
	BlankBodyIsAbsent bool
	// Audited opts a mutation outside /admin into domain audit rows: the
	// account, permission and credential actions its service records through
	// auditmutation (docs/admin-api.md, "Account and permission audit
	// details"). Every /admin operation records them already; any other
	// operation, and every v1 route, records request rows only.
	Audited bool
	// BodyMayLackMediaType accepts a body sent with no Content-Type header, for
	// a client whose HTTP stack sends none. The operation must read and decode
	// the body itself; a Content-Type that is present is still checked.
	BodyMayLackMediaType bool
}

type routeKey struct {
	method string
	path   string
}

// Registry is the deterministic registration surface. Domain files call
// Register on it at router build; nothing registers later.
type Registry struct {
	api  huma.API
	deps Dependencies
	// fromSnapshot is true while registering base routes against
	// sharedRuntimeSchemas: it skips startup validation and base-only OpenAPI
	// documentation passes (declaredResponseDescriptions,
	// documentCapabilityScope, documentConcurrencyResponses) that already ran
	// when building the snapshot and GenerateOpenAPI.
	fromSnapshot bool
	// runtimeOnly is true on the single-pass production listener path: it skips
	// startup validation and OpenAPI-only documentation metadata
	// (documentDeclaration, Extensions, Security, Errors, Summary, Description,
	// Tags, and raw OpenAPI descriptions) because production serves the
	// committed OpenAPI artifact directly.
	runtimeOnly bool

	mu                      sync.Mutex
	ops                     []Declared
	origins                 map[string]OriginDecisions
	permissionOps           map[string][]string
	sameOriginPaths         []string
	routes                  map[routeKey]struct{}
	publicCapabilitySchemas map[string]bool
}

// Declared is what the registry recorded for one operation; the runtime
// reconcile test compares it with the routes the router really serves.
type Declared struct {
	Method      string
	Path        string
	OperationID string
	Class       Class
	Guarded     bool
	Conditional bool
	CreateOnly  bool
	RetrySafety RetrySafety
	Audited     bool
}

// Declared lists every registered operation, sorted by method then path.
func (reg *Registry) Declared() []Declared {
	reg.mu.Lock()
	defer reg.mu.Unlock()
	out := append([]Declared(nil), reg.ops...)
	sort.Slice(out, func(i, j int) bool {
		if out[i].Path != out[j].Path {
			return out[i].Path < out[j].Path
		}
		return out[i].Method < out[j].Method
	})
	return out
}

// Register adds one operation. It panics on a declaration the contract
// forbids: registration runs at startup, where a panic is a build failure,
// not a request failure.
func Register[I, O any](reg *Registry, op Operation, handler func(context.Context, *I) (*O, error)) {
	if op.CapabilityFor == nil {
		op.CapabilityFor = capabilityMembers[op.OperationID+" allowed"].governs
	}
	handler = prepareCapabilityOperation(&op, handler, reg.capabilityPermitted(op.CapabilityFor))
	reg.recordOrigins(op.OperationID, op.Origins)
	reg.recordPermission(op.Permission, op.OperationID)
	if op.Audited {
		audited := handler
		handler = func(ctx context.Context, in *I) (*O, error) {
			return audited(auditmutation.WithDomainAudit(ctx), in)
		}
	}
	inType, outType := reflect.TypeFor[I](), reflect.TypeFor[O]()
	descriptions := reg.prepareOperation(&op, inType, outType)
	huma.Register(reg.api, op.Operation, handler)
	reg.documentOperation(op, outType, descriptions)
}

// prepareOperation checks and completes a declaration before Huma reads it. It
// and documentOperation are not generic because the compiler copies Register
// for every operation, and there are more than a thousand.
func (reg *Registry) prepareOperation(op *Operation, inType, outType reflect.Type) map[string]string {
	skipDocs := reg.fromSnapshot || reg.runtimeOnly
	if !skipDocs {
		validateRegistration(*op, inType, outType)
	}
	limit := op.MaxBodyBytes
	if limit == 0 {
		limit = MaxJSONBodyBytes
	}
	meta := &operationMeta{
		class:           op.Class,
		permission:      op.Permission,
		rateLimitBucket: op.RateLimitBucket,
		formSchema:      multipartFormName(inType),
		origins:         op.Origins,
		deprecation:     op.Deprecation,
		maxBodyBytes:    limit,
		libraryScoped:   op.LibraryScoped,
		demoRestricted:  op.DemoRestricted,
		sameOrigin:      op.SameOrigin,
		profileOptional: op.ProfileOptional,
		householdGate:   op.HouseholdProfileGate,
		blankBodyAbsent: op.BlankBodyIsAbsent,
		bodyNoMediaType: op.BodyMayLackMediaType,
		identityOnly:    op.GuardedReceipt || (declaresHeader(outType, etagField) && !op.WeakValidator),
		weakValidator:   op.WeakValidator,
		untimed:         op.Untimed,
	}
	if op.Metadata != nil {
		meta.directDownloadLink, _ = op.Metadata[metaDirectDownloadLink].(bool)
		meta.attachSession, _ = op.Metadata[metaAttachSession].(bool)
		meta.optionalViewerScope, _ = op.Metadata[metaOptionalViewerScope].(bool)
	}
	op.Metadata = map[string]any{metaOp: meta}
	if reg.runtimeOnly {
		op.Summary = ""
		op.Description = ""
		op.Tags = nil
		op.Extensions = nil
		op.Security = nil
		op.Errors = nil
	} else {
		recordOriginDecisions(op)
		documentDeclaration(op, inType)
	}
	// Huma reads through a LimitReader and reports "too large" when the count
	// reaches the limit, so a body of exactly N bytes needs N+1. Every limit
	// goes through this translation, the default and an override alike.
	op.Operation.MaxBodyBytes = limit + 1
	if op.BodyReadTimeout == 0 {
		op.BodyReadTimeout = BodyReadTimeout
		if reg.deps.bodyReadTimeout > 0 {
			op.BodyReadTimeout = reg.deps.bodyReadTimeout
		}
	}
	reg.recordDeclared(Declared{Method: op.Method, Path: op.Path, OperationID: op.OperationID, Class: op.Class,
		Guarded: op.Guarded, Conditional: op.Conditional, CreateOnly: op.CreateOnly, RetrySafety: op.RetrySafety, Audited: op.Audited})
	if op.SameOrigin {
		reg.mu.Lock()
		reg.sameOriginPaths = append(reg.sameOriginPaths, op.Path)
		reg.mu.Unlock()
	}
	// Huma's defineErrors rewrites every status in Errors with the bare
	// http.StatusText, and the registration's Responses map is shared with
	// the copy it rewrites, so the declared descriptions are read first and
	// restored after.
	var descriptions map[string]string
	if !skipDocs {
		descriptions = declaredResponseDescriptions(*op)
	}
	return descriptions
}

// documentOperation completes the OpenAPI document after Huma registered op.
func (reg *Registry) documentOperation(op Operation, outType reflect.Type, descriptions map[string]string) {
	if !reg.fromSnapshot && !reg.runtimeOnly {
		documentCapabilityScope(reg, op, outType)
		documentDeclaredResponseDescriptions(reg.api.OpenAPI(), op, descriptions)
		documentConcurrencyResponses(reg.api.OpenAPI(), op)
	}
}

// releaseRegistrationState drops fields only needed while building the router
// so handlers capturing *Registry (for deps, origins and permissionOps) do not
// pin the Huma API, route tables or OpenAPI scratch state on the idle heap.
func (reg *Registry) releaseRegistrationState() {
	reg.mu.Lock()
	reg.api = nil
	reg.ops = nil
	reg.routes = nil
	reg.sameOriginPaths = nil
	reg.publicCapabilitySchemas = nil
	reg.mu.Unlock()
}

func validateRegistration(op Operation, inType, outType reflect.Type) {
	if err := checkOperation(op); err != nil {
		panic(fmt.Sprintf("apiv2: %s: %v", op.OperationID, err))
	}
	if err := checkInput(inType); err != nil {
		panic(fmt.Sprintf("apiv2: %s: %v", op.OperationID, err))
	}
	if err := checkEnums(outType); err != nil {
		panic(fmt.Sprintf("apiv2: %s: %v", op.OperationID, err))
	}
	if err := checkConcurrencyShape(op, inType, outType); err != nil {
		panic(fmt.Sprintf("apiv2: %s: %v", op.OperationID, err))
	}
}

func (reg *Registry) recordDeclared(d Declared) {
	reg.mu.Lock()
	defer reg.mu.Unlock()
	reg.ops = append(reg.ops, d)
	if reg.routes == nil {
		reg.routes = make(map[routeKey]struct{}, 256)
	}
	reg.routes[routeKey{method: d.Method, path: d.Path}] = struct{}{}
}

func (reg *Registry) hasDeclaredRoute(method, path string) bool {
	reg.mu.Lock()
	defer reg.mu.Unlock()
	_, ok := reg.routes[routeKey{method: method, path: path}]
	return ok
}

// multipartFormName returns the form type name of an input whose RawBody is
// a huma.MultipartFormFiles[T], else "".
func multipartFormName(t reflect.Type) string {
	if t == nil || t.Kind() != reflect.Struct {
		return ""
	}
	f, ok := t.FieldByName("RawBody")
	if !ok || !strings.HasPrefix(f.Type.Name(), "MultipartFormFiles[") {
		return ""
	}
	data, ok := f.Type.FieldByName("data")
	if !ok {
		return ""
	}
	return data.Type.Elem().Name()
}

func checkOperation(op Operation) error {
	if op.OperationID == "" || !isLowerCamel(op.OperationID) {
		return fmt.Errorf("operation id %q must be lowerCamelCase", op.OperationID)
	}
	if len(op.Tags) != 1 || op.Tags[0] != strings.ToLower(op.Tags[0]) {
		return fmt.Errorf("exactly one lowercase domain tag is required, got %v", op.Tags)
	}
	if !strings.HasPrefix(op.Path, Prefix+"/") {
		return fmt.Errorf("path %q must start with %s/", op.Path, Prefix)
	}
	if op.Audited && (!isMutatingMethod(op.Method) || strings.HasPrefix(op.Path, Prefix+"/admin/")) {
		return fmt.Errorf("audited operations are mutations outside %s/admin, which records domain actions already", Prefix)
	}
	if strings.HasSuffix(op.Path, "/") {
		return fmt.Errorf("path %q must not end with a slash", op.Path)
	}
	if !classes[op.Class] {
		return fmt.Errorf("unknown operation class %q", op.Class)
	}
	if (op.Class == ClassPermissionGated) != (op.Permission != "") {
		return fmt.Errorf("permission %q must be set exactly when the class is %s", op.Permission, ClassPermissionGated)
	}
	if op.Permission != "" && !knownPermissions[op.Permission] {
		return fmt.Errorf("permission %q is not a policy permission; a name the policy engine does not know decides nothing", op.Permission)
	}
	if op.LibraryScoped && op.Permission != policy.PermissionMetadataCuration {
		return fmt.Errorf("library scope is only defined for permission %s", policy.PermissionMetadataCuration)
	}
	if op.Permission == policy.PermissionMetadataCuration && !op.LibraryScoped && !declaresPathParam(op.Path, "id") {
		return fmt.Errorf("permission %s is item scoped and its gate reads the {id} path parameter, "+
			"but path %q declares none", policy.PermissionMetadataCuration, op.Path)
	}
	if op.DemoRestricted && op.Class == ClassPublic {
		return fmt.Errorf("demo restriction is inert on class %s: no gate runs in front of a public operation", ClassPublic)
	}
	if op.DemoRestricted && !isMutatingMethod(op.Method) {
		return fmt.Errorf("demo restriction is inert on %s: only mutations are restricted", op.Method)
	}
	if err := checkOriginDecisions(op); err != nil {
		return err
	}
	if op.ProfileOptional && op.Class != ClassProfileScoped {
		return fmt.Errorf("profile optional is only meaningful on class %s", ClassProfileScoped)
	}
	if op.HouseholdProfileGate && op.Class != ClassPermissionGated && (op.Class != ClassProfileScoped || !op.ProfileOptional) {
		return fmt.Errorf("household profile gate narrows an absent X-Profile-Id; it needs a profile-optional %s or a %s operation", ClassProfileScoped, ClassPermissionGated)
	}
	if op.MaxBodyBytes < 0 {
		return fmt.Errorf("max body bytes %d must not be negative", op.MaxBodyBytes)
	}
	if op.Operation.MaxBodyBytes != 0 {
		return fmt.Errorf("set apiv2.Operation.MaxBodyBytes, not the embedded Huma field: Register owns the limit translation")
	}
	if op.Guarded && op.Method != http.MethodPut && op.Method != http.MethodPatch && op.Method != http.MethodDelete {
		return fmt.Errorf("guarded is for PUT, PATCH and DELETE; %s has no If-Match precondition to guard", op.Method)
	}
	if op.GuardedReceipt && (!op.Guarded || (op.Method != http.MethodPut && op.Method != http.MethodPatch)) {
		return fmt.Errorf("guarded receipt requires a guarded PUT or PATCH")
	}
	if op.Conditional && op.Method != http.MethodGet && op.Method != http.MethodHead {
		return fmt.Errorf("conditional is for GET and HEAD; %s has no If-None-Match read to answer 304", op.Method)
	}
	if op.WeakValidator && !op.Conditional {
		return errors.New("weak validator is for conditional reads; guarded and create-only writes need a strong ETag")
	}
	if op.CreateOnly && op.Method != http.MethodPut {
		return fmt.Errorf("create-only is for PUT with a client-selected id; %s has no If-None-Match: * create to refuse", op.Method)
	}
	if op.CreateOnly && op.Guarded {
		return fmt.Errorf("create-only and guarded are exclusive: a guarded PUT requires If-Match and has no create path")
	}
	switch {
	case isMutatingMethod(op.Method) && op.RetrySafety == "":
		return fmt.Errorf("retry safety is required on %s: declare how a duplicate submission or a retry after a lost response stays safe", op.Method)
	case isMutatingMethod(op.Method) && !knownRetrySafety[op.RetrySafety]:
		return fmt.Errorf("unknown retry safety %q", op.RetrySafety)
	case op.RetrySafety == RetrySafetyIdempotencyKey:
		return fmt.Errorf("retry safety %s is not implementable yet: no durable replay store exists, so the declaration would advertise a guarantee the server cannot keep", RetrySafetyIdempotencyKey)
	case !isMutatingMethod(op.Method) && op.RetrySafety != "":
		return fmt.Errorf("retry safety is for POST, PUT, PATCH and DELETE; %s has no durable effect to classify", op.Method)
	}
	if op.Deprecated && op.Deprecation == nil {
		return fmt.Errorf("set apiv2.Operation.Deprecation, not the embedded Huma Deprecated flag: the declaration carries the headers and the document")
	}
	if err := op.Deprecation.validate(); err != nil {
		return err
	}
	return nil
}

// isMutatingMethod reports whether a method carries a durable effect the
// contract classifies for retry safety.
func isMutatingMethod(method string) bool {
	switch method {
	case http.MethodPost, http.MethodPut, http.MethodPatch, http.MethodDelete:
		return true
	}
	return false
}

// checkConcurrencyShape requires the transport fields a guarded,
// conditional or create-only declaration relies on: the precondition header
// as a string on the input, ETag as a string on the output, and for a
// conditional read an int Status so the handler can answer 304.
func checkConcurrencyShape(op Operation, in, out reflect.Type) error {
	if op.CreateOnly {
		if !declaresHeaderString(in, ifNoneMatchField) {
			return fmt.Errorf("create-only: input must declare a string field with `header:\"%s\"`", ifNoneMatchField)
		}
		if !declaresHeaderString(in, ifMatchField) {
			// RFC 9110 13.2.2 evaluates If-Match first; an input that does
			// not bind it would let Huma drop a stale tag and the write
			// proceed instead of answering 412.
			return fmt.Errorf("create-only: input must declare a string field with `header:\"%s\"` so it is evaluated before If-None-Match", ifMatchField)
		}
		if !declaresHeaderString(out, etagField) {
			return fmt.Errorf("create-only: output must declare a string field with `header:\"%s\"`", etagField)
		}
	}
	if op.Guarded {
		if !declaresHeaderString(in, ifMatchField) {
			return fmt.Errorf("guarded: input must declare a string field with `header:\"%s\"`", ifMatchField)
		}
		if !declaresHeaderString(in, ifNoneMatchField) {
			// RFC 9110 13.2.2 evaluates If-None-Match after If-Match on a
			// mutation; an input that does not bind it would let Huma drop
			// the field and the handler apply a write the client forbade.
			// It is an entity-tag list the RFC parser reads, so a typed
			// binding is refused too.
			return fmt.Errorf("guarded: input must declare a string field with `header:\"%s\"` so the second precondition is evaluated after If-Match", ifNoneMatchField)
		}
		if op.Method == http.MethodDelete {
			// The deleted representation has no validator: a guarded DELETE
			// answers a bodyless 204 and nothing else, so the output must
			// declare no ETag, no body, and no Status that could turn it
			// into a representation-bearing success the document would
			// decorate with a header the handler cannot send.
			if declaresHeader(out, etagField) {
				return fmt.Errorf("guarded delete: output must not declare `header:\"%s\"`; a 204 has no representation to validate", etagField)
			}
			if declaresBody(out) {
				return fmt.Errorf("guarded delete: output must be bodyless; the deleted representation is not returned")
			}
			if _, ok := out.FieldByName("Status"); ok {
				return fmt.Errorf("guarded delete: output must not declare Status; the only success is 204")
			}
			if op.DefaultStatus != 0 && op.DefaultStatus != http.StatusNoContent {
				// Huma derives the success status from DefaultStatus when
				// the output has no Status field; anything but 204 would be
				// a representation-bearing success without a validator.
				return fmt.Errorf("guarded delete: DefaultStatus must be unset or 204, not %d", op.DefaultStatus)
			}
			for status := range op.Responses {
				// A hand-declared 2xx other than 204, including the OpenAPI
				// range key "2XX", survives into the document, where the
				// concurrency decoration would add an ETag the bodyless
				// handler can never send.
				if strings.EqualFold(status, "2XX") {
					return fmt.Errorf("guarded delete: Responses declares the 2XX range, but the only success is 204")
				}
				code, err := strconv.Atoi(status)
				if err != nil {
					continue
				}
				if code >= 200 && code < 300 && code != http.StatusNoContent {
					return fmt.Errorf("guarded delete: Responses declares %s, but the only success is 204", status)
				}
				if code == http.StatusNoContent {
					// A hand-declared 204 may add a description, but no
					// representation and no validator: the runtime sends
					// neither.
					resp := op.Responses[status]
					if resp != nil && len(resp.Content) > 0 {
						return fmt.Errorf("guarded delete: Responses[\"204\"] declares content, but the 204 is bodyless")
					}
					if resp != nil {
						for name := range resp.Headers {
							if strings.EqualFold(name, etagField) {
								return fmt.Errorf("guarded delete: Responses[\"204\"] declares an ETag header, but a deleted representation has no validator")
							}
						}
					}
				}
			}
		} else if op.GuardedReceipt {
			if declaresHeader(out, etagField) || !declaresBody(out) {
				return fmt.Errorf("guarded receipt: output must declare a body without an ETag header")
			}
		} else if !declaresHeaderString(out, etagField) {
			return fmt.Errorf("guarded: output must declare a string field with `header:\"%s\"`", etagField)
		}
	}
	if op.Conditional {
		if !declaresHeaderString(in, ifNoneMatchField) {
			return fmt.Errorf("conditional: input must declare a string field with `header:\"%s\"`", ifNoneMatchField)
		}
		if !declaresHeaderString(in, ifMatchField) {
			// A stale If-Match on a read is 412 before If-None-Match is
			// looked at; an input that does not bind it would answer 200
			// or 304 instead.
			return fmt.Errorf("conditional: input must declare a string field with `header:\"%s\"` so it is evaluated before If-None-Match", ifMatchField)
		}
		if !declaresHeaderString(out, etagField) {
			return fmt.Errorf("conditional: output must declare a string field with `header:\"%s\"`", etagField)
		}
		if f, ok := out.FieldByName("Status"); !ok || !f.IsExported() || f.Type.Kind() != reflect.Int || len(f.Index) != 1 {
			return fmt.Errorf("conditional: output must declare a direct, exported int Status field so the handler can answer 304")
		}
	}
	return nil
}

// declaresHeader reports whether struct type t has a direct, exported field
// bound to the named header, of any type.
func declaresHeader(t reflect.Type, name string) bool {
	if t == nil || t.Kind() != reflect.Struct {
		return false
	}
	for i := 0; i < t.NumField(); i++ {
		f := t.Field(i)
		if f.Anonymous || !f.IsExported() {
			continue
		}
		if strings.EqualFold(f.Tag.Get("header"), name) {
			// Any spelling counts here: this is the "must not declare" and
			// "binds but not as a string" side, which wants to catch every
			// variant.
			return true
		}
	}
	return false
}

// declaresHeaderString reports whether struct type t has a direct, exported
// string field bound to the named header, compared case-insensitively as
// HTTP header names are. Only direct exported fields count: Huma ignores
// embedded structs and cannot bind or write an unexported field, so a header
// declared either way never reaches the wire.
func declaresHeaderString(t reflect.Type, name string) bool {
	if t == nil || t.Kind() != reflect.Struct {
		return false
	}
	// Exactly one direct exported field may bind the header, it must be a
	// string, and its tag must be spelled canonically: a second binding of
	// another type would satisfy a "some string field" check while
	// NotModified's SetString panics on it and Huma writes whichever it
	// visits last; a case-variant spelling would survive into the response
	// header map under that spelling, so the document's exact-key merge
	// would add a second, case-equivalent OpenAPI header.
	matches := 0
	for i := 0; i < t.NumField(); i++ {
		f := t.Field(i)
		if f.Anonymous || !f.IsExported() || !strings.EqualFold(f.Tag.Get("header"), name) {
			continue
		}
		if f.Type.Kind() != reflect.String || f.Tag.Get("header") != name {
			return false
		}
		if bindsBeforeHandler(f) {
			// A Huma binding tag would decide the field before the handler
			// runs: default:"*" turns an absent If-Match into an overwrite
			// instead of the documented 428, required:"true" answers a
			// framework 422 in place of it, and a validation tag could
			// reject a well-formed entity-tag list. The handler is the only
			// source of 428/412.
			return false
		}
		matches++
	}
	return matches == 1
}

// preconditionBindingTags are the Huma binding and validation tags that act
// on a header value before the handler sees it.
var preconditionBindingTags = []string{"default", codeRequired, "enum", "pattern", "minLength", "maxLength", "format"}

// bindsBeforeHandler reports whether a header field carries one of
// preconditionBindingTags.
func bindsBeforeHandler(f reflect.StructField) bool {
	for _, tag := range preconditionBindingTags {
		if _, ok := f.Tag.Lookup(tag); ok {
			return true
		}
	}
	return false
}

// declaresPathParam reports whether a route path declares {name} as one whole
// segment.
func declaresPathParam(path, name string) bool {
	for _, segment := range strings.Split(path, "/") {
		if segment == "{"+name+"}" {
			return true
		}
	}
	return false
}

func isLowerCamel(s string) bool {
	if s == "" || !unicode.IsLower(rune(s[0])) {
		return false
	}
	for _, r := range s {
		if !unicode.IsLetter(r) && !unicode.IsDigit(r) {
			return false
		}
	}
	return true
}

// checkInput enforces the query-parameter rules that Huma leaves to the
// caller: a slice query parameter carries explicit `explode` so it is read
// from repeated keys, never split on commas; and request enums are lowercase.
func checkInput(t reflect.Type) error {
	if t == nil || t.Kind() != reflect.Struct {
		return nil
	}
	for i := 0; i < t.NumField(); i++ {
		f := t.Field(i)
		if f.Anonymous && f.Type.Kind() == reflect.Struct {
			if err := checkInput(f.Type); err != nil {
				return err
			}
			continue
		}
		if q := f.Tag.Get("query"); q != "" && f.Type.Kind() == reflect.Slice {
			parts := strings.Split(q, ",")
			explode := false
			for _, p := range parts[1:] {
				if p == "explode" {
					explode = true
				}
			}
			if !explode {
				return fmt.Errorf("slice query parameter %q must declare explode (repeated keys)", parts[0])
			}
		}
	}
	return checkEnums(t)
}

// checkEnums walks a transport type and requires every `enum` tag value to be
// lowercase (docs/architecture/api-contract.md, "Wire data representation").
func checkEnums(t reflect.Type) error {
	seen := map[reflect.Type]bool{}
	var walk func(t reflect.Type) error
	walk = func(t reflect.Type) error {
		for t.Kind() == reflect.Pointer || t.Kind() == reflect.Slice || t.Kind() == reflect.Array || t.Kind() == reflect.Map {
			t = t.Elem()
		}
		if t.Kind() != reflect.Struct || seen[t] {
			return nil
		}
		seen[t] = true
		for i := 0; i < t.NumField(); i++ {
			f := t.Field(i)
			if e := f.Tag.Get("enum"); e != "" && e != strings.ToLower(e) {
				return fmt.Errorf("enum on %s.%s must be lowercase: %q", t.Name(), f.Name, e)
			}
			if err := walk(f.Type); err != nil {
				return err
			}
		}
		return nil
	}
	if t == nil {
		return nil
	}
	return walk(t)
}

// methodOrder is the order the Allow header lists methods in: safe first,
// then mutations, so the field reads the same for every path.
var methodOrder = []string{
	http.MethodGet, http.MethodHead, http.MethodPost, http.MethodPut,
	http.MethodPatch, http.MethodDelete, http.MethodOptions,
}

// AllowedMethods lists the methods declared for the operation path that
// matches a concrete request path, in methodOrder. It is the source of the
// Allow header on a 405.
func (reg *Registry) AllowedMethods(path string) []string {
	found := map[string]bool{}
	for _, d := range reg.Declared() {
		if pathMatches(d.Path, path) {
			found[d.Method] = true
		}
	}
	return orderedMethods(found)
}

func orderedMethods(found map[string]bool) []string {
	out := make([]string, 0, len(found))
	for _, m := range methodOrder {
		if found[m] {
			out = append(out, m)
			delete(found, m)
		}
	}
	rest := make([]string, 0, len(found))
	for m := range found {
		rest = append(rest, m)
	}
	sort.Strings(rest)
	return append(out, rest...)
}

type pathMethods struct {
	pattern string
	methods []string
}

// allowedMethodsTable answers 405 Allow headers without capturing *Registry or
// retaining every Declared operation struct.
type allowedMethodsTable struct {
	exact    map[string][]string
	patterns []pathMethods
}

func newAllowedMethodsTable(declared []Declared) *allowedMethodsTable {
	byPath := make(map[string]map[string]bool, len(declared))
	for _, d := range declared {
		p := strings.TrimSuffix(d.Path, "/")
		methods := byPath[p]
		if methods == nil {
			methods = make(map[string]bool, 2)
			byPath[p] = methods
		}
		methods[d.Method] = true
	}
	t := &allowedMethodsTable{exact: make(map[string][]string)}
	for p, methods := range byPath {
		ordered := orderedMethods(methods)
		if strings.Contains(p, "{") {
			t.patterns = append(t.patterns, pathMethods{pattern: p, methods: ordered})
		} else {
			t.exact[p] = ordered
		}
	}
	return t
}

func (t *allowedMethodsTable) allowed(path string) []string {
	normalized := strings.TrimSuffix(path, "/")
	exact := t.exact[normalized]
	var matched []string
	var found map[string]bool
	for _, pm := range t.patterns {
		if !pathMatches(pm.pattern, normalized) {
			continue
		}
		if len(exact) == 0 && len(matched) == 0 && found == nil {
			matched = pm.methods
			continue
		}
		if found == nil {
			found = make(map[string]bool, len(exact)+len(matched)+len(pm.methods))
			for _, m := range exact {
				found[m] = true
			}
			for _, m := range matched {
				found[m] = true
			}
		}
		for _, m := range pm.methods {
			found[m] = true
		}
	}
	if found != nil {
		return orderedMethods(found)
	}
	if len(matched) > 0 {
		return matched
	}
	return exact
}

func (t *allowedMethodsTable) methodNotAllowed(w http.ResponseWriter, r *http.Request) {
	p := NewProblem(TypeMethodNotAllowed, "The method is not supported at this path.")
	methods := t.allowed(r.URL.Path)
	if len(methods) == 0 {
		methods = pluginContentAllowedMethods(r.URL.Path)
	}
	if allow := strings.Join(methods, ", "); allow != "" {
		p = p.WithHeader("Allow", allow)
	}
	writeProblem(w, r, p)
}

func matchesAnyPath(patterns []string, path string) bool {
	for _, pattern := range patterns {
		if pathMatches(pattern, path) {
			return true
		}
	}
	return false
}

func (reg *Registry) snapshotSameOriginPaths() []string {
	reg.mu.Lock()
	defer reg.mu.Unlock()
	return slices.Clone(reg.sameOriginPaths)
}

// pathMatches reports whether a concrete request path is an instance of a
// declared operation path. A {name} segment matches one non-empty segment;
// v2 declares no wildcards, so nothing else is variable.
func pathMatches(pattern, path string) bool {
	ps := strings.Split(strings.TrimSuffix(pattern, "/"), "/")
	rs := strings.Split(strings.TrimSuffix(path, "/"), "/")
	if len(ps) != len(rs) {
		return false
	}
	for i, seg := range ps {
		if strings.HasPrefix(seg, "{") && strings.HasSuffix(seg, "}") {
			if rs[i] == "" {
				return false
			}
			continue
		}
		if seg != rs[i] {
			return false
		}
	}
	return true
}
