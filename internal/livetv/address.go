package livetv

import (
	"context"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/netip"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"
	"unicode/utf8"

	"github.com/Silo-Server/silo-server/internal/buildinfo"
	"github.com/Silo-Server/silo-server/internal/netguard"
)

// AddressPolicy says which addresses a source, a guide source or one of
// their artwork fetches may connect to. It is the whole rule, and
// GuardedClient, or StreamClient for a playlist's channels, is the one way to
// make a request under it: the source and guide parts call it and write no
// address check of their own.
//
// Refused always, whatever the flag: loopback, link-local, unspecified,
// multicast and broadcast addresses; the cloud metadata addresses, which are
// link-local at most providers and listed by name where they are not
// (metadataRanges). On the server's own interfaces only the source's
// explicitly configured host and port can qualify (ForSource).
//
// Refused unless AllowPrivate: private-network addresses (10/8, 172.16/12,
// 192.168/16, fc00::/7, fec0::/10) and the carrier and benchmark ranges
// (100.64/10, 198.18/15). AllowPrivate admits all of them, not one origin:
// with it on, a redirect or a later answer of the name may lead to any host
// of the server's private networks, its own database or cache on a container
// network included, since those are not the server's own addresses. That is
// what an administrator turns on, and the admin text says so. It ends where a
// StreamClient follows a redirect from https to http.
//
// Who sets it: a playlist or guide source's administrator, with
// allow_private. A tuner source always has it, since a tuner is a device on
// the server's network; in exchange a tuner source reaches one device only,
// on any of its ports, since such a device commonly answers its documents on
// one port and serves its streams on another. Two things hold it there. Its
// adapter rejects every lineup entry that is not on the device's host
// (SameDevice, RejectOtherHost). And its client is made with DeviceHost set,
// so that every connection it opens, for the first request or after a
// redirect, during a refresh or a tune, goes to an address of the device
// and nowhere else. The rest of the rule applies as to any source: a device
// "at" a loopback or metadata address is refused. A device on this
// server is held to the configured port too.
//
// An IPv6 address that carries an IPv4 address is judged by the address it
// carries: IPv4-mapped (::ffff:a.b.c.d), IPv4-compatible (::a.b.c.d),
// IPv4-translated (::ffff:0:a.b.c.d), 6to4 (2002::/16) and the well-known
// NAT64 prefix (64:ff9b::/96). So a server on an IPv6-only network behind
// DNS64 reaches an IPv4-only provider, and reaches nothing through NAT64
// that it could not reach directly. Teredo (2001::/32) and the local-use
// NAT64 prefix (64:ff9b:1::/48) are refused.
//
// Everything else, a public address, is allowed.
type AddressPolicy struct {
	AllowPrivate bool
	// Only ForSource sets these. A playlist entry, redirect, or discovery
	// reply cannot grant itself access to another service on this server.
	localHost, localPort string
	// DeviceHost, when set, holds a client to one device: it connects only
	// to the addresses this host name or address literal resolves to, on
	// any otherwise permitted port. A tuner sets it to its base host.
	DeviceHost string
	// allowLoopback lets this package's tests reach an httptest server. It is
	// unexported, so nothing else can set it.
	allowLoopback bool
}

// ForSource binds the same-host exception to the address an administrator
// supplied. Call only with the configured URL, never a downstream URL.
func (p AddressPolicy) ForSource(base *url.URL) AddressPolicy {
	p.localHost, p.localPort = "", ""
	if p.AllowPrivate && base != nil && base.Port() != "" {
		p.localHost, p.localPort = base.Hostname(), base.Port()
	}
	return p
}

// PermitsLocal reports whether the destination qualifies for the source's
// local port exception. The address itself still has to pass the policy.
func (p AddressPolicy) PermitsLocal(host, port string) bool {
	if !p.AllowPrivate || p.localHost == "" || !strings.EqualFold(host, p.localHost) || port != p.localPort {
		return false
	}
	number, err := strconv.ParseUint(port, 10, 16)
	if err != nil {
		return false
	}
	switch number {
	case 0, 8080, 8096, 13378, 5432, 6379, 26379, 7700: // standard listeners, PostgreSQL, Redis, Sentinel, Meilisearch
		return false
	}
	return !netguard.LocalPortReserved(uint16(number))
}

