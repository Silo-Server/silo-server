package directconn

import (
	"strconv"
	"strings"

	"github.com/darthShadow/shunpike/engine"
)

const (
	featureDirect       = "direct"
	featureIPv6         = "ipv6"
	featureReachability = "reachability"
	featureNATMapping   = "nat_mapping"
	kindLocal           = "local"
	stateOn             = "on"
	stateOff            = "off"
	stateUnknown        = "unknown"
	stateDegraded       = "degraded"
	reasonDisabled      = "disabled"
	reasonNotMeasured   = "not_measured"
	reasonProbeFailed   = "probe_failed"
	reasonMappingVaries = "mapping_varies"
)

func featureStates(cfg settings, heldAtStart bool, caps engine.CapabilityReport, capErr error, nat engine.NATReport, natErr error, mapping engine.PortMappingReport, mappingErr error) []Feature {
	return append(localFeatureStates(cfg, heldAtStart, caps, capErr), networkFeatureStates(cfg, nat, natErr, mapping, mappingErr)...)
}

func localFeatureStates(cfg settings, heldAtStart bool, caps engine.CapabilityReport, capErr error) []Feature {
	rows := []Feature{{Feature: featureDirect, Kind: kindLocal, State: stateOff, Reason: reasonDisabled}}
	if cfg.enabled {
		rows[0].State = stateOn
		rows[0].Reason = ""
	}
	for _, item := range []struct {
		name    string
		support engine.Support
	}{{"gso", caps.GSO}, {"gro", caps.GRO}, {"pmtu_fallback", caps.DF}} {
		f := Feature{Feature: item.name, Kind: kindLocal, State: stateUnknown, Reason: reasonNotMeasured}
		switch item.support {
		case engine.Supported:
			f.State = stateOn
			f.Reason = ""
		case engine.Unsupported:
			f.State = stateOff
			f.Reason = "kernel_unsupported"
		}
		rows = append(rows, f)
	}
	for _, item := range []struct {
		name   string
		buffer engine.BufferReport
	}{{"socket_receive_buffer", caps.ReceiveBuffer}, {"socket_send_buffer", caps.SendBuffer}} {
		b := item.buffer
		f := Feature{Feature: item.name, Kind: kindLocal, State: "capped"}
		if b.Requested > 0 {
			f.Requested = strconv.Itoa(b.Requested)
			// Linux doubles socket-buffer readbacks; report usable bytes (socket(7)).
			f.Granted = strconv.Itoa(b.Granted / 2)
		}
		switch {
		case b.Requested > 0 && b.Granted >= 2*b.Requested:
			f.State = stateOn
		case b.Forced:
			f.Reason = "limit"
		case b.ForceErrno == "EPERM" && heldAtStart:
			f.Reason = "net_admin_dropped"
		case b.ForceErrno == "EPERM":
			f.Reason = "no_cap_net_admin"
		default:
			f.Reason = "force_failed"
		}
		rows = append(rows, f)
	}
	admin := Feature{Feature: "cap_net_admin", Kind: kindLocal, State: stateOff, Reason: "no_cap_net_admin"}
	if caps.ReceiveBuffer.Forced || caps.SendBuffer.Forced {
		admin.State = stateOn
		admin.Reason = ""
	} else if heldAtStart {
		admin.Reason = "net_admin_dropped"
	}
	rows = append(rows, admin)
	for i := range rows {
		if caps.Platform != "linux" {
			rows[i].State = stateOff
			rows[i].Reason = "unsupported_platform"
		} else if capErr != nil && rows[i].Feature != featureDirect {
			rows[i].State = stateUnknown
			rows[i].Reason = reasonNotMeasured
		}
	}
	return rows
}

func networkFeatureStates(cfg settings, nat engine.NATReport, natErr error, mapping engine.PortMappingReport, mappingErr error) []Feature {
	rows := make([]Feature, 0, 6)
	for _, name := range []string{featureNATMapping, "ipv4", featureIPv6, "nat_hairpin", "port_mapping", featureReachability} {
		f := Feature{Feature: name, Kind: "network", State: stateOff, Reason: reasonDisabled}
		if !cfg.enabled {
			rows = append(rows, f)
			continue
		}
		f.State = stateUnknown
		f.Reason = reasonNotMeasured
		switch name {
		case featureNATMapping:
			f.Detail = observedAddress(nat)
			switch {
			case natErr != nil:
				f.State = stateDegraded
				f.Reason = reasonProbeFailed
			case !nat.UDP:
				f.State = stateOff
				f.Reason = reasonProbeFailed
			case nat.MappingVariesByDest == engine.TriNo:
				f.State = stateOn
				f.Reason = ""
			case nat.MappingVariesByDest == engine.TriYes:
				f.State = stateDegraded
				f.Reason = reasonMappingVaries
			}
		case "ipv4", featureIPv6:
			// The row says only what the probe measured for its family: a reply, a
			// send that got none, or that nothing was sent because the host has no
			// address in the family. A family the probe did not try stays unknown
			// when the host could have used it.
			reply, addr, sent, have := nat.IPv4Reply, nat.GlobalIPv4, nat.IPv4Probed, nat.HasIPv4Address
			if name == featureIPv6 {
				reply, addr, sent, have = nat.IPv6Reply, nat.GlobalIPv6, nat.IPv6Probed, nat.HasIPv6Address
			}
			switch {
			case natErr != nil:
				f.State = stateDegraded
				f.Reason = reasonProbeFailed
			case reply:
				f.State = stateOn
				f.Reason = ""
				if addr.IsValid() {
					f.Detail = addr.String()
				}
			case !sent && !have:
				f.State = stateOff
				f.Reason = "not_available"
			case !sent:
				// The host has an address in this family and the probe did not use it,
				// so f stays unknown/not_measured, also when no reply came at all.
			case !nat.UDP:
				f.State = stateOff
				f.Reason = reasonProbeFailed
			default:
				f.State = stateOff
				f.Reason = "not_available"
			}
		case "port_mapping":
			switch {
			case !cfg.portMapping:
				f.State = stateOff
				f.Reason = "admin_off"
			case mappingErr != nil:
				f.State = stateDegraded
				f.Reason = reasonProbeFailed
			case mapping.NoGateway:
				f.State = stateOff
				f.Reason = "no_gateway"
			default:
				var protocols []string
				if mapping.UPnP {
					protocols = append(protocols, "upnp")
				}
				if mapping.PMP {
					protocols = append(protocols, "pmp")
				}
				if mapping.PCP {
					protocols = append(protocols, "pcp")
				}
				f.State = stateOff
				f.Reason = "gateway_unsupported"
				if len(protocols) > 0 {
					f.State = stateOn
					f.Reason = ""
					f.Detail = strings.Join(protocols, ",")
				}
			}
		case featureReachability:
			f.Detail = observedAddress(nat)
		}
		rows = append(rows, f)
	}
	return rows
}

func observedAddress(nat engine.NATReport) string {
	if nat.GlobalIPv4.IsValid() {
		return nat.GlobalIPv4.String()
	}
	if nat.GlobalIPv6.IsValid() {
		return nat.GlobalIPv6.String()
	}
	return ""
}
