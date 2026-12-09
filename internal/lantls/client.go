package lantls

import (
	"crypto/tls"
	"errors"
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
