package directconn

import (
	"errors"
	"net/netip"
	"slices"
	"strconv"
	"testing"

	"github.com/darthShadow/shunpike/engine"
)

func TestFeatureStates(t *testing.T) {
	const request = 7 << 20
	base := engine.CapabilityReport{Platform: "linux", GSO: engine.Supported, GRO: engine.Unsupported, DF: engine.SupportUnknown, ReceiveBuffer: engine.BufferReport{Requested: request, Granted: 8 << 20, ForceErrno: "EPERM"}, SendBuffer: engine.BufferReport{Requested: request, Granted: 14 << 20, Forced: true}}
	testLocalFeatureStates(t, request, base)
	testNetworkFeatureStates(t, base)
	testUnsupportedPlatformFeatureStates(t)
}

func testLocalFeatureStates(t *testing.T, request int, base engine.CapabilityReport) {
	t.Helper()
	for _, tc := range []struct {
		name                  string
		held                  bool
		caps                  engine.CapabilityReport
		target, state, reason string
		capErr                error
	}{
		{"receive capped", false, base, "socket_receive_buffer", "capped", "no_cap_net_admin", nil},
		{"privilege dropped", true, base, "socket_receive_buffer", "capped", "net_admin_dropped", nil},
		{"send doubled", false, base, "socket_send_buffer", "on", "", nil},
		{"GSO", false, base, "gso", "on", "", nil}, {"GRO", false, base, "gro", "off", "kernel_unsupported", nil}, {"DF unknown", false, base, "pmtu_fallback", "unknown", "not_measured", nil},
		{"admin forced", false, base, "cap_net_admin", "on", "", nil},
		{"capability probe failed", false, engine.CapabilityReport{Platform: "linux"}, "gso", "unknown", "not_measured", errors.New("capability probe failed")},
	} {
		t.Run(tc.name, func(t *testing.T) {
			rows := featureStates(settings{enabled: true, portMapping: true}, tc.held, tc.caps, tc.capErr, engine.NATReport{}, nil, engine.PortMappingReport{}, nil)
			f := feature(t, rows, tc.target)
			if f.State != tc.state || f.Reason != tc.reason {
				t.Fatalf("feature=%+v, want %s/%s", f, tc.state, tc.reason)
			}
			if tc.capErr != nil {
				for _, row := range rows {
					if row.Kind == "local" && row.Feature != "direct" && (row.State != "unknown" || row.Reason != "not_measured") {
						t.Fatalf("failed capability probe row = %+v", row)
					}
				}
				if direct := feature(t, rows, "direct"); direct.State != "on" || direct.Reason != "" {
					t.Fatalf("direct toggle after probe failure = %+v", direct)
				}
			}
		})
	}
	for _, held := range []bool{false, true} {
		caps := base
		caps.SendBuffer.Forced = false
		caps.SendBuffer.ForceErrno = "EPERM"
		f := feature(t, featureStates(settings{}, held, caps, nil, engine.NATReport{}, nil, engine.PortMappingReport{}, nil), "cap_net_admin")
		want := "no_cap_net_admin"
		if held {
			want = "net_admin_dropped"
		}
		if f.State != "off" || f.Reason != want {
			t.Fatalf("admin=%+v", f)
		}
	}
	for _, tc := range []struct {
		name, target           string
		buffer                 engine.BufferReport
		state, reason, granted string
	}{
		{"forced limit", "socket_receive_buffer", engine.BufferReport{Requested: request, Granted: 8 << 20, Forced: true}, "capped", "limit", "4194304"},
		{"force failure", "socket_receive_buffer", engine.BufferReport{Requested: request, Granted: 8 << 20, ForceErrno: "EINVAL"}, "capped", "force_failed", "4194304"},
		{"receive usable grant", "socket_receive_buffer", engine.BufferReport{Requested: request, Granted: 14 << 20, Forced: true}, "on", "", "7340032"},
		{"send usable grant", "socket_send_buffer", engine.BufferReport{Requested: request, Granted: 14 << 20, Forced: true}, "on", "", "7340032"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			caps := base
			if tc.target == "socket_send_buffer" {
				caps.SendBuffer = tc.buffer
			} else {
				caps.ReceiveBuffer = tc.buffer
			}
			f := feature(t, featureStates(settings{}, false, caps, nil, engine.NATReport{}, nil, engine.PortMappingReport{}, nil), tc.target)
			if f.State != tc.state || f.Reason != tc.reason {
				t.Fatalf("buffer=%+v", f)
			}
			if want := strconv.Itoa(request); f.Requested != want || f.Granted != tc.granted {
				t.Errorf("Requested/Granted = %s/%s, want %s/%s", f.Requested, f.Granted, want, tc.granted)
			}
		})
	}
}