// A deployment with dynamically assigned backing services must refresh
// their port reservations before admitting a new same-host connection.
// The application installs this once, before it starts serving requests.
var localPortRefresh atomic.Pointer[func(context.Context) bool]

func RegisterLocalPortRefresh(ctx context.Context, refresh func(context.Context) bool) {
	localPortRefresh.Store(&refresh)
	context.AfterFunc(ctx, func() { localPortRefresh.CompareAndSwap(&refresh, nil) })
}

// MaxRedirects is how many redirects a guarded request follows.
const MaxRedirects = 5

// errRedirectLoop is a source that redirects past MaxRedirects: one that
// cannot be reached, not an address the policy refuses.
var errRedirectLoop = fmt.Errorf("%w: too many redirects", ErrUpstreamUnavailable)

// ErrBlockedAddress is an address the policy refuses. It is ErrUpstreamDenied
// too, and a refresh or a test reports it as FailureBlockedAddress.
var ErrBlockedAddress = fmt.Errorf("%w: address not allowed", ErrUpstreamDenied)

var (
	privateRanges = mustPrefixes("10.0.0.0/8", "172.16.0.0/12", "192.168.0.0/16", "fc00::/7", "100.64.0.0/10", "198.18.0.0/15")
	// Ranges no source is ever in, beside what netip classifies: this
	// network, documentation and reserved space, and the IPv4-mapped forms
	// are unmapped before any check.
	neverRanges = mustPrefixes("0.0.0.0/8", "192.0.0.0/24", "192.0.2.0/24", "198.51.100.0/24", "203.0.113.0/24", "240.0.0.0/4", "2001:db8::/32",
		"2001::/32", "64:ff9b:1::/48")
	// metadataRanges are the cloud metadata and platform addresses that are
	// not link-local, and so would pass as private or public: two providers'
	// IPv6 metadata addresses, another's metadata address inside the carrier
	// range, and a platform address in public space.
	metadataRanges = mustPrefixes("fd00:ec2::/32", "fd20:ce::254/128", "100.100.100.200/32", "168.63.129.16/32")
	siteLocal      = netip.MustParsePrefix("fec0::/10")
	sixToFour      = netip.MustParsePrefix("2002::/16")
	// embeddingRanges carry an IPv4 address in their last four bytes.
	embeddingRanges = mustPrefixes("::/96", "::ffff:0:0:0/96", "64:ff9b::/96")
)

// carried returns the IPv4 address an IPv6 address carries, when it is of a
// form that carries one.
func carried(addr netip.Addr) (netip.Addr, bool) {
	if !addr.Is6() || addr == netip.IPv6Unspecified() || addr == netip.IPv6Loopback() {
		return netip.Addr{}, false
	}
	raw := addr.As16()
	switch {
	case sixToFour.Contains(addr):
		return netip.AddrFrom4([4]byte(raw[2:6])), true
	case inAny(addr, embeddingRanges):
		return netip.AddrFrom4([4]byte(raw[12:16])), true
	}
	return netip.Addr{}, false
}

// SameDevice reports whether candidate is on base's host, on any port and
// with either scheme: host names compared without case, or, when candidate
// names an address literal, that address being one of deviceAddrs (the
// addresses base's host resolved to, when the caller has them: a lineup
// lists address literals even where an administrator typed the device's
// name). It is how a tuner's lineup is held to its device at a refresh;
// AddressPolicy.DeviceHost holds the connections.
func SameDevice(base, candidate *url.URL, deviceAddrs ...netip.Addr) bool {
	if base == nil || candidate == nil || base.Hostname() == "" || candidate.Hostname() == "" {
		return false
	}
	if strings.EqualFold(base.Hostname(), candidate.Hostname()) {
		return true
	}
	literal, err := netip.ParseAddr(candidate.Hostname())
	if err != nil {
		return false
	}
	literal = literal.Unmap().WithZone("")
	for _, addr := range deviceAddrs {
		if addr.Unmap().WithZone("") == literal {
			return true
		}
	}
	return false
}

