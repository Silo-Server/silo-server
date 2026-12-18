package nodecontrol

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"slices"
	"testing"

	"github.com/Silo-Server/silo-server/internal/nodedeclare"
	"github.com/Silo-Server/silo-server/internal/nodepool"
)

// declaringNodes applies a declaration by answering with err, or by recording
// which node declared what.
type declaringNodes struct {
	err      error
	declared map[int]nodepool.UpdateNodeInput
}

func (d *declaringNodes) DeclareNode(_ context.Context, id int, input nodepool.UpdateNodeInput) (*nodepool.Node, bool, error) {
	if d.err != nil {
		return nil, false, d.err
	}
	d.declared[id] = input
	return &nodepool.Node{ID: id, Name: "gpu-7", URL: "http://gpu-7:8080", EnvManaged: input.SetFields()}, true, nil
}

// A registration applies to the node whose key signed it, and the node's
// client reads each answer the way its startup rules need: the result, a
// refusal naming its field, or a status for a core without the route.
func TestRegistrationOverTheWire(t *testing.T) {
	f := newControlFixture(t)
	key := f.addNode(7, "gpu-7")
	otherKey := f.addNode(8, "gpu-8")
	registrar := &declaringNodes{declared: map[int]nodepool.UpdateNodeInput{}}
	f.server.opts.Registrar = registrar
	core := httptest.NewServer(f.handler)
	t.Cleanup(core.Close)
	client := func(key string) *Client {
		c, err := NewClient(core.URL, key)
		if err != nil {
			t.Fatal(err)
		}
		return c
	}
	group := "rack-a"

	if got := f.serve(7, otherKey, http.MethodPut, PathRegistration, Registration{Group: &group}, nil); got.Code != http.StatusUnauthorized {
		t.Fatalf("signed with another node's key: %d", got.Code)
	}
	result, err := client(key).Register(t.Context(), Registration{Group: &group})
	if err != nil {
		t.Fatal(err)
	}
	if declared, ok := registrar.declared[7]; !ok || declared.Group == nil || *declared.Group != group || len(registrar.declared) != 1 {
		t.Fatalf("declared %+v, want node 7's group only", registrar.declared)
	}
	if result.Node.ID != 7 || len(result.EnvManaged) != 1 || result.EnvManaged[0] != nodepool.FieldGroup {
		t.Fatalf("result %+v", result)
	}
	// A field the core does not know must not read as an empty declaration,
	// which would release the node's locks.
	if got := f.serve(7, key, http.MethodPut, PathRegistration, map[string]int{"max_job": 3}, nil); got.Code != http.StatusUnprocessableEntity {
		t.Fatalf("unknown field: %d, want 422", got.Code)
	}
	if declared := registrar.declared[7]; declared.Group == nil {
		t.Fatal("an unknown field replaced node 7's declaration")
	}

	for _, tc := range []struct {
		name       string
		err        error
		wantStatus int
		wantField  string
	}{
		{"invalid value", &nodepool.DeclarationError{Field: nodepool.FieldHWAccelOverride, Detail: "bad"}, http.StatusUnprocessableEntity, nodepool.FieldHWAccelOverride},
		{"url taken", nodepool.ErrTranscodeNodeURLTaken, http.StatusConflict, nodepool.FieldURL},
	} {
		t.Run(tc.name, func(t *testing.T) {
			registrar.err = tc.err
			_, err := client(otherKey).Register(t.Context(), Registration{})
			refusal, ok := errors.AsType[*RegistrationError](err)
			if !ok || refusal.Status != tc.wantStatus || refusal.Field != tc.wantField {
				t.Fatalf("err %v, want a %d refusal for %s", err, tc.wantStatus, tc.wantField)
			}
		})
	}

	// Registration reloads every API server's node pools, so one node gets a
	// handful of them and then 429.
	registrar.err = nil
	spendKey := f.addNode(9, "gpu-9")
	last := 0
	for range nodeRegistrationBurst + 1 {
		last = f.serve(9, spendKey, http.MethodPut, PathRegistration, Registration{}, nil).Code
	}
	if last != http.StatusTooManyRequests {
		t.Fatalf("after the registration budget: %d, want 429", last)
	}

	// A core that predates the route answers 404 from its router.
	f.server.opts.Registrar = nil
	old := httptest.NewServer(http.NotFoundHandler())
	t.Cleanup(old.Close)
	oldClient, err := NewClient(old.URL, key)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := oldClient.Register(t.Context(), Registration{}); Status(err) != http.StatusNotFound {
		t.Fatalf("older core: %v, want status 404", err)
	}
}

// validatingNodes applies a declaration the way the core's store checks it,
// by the declaring row's type, records what it accepted and writes the
// declared values to the row. On a proxy's row it applies the signed route's
// rules as nodepool's AdminConfigurationStore.Declare does: public_url and
// group are dropped, a cap is only lowered, and env_managed holds the caps
// the row took.
type validatingNodes struct {
	nodes    *fakeNodes
	declared map[int]nodepool.UpdateNodeInput
}