func testNetworkFeatureStates(t *testing.T, base engine.CapabilityReport) {
	t.Helper()
	nat := engine.NATReport{UDP: true, IPv4Reply: true, IPv6Reply: true, GlobalIPv4: netip.MustParseAddrPort("192.0.2.1:1234"), GlobalIPv6: netip.MustParseAddrPort("[2001:db8::1]:1234"), MappingVariesByDest: engine.TriNo}
	rows := featureStates(settings{enabled: true, portMapping: true}, false, base, nil, nat, nil, engine.PortMappingReport{UPnP: true, PMP: true, PCP: true}, nil)
	names := make([]string, 0, len(rows))
	for _, row := range rows {
		names = append(names, row.Feature)
	}
	want := []string{"direct", "gso", "gro", "pmtu_fallback", "socket_receive_buffer", "socket_send_buffer", "cap_net_admin", "nat_mapping", "ipv4", "ipv6", "nat_hairpin", "port_mapping", "reachability"}
	if !slices.Equal(names, want) {
		t.Errorf("features=%v, want %v", names, want)
	}
	for _, name := range []string{"direct", "nat_mapping", "ipv4", "ipv6", "port_mapping"} {
		if f := feature(t, rows, name); f.State != "on" {
			t.Fatalf("%s=%+v", name, f)
		}
	}
	if f := feature(t, rows, "port_mapping"); f.Detail != "upnp,pmp,pcp" {
		t.Fatalf("protocols=%+v", f)
	}
	for _, name := range []string{"nat_hairpin", "reachability"} {
		if f := feature(t, rows, name); f.State != "unknown" || f.Reason != "not_measured" {
			t.Fatalf("%s=%+v", name, f)
		}
	}
	if f := feature(t, rows, "reachability"); f.Detail != "192.0.2.1:1234" {
		t.Fatalf("mapped address=%+v", f)
	}
	for _, tc := range []struct {
		name, target string
		nat          engine.NATReport
		reason       string
	}{
		{"no UDP", "nat_mapping", engine.NATReport{}, "probe_failed"},
		{"IPv4 no UDP", "ipv4", engine.NATReport{IPv4Probed: true, HasIPv4Address: true}, "probe_failed"},
		{"IPv6 no UDP", "ipv6", engine.NATReport{IPv6Probed: true, HasIPv6Address: true}, "probe_failed"},
		{"IPv4 only", "ipv6", engine.NATReport{UDP: true, IPv4Reply: true, IPv4Probed: true, IPv6Probed: true, HasIPv4Address: true, HasIPv6Address: true}, "not_available"},
		{"IPv6 only", "ipv4", engine.NATReport{UDP: true, IPv6Reply: true, IPv4Probed: true, IPv6Probed: true, HasIPv4Address: true, HasIPv6Address: true}, "not_available"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			rows := featureStates(settings{enabled: true}, false, base, nil, tc.nat, nil, engine.PortMappingReport{}, nil)
			f := feature(t, rows, tc.target)
			if f.State != "off" || f.Reason != tc.reason {
				t.Fatalf("feature=%+v, want off/%s", f, tc.reason)
			}
		})
	}
	v6only := nat
	v6only.GlobalIPv4 = netip.AddrPort{}
	if f := feature(t, featureStates(settings{enabled: true}, false, base, nil, v6only, nil, engine.PortMappingReport{}, nil), "reachability"); f.Detail != "[2001:db8::1]:1234" {
		t.Fatalf("IPv6 mapped=%+v", f)
	}
	for _, tri := range []engine.Tri{engine.TriYes, engine.TriUnknown} {
		nat.MappingVariesByDest = tri
		f := feature(t, featureStates(settings{enabled: true}, false, base, nil, nat, nil, engine.PortMappingReport{}, nil), "nat_mapping")
		want := "mapping_varies"
		if tri == engine.TriUnknown {
			want = "not_measured"
		}
		if f.Reason != want {
			t.Fatalf("mapping=%+v", f)
		}
	}
	for _, mapping := range []engine.PortMappingReport{{NoGateway: true}, {}} {
		f := feature(t, featureStates(settings{enabled: true, portMapping: true}, false, base, nil, nat, nil, mapping, nil), "port_mapping")
		want := "gateway_unsupported"
		if mapping.NoGateway {
			want = "no_gateway"
		}
		if f.State != "off" || f.Reason != want {
			t.Fatalf("gateway=%+v", f)
		}
	}
	rows = featureStates(settings{enabled: true, portMapping: true}, false, base, nil, nat, errors.New("NAT failed"), engine.PortMappingReport{}, errors.New("mapping failed"))
	for _, name := range []string{"nat_mapping", "ipv4", "ipv6", "port_mapping"} {
		f := feature(t, rows, name)
		if f.State != "degraded" || f.Reason != "probe_failed" {
			t.Fatalf("failure=%+v", f)
		}
	}
}

func testUnsupportedPlatformFeatureStates(t *testing.T) {
	t.Helper()
	rows := featureStates(settings{enabled: true}, false, engine.CapabilityReport{Platform: "darwin"}, nil, engine.NATReport{}, nil, engine.PortMappingReport{}, nil)
	for _, f := range rows {
		if f.Kind != "local" {
			continue
		}
		if f.Requested != "" || f.Granted != "" {
			t.Fatalf("unmeasured platform byte counts = %+v", f)
		}
		if f.State != "off" || f.Reason != "unsupported_platform" {
			t.Fatalf("platform=%+v", f)
		}
	}
}