// SameOrigin reports whether candidate has base's scheme, host and port. It
// decides which requests carry a source's own headers: the same host and port
// over another scheme does not, since that may be the same request in clear.
func SameOrigin(base, candidate *url.URL) bool {
	return SameHost(base, candidate) && strings.EqualFold(base.Scheme, candidate.Scheme)
}

// SameHost reports whether candidate is on base's host and port, compared
// without case and with each scheme's default port filled in. A tuner is held
// to its device by SameDevice, which ignores the port.
func SameHost(base, candidate *url.URL) bool {
	if base == nil || candidate == nil {
		return false
	}
	return base.Hostname() != "" && strings.EqualFold(base.Hostname(), candidate.Hostname()) && HTTPPort(base) == HTTPPort(candidate)
}

// HTTPPort returns the explicit port or the HTTP scheme default.
func HTTPPort(u *url.URL) string {
	if p := u.Port(); p != "" {
		return p
	}
	if u.Scheme == schemeHTTPS {
		return "443"
	}
	return "80"
}

func mustPrefixes(cidrs ...string) []netip.Prefix {
	out := make([]netip.Prefix, len(cidrs))
	for i, cidr := range cidrs {
		out[i] = netip.MustParsePrefix(cidr)
	}
	return out
}

func inAny(addr netip.Addr, ranges []netip.Prefix) bool {
	for _, r := range ranges {
		if r.Contains(addr) {
			return true
		}
	}
	return false
}

// Allows checks an IP without a destination port. An address on this server
// requires a full endpoint check and is always refused here.
func (p AddressPolicy) Allows(addr netip.Addr, own []netip.Addr) bool {
	return p.allowsEndpoint(addr, own, "", "")
}

func (p AddressPolicy) allowsEndpoint(addr netip.Addr, own []netip.Addr, host, port string) bool {
	addr = addr.Unmap().WithZone("")
	if !addr.IsValid() {
		return false
	}
	if inner, ok := carried(addr); ok {
		return p.Allows(inner, own)
	}
	if addr.IsLoopback() {
		return p.allowLoopback
	}
	switch {
	case addr.IsUnspecified(), addr.IsMulticast(), addr.IsLinkLocalUnicast(), addr.IsLinkLocalMulticast(),
		addr.IsInterfaceLocalMulticast(), addr == netip.AddrFrom4([4]byte{255, 255, 255, 255}), inAny(addr, neverRanges), inAny(addr, metadataRanges):
		return false
	}
	for _, mine := range own {
		if mine.Unmap().WithZone("") == addr {
			return p.PermitsLocal(host, port)
		}
	}
	if addr.IsPrivate() || inAny(addr, privateRanges) || siteLocal.Contains(addr) {
		return p.AllowPrivate
	}
	return true
}

// OwnAddresses lists the addresses of the server's own interfaces.
func OwnAddresses() []netip.Addr {
	addrs, err := net.InterfaceAddrs()
	if err != nil {
		return nil
	}
	var out []netip.Addr
	for _, a := range addrs {
		if ipnet, ok := a.(*net.IPNet); ok {
			if addr, ok := netip.AddrFromSlice(ipnet.IP); ok {
				out = append(out, addr.Unmap())
			}
		}
	}
	return out
}

const schemeHTTPS = "https"

// redirectHeaders are the request headers that follow a redirect to another
// host: what describes the request, nothing that identifies the requester.
var redirectHeaders = map[string]bool{
	"Accept": true, "Accept-Encoding": true, "Accept-Language": true, "User-Agent": true,
	"Range": true, "If-None-Match": true, "If-Modified-Since": true,
}

