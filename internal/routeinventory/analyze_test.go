package routeinventory

import (
	"fmt"
	"go/token"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"

	"golang.org/x/tools/go/packages"
)

type loadedFixtures struct {
	fset     *token.FileSet
	routers  []*packages.Package
	packages map[string][]*packages.Package
}

// Share type checking of chi and net/http across the rejection cases. Each
// analysis still indexes and sweeps only the packages under that fixture root.
var loadFixtures = sync.OnceValues(func() (*loadedFixtures, error) {
	root, err := filepath.Abs("testdata/fixtures")
	if err != nil {
		return nil, err
	}
	fset := token.NewFileSet()
	pkgs, err := loadPackages(root, fset)
	if err != nil {
		return nil, err
	}
	fixtures := &loadedFixtures{fset: fset, packages: make(map[string][]*packages.Package)}
	for _, pkg := range pkgs {
		if pkg.PkgPath == chiImportPath || pkg.PkgPath == httpImportPath {
			fixtures.routers = append(fixtures.routers, pkg)
			continue
		}
		rel, err := filepath.Rel(root, pkg.Dir)
		if err != nil {
			return nil, err
		}
		fixture, _, ok := strings.Cut(filepath.ToSlash(rel), "/")
		if !ok || fixture == ".." {
			return nil, fmt.Errorf("package %s is outside a fixture directory", pkg.PkgPath)
		}
		dir := filepath.Join(root, fixture)
		fixtures.packages[dir] = append(fixtures.packages[dir], pkg)
	}
	return fixtures, nil
})

func analyzeLoadedFixture(t *testing.T, cfg Config) (*Inventory, error) {
	t.Helper()
	fixtures, err := loadFixtures()
	if err != nil {
		t.Fatalf("load fixture packages: %v", err)
	}
	root, err := filepath.Abs(cfg.Root)
	if err != nil {
		t.Fatal(err)
	}
	pkgs := fixtures.packages[root]
	if len(pkgs) == 0 {
		t.Fatalf("no packages for fixture %s", cfg.Root)
	}
	set, err := indexSources(root, cfg.analyzedDirs(), fixtures.fset, slices.Concat(pkgs, fixtures.routers))
	if err != nil {
		t.Fatalf("index fixture %s: %v", cfg.Root, err)
	}
	return analyzeSources(cfg, set)
}

func fixtureConfig(name string) Config {
	return Config{
		Root: filepath.Join("testdata", "fixtures", name),
		Listeners: []ListenerSpec{{
			ID:          "fixture",
			Description: "analyzer fixture",
			Dir:         "listener",
			Func:        "NewRouter",
			Constructor: "newRouter",
		}},
		AuditDirs: []string{"listener"},
	}
}

// servemuxFixtureConfig declares both halves of the root-listener shape: a chi
// listener and the http.ServeMux in front of it.
func servemuxFixtureConfig(name string) Config {
	return Config{
		Root: filepath.Join("testdata", "fixtures", name),
		Listeners: []ListenerSpec{
			{
				ID:          "api",
				Description: "analyzer fixture api listener",
				Dir:         "api",
				Func:        "NewRouter",
				Constructor: "newRouter",
			},
			{
				ID:          "root",
				Kind:        ListenerKindServeMux,
				Description: "analyzer fixture root listener",
				Dir:         "root",
				Func:        "newRootHandler",
				Constructor: "newRootMux",
				Delegates:   map[string]string{"apiRouter": "api"},
			},
		},
		AuditDirs: []string{"api", "root"},
	}
}

// rootOnlyFixtureConfig is the ServeMux half on its own, for fixtures that have
// no API listener beside it.
func rootOnlyFixtureConfig(name string) Config {
	cfg := servemuxFixtureConfig(name)
	cfg.Listeners = cfg.Listeners[1:]
	cfg.Listeners[0].Delegates = nil
	cfg.AuditDirs = []string{"root"}
	return cfg
}

func analyzeFixture(t *testing.T, name string) *Inventory {
	t.Helper()
	inv, err := Analyze(fixtureConfig(name))
	if err != nil {
		t.Fatalf("analyze %s: %v", name, err)
	}
	return inv
}

