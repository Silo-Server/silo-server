package streamtoken

import "time"

// Signer mints stream tokens. Implementations seal the media path and set
// the registered times themselves, like Sign.
type Signer interface {
	Sign(c Claims, ttl time.Duration) (string, error)
}

// Verifier checks a stream token and returns its claims with the media path
// opened into MediaPath, like Verify.
type Verifier interface {
	Verify(token string) (*Claims, error)
}

// HMAC is the shared-secret stream token: HS256 under auth.jwt_secret with
// the v1 sealed media path. It is Sign and Verify behind the Signer and
// Verifier interfaces, unchanged. The secret is read on every call, so a
// reloaded config takes effect without a new HMAC.
type HMAC struct {
	secret func() string
}

var (
	_ Signer   = (*HMAC)(nil)
	_ Verifier = (*HMAC)(nil)
)

// NewHMAC returns the shared-secret signer and verifier. A nil secret
// function, like an empty secret, refuses every call with ErrNoSecret.
func NewHMAC(secret func() string) *HMAC {
	return &HMAC{secret: secret}
}

func (h *HMAC) currentSecret() string {
	if h == nil || h.secret == nil {
		return ""
	}
	return h.secret()
}

// Sign is Sign with the current secret.
func (h *HMAC) Sign(c Claims, ttl time.Duration) (string, error) {
	return Sign(c, h.currentSecret(), ttl)
}

// Verify is Verify with the current secret.
func (h *HMAC) Verify(token string) (*Claims, error) {
	return Verify(token, h.currentSecret())
}