// CheckURL refuses an address before anything is resolved: only http and
// https, with a host, without credentials in the authority.
func CheckURL(u *url.URL) error {
	switch {
	case u == nil, u.Scheme != "http" && u.Scheme != schemeHTTPS, u.Hostname() == "":
		return ErrBlockedAddress
	case u.User != nil:
		return ErrBlockedAddress
	}
	return nil
}

// CheckAddressTimeout bounds the name resolution of one CheckAddress call,
// whatever time the caller's context has left.
const CheckAddressTimeout = 3 * time.Second

// lookupFunc resolves a host to its addresses, as net.Resolver.LookupNetIP
// does. A literal address resolves to itself without a query.
type lookupFunc func(ctx context.Context, network, host string) ([]netip.Addr, error)

// admitted resolves host and answers the addresses a connection to it on
// port may go to, when the policy allows every one of them. It is the one
// verdict: the guarded dial connects to what it answers, and CheckAddress
// reports its error, so the two cannot disagree. ErrBlockedAddress is a
// refusal by the rule; ErrUpstreamUnavailable is a name that did not
// resolve, which is no verdict on the address.
func (p AddressPolicy) admitted(ctx context.Context, lookup lookupFunc, host, port string) ([]netip.Addr, error) {
	addrs, err := lookup(ctx, "ip", host)
	if err != nil || len(addrs) == 0 {
		return nil, ErrUpstreamUnavailable
	}
	own := OwnAddresses()
	if refresh := localPortRefresh.Load(); refresh != nil && p.PermitsLocal(host, port) {
		local := slices.ContainsFunc(addrs, func(addr netip.Addr) bool { return slices.Contains(own, addr.Unmap().WithZone("")) })
		if local && !(*refresh)(ctx) {
			return nil, ErrUpstreamUnavailable
		}
	}
	for _, addr := range addrs {
		if !p.allowsEndpoint(addr, own, host, port) && !testServerAllowed(addr, port) {
			return nil, ErrBlockedAddress
		}
	}
	if p.DeviceHost != "" {
		device, err := lookup(ctx, "ip", p.DeviceHost)
		if err != nil || len(device) == 0 {
			return nil, ErrUpstreamUnavailable
		}
		for _, addr := range addrs {
			if !slices.ContainsFunc(device, func(d netip.Addr) bool { return d.Unmap().WithZone("") == addr.Unmap().WithZone("") }) {
				return nil, ErrBlockedAddress
			}
		}
	}
	return addrs, nil
}

// CheckAddress applies the address rule to u without connecting to it: the
// scheme and authority (CheckURL), then every address its host resolves to,
// exactly as the guarded dial would judge them. It is the same verdict, by
// the same code: a name of which any address is refused is refused whole,
// the private-network switch, the device rule (DeviceHost) and a test's own
// server count as they do for a GuardedClient of the same policy.
//
// It answers one of four things, and only nil says the address may be
// fetched:
//
//   - nil: a GuardedClient of this policy would connect to it.
//   - ErrBlockedAddress: the rule refuses it. Final until an administrator
//     changes the source or the policy.
//   - ErrUpstreamUnavailable: the name, or the device's, did not resolve
//     within CheckAddressTimeout. No verdict on the address.
//   - the context's own error: the caller's context ended before the name
//     resolved. No verdict either, and not the name's fault: a caller that
//     checks several addresses under one deadline must not read it as a
//     pass, nor as the address being unreachable.
//
// A literal address needs no resolution and gets its verdict even from a
// context that has already ended. No error carries the address.
//
// It is for a caller that must say "the rule refuses this" before, or
// without, fetching: a source test that reads a lineup and wants to tell the
// administrator that its stream addresses are out of reach. It sends nothing
// to the destination. The host lookup and any same-host reservation check
// against Redis Sentinel are bounded by CheckAddressTimeout.
//
// It is a check at one moment. What a name resolves to can change, so the
// fetch itself still goes through GuardedClient, which checks again and
// connects to the address it checked; a redirect the fetch then follows is
// judged there, not here.
func CheckAddress(ctx context.Context, policy AddressPolicy, u *url.URL) error {
	return checkAddress(ctx, net.DefaultResolver.LookupNetIP, CheckAddressTimeout, policy, u)
}

