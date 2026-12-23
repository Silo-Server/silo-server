package policy

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"
)

func TestCompileCheckRejectsForbiddenBuiltins(t *testing.T) {
	tests := []struct {
		name   string
		source string
	}{
		{
			name: "http_send",
			source: `package silo_custom.scope

import rego.v1

override(base, _) := base if {
	resp := http.send({"method": "get", "url": "https://example.test"})
	resp.status_code >= 100
}`,
		},
		{
			name: "opa_runtime",
			source: `package silo_custom.scope

import rego.v1

override(base, _) := base if {
	runtime := opa.runtime()
	object.get(runtime, "version", "") == ""
}`,
		},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			err := CompileCheck(context.Background(), "scope", test.source)
			if !errors.Is(err, ErrCompileFailed) {
				t.Fatalf("CompileCheck() error = %v, want ErrCompileFailed", err)
			}
		})
	}
}

func TestEngineReloadRejectsInvalidCustomSource(t *testing.T) {
	ctx := context.Background()
	engine, err := NewEngineWithCustom(ctx, map[string]ActiveSource{
		"scope": {DocumentID: 1, VersionID: 1, Source: tighteningScopeOverrideSource()},
	}, WithRevision(7))
	if err != nil {
		t.Fatalf("NewEngineWithCustom() error: %v", err)
	}

	err = engine.Reload(ctx, map[string]ActiveSource{
		"scope": {
			DocumentID: 1,
			VersionID:  2,
			Source: `package silo_custom.scope

import rego.v1

override(base, _) := base if {`,
		},
	}, 8)
	if err == nil {
		t.Fatal("Reload() error = nil, want compile failure for the invalid custom source")
	}
	if !strings.Contains(err.Error(), `domain "scope"`) || !strings.Contains(err.Error(), "document 1") {
		t.Fatalf("Reload() error = %v, want domain and document identified", err)
	}

	// The last known-good bundle must keep serving: revision unchanged and the
	// previous tightening override still applied.
	if got := engine.Revision(); got != 7 {
		t.Fatalf("Revision() after failed reload = %d, want 7", got)
	}
	pdp := NewPDP(engine)
	decision, _, err := pdp.ResolveViewerScope(ctx, ScopeInput{
		SchemaVersion:        1,
		UserID:               42,
		SessionID:            "sess-1",
		AccountRestricted:    false,
		AccessPolicyRevision: 9,
		ProfileVerified:      true,
		RequestTime:          "2026-07-02T12:00:00Z",
	})
	if err != nil {
		t.Fatalf("ResolveViewerScope() error: %v", err)
	}
	if decision.Unrestricted {
		t.Fatalf("Unrestricted = true after failed reload, want last known-good tightened decision: %#v", decision)
	}
}

// A reload must stop answering from decisions the previous bundle made, even
// when it loads the same generation.
func TestEngineReloadForgetsRememberedDecisions(t *testing.T) {
	ctx := context.Background()
	engine, err := NewEngine(ctx, WithRevision(7), WithEvalTimeout(time.Minute))
	if err != nil {
		t.Fatalf("NewEngine() error: %v", err)
	}
	pdp := NewPDP(engine)
	input := ScopeInput{
		SchemaVersion:        1,
		UserID:               42,
		SessionID:            "sess-1",
		AccessPolicyRevision: 9,
		ProfileVerified:      true,
		RequestTime:          "2026-07-02T12:00:00Z",
	}
	for range 2 {
		decision, _, err := pdp.ResolveViewerScope(ctx, input)
		if err != nil {
			t.Fatalf("ResolveViewerScope() error: %v", err)
		}
		if !decision.Unrestricted {
			t.Fatalf("Unrestricted = false, want vendor-only unrestricted decision: %#v", decision)
		}
	}

	if err := engine.Reload(ctx, map[string]ActiveSource{
		"scope": {DocumentID: 1, VersionID: 1, Source: tighteningScopeOverrideSource()},
	}, 7); err != nil {
		t.Fatalf("Reload() error: %v", err)
	}
	decision, _, err := pdp.ResolveViewerScope(ctx, input)
	if err != nil {
		t.Fatalf("ResolveViewerScope() after reload error: %v", err)
	}
	if decision.Unrestricted {
		t.Fatalf("Unrestricted = true after reload, want the tightening override applied: %#v", decision)
	}
}