func TestAnalyzeEnumeratesConditionalAndHelperRoutes(t *testing.T) {
	inv := analyzeFixture(t, "basic")

	// Both branches of the admin `if` are present: a runtime walk of one
	// wiring could only ever show one of them.
	want := map[string]struct {
		conditions []string
		middleware []string
		origin     string
	}{
		"GET /api/v1/health": {
			conditions: nil,
			middleware: []string{"baseMiddleware"},
			origin:     "explicit",
		},
		"POST /api/v1/admin/things|enableAdmin": {
			conditions: []string{"enableAdmin"},
			middleware: []string{"baseMiddleware", "requireAdmin"},
			origin:     "explicit",
		},
		"POST /api/v1/admin/things|!(enableAdmin)": {
			conditions: []string{"!(enableAdmin)"},
			middleware: []string{"baseMiddleware"},
			origin:     "explicit",
		},
		"GET /api/v1/extras": {
			conditions: nil,
			middleware: []string{"baseMiddleware"},
			origin:     "explicit",
		},
	}

	got := map[string]Route{}
	for _, route := range inv.Routes {
		key := route.Method + " " + route.Path
		if len(route.Conditions) > 0 {
			key += "|" + strings.Join(route.Conditions, "&&")
		}
		got[key] = route
	}
	for key, expected := range want {
		route, ok := got[key]
		if !ok {
			t.Fatalf("missing route %q; inventory has %d routes", key, len(inv.Routes))
		}
		if route.MethodOrigin != expected.origin {
			t.Errorf("%s: method_origin = %q, want %q", key, route.MethodOrigin, expected.origin)
		}
		middleware := inv.MiddlewareFor(route)
		if strings.Join(middleware, ",") != strings.Join(expected.middleware, ",") {
			t.Errorf("%s: middleware = %v, want %v", key, middleware, expected.middleware)
		}
	}

	// Handle/HandleFunc registers every method; the inventory enumerates them
	// instead of hiding nine operations behind a wildcard row.
	wildcard := map[string]bool{}
	for _, route := range inv.Routes {
		if route.Path == "/api/v1/wildcard" {
			if route.MethodOrigin != "handle_all" {
				t.Errorf("wildcard route has method_origin %q", route.MethodOrigin)
			}
			wildcard[route.Method] = true
		}
	}
	if len(wildcard) != len(handleAllMethods) {
		t.Errorf("wildcard expanded to %d methods, want %d", len(wildcard), len(handleAllMethods))
	}

	for _, route := range inv.Routes {
		if route.Method != "POST" || route.Path != "/api/v1/admin/things" {
			continue
		}
		if !route.HandlerResolved {
			t.Fatalf("handler not resolved: %+v", route)
		}
		if !strings.HasSuffix(route.Handler, "listener.Handlers).Create") {
			t.Errorf("handler = %q, want the Create method identity", route.Handler)
		}
		if route.RequestKind != KindJSON {
			t.Errorf("request_kind = %q, want %q", route.RequestKind, KindJSON)
		}
		if route.ResponseMediaKind != KindJSON {
			t.Errorf("response_media_kind = %q, want %q", route.ResponseMediaKind, KindJSON)
		}
		if route.SuccessStatuses != nil || route.ErrorCodes != nil {
			t.Errorf("statuses must be explicitly absent, got %v / %v", route.SuccessStatuses, route.ErrorCodes)
		}
		return
	}
	t.Fatal("POST /api/v1/admin/things not found")
}