func checkAddress(ctx context.Context, lookup lookupFunc, timeout time.Duration, policy AddressPolicy, u *url.URL) error {
	if err := CheckURL(u); err != nil {
		return err
	}
	port := HTTPPort(u)
	resolving, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	// A name resolved while the caller's context ended gets no verdict,
	// whatever the resolver answered (it may answer from the hosts file
	// without reading the context): the answer is the context's. A literal
	// needs no resolution, and its verdict stands.
	named := false
	resolve := func(ctx context.Context, network, host string) ([]netip.Addr, error) {
		if _, err := netip.ParseAddr(host); err != nil {
			named = true
		}
		return lookup(ctx, network, host)
	}
	_, err := policy.admitted(resolving, resolve, u.Hostname(), port)
	if ctx.Err() != nil && (named || errors.Is(err, ErrUpstreamUnavailable)) {
		return ctx.Err()
	}
	return err
}

// GuardedClient returns an HTTP client that can reach only what the policy
// allows. A transport of its own, so no connection is shared with another
// source; no proxy from the environment.
//
// For every connection it opens, the first request's, each redirect's and
// each retry's alike, it resolves the host, checks every address the name
// resolves to, and connects to an address it checked: the connection is
// pinned to the validated address, so a name that resolves to a public
// address when checked and to an internal one when dialed gains nothing. A
// name of which any address is refused is refused whole. Each redirect is
// checked by CheckURL and counted against MaxRedirects, past which the source
// is one that cannot be reached (ErrUpstreamUnavailable), and a redirect from
// https to http is refused (StreamClient follows one). A redirect to another
// scheme, host or port than the first request's carries none of the request's
// own headers, only those of redirectHeaders: a source's custom headers stay
// with the origin they were entered for. A redirect back to that origin
// carries them again, but for Authorization and Cookie, which net/http leaves
// out once a redirect has led to another domain.
//
// A request that names no client names the server (buildinfo.UserAgent), as
// its other outbound requests do, a redirect's included: some providers
// answer the HTTP library's own name with a page instead of what was asked
// for. A User-Agent the request sets, a source's configured one, is kept,
// and follows a redirect to another host as redirectHeaders lets it.
//
// The timeout bounds a request that reads a document. A caller that reads a
// stream passes 0 and bounds the read itself.
func GuardedClient(policy AddressPolicy, timeout time.Duration) *http.Client {
	return &http.Client{
		Transport:     namedTransport{next: guardedTransport(policy)},
		Timeout:       timeout,
		CheckRedirect: checkRedirect(false),
	}
}

// StreamClient is a GuardedClient without a timeout, for the channels of a
// playlist source, that also follows a redirect from https to http: providers
// send an https address on to an http one, and a playlist may list http
// addresses anyway. From that redirect on, the request reaches public
// addresses only, whatever AllowPrivate says: whoever can answer in clear on
// the way must not lead the server into its private networks. A caller that
// reads further addresses from such an answer (Downgraded) sends their
// requests with PublicOnly.
func StreamClient(policy AddressPolicy) *http.Client {
	public := policy
	public.AllowPrivate = false
	return &http.Client{
		Transport:     namedTransport{next: downgradeTransport{guarded: guardedTransport(policy), public: guardedTransport(public)}},
		CheckRedirect: checkRedirect(true),
	}
}

// downgradeTransport sends a request that a redirect took from https to http,
// and what it is redirected to after, through a transport of its own. A
// connection the other one keeps open to a private address is not reused.
type downgradeTransport struct{ guarded, public *http.Transport }

func (t downgradeTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	if req.Context().Value(publicOnlyKey{}) != nil || Downgraded(req) {
		return t.public.RoundTrip(req)
	}
	return t.guarded.RoundTrip(req)
}

type publicOnlyKey struct{}

// PublicOnly makes a StreamClient's request reach public addresses only.
func PublicOnly(ctx context.Context) context.Context {
	return context.WithValue(ctx, publicOnlyKey{}, true)
}

