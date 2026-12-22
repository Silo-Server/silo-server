package nodepool

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/netip"
	"net/url"
	"strconv"
	"syscall"
	"time"

	"github.com/Silo-Server/silo-server/internal/nodeauth"
)

// addressCheckTimeout bounds one check of an address a node reported.
const addressCheckTimeout = 5 * time.Second

// DockerHostName is the address a Mac node reports when the server it uses
// is Docker Desktop on the same Mac: the container reaches the Mac there.
const DockerHostName = "host.docker.internal"

var (
	// ErrAddressNotAllowed refuses a reported address outside the private,
	// carrier-grade NAT (Tailscale) and Docker host ranges.
	ErrAddressNotAllowed = errors.New("address is not a private network address")
	// ErrAddressNotThisNode reports an address where something answered but
	// could not prove it holds the node's key.
	ErrAddressNotThisNode = errors.New("the service at this address is not this node")
)

var cgnat = netip.MustParsePrefix("100.64.0.0/10")

// schemeHTTP is the only scheme a node listens on.
const schemeHTTP = "http"

// allowedNodeIP is the range rule for an automatic address: private
// (RFC 1918 and IPv6 unique local) or carrier-grade NAT, which Tailscale
// numbers its devices from. It is hygiene, not a boundary: a node's key holder
// can already declare any URL.
func allowedNodeIP(ip netip.Addr) bool {
	ip = ip.Unmap()
	if ip.IsLoopback() || ip.IsLinkLocalUnicast() || ip.IsUnspecified() || ip.IsMulticast() {
		return false
	}
	return ip.IsPrivate() || cgnat.Contains(ip)
}

// ParseReportedAddress checks the URL a node reports for itself: plain http,
// an IP address in the allowed ranges or DockerHostName, a port, and nothing
// else. It returns the URL in the form the node row stores.
func ParseReportedAddress(raw string) (string, error) {
	u, err := url.Parse(raw)
	if err != nil || u.Scheme != schemeHTTP || u.User != nil || (u.Path != "" && u.Path != "/") || u.RawQuery != "" || u.Fragment != "" {
		return "", fmt.Errorf("%w: want http://<address>:<port>", ErrAddressNotAllowed)
	}
	port, err := strconv.Atoi(u.Port())
	if err != nil || port < 1 || port > 65535 {
		return "", fmt.Errorf("%w: missing port", ErrAddressNotAllowed)
	}
	host := u.Hostname()
	if host != DockerHostName {
		ip, err := netip.ParseAddr(host)
		if err != nil || !allowedNodeIP(ip) {
			return "", ErrAddressNotAllowed
		}
	}
	return schemeHTTP + "://" + net.JoinHostPort(host, strconv.Itoa(port)), nil
}

// AddressChecker proves a node answers at an address: it sends the node an
// identity challenge signed with the node's key (nodeauth.IdentifyPath) and
// accepts only the answer that key's holder can make.
type AddressChecker struct {
	ranged   *http.Client // automatic addresses: allowed ranges, enforced at dial time
	unranged *http.Client // pinned addresses an administrator typed
}

// NewAddressChecker returns a checker with its own connections.
func NewAddressChecker() *AddressChecker {
	return &AddressChecker{ranged: addressCheckClient(true), unranged: addressCheckClient(false)}
}

func addressCheckClient(ranged bool) *http.Client {
	dialer := &net.Dialer{Timeout: addressCheckTimeout}
	if ranged {
		// Checked on the address actually dialed, after name resolution, so a
		// name cannot resolve somewhere the URL check would refuse.
		dialer.Control = func(_, address string, _ syscall.RawConn) error {
			ap, err := netip.ParseAddrPort(address)
			if err != nil || !allowedNodeIP(ap.Addr()) {
				return ErrAddressNotAllowed
			}
			return nil
		}
	}
	return &http.Client{
		Timeout: addressCheckTimeout,
		Transport: &http.Transport{
			DialContext:         dialer.DialContext,
			DisableKeepAlives:   true,
			TLSHandshakeTimeout: addressCheckTimeout,
		},
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
	}
}

// Check proves node nodeID, holding key, answers at nodeURL. ranged applies
// the automatic-address range rule; a pinned URL an administrator typed is
// checked without it.
func (c *AddressChecker) Check(ctx context.Context, nodeURL string, nodeID int, key string, ranged bool) error {
	challengeBytes := make([]byte, 24)
	if _, err := rand.Read(challengeBytes); err != nil {
		return err
	}
	challenge := hex.EncodeToString(challengeBytes)
	ctx, cancel := context.WithTimeout(ctx, addressCheckTimeout)
	defer cancel()
	target, err := url.JoinPath(nodeURL, nodeauth.IdentifyPath)
	if err != nil {
		return err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, target+"?c="+challenge, nil)
	if err != nil {
		return err
	}
	if err := nodeauth.SignWithKey(req, nodeURL, key); err != nil {
		return err
	}
	client := c.unranged
	if ranged {
		client = c.ranged
	}
	resp, err := client.Do(req)
	if err != nil {
		return err
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("%w (HTTP %d)", ErrAddressNotThisNode, resp.StatusCode)
	}
	var answer struct {
		NodeID int    `json:"node_id"`
		Proof  string `json:"proof"`
	}
	if err := json.NewDecoder(io.LimitReader(resp.Body, 4<<10)).Decode(&answer); err != nil {
		return ErrAddressNotThisNode
	}
	if answer.NodeID != nodeID || !nodeauth.CheckIdentifyProof(key, challenge, nodeID, answer.Proof) {
		return ErrAddressNotThisNode
	}
	return nil
}
