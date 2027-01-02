package clientip

import (
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/Silo-Server/silo-server/internal/netaccess"
)

func TestMiddlewareTrustBoundaryAndHotReload(t *testing.T) {
	trusted, err := ParseCIDRs("127.0.0.0/8,10.0.0.0/8")
	if err != nil {
		t.Fatal(err)
	}
	resolver := NewResolver(trusted)
	resolve := func(remote, xff, realIP string) string {
		t.Helper()
		var got string
		h := Middleware(resolver)(http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) {
			got = r.RemoteAddr
			if contextIP := FromContext(r.Context()); contextIP != got {
				t.Fatalf("context IP = %q, RemoteAddr = %q", contextIP, got)
			}
		}))
		r := httptest.NewRequest(http.MethodGet, "/", nil)
		r.RemoteAddr = remote
		r.Header.Set("X-Forwarded-For", xff)
		r.Header.Set("X-Real-IP", realIP)
		h.ServeHTTP(httptest.NewRecorder(), r)
		return got
	}

	if got := resolve("127.0.0.1:1234", "198.51.100.9", ""); got != "198.51.100.9" {
		t.Fatalf("trusted peer XFF = %q", got)
	}
	if got := resolve("203.0.113.7:1234", "198.51.100.9", ""); got != "203.0.113.7" {
		t.Fatalf("untrusted spoof = %q", got)
	}
	if got := resolve("127.0.0.1:1234", "10.1.1.1, 127.0.0.2", ""); got != "10.1.1.1" {
		t.Fatalf("all-trusted chain = %q", got)
	}
	if got := resolve("127.0.0.1:1234", "", "198.51.100.10"); got != "198.51.100.10" {
		t.Fatalf("X-Real-IP fallback = %q", got)
	}

	narrowed, err := ParseCIDRs("10.0.0.0/8")
	if err != nil {
		t.Fatal(err)
	}
	resolver.UpdateTrustedCIDRs(narrowed)
	if got := resolve("127.0.0.1:1234", "198.51.100.9", ""); got != "127.0.0.1" {
		t.Fatalf("hot reload did not narrow trust: %q", got)
	}
}

