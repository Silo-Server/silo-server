package nodecontrol

import (
	"encoding/json"
	"net/http"
	"slices"
	"strconv"
	"testing"

	"github.com/Silo-Server/silo-server/internal/nodepool"
)

// proxyRegistrationFixture is a keyed proxy whose row has the public URL an
// administrator set, behind a registrar that writes what it is given.
func proxyRegistrationFixture(t *testing.T, id int, adminURL string) (*controlFixture, string, *validatingNodes) {
	t.Helper()
	f := newControlFixture(t)
	key := f.addKeyedProxy(id, "edge-"+strconv.Itoa(id))
	f.nodes.update(id, func(row *nodepool.Node) { row.PublicURL = &adminURL })
	registrar := &validatingNodes{nodes: f.nodes, declared: map[int]nodepool.UpdateNodeInput{}}
	f.server.opts.Registrar = registrar
	return f, key, registrar
}

// Whatever public_url and group a proxy's key declares (another host or
// group, a malformed or empty value, or none), the row keeps the
// administrator's, neither field is locked, and the rest of the declaration
// applies. A transcode node, which has no public URL, is still refused one.
func TestProxyRegistrationCannotRedirectOrLockOrigin(t *testing.T) {
	adminURL := "https://edge.example.com"
	for _, tc := range []struct {
		name     string
		declared *string
	}{
		{"differing", new("https://elsewhere.example.net")},
		{"malformed", new("not a url")},
		{"empty", new("")},
		{"omitted", nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f, key, registrar := proxyRegistrationFixture(t, 4, adminURL)
			adminGroup := "rack-a"
			f.nodes.update(4, func(row *nodepool.Node) { row.Group = &adminGroup })
			group, bandwidth := "rack-b", 40_000
			got := f.serve(4, key, http.MethodPut, PathRegistration, Registration{PublicURL: tc.declared, Group: &group, MaxBandwidthKbps: &bandwidth}, nil)
			if got.Code != http.StatusOK {
				t.Fatalf("registration: %d %s, want 200", got.Code, got.Body.String())
			}
			var result RegistrationResult
			if err := json.Unmarshal(got.Body.Bytes(), &result); err != nil {
				t.Fatal(err)
			}
			if slices.Contains(result.EnvManaged, nodepool.FieldPublicURL) || slices.Contains(result.EnvManaged, nodepool.FieldGroup) {
				t.Fatalf("env_managed %v, want public_url and group unlocked", result.EnvManaged)
			}
			if registrar.declared[4].PublicURL != nil || registrar.declared[4].Group != nil {
				t.Fatal("the registrar was handed the proxy's public_url or group")
			}
			row, _ := f.nodes.GetByID(t.Context(), 4)
			if row.PublicURL == nil || *row.PublicURL != adminURL || row.Group == nil || *row.Group != adminGroup ||
				row.MaxBandwidthKbps == nil || *row.MaxBandwidthKbps != bandwidth {
				t.Fatalf("row public_url %v, group %v, max_bandwidth_kbps %v", row.PublicURL, row.Group, row.MaxBandwidthKbps)
			}
		})
	}

	f := newControlFixture(t)
	key := f.addNode(7, "gpu-7")
	f.server.opts.Registrar = &validatingNodes{nodes: f.nodes, declared: map[int]nodepool.UpdateNodeInput{}}
	public := "https://gpu.example.com"
	got := f.serve(7, key, http.MethodPut, PathRegistration, Registration{PublicURL: &public}, nil)
	var refusal RegistrationRefusal
	if got.Code != http.StatusUnprocessableEntity || json.Unmarshal(got.Body.Bytes(), &refusal) != nil || refusal.Field != nodepool.FieldPublicURL {
		t.Fatalf("a transcode node declaring public_url: %d %s, want 422 naming public_url", got.Code, got.Body.String())
	}
}