// Downgraded reports whether a redirect took req, or a request that led to
// it, from https to http.
func Downgraded(req *http.Request) bool {
	// A redirected request holds the answer that led to it, and that answer
	// its own request.
	for r := req; r.Response != nil && r.Response.Request != nil; r = r.Response.Request {
		if downgrades(r.Response.Request.URL, r.URL) {
			return true
		}
	}
	return false
}

func (t downgradeTransport) CloseIdleConnections() {
	t.guarded.CloseIdleConnections()
	t.public.CloseIdleConnections()
}

func downgrades(from, to *url.URL) bool {
	return from.Scheme == schemeHTTPS && to.Scheme != schemeHTTPS
}

// guardedTransport is GuardedClient's transport: it dials only what the
// policy allows.
func guardedTransport(policy AddressPolicy) *http.Transport {
	dialer := &net.Dialer{Timeout: 10 * time.Second, KeepAlive: 30 * time.Second}
	return &http.Transport{
		Proxy: nil,
		DialContext: func(ctx context.Context, network, address string) (net.Conn, error) {
			host, port, err := net.SplitHostPort(address)
			if err != nil {
				return nil, ErrBlockedAddress
			}
			addrs, err := policy.admitted(ctx, net.DefaultResolver.LookupNetIP, host, port)
			if err != nil {
				return nil, err
			}
			var last error
			for _, addr := range addrs {
				conn, err := dialer.DialContext(ctx, network, net.JoinHostPort(addr.Unmap().String(), port))
				if err == nil {
					return conn, nil
				}
				last = err
			}
			// The dial error names the address; the caller gets none of it.
			_ = last
			return nil, ErrUpstreamUnavailable
		},
		TLSHandshakeTimeout:   10 * time.Second,
		ResponseHeaderTimeout: 20 * time.Second,
		MaxIdleConnsPerHost:   2,
		IdleConnTimeout:       60 * time.Second,
	}
}

// checkRedirect is the redirect rule of GuardedClient, and of StreamClient
// with allowDowngrade.
func checkRedirect(allowDowngrade bool) func(*http.Request, []*http.Request) error {
	return func(req *http.Request, via []*http.Request) error {
		if len(via) > MaxRedirects {
			return errRedirectLoop
		}
		if err := CheckURL(req.URL); err != nil {
			return err
		}
		if !allowDowngrade && downgrades(via[len(via)-1].URL, req.URL) {
			return ErrBlockedAddress
		}
		// The client copies the first request's headers onto every redirect.
		// A source's own headers are commonly its credentials, and are for
		// the origin its administrator named: off it, only the headers that
		// describe the request go along.
		if !SameOrigin(via[0].URL, req.URL) {
			for name := range req.Header {
				if !redirectHeaders[http.CanonicalHeaderKey(name)] {
					req.Header.Del(name)
				}
			}
		}
		return nil
	}
}

// namedTransport names the server on a request that names no client.
type namedTransport struct {
	next interface {
		http.RoundTripper
		CloseIdleConnections()
	}
}

func (t namedTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	if _, ok := req.Header["User-Agent"]; !ok {
		// A copy, so the caller's request stays as it was.
		r := *req
		r.Header = req.Header.Clone()
		if r.Header == nil {
			r.Header = http.Header{}
		}
		r.Header.Set("User-Agent", buildinfo.UserAgent())
		req = &r
	}
	return t.next.RoundTrip(req)
}

// CloseIdleConnections closes the transport's idle connections, as
// http.Client.CloseIdleConnections asks.
func (t namedTransport) CloseIdleConnections() { t.next.CloseIdleConnections() }

// RequestFailure maps an error from a GuardedClient request to the error the
// contract names, dropping the client's own text, which carries the address.
func RequestFailure(err error) error {
	switch {
	case err == nil:
		return nil
	case errors.Is(err, ErrBlockedAddress):
		return ErrBlockedAddress
	case errors.Is(err, context.Canceled), errors.Is(err, context.DeadlineExceeded):
		return ErrUpstreamUnavailable
	}
	return ErrUpstreamUnavailable
}

