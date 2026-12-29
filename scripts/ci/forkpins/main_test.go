package main

import (
	"strings"
	"testing"
)

const pinnedModules = `module example.org/server

go 1.27.3

require github.com/darthShadow/shunpike v0.1.0

replace github.com/quic-go/quic-go => github.com/darthShadow/quic-go v0.64.1-patch.1
replace tailscale.com => github.com/darthShadow/tailscale v1.104.2-patch.1
replace github.com/zishang520/webtransport-go => ./internal/compat/shim
`

var forkPinCases = []struct {
	name     string
	server   string
	upstream string
	wantErr  string
}{
	{name: "shunpike required without replace, forks equal", server: pinnedModules, upstream: pinnedModules},
	{
		name: "new version differs", server: pinnedModules,
		upstream: strings.ReplaceAll(pinnedModules, "v0.64.1-patch.1", "v0.64.1-patch.2"),
		wantErr:  "github.com/quic-go/quic-go",
	},
	{
		name:     "matching local directories still refused",
		server:   strings.ReplaceAll(pinnedModules, "github.com/darthShadow/quic-go v0.64.1-patch.1", "../quic-go"),
		upstream: strings.ReplaceAll(pinnedModules, "github.com/darthShadow/quic-go v0.64.1-patch.1", "../quic-go"),
		wantErr:  "local directory",
	},
	{
		name: "shunpike pins a fork the server lacks", server: pinnedModules,
		upstream: pinnedModules + "replace golang.zx2c4.com/wireguard => github.com/darthShadow/wireguard v0.0.1-patch.1\n",
		wantErr:  "golang.zx2c4.com/wireguard",
	},
	{
		name: "server replaces shunpike", server: pinnedModules + "replace github.com/darthShadow/shunpike => ../shunpike\n",
		upstream: pinnedModules, wantErr: "must not replace github.com/darthShadow/shunpike",
	},
}

func TestCompareForkPins(t *testing.T) {
	for _, tc := range forkPinCases {
		t.Run(tc.name, func(t *testing.T) {
			err := compareForkPins([]byte(tc.server), []byte(tc.upstream))
			if tc.wantErr == "" {
				if err != nil {
					t.Fatalf("compareForkPins: %v", err)
				}
				return
			}
			if err == nil || !strings.Contains(err.Error(), tc.wantErr) {
				t.Fatalf("compareForkPins error = %v, want error containing %q", err, tc.wantErr)
			}
		})
	}
}
