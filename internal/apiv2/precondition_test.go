package apiv2

import (
	"net/http"
	"strings"
	"testing"

	"github.com/Silo-Server/silo-server/internal/httpetag"
)

func TestRenderETag(t *testing.T) {
	a := RenderETag("group.editor", "42", 7)
	if a.Weak || a.IsZero() {
		t.Fatalf("rendered tag is not a strong, non-empty tag: %+v", a)
	}
	if got := a.String(); !strings.HasPrefix(got, `"`) || !strings.HasSuffix(got, `"`) {
		t.Fatalf("String() = %q, want quoted", got)
	}
	back, err := httpetag.Parse(a.String())
	if err != nil || back != a {
		t.Fatalf("rendered tag does not round-trip through the parser: %+v %v", back, err)
	}
	if a != RenderETag("group.editor", "42", 7) {
		t.Fatal("rendering is not stable")
	}
	if a == RenderETag("group.editor", "42", 8) {
		t.Fatal("two versions of one resource share a tag")
	}
	if a == RenderETag("group.admin", "42", 7) {
		t.Fatal("two scopes of one resource share a tag")
	}
	if a == RenderETag("group.editor", "43", 7) {
		t.Fatal("two resources at one version share a tag")
	}
	// The binding is length-prefixed, so a scope/id boundary shift never
	// yields the same input bytes.
	if RenderETag("ab", "c", 7) == RenderETag("a", "bc", 7) {
		t.Fatal("scope/id boundary is ambiguous in the binding")
	}
	if strings.Contains(a.Opaque, "7") && strings.Count(a.Opaque, "7") == 1 && strings.HasSuffix(a.Opaque, ".7") {
		t.Fatalf("opaque text %q exposes the version as plain decimal", a.Opaque)
	}
	seen := map[EntityTag]bool{}
	for v := int64(0); v < 1000; v++ {
		tag := RenderETag("s", "r", v)
		if seen[tag] {
			t.Fatalf("version %d collides", v)
		}
		seen[tag] = true
	}
}

func TestEvaluateIfMatch(t *testing.T) {
	current := RenderETag("probe", "a", 3)
	stale := RenderETag("probe", "a", 2)
	weakCurrent := EntityTag{Opaque: current.Opaque, Weak: true}
	cases := []struct {
		name     string
		ifMatch  string
		want     ProblemType
		wantETag bool
	}{
		{name: "exact strong match", ifMatch: current.String()},
		{name: "match within a list", ifMatch: stale.String() + ", " + current.String()},
		{name: "wildcard", ifMatch: "*"},
		{name: "absent is 428", ifMatch: "", want: TypePreconditionRequired},
		{name: "stale is 412 with ETag", ifMatch: stale.String(), want: TypePreconditionFailed, wantETag: true},
		{name: "weak tag never matches", ifMatch: weakCurrent.String(), want: TypePreconditionFailed, wantETag: true},
		{name: "unparseable is 400", ifMatch: "abc", want: TypeMalformedRequest},
		{name: "wildcard in a list is 400", ifMatch: `*, ` + current.String(), want: TypeMalformedRequest},
		{name: "all-empty list matches nothing", ifMatch: ", ,", want: TypePreconditionFailed, wantETag: true},
	}
	for _, c := range cases {
		p := EvaluateIfMatch(c.ifMatch, current)
		if c.want.ID == "" {
			if p != nil {
				t.Errorf("%s: got problem %v, want nil", c.name, p)
			}
			continue
		}
		if p == nil || p.Type != c.want.URI() || p.Status != c.want.Status {
			t.Errorf("%s: got %v, want %s", c.name, p, c.want.ID)
			continue
		}
		if got := p.GetHeaders().Get("ETag"); (got != "") != c.wantETag || (c.wantETag && got != current.String()) {
			t.Errorf("%s: ETag header %q, want present=%v", c.name, got, c.wantETag)
		}
		if strings.Contains(p.Detail, c.ifMatch) && c.ifMatch != "" && c.want.ID == TypeMalformedRequest.ID {
			t.Errorf("%s: detail echoes the rejected value: %q", c.name, p.Detail)
		}
		if c.want.ID == TypePreconditionRequired.ID && !strings.Contains(p.Detail, "If-Match") {
			t.Errorf("%s: detail does not name If-Match: %q", c.name, p.Detail)
		}
		if c.want.ID == TypeMalformedRequest.ID && (len(p.Errors) != 1 || p.Errors[0].Location != "header.If-Match") {
			t.Errorf("%s: errors = %+v, want one at header.If-Match", c.name, p.Errors)
		}
	}
}

func TestEvaluateIfNoneMatch(t *testing.T) {
	current := RenderETag("probe", "a", 3)
	weak := EntityTag{Opaque: current.Opaque, Weak: true}
	other := RenderETag("probe", "a", 4)
	for _, c := range []struct {
		name    string
		field   string
		matched bool
		want    ProblemType
	}{
		{name: "absent", field: ""},
		{name: "strong match", field: current.String(), matched: true},
		{name: "weak match", field: weak.String(), matched: true},
		{name: "in a list", field: other.String() + ", " + current.String(), matched: true},
		{name: "wildcard", field: "*", matched: true},
		{name: "no match", field: other.String()},
		{name: "malformed", field: "abc", want: TypeMalformedRequest},
	} {
		matched, p := EvaluateIfNoneMatch(c.field, current)
		if c.want.ID != "" {
			if p == nil || p.Type != c.want.URI() || matched {
				t.Errorf("%s: got %v %v, want %s", c.name, matched, p, c.want.ID)
			} else if p.Errors[0].Location != "header.If-None-Match" {
				t.Errorf("%s: location %q", c.name, p.Errors[0].Location)
			}
			continue
		}
		if p != nil || matched != c.matched {
			t.Errorf("%s: got %v %v, want matched=%v", c.name, matched, p, c.matched)
		}
	}
}

func TestEvaluateCreateOnly(t *testing.T) {
	existing := RenderETag("probe", "a", 1)
	if p := EvaluateCreateOnly("*", nil); p != nil {
		t.Fatalf("no resource: %v", p)
	}
	if p := EvaluateCreateOnly("", &existing); p != nil {
		t.Fatalf("absent field: %v", p)
	}
	p := EvaluateCreateOnly("*", &existing)
	if p == nil || p.Status != http.StatusPreconditionFailed || p.GetHeaders().Get("ETag") != existing.String() {
		t.Fatalf("wildcard against an existing resource: %v", p)
	}
	if p := EvaluateCreateOnly(existing.String(), &existing); p == nil || p.Status != http.StatusPreconditionFailed {
		t.Fatalf("matching tag against an existing resource: %v", p)
	}
	if p := EvaluateCreateOnly(RenderETag("probe", "a", 2).String(), &existing); p != nil {
		t.Fatalf("non-matching tag: %v", p)
	}
	if p := EvaluateCreateOnly("abc", nil); p == nil || p.Status != http.StatusBadRequest {
		t.Fatalf("malformed is 400 even with no resource: %v", p)
	}
}

func TestStaleVersionProblem(t *testing.T) {
	cur := RenderETag("probe", "a", 9)
	p := StaleVersionProblem(cur)
	if p.Status != http.StatusPreconditionFailed || p.GetHeaders().Get("ETag") != cur.String() {
		t.Fatalf("with current: %v %v", p, p.GetHeaders())
	}
	if p := StaleVersionProblem(EntityTag{}); p.GetHeaders().Get("ETag") != "" {
		t.Fatal("zero current tag must not render an ETag header")
	}
}