// TestAnalyzeRefusesHiddenRegistration is the structural guarantee: every way
// a route could be registered outside the enumerated walk has to fail the
// generator rather than quietly shrink the inventory.
func TestAnalyzeRefusesHiddenRegistration(t *testing.T) {
	cases := []struct {
		fixture string
		cfg     func(string) Config
		want    []string
	}{
		{fixture: "unreachable_helper", want: []string{"never reached from a declared listener entry point"}},
		{fixture: "escaping_router", want: []string{"cannot follow"}},
		{fixture: "loop_registration", want: []string{"does not model"}},
		{fixture: "dynamic_pattern", want: []string{"must be a string literal"}},
		{fixture: "stray_router", want: []string{"outside the inventoried listeners"}},
		// A second router in the entry point is attached somewhere the walk
		// cannot prove, so its rows would claim the wrong paths. The variants
		// below are the same defect in the binding forms a walk that matched
		// only `name := chi.NewRouter()` did not recognize.
		{fixture: "second_router", want: []string{"a second chi router is constructed"}},
		// A package-level router reaches the entry point as a value the walk
		// never bound.
		{fixture: "package_scope_router", want: []string{"was never bound by the route inventory's walk"}},
		// An entry point that hands its router out as a router lets a caller
		// keep registering after the walk is over.
		{fixture: "entry_returns_router", want: []string{"must return exactly one http.Handler"}},
		{fixture: "hidden_notfound_closure", want: []string{`router value "r" escapes`}},
		// The sealing invariant (seal.go): the entry function returns a sealed
		// type built from the unexported constructor, and nothing else reaches
		// either.
		{fixture: "seal_missing", want: []string{"does not seal its router"}},
		{fixture: "seal_ctor_called_elsewhere", want: []string{"is called outside the sealing entry function"}},
		{fixture: "exported_router_return", want: []string{"listener.Sub is exported and returns chi.Router"}},
		{fixture: "recover_structural", want: []string{"type-asserts to interface{Get(string, http.HandlerFunc)}, which is a chi router"}},
		{fixture: "recover_switch_default", want: []string{"switches on chi.Router"}},
		{fixture: "recover_reflect", want: []string{"reflect.Value.MethodByName"}},
		// An audited package may not import unsafe at all.
		{fixture: "unsafe_import", want: []string{"listener/peek.go:5: listener/peek.go imports unsafe in an audited package"}},
		// A helper pair split by build constraint registers in one build and
		// not the other; the generator refuses the audited package rather
		// than report whichever half its own build context selected.
		{fixture: "tagged_helper", want: []string{"build-constrained registration source is not analyzable", "listener/arch_"}},
		// A ServeMux built without http.NewServeMux() is a working router the
		// walk never bound: the root listener's own rows would vanish.
		{fixture: "servemux_new", cfg: rootOnlyFixtureConfig, want: []string{"built by literal or new()"}},
		{fixture: "ctor_value_package", want: []string{"is used as a function value rather than called"}},
		// Everything that would serve http.DefaultServeMux.
		{fixture: "default_servemux", want: []string{"refers to http.DefaultServeMux"}},
		{fixture: "pprof_import", want: []string{"imports net/http/pprof"}},
		{fixture: "listen_nil", want: []string{"serves a nil handler"}},
		// An exclusion covers one function, not the file it lives in.
		{
			fixture: "excluded_construct",
			cfg: func(name string) Config {
				cfg := fixtureConfig(name)
				cfg.Exclusions = []RouterExclusion{{
					File:   "compat/server.go",
					Func:   "NewCompat",
					Reason: "fixture compatibility listener",
				}}
				return cfg
			},
			want: []string{"constructed in NewSneaky outside the inventoried listeners"},
		},
	}
	for _, tc := range cases {
		t.Run(tc.fixture, func(t *testing.T) {
			build := tc.cfg
			if build == nil {
				build = fixtureConfig
			}
			cfg := build(tc.fixture)
			var inv *Inventory
			var err error
			if tc.fixture == "tagged_helper" {
				// This case exercises source loading and build constraints directly.
				inv, err = Analyze(cfg)
			} else {
				inv, err = analyzeLoadedFixture(t, cfg)
			}
			if err == nil {
				t.Fatalf("expected a failure, got an inventory with %d routes", len(inv.Routes))
			}
			for _, want := range tc.want {
				if !strings.Contains(err.Error(), want) {
					t.Errorf("error = %q, want it to mention %q", err.Error(), want)
				}
			}
		})
	}
}