// Requests seconds apart share a memo entry only while no rule can read
// request_time; once a loaded policy reads it, each request time is decided
// on its own.
func TestEngineMemoKeysOnRequestTimeWhenPolicyReadsIt(t *testing.T) {
	ctx := context.Background()
	engine, err := NewEngine(ctx, WithEvalTimeout(time.Minute))
	if err != nil {
		t.Fatalf("NewEngine() error: %v", err)
	}
	pdp := NewPDP(engine)
	early := ScopeInput{SchemaVersion: 1, UserID: 42, SessionID: "sess-1", ProfileVerified: true, RequestTime: "2026-07-02T12:00:00Z"}
	late := early
	late.RequestTime = "2026-07-02T12:00:01Z"
	unrestricted := func(input ScopeInput) bool {
		t.Helper()
		decision, _, err := pdp.ResolveViewerScope(ctx, input)
		if err != nil {
			t.Fatalf("ResolveViewerScope() error: %v", err)
		}
		return decision.Unrestricted
	}

	if !unrestricted(early) || !unrestricted(late) {
		t.Fatal("vendor bundle restricted a viewer with no limits")
	}
	if n := len(engine.memo.entries); n != 1 {
		t.Fatalf("vendor bundle remembered %d entries for two request times, want 1", n)
	}

	if err := engine.Reload(ctx, map[string]ActiveSource{"scope": {DocumentID: 1, VersionID: 1, Source: `package silo_custom.scope

import rego.v1

override(_, _) := {"unrestricted": false, "allowed_library_ids": [2]} if {
	input.request_time == "2026-07-02T12:00:01Z"
}`}}, 1); err != nil {
		t.Fatalf("Reload() error: %v", err)
	}
	if !unrestricted(early) {
		t.Fatal("early request restricted, want the override to skip it")
	}
	if unrestricted(late) {
		t.Fatal("late request answered from the early one, want the override that reads request_time applied")
	}
}

func TestUnreadRequestFieldsFollowInputThroughPolicy(t *testing.T) {
	allUnread := unreadRequestFields{requestTime: true, deviceID: true, clientIP: true}
	tests := []struct {
		name   string
		domain string
		rules  string
		want   unreadRequestFields
	}{
		{name: "vendor only", want: allUnread},
		{
			name:   "input reference",
			domain: DomainScope,
			rules:  `override(_, _) := {} if input.request_time == "x"`,
			want:   unreadRequestFields{deviceID: true, clientIP: true},
		},
		{
			name:   "override parameter",
			domain: DomainAction,
			rules:  `override(_, i) := {} if i.client_ip == "192.0.2.1"`,
			want:   unreadRequestFields{requestTime: true, deviceID: true},
		},
		{
			name:   "helper function and object.get",
			domain: DomainPermission,
			rules: `override(_, i) := {} if from_tv(i)

from_tv(x) if object.get(x, "device_id", "") == "tv"`,
			want: unreadRequestFields{requestTime: true, clientIP: true},
		},
		{
			name:   "dynamic key",
			domain: DomainScope,
			rules: `override(_, i) := {} if {
	some key in ["device", "client"]
	i[concat("_", [key, "id"])] == "x"
}`,
		},
		{
			name:   "returned document",
			domain: DomainScope,
			rules: `override(_, i) := {} if same(i).request_time == "x"

same(x) := x`,
		},
		{
			name:   "with modifier",
			domain: DomainScope,
			rules: `override(_, _) := {} if probe with input.profile_id as "x"

probe if input.profile_id == "x"`,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			modules, err := vendorModules(false)
			if err != nil {
				t.Fatalf("vendorModules() error: %v", err)
			}
			if tt.domain != "" {
				source := "package silo_custom." + tt.domain + "\n\nimport rego.v1\n\n" + tt.rules
				// A source that fails to compile would read as "every field".
				if err := CompileCheck(context.Background(), tt.domain, source); err != nil {
					t.Fatalf("CompileCheck() error: %v", err)
				}
				modules = append(modules, ModuleSource{Path: customModulePath(tt.domain), Source: source})
			}
			if got := unreadRequestFieldsOf(modules); got != tt.want {
				t.Fatalf("unreadRequestFieldsOf() = %+v, want %+v", got, tt.want)
			}
		})
	}
}

func TestEvaluateTimeoutFailsClosed(t *testing.T) {
	engine, err := newEngineFromModules(context.Background(), time.Nanosecond, []ModuleSource{{
		Path: "slow.rego",
		Source: `package silo.slow

import rego.v1

decision := count([x |
	some i in numbers.range(1, 10000)
	some j in numbers.range(1, 10000)
	x := i + j
])`,
	}}, map[DecisionName]string{
		"slow.decision": "data.silo.slow.decision",
	})
	if err != nil {
		t.Fatalf("compile slow policy: %v", err)
	}

	var out int
	_, err = engine.Evaluate(context.Background(), "slow.decision", map[string]any{}, &out)
	if !errors.Is(err, ErrPolicyEvalFailed) {
		t.Fatalf("Evaluate() error = %v, want ErrPolicyEvalFailed", err)
	}
	// Timeouts stay fail-closed but carry the distinct sentinel and counter so
	// a slow policy is attributable, not just a generic eval failure.
	if !errors.Is(err, ErrPolicyEvalTimeout) {
		t.Fatalf("Evaluate() error = %v, want ErrPolicyEvalTimeout to match", err)
	}
	if got := engine.EvalTimeouts(); got != 1 {
		t.Fatalf("EvalTimeouts() = %d, want 1", got)
	}
}

func tighteningScopeOverrideSource() string {
	return `package silo_custom.scope

import rego.v1

override(_, _) := result if {
	result := {
		"unrestricted": false,
		"allowed_library_ids": [2],
	}
}`
}