// ImportDirEnv names the server's TV import directory: a read-only mount an
// operator puts playlists and guide documents in.
const ImportDirEnv = "SILO_TV_IMPORT_DIR"

// ErrImportFile is a Location.File that cannot be opened: no import
// directory is configured, the path leaves it, or there is no such file. A
// refresh reports it as FailureFileNotFound; which of the three it was is
// not told apart, so the route cannot be used to look around the disk.
var ErrImportFile = fmt.Errorf("%w: import file not available", ErrUpstreamUnavailable)

// importOpenTimeout bounds opening one file, whatever time the caller's
// context has left.
const importOpenTimeout = 30 * time.Second

// stuckOpens are the files an open was given up on that has not returned.
var stuckOpens sync.Map // path -> struct{}

// OpenImportFile opens a file of the import directory dir by its path
// relative to it. It is the one way a playlist or a guide document is read
// from disk.
//
// An open that never returns, as on a network mount that hangs, is given up
// when ctx ends, or after importOpenTimeout, with ErrUpstreamUnavailable. While
// it is stuck the file is not opened again, so each file costs one thread at
// most.
//
// The file is opened through an os.Root of the directory, so the path cannot
// leave it: not by "..", not by an absolute path, and not through a symbolic
// link that points outside, at any depth, checked by the kernel at open and
// not by comparing strings beforehand. Only a regular file is returned.
func OpenImportFile(ctx context.Context, dir, relative string) (*os.File, error) {
	relative = strings.TrimSpace(relative)
	if dir == "" || relative == "" || filepath.IsAbs(relative) || strings.ContainsRune(relative, 0) {
		return nil, ErrImportFile
	}
	path := filepath.Join(dir, filepath.FromSlash(relative))
	if _, stuck := stuckOpens.Load(path); stuck {
		return nil, ErrUpstreamUnavailable
	}
	ctx, cancel := context.WithTimeout(ctx, importOpenTimeout)
	defer cancel()
	type result struct {
		file *os.File
		err  error
	}
	opened, givenUp := make(chan result), make(chan struct{})
	go func() {
		file, err := openRegular(dir, relative)
		select {
		case opened <- result{file, err}:
		case <-givenUp:
			if file != nil {
				_ = file.Close()
			}
			stuckOpens.Delete(path)
		}
	}()
	select {
	case r := <-opened:
		return r.file, r.err
	case <-ctx.Done():
		stuckOpens.Store(path, struct{}{})
		close(givenUp)
		return nil, ErrUpstreamUnavailable
	}
}

// openRegular opens a regular file inside dir.
func openRegular(dir, relative string) (*os.File, error) {
	root, err := os.OpenRoot(dir)
	if err != nil {
		return nil, ErrImportFile
	}
	defer func() { _ = root.Close() }()
	file, err := root.Open(filepath.FromSlash(relative))
	if err != nil {
		return nil, ErrImportFile
	}
	if info, err := file.Stat(); err != nil || !info.Mode().IsRegular() {
		_ = file.Close()
		return nil, ErrImportFile
	}
	return file, nil
}

// SameAddress reports whether two web addresses are one: scheme and host in
// any case, a port that is the scheme's own or left out, and the query's
// members in any order. An address that cannot be read is no other's.
func SameAddress(a, b Secret) bool {
	x, y := addressKey(a), addressKey(b)
	return x != "" && x == y
}

func addressKey(address Secret) string {
	u, err := url.Parse(strings.TrimSpace(address.Reveal()))
	if err != nil || u.Host == "" {
		return ""
	}
	u.Scheme, u.Host, u.Fragment = strings.ToLower(u.Scheme), strings.ToLower(u.Host), ""
	if port := u.Port(); port == "80" && u.Scheme == "http" || port == "443" && u.Scheme == "https" {
		u.Host = strings.TrimSuffix(u.Host, ":"+port)
	}
	if u.Path == "" {
		u.Path = "/"
	}
	if query, err := url.ParseQuery(u.RawQuery); err == nil {
		u.RawQuery = query.Encode()
	}
	return u.String()
}

