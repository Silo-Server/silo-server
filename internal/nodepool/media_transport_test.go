package nodepool

import (
	"testing"

	"github.com/Silo-Server/silo-server/internal/netaccess"
)

// A proxy is a regular media origin: a direct_only device never takes one,
// whatever transport the request asks for, and every other device keeps the
// proxy it had.
func TestMediaReachableVia(t *testing.T) {
	proxy := &Node{ID: 1, URL: "http://lan-1/"}
	for _, tc := range []struct {
		name   string
		direct DirectMedia
		want   bool
	}{
		{"regular request, automatic or not enrolled", DirectMedia{}, true},
		{"direct request, automatic", DirectMedia{Requested: true}, true},
		{"regular request, direct_only", DirectMedia{DirectOnly: true}, false},
		{"direct request, direct_only", DirectMedia{Requested: true, DirectOnly: true}, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			wantURL := ""
			if tc.want {
				wantURL = proxy.ClientURLFor(netaccess.Path{})
			}
			if got := proxy.MediaURLFor(netaccess.Path{}, tc.direct); got != wantURL {
				t.Fatalf("MediaURLFor = %q, want %q", got, wantURL)
			}
			eligible := MediaReachableVia(netaccess.Path{}, tc.direct, nil)
			if got := eligible == nil || eligible(proxy); got != tc.want {
				t.Fatalf("MediaReachableVia accepts the proxy = %v, want %v", got, tc.want)
			}
		})
	}
}
