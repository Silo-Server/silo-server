package streamlocation

import (
	"context"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/Silo-Server/silo-server/internal/clientip"
	"github.com/Silo-Server/silo-server/internal/netaccess"
)

// A forwarder outside the trusted proxies resolves to its own private address;
// its client may be anywhere, so the request is remote.
func TestFromContextBehindForwarders(t *testing.T) {
	trusted, err := clientip.ParseCIDRs("10.0.0.20/32")
	if err != nil {
		t.Fatal(err)
	}
	tests := []struct {
		name   string
		remote string
		xff    string
		want   Location
	}{
		{name: "untrusted forwarder naming a public client", remote: "10.0.0.21:4000", xff: "203.0.113.7", want: Remote},
		{name: "trusted proxy naming a private client", remote: "10.0.0.20:4000", xff: "192.168.1.7", want: Local},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			var got Location
			h := clientip.Middleware(clientip.NewResolver(trusted))(http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) {
				got = FromContext(r.Context())
			}))
			r := httptest.NewRequest(http.MethodGet, "/", nil)
			r.RemoteAddr = test.remote
			r.Header.Set("X-Forwarded-For", test.xff)
			h.ServeHTTP(httptest.NewRecorder(), r)
			if got != test.want {
				t.Fatalf("FromContext() = %q, want %q", got, test.want)
			}
		})
	}
}

// Listed networks count as local only by the client's own address: a listed
// forwarder is not trusted, and a provider or direct path stays remote.
func TestLocalNetworks(t *testing.T) {
	trusted, err := clientip.ParseCIDRs("10.0.0.20/32")
	if err != nil {
		t.Fatal(err)
	}
	const listed = "2001:db8:1::/48, 100.64.0.0/10"
	t.Cleanup(func() { localNetworks.Store(nil) })
	tests := []struct {
		name, networks, remote, xff string
		path                        netaccess.Path
		want                        Location
	}{
		{name: "no list, public IPv6", remote: "[2001:db8:1:2::50]:4000", want: Remote},
		{name: "no list, private IPv4", remote: "192.168.1.7:4000", want: Local},
		{name: "listed IPv6", networks: listed, remote: "[2001:db8:1:2::50]:4000", want: Local},
		{name: "listed IPv4", networks: listed, remote: "100.101.102.103:4000", want: Local},
		{name: "unlisted IPv6", networks: listed, remote: "[2001:db8:2::50]:4000", want: Remote},
		{name: "private IPv4 beside a list", networks: listed, remote: "192.168.1.7:4000", want: Local},
		{name: "trusted proxy naming a listed client", networks: listed, remote: "10.0.0.20:4000", xff: "2001:db8:1:2::50", want: Local},
		{name: "listed forwarder is not trusted", networks: listed, remote: "[2001:db8:1::2]:4000", xff: "192.168.1.7", want: Remote},
		{name: "provider path", networks: listed, remote: "100.101.102.103:4000", path: netaccess.Path{Provider: "tailscale"}, want: Remote},
		{name: "direct path", networks: listed, remote: "[2001:db8:1:2::50]:4000", path: netaccess.Path{Direct: &netaccess.DirectPath{}}, want: Remote},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			if err := SetLocalNetworks(test.networks); err != nil {
				t.Fatal(err)
			}
			var got Location
			h := clientip.Middleware(clientip.NewResolver(trusted))(http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) {
				got = FromContext(r.Context())
			}))
			r := httptest.NewRequest(http.MethodGet, "/", nil)
			r = r.WithContext(netaccess.WithPath(r.Context(), test.path))
			r.RemoteAddr = test.remote
			if test.xff != "" {
				r.Header.Set("X-Forwarded-For", test.xff)
			}
			h.ServeHTTP(httptest.NewRecorder(), r)
			if got != test.want {
				t.Fatalf("FromContext() = %q, want %q", got, test.want)
			}
		})
	}
}

type storedNetworks struct {
	clientip.SettingsStore
	value string
}

func (s storedNetworks) Get(context.Context, string) (string, error) { return s.value, nil }

func TestReloadLocalNetworksKeepsLastValidList(t *testing.T) {
	t.Cleanup(func() { localNetworks.Store(nil) })
	if err := ReloadLocalNetworks(t.Context(), storedNetworks{value: "2001:db8:1::/48"}); err != nil {
		t.Fatal(err)
	}
	if ReloadLocalNetworks(t.Context(), storedNetworks{value: "not a network"}) == nil {
		t.Fatal("an invalid list was accepted")
	}
	if got := FromMetadata("2001:db8:1::5", ""); got != Local {
		t.Fatalf("after a failed reload: %q, want the last valid list to stay", got)
	}
	if err := ReloadLocalNetworks(t.Context(), storedNetworks{}); err != nil {
		t.Fatal(err)
	}
	if got := FromMetadata("2001:db8:1::5", ""); got != Remote {
		t.Fatalf("after clearing the list: %q, want remote", got)
	}
}