func TestClassifyAuthReportsUnknownMiddleware(t *testing.T) {
	class, traits := classifyAuth([]string{"middleware.RequestID", "somethingBrandNew"})
	if class != "public" {
		t.Errorf("class = %q, want public", class)
	}
	if !contains(traits, "unclassified_middleware") {
		t.Errorf("traits = %v, want unclassified_middleware", traits)
	}

	class, traits = classifyAuth([]string{"authMiddleware.RequireAuth", "requireActingAdmin", "deps.RateLimitMW.Handler"})
	if class != "acting_admin" {
		t.Errorf("class = %q, want acting_admin", class)
	}
	for _, want := range []string{"acting_admin", "authenticated", "rate_limited"} {
		if !contains(traits, want) {
			t.Errorf("traits = %v, want %q", traits, want)
		}
	}
}

// TestReconcileExactCatchesPhantomRows covers the direction the one-way check
// cannot: for a listener with no conditional rows, a row nothing registers is
// an invention, not a surplus.
func TestReconcileExactCatchesPhantomRows(t *testing.T) {
	inv := &Inventory{Routes: []Route{
		{Listener: ListenerProxy, Method: "GET", Path: "/healthz"},
		{Listener: ListenerProxy, Method: "GET", Path: "/phantom"},
	}}
	if count := inv.ConditionalCount(ListenerProxy); count != 0 {
		t.Fatalf("conditional count = %d, want 0", count)
	}
	unledgered, unobserved := inv.ReconcileExact(ListenerProxy, []string{"GET /healthz", "GET /extra"})
	if len(unledgered) != 1 || unledgered[0] != "GET /extra" {
		t.Errorf("unledgered = %v, want the route with no row", unledgered)
	}
	if len(unobserved) != 1 || unobserved[0] != "GET /phantom" {
		t.Errorf("unobserved = %v, want the row nothing registers", unobserved)
	}

	inv.Routes = inv.Routes[:1]
	if unledgered, unobserved := inv.ReconcileExact(ListenerProxy, []string{"GET /healthz"}); len(unledgered)+len(unobserved) != 0 {
		t.Errorf("clean equality reported %v / %v", unledgered, unobserved)
	}
}

// A node_signed route says which kind of node it admits. RequireNode alone
// admits a proxy's key and a transcode node's alike, so a route with no
// RequireNodeType guard is refused unless it is one of the few listed as open
// to both, and the guard's trait comes only from the call as the router
// spells it.
func TestInventoryValidateRequiresANodeKindOnNodeSignedRoutes(t *testing.T) {
	const (
		requireNode   = "nodecontrol.RequireNode(deps.NodeKeyRegistry)"
		transcodeOnly = "nodecontrol.RequireNodeType(deps.NodeKeyRegistry, nodepool.NodeTypeTranscode)"
		proxyOnly     = "nodecontrol.RequireNodeType(deps.NodeKeyRegistry, nodepool.NodeTypeProxy)"
	)
	for _, tc := range []struct {
		name       string
		path       string
		middleware []string
		refused    bool
	}{
		{"both kinds, listed", "/api/internal/nodes/self/logs", []string{requireNode}, false},
		{"transcode only", "/api/internal/nodes/self/resolve", []string{requireNode, transcodeOnly}, false},
		{"proxy only", "/api/internal/nodes/self/proxy/authorize", []string{requireNode, proxyOnly}, false},
		{"no guard, not listed", "/api/internal/nodes/self/resolve", []string{requireNode}, true},
		{"guard through a variable", "/api/internal/nodes/self/resolve", []string{requireNode, "transcodeNodeOnly"}, true},
		{"listed and guarded", "/api/internal/nodes/self/logs", []string{requireNode, transcodeOnly}, true},
		{"both guards", "/api/internal/nodes/self/resolve", []string{requireNode, transcodeOnly, proxyOnly}, true},
	} {
		class, traits := classifyAuth(tc.middleware)
		inv := &Inventory{Routes: []Route{{Listener: ListenerAPI, Method: "POST", Path: tc.path, HandlerExpr: "h", AuthClass: class, AuthTraits: traits}}}
		if err := inv.Validate(); (err != nil) != tc.refused {
			t.Errorf("%s: Validate = %v, want refused=%v", tc.name, err, tc.refused)
		}
	}
}

func contains(haystack []string, needle string) bool {
	for _, candidate := range haystack {
		if candidate == needle {
			return true
		}
	}
	return false
}