// familyEvidence is what the probe measured in one address family.
type familyEvidence struct{ reply, sent, have bool }

// The ipv4 and ipv6 rows say only what the probe measured for their family: a
// reply, a send that got none, or no send because the host has no address in the
// family. A family the probe did not try stays unknown when the host could have
// used it, and the configured STUN servers no longer decide.
func TestFamilyRowsFromProbeEvidence(t *testing.T) {
	base := engine.CapabilityReport{Platform: "linux"}
	for _, tc := range []struct {
		name        string
		probeErr    bool
		own, other  familyEvidence
		state, rsn  string
		detailOfOwn bool
	}{
		{name: "probe error", probeErr: true, own: familyEvidence{true, true, true}, state: "degraded", rsn: "probe_failed"},
		{name: "a reply in this family", own: familyEvidence{true, true, true}, state: "on", detailOfOwn: true},
		{name: "a reply here and none sent in the other family", own: familyEvidence{true, true, true}, other: familyEvidence{}, state: "on", detailOfOwn: true},
		{name: "not sent, no address in the family", own: familyEvidence{}, other: familyEvidence{true, true, true}, state: "off", rsn: "not_available"},
		{name: "not sent, the host has an address in it", own: familyEvidence{have: true}, other: familyEvidence{true, true, true}, state: "unknown", rsn: "not_measured"},
		{name: "not sent, the host has an address, and no reply at all", own: familyEvidence{have: true}, other: familyEvidence{}, state: "unknown", rsn: "not_measured"},
		{name: "sent, no reply in any family", own: familyEvidence{sent: true, have: true}, other: familyEvidence{sent: true, have: true}, state: "off", rsn: "probe_failed"},
		{name: "sent, a reply only in the other family", own: familyEvidence{sent: true, have: true}, other: familyEvidence{true, true, true}, state: "off", rsn: "not_available"},
	} {
		for _, family := range []string{"ipv4", "ipv6"} {
			t.Run(tc.name+" "+family, func(t *testing.T) {
				nat := engine.NATReport{UDP: tc.own.reply || tc.other.reply}
				if family == "ipv4" {
					nat.IPv4Reply, nat.IPv4Probed, nat.HasIPv4Address = tc.own.reply, tc.own.sent, tc.own.have
					nat.IPv6Reply, nat.IPv6Probed, nat.HasIPv6Address = tc.other.reply, tc.other.sent, tc.other.have
					nat.GlobalIPv4 = netip.MustParseAddrPort("192.0.2.1:1234")
				} else {
					nat.IPv6Reply, nat.IPv6Probed, nat.HasIPv6Address = tc.own.reply, tc.own.sent, tc.own.have
					nat.IPv4Reply, nat.IPv4Probed, nat.HasIPv4Address = tc.other.reply, tc.other.sent, tc.other.have
					nat.GlobalIPv6 = netip.MustParseAddrPort("[2001:db8::1]:1234")
				}
				var natErr error
				if tc.probeErr {
					natErr = errors.New("NAT failed")
				}
				f := feature(t, featureStates(settings{enabled: true}, false, base, nil, nat, natErr, engine.PortMappingReport{}, nil), family)
				if f.State != tc.state || f.Reason != tc.rsn {
					t.Fatalf("%s = %s/%s, want %s/%s", family, f.State, f.Reason, tc.state, tc.rsn)
				}
				wantDetail := ""
				if tc.detailOfOwn {
					wantDetail = nat.GlobalIPv4.String()
					if family == "ipv6" {
						wantDetail = nat.GlobalIPv6.String()
					}
				}
				if f.Detail != wantDetail {
					t.Fatalf("%s detail = %q, want %q", family, f.Detail, wantDetail)
				}
			})
		}
	}
}

// The case the old rule got wrong: the probe sent nothing in IPv6, so nothing
// shows that IPv6 is unavailable, and the host has an IPv6 address. The server is
// a host name, which the old rule took to reach both families, so it answered off
// where the row now answers unknown.
func TestFamilyRowIPv6NotSentIsNotOff(t *testing.T) {
	nat := engine.NATReport{UDP: true, IPv4Reply: true, IPv4Probed: true, HasIPv4Address: true, HasIPv6Address: true, GlobalIPv4: netip.MustParseAddrPort("192.0.2.1:1234")}
	f := feature(t, featureStates(settings{enabled: true, stunServers: "stun.example.test:3478"}, false, engine.CapabilityReport{Platform: "linux"}, nil, nat, nil, engine.PortMappingReport{}, nil), "ipv6")
	if f.State != "unknown" || f.Reason != "not_measured" {
		t.Fatalf("ipv6 = %s/%s, want unknown/not_measured", f.State, f.Reason)
	}
}