// AddressOrigin is the part of a source's address an administrator may read
// back: its scheme, host and port. The rest can hold an account's name and
// password, in the path as well as the query, and is never shown. It is
// empty for an address that is not a web address.
func AddressOrigin(address Secret) string {
	u, err := url.Parse(address.Reveal())
	if err != nil || u.Host == "" || (u.Scheme != "http" && u.Scheme != "https") {
		return ""
	}
	return u.Scheme + "://" + u.Host
}

// Bounds of the headers and the file a source is given.
const (
	maxHeaders          = 16
	maxHeaderNameBytes  = 128
	maxHeaderValueBytes = 4096
	maxImportFileBytes  = 512
)

// reservedHeaders are set by the client itself.
var reservedHeaders = map[string]bool{"host": true, "content-length": true, "transfer-encoding": true, "connection": true,
	"upgrade": true, "te": true, "trailer": true, "proxy-authorization": true}

// ValidateLocation checks where a playlist or a guide is read from, as an
// administrator gives it: an address the server may fetch or a file path, one
// of them, and headers that can be sent. A refusal is a *FieldError that names
// the member, under prefix, and never its value.
func ValidateLocation(prefix string, location Location, headers map[string]Secret, allowPrivate bool) error {
	refuse := func(field, detail string) error { return &FieldError{Field: prefix + field, Detail: detail} }
	file := location.File
	switch {
	case location.URL.IsZero() == (file == ""):
		return refuse("url", "send url or file, one of them")
	case file == "":
		if err := ValidateAddress(prefix+"url", location.URL, AddressPolicy{AllowPrivate: allowPrivate}); err != nil {
			return err
		}
	case len(file) > maxImportFileBytes, strings.ContainsRune(file, 0), !utf8.ValidString(file), !filepath.IsLocal(filepath.FromSlash(file)):
		// OpenImportFile holds the path to the directory all the same; this
		// refuses at save what can never open.
		return refuse("file", "must be a path relative to the import directory, inside it")
	}
	if len(headers) > maxHeaders {
		return refuse("headers", fmt.Sprintf("at most %d", maxHeaders))
	}
	for name, value := range headers {
		if !validHeaderName(name) || reservedHeaders[strings.ToLower(name)] {
			return refuse("headers", "a header name is not one that can be sent")
		}
		if v := value.Reveal(); len(v) > maxHeaderValueBytes || !sendableHeaderValue(v) {
			return refuse("headers", "a header value is not one that can be sent")
		}
	}
	return nil
}

// ValidateAddress checks an address an administrator gives for field: one the
// server could fetch, and, when its host is an address literal, one the policy
// lets it reach. A name is judged when it is resolved, at every fetch, so it
// passes here. A refusal is a *FieldError that names no address.
func ValidateAddress(field string, address Secret, policy AddressPolicy) error {
	u, err := url.Parse(address.Reveal())
	if err != nil || CheckURL(u) != nil {
		return &FieldError{Field: field, Detail: "must be an http or https address with a host and no user information"}
	}
	if literal, err := netip.ParseAddr(u.Hostname()); err == nil && !policy.ForSource(u).allowsEndpoint(literal, OwnAddresses(), u.Hostname(), u.Port()) {
		return &FieldError{Field: field, Detail: "is an address or port this server may not reach, such as loopback, a blocked port, or a private network without allow_private"}
	}
	return nil
}

// sendableHeaderValue reports a value the HTTP transport sends: no control
// character but a horizontal tab.
func sendableHeaderValue(v string) bool {
	return !strings.ContainsFunc(v, func(r rune) bool { return r < ' ' && r != '\t' || r == 0x7F })
}

func validHeaderName(name string) bool {
	return name != "" && len(name) <= maxHeaderNameBytes &&
		!strings.ContainsFunc(name, func(r rune) bool { return r >= 0x7F || r <= ' ' || strings.ContainsRune(`"(),/:;<=>?@[\]{}`, r) })
}