func (v *validatingNodes) DeclareNode(ctx context.Context, id int, input nodepool.UpdateNodeInput) (*nodepool.Node, bool, error) {
	node, err := v.nodes.GetByID(ctx, id)
	if err != nil {
		return nil, false, err
	}
	if node.Type == nodepool.NodeTypeProxy {
		input.PublicURL, input.Group = nil, nil
	}
	if err := nodepool.ValidateDeclaration(node.Type, input); err != nil {
		return nil, false, err
	}
	v.declared[id] = input
	v.nodes.update(id, func(row *nodepool.Node) {
		if input.PublicURL != nil {
			row.PublicURL = input.PublicURL
		}
		if input.Group != nil {
			row.Group = input.Group
		}
		proxy := row.Type == nodepool.NodeTypeProxy
		took := []string{}
		if input.MaxJobs != nil && (!proxy || !raisesCap(row.MaxJobs, input.MaxJobs)) {
			row.MaxJobs = input.MaxJobs
			took = append(took, nodepool.FieldMaxJobs)
		}
		if input.MaxBandwidthKbps != nil && (!proxy || !raisesCap(row.MaxBandwidthKbps, input.MaxBandwidthKbps)) {
			row.MaxBandwidthKbps = input.MaxBandwidthKbps
			took = append(took, nodepool.FieldMaxBandwidthKbps)
		}
		row.EnvManaged = input.SetFields()
		if proxy {
			row.EnvManaged = took
		}
	})
	node, err = v.nodes.GetByID(ctx, id)
	return node, true, err
}

// raisesCap mirrors nodepool's capRaises: 0 or unset is unlimited.
func raisesCap(stored, declared *int) bool {
	if stored == nil || *stored <= 0 {
		return false
	}
	return *declared <= 0 || *declared > *stored
}

// A proxy declares its bandwidth cap over the control plane, but not its
// public URL: only an
// administrator sets where clients are sent for a proxy's media, so the
// declared one is dropped and the rest applies.
func TestProxyRegistrationIgnoresPublicURLAndAppliesBandwidth(t *testing.T) {
	f := newControlFixture(t)
	proxyKey := f.addKeyedProxy(3, "edge-3")
	adminURL := "https://edge.example.com"
	f.nodes.update(3, func(row *nodepool.Node) { row.PublicURL = &adminURL })
	registrar := &validatingNodes{nodes: f.nodes, declared: map[int]nodepool.UpdateNodeInput{}}
	f.server.opts.Registrar = registrar
	core := httptest.NewServer(f.handler)
	t.Cleanup(core.Close)
	proxy, err := NewClient(core.URL, proxyKey)
	if err != nil {
		t.Fatal(err)
	}

	elsewhere, bandwidth := "https://elsewhere.example.net", 50_000
	result, err := proxy.Register(t.Context(), Registration{PublicURL: &elsewhere, MaxBandwidthKbps: &bandwidth})
	if err != nil {
		t.Fatal(err)
	}
	declared := registrar.declared[3]
	if declared.PublicURL != nil || declared.MaxBandwidthKbps == nil || *declared.MaxBandwidthKbps != bandwidth {
		t.Fatalf("declared %+v, want the bandwidth cap and no public URL", declared)
	}
	if fmt.Sprint(result.EnvManaged) != "["+nodepool.FieldMaxBandwidthKbps+"]" {
		t.Fatalf("env_managed %v, want the bandwidth cap the row took locked and nothing else", result.EnvManaged)
	}
	row, _ := f.nodes.GetByID(t.Context(), 3)
	if row.PublicURL == nil || *row.PublicURL != adminURL || row.MaxBandwidthKbps == nil || *row.MaxBandwidthKbps != bandwidth {
		t.Fatalf("row public_url %v, max_bandwidth_kbps %v", row.PublicURL, row.MaxBandwidthKbps)
	}

	// A proxy's name and URL are its identity, never declared.
	name := "edge-renamed"
	got := f.serve(3, proxyKey, http.MethodPut, PathRegistration, Registration{Name: &name}, nil)
	var refusal RegistrationRefusal
	if got.Code != http.StatusUnprocessableEntity || json.Unmarshal(got.Body.Bytes(), &refusal) != nil || refusal.Field != nodepool.FieldName {
		t.Fatalf("a proxy declaring its name: %d %s, want 422 naming name", got.Code, got.Body.String())
	}
}

// Every field a node of either type declares from its environment survives
// the trip through a Registration, so a node never silently stops declaring
// one (which would also release its lock).
func TestRegistrationCarriesEveryDeclarableField(t *testing.T) {
	env := map[string]string{
		"SILO_NODE_PUBLIC_URL": "https://edge.example.com", "SILO_NODE_GROUP": "rack-a", "SILO_NODE_MAX_STREAMS": "10",
		"SILO_NODE_MAX_BANDWIDTH_KBPS": "50000", "SILO_NODE_NAME": "gpu-7", "SILO_NODE_URL": "http://gpu-7:8080",
		"SILO_NODE_MAX_TRANSCODES": "2", "SILO_NODE_SOURCE_ACCESS": "core", "SILO_NODE_HW_ACCEL": "vaapi",
		"SILO_NODE_HW_DEVICE": "/dev/dri/renderD128", "SILO_NODE_DOWNLOAD_ARTIFACT_DIR": "/srv/artifacts",
		"SILO_NODE_DOWNLOAD_ARTIFACT_MAX_BYTES": "1000",
	}
	for _, nodeType := range []string{nodepool.NodeTypeProxy, nodepool.NodeTypeTranscode} {
		input, err := nodedeclare.FromEnv(nodeType, func(name string) string { return env[name] })
		if err != nil {
			t.Fatal(err)
		}
		if got, want := RegistrationFrom(input).Input().SetFields(), nodepool.DeclarableFields(nodeType); !slices.Equal(got, want) {
			t.Errorf("%s: a registration carries %v, want %v", nodeType, got, want)
		}
	}
}
