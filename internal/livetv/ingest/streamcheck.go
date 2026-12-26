package ingest

import (
	"context"
	"errors"
	"net/netip"
	"net/url"
	"strings"

	"github.com/Silo-Server/silo-server/internal/livetv"
)

// streamCheckHosts is how many distinct stream hosts a source test checks:
// a source's streams are commonly on one host or a few.
const streamCheckHosts = 4

// refusedStreamAddress reports whether the rule a tune is held to refuses
// one of the channels' stream addresses, checking up to streamCheckHosts
// distinct hosts in lineup order with livetv.CheckAddress under policy,
// the source's stream policy. It sends nothing to an address and opens no
// connection; each name is resolved under CheckAddress's own bound, so one
// slow name costs the next host nothing.
//
// A name that does not resolve is no verdict: the tune answers it as a
// source to try again, and the check goes on to the next host. An error is
// ctx's: the test was canceled or ran out of time before the check could
// answer, and the caller fails the test rather than pass it.
func refusedStreamAddress(ctx context.Context, policy livetv.AddressPolicy, channels []livetv.LineupChannel) (bool, error) {
	// The configured port and every other port on that host can have
	// different verdicts. Sample them separately within the same DNS budget.
	type sample struct {
		host           string
		localException bool
	}
	seen := map[sample]bool{}
	for _, channel := range channels {
		if len(seen) >= streamCheckHosts {
			break
		}
		u, err := url.Parse(channel.Locator.Reveal())
		if err != nil {
			continue
		}
		key := sample{hostKey(u.Hostname()), policy.PermitsLocal(u.Hostname(), livetv.HTTPPort(u))}
		if seen[key] {
			continue
		}
		seen[key] = true
		switch err := livetv.CheckAddress(ctx, policy, u); {
		case err == nil, errors.Is(err, livetv.ErrUpstreamUnavailable):
		case errors.Is(err, livetv.ErrBlockedAddress):
			return true, nil
		default:
			return false, err
		}
	}
	return false, nil
}

// hostKey is a host as the sample counts it: an address literal in its
// one spelling (an IPv4 address carried in IPv6 as the IPv4 address), a
// name in lower case without a trailing dot.
func hostKey(host string) string {
	if addr, err := netip.ParseAddr(host); err == nil {
		return addr.Unmap().WithZone("").String()
	}
	return strings.TrimSuffix(strings.ToLower(host), ".")
}

// withStreamCheck is a test's result once the source's stream addresses
// are checked: blocked_address when the rule refuses one, the check's
// error when it could not answer.
func withStreamCheck(ctx context.Context, result livetv.TestResult, policy livetv.AddressPolicy, channels []livetv.LineupChannel) (livetv.TestResult, error) {
	refused, err := refusedStreamAddress(ctx, policy, channels)
	if err != nil {
		return livetv.TestResult{}, err
	}
	if refused {
		result.OK, result.Failure = false, livetv.FailureBlockedAddress
	}
	return result, nil
}