func TestClientIPForwardingHeaders(t *testing.T) {
	trusted, err := ParseCIDRs("127.0.0.0/8,10.0.0.0/8,::1/128,fd00::/8")
	if err != nil {
		t.Fatal(err)
	}
	resolver := NewResolver(trusted)

	tests := []struct {
		name      string
		remote    string
		xff       []string
		realIP    []string
		forwarded []string
		want      string
		// unknown: want is a forwarder's own address, not the client's.
		unknown bool
	}{
		{name: "no headers from trusted peer", remote: "127.0.0.1:1234", want: "127.0.0.1"},
		{name: "untrusted peer ignores XFF", remote: "203.0.113.7:1234", xff: []string{"198.51.100.9"}, want: "203.0.113.7", unknown: true},
		{name: "untrusted peer ignores X-Real-IP", remote: "203.0.113.7:1234", realIP: []string{"198.51.100.9"}, want: "203.0.113.7", unknown: true},
		{name: "single entry", remote: "127.0.0.1:1234", xff: []string{"198.51.100.9"}, want: "198.51.100.9"},
		{name: "proxy adds its own line after a spoofed line", remote: "127.0.0.1:1234", xff: []string{"192.0.2.66", "198.51.100.9"}, want: "198.51.100.9", unknown: true},
		{name: "spoofed trusted address before proxy line", remote: "127.0.0.1:1234", xff: []string{"10.9.9.9", "198.51.100.9"}, want: "198.51.100.9", unknown: true},
		{name: "two trusted hops across lines", remote: "127.0.0.1:1234", xff: []string{"192.0.2.66", "198.51.100.9, 10.0.0.2"}, want: "198.51.100.9", unknown: true},
		{name: "all trusted returns leftmost", remote: "127.0.0.1:1234", xff: []string{"10.1.1.1, 127.0.0.2"}, want: "10.1.1.1"},
		{name: "empty entries are skipped", remote: "127.0.0.1:1234", xff: []string{"", "198.51.100.9,"}, want: "198.51.100.9"},
		{name: "entry with port", remote: "127.0.0.1:1234", xff: []string{"192.0.2.66", "198.51.100.9:4433"}, want: "198.51.100.9", unknown: true},
		{name: "unparsable entry stops the walk", remote: "127.0.0.1:1234", xff: []string{"192.0.2.66, unknown"}, want: "127.0.0.1", unknown: true},
		{name: "unparsable entry behind trusted hop", remote: "127.0.0.1:1234", xff: []string{"192.0.2.66, unknown, 10.0.0.2"}, want: "10.0.0.2", unknown: true},
		{name: "IPv6 peer and entry", remote: "[::1]:1234", xff: []string{"2001:db8::66", "2001:db8::9"}, want: "2001:db8::9", unknown: true},
		{name: "bracketed IPv6 entry with port", remote: "[::1]:1234", xff: []string{"2001:db8::66, [2001:db8::9]:443"}, want: "2001:db8::9", unknown: true},
		{name: "IPv6 entry with zone", remote: "[::1]:1234", xff: []string{"fe80::1%eth0"}, want: "fe80::1"},
		{name: "link-local peer with zone", remote: "[fe80::1%eth0]:1234", want: "fe80::1"},
		{name: "IPv4 entry with a zone is not an address", remote: "127.0.0.1:1234", xff: []string{"203.0.113.9%x"}, want: "127.0.0.1", unknown: true},
		{name: "X-Real-IP without XFF", remote: "127.0.0.1:1234", realIP: []string{"198.51.100.10"}, want: "198.51.100.10"},
		{name: "X-Real-IP when XFF is empty", remote: "127.0.0.1:1234", xff: []string{""}, realIP: []string{"198.51.100.10"}, want: "198.51.100.10"},
		{name: "XFF entry wins over X-Real-IP", remote: "127.0.0.1:1234", xff: []string{"198.51.100.9"}, realIP: []string{"192.0.2.66"}, want: "198.51.100.9"},
		{name: "trusted hop before unparsable entry wins over X-Real-IP", remote: "127.0.0.1:1234", xff: []string{"unknown, 10.0.0.2"}, realIP: []string{"192.0.2.66"}, want: "10.0.0.2", unknown: true},
		{name: "repeated X-Real-IP is ignored", remote: "127.0.0.1:1234", realIP: []string{"192.0.2.66", "198.51.100.10"}, want: "127.0.0.1", unknown: true},
		{name: "untrusted private peer without forwarding headers", remote: "192.168.1.5:1234", want: "192.168.1.5"},
		{name: "untrusted peer with Forwarded", remote: "192.168.1.5:1234", forwarded: []string{"for=203.0.113.9"}, want: "192.168.1.5", unknown: true},
		{name: "trusted peer with only Forwarded", remote: "127.0.0.1:1234", forwarded: []string{"for=203.0.113.9"}, want: "127.0.0.1", unknown: true},
		{name: "untrusted private hop behind trusted peer", remote: "127.0.0.1:1234", xff: []string{"203.0.113.9, 192.168.1.5"}, want: "192.168.1.5", unknown: true},
		{name: "untrusted private client behind trusted peer", remote: "127.0.0.1:1234", xff: []string{"192.168.1.5"}, want: "192.168.1.5"},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			r := httptest.NewRequest(http.MethodGet, "/", nil)
			r.RemoteAddr = tc.remote
			for _, v := range tc.xff {
				r.Header.Add("X-Forwarded-For", v)
			}
			for _, v := range tc.realIP {
				r.Header.Add("X-Real-IP", v)
			}
			for _, v := range tc.forwarded {
				r.Header.Add("Forwarded", v)
			}
			if got := resolver.ClientIP(r); got != tc.want {
				t.Fatalf("ClientIP = %q, want %q", got, tc.want)
			}
			if _, unknown := resolver.resolve(r); unknown != tc.unknown {
				t.Fatalf("forwarded client unknown = %t, want %t", unknown, tc.unknown)
			}
		})
	}
}

// A provider's token covers only the address and scheme its contract has it
// set. A peer that is also a listed trusted proxy keeps that wider trust.
func TestProviderTokenForwardingHeaders(t *testing.T) {
	for _, tc := range []struct {
		name, trusted, xff, realIP string
		client, host               string
	}{
		{"provider replaces the viewer's entry", "10.0.0.0/8", "100.64.0.9", "8.8.8.8", "100.64.0.9", "silo.example"},
		{"provider appends to the viewer's entry", "10.0.0.0/8", "8.8.8.8, 100.64.0.9", "", "100.64.0.9", "silo.example"},
		{"provider names no address", "10.0.0.0/8", "", "8.8.8.8", "127.0.0.1", "silo.example"},
		{"listed peer", "127.0.0.0/8", "", "8.8.8.8", "8.8.8.8", "forwarded.example"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			trusted, err := ParseCIDRs(tc.trusted)
			if err != nil {
				t.Fatal(err)
			}
			var client, host string
			h := Middleware(NewResolver(trusted))(http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) {
				client, host = FromContext(r.Context()), RequestHost(r)
			}))
			r := httptest.NewRequest(http.MethodGet, "http://silo.example/", nil)
			r = r.WithContext(netaccess.WithPath(r.Context(), netaccess.Path{Provider: "tailscale", InstallationID: 1}))
			r.RemoteAddr = "127.0.0.1:4242"
			r.Header.Set("X-Forwarded-For", tc.xff)
			r.Header.Set("X-Real-IP", tc.realIP)
			r.Header.Set("X-Forwarded-Host", "forwarded.example")
			h.ServeHTTP(httptest.NewRecorder(), r)
			if client != tc.client || host != tc.host {
				t.Fatalf("client %q, host %q; want %q, %q", client, host, tc.client, tc.host)
			}
		})
	}
}
