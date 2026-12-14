package lantls

import (
	"crypto/tls"
	"errors"
	"net"
	"net/url"
	"strings"
)

// ErrPinMismatch reports a server whose TLS key is not the pinned one.
var ErrPinMismatch = errors.New("the server presented a different TLS key than the pinned one")

// PinnedClientConfig is the TLS configuration of a client that reaches the
// API listener directly and accepts it only when it presents the key whose
// Pin is pin. The certificate is self-signed and names no host, so the pin is
// the whole check; it is learned over an address the client already trusts
// (the connections document, or a pairing an administrator copied).
func PinnedClientConfig(pin string) *tls.Config {
	return &tls.Config{
		MinVersion: tls.VersionTLS12,
		// The chain and name checks are replaced by the pin below.
		InsecureSkipVerify: true, //nolint:gosec // G402: the leaf's key is pinned in VerifyConnection.
		// VerifyConnection, unlike VerifyPeerCertificate, also runs on a
		// resumed session, so resumption cannot skip the pin.
		VerifyConnection: func(state tls.ConnectionState) error {
			if len(state.PeerCertificates) == 0 || Pin(state.PeerCertificates[0]) != pin {
				return ErrPinMismatch
			}
			return nil
		},
	}
}

// PinnedURL is the URL a pinned client reaches the API listener at for
// rawURL: https on rawURL's host and port, since the listener answers TLS and
// plain HTTP on one port. An http URL without a port was served on 80, so it
// keeps 80 rather than moving to https's default 443.
func PinnedURL(rawURL string) (string, error) {
	u, err := url.Parse(rawURL)
	if err != nil {
		return "", err
	}
	if strings.EqualFold(u.Scheme, "http") && u.Host != "" && u.Port() == "" {
		u.Host = net.JoinHostPort(u.Hostname(), "80")
	}
	u.Scheme = "https"
	return u.String(), nil
}
