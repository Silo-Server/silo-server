package auth

import (
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha1" //nolint:gosec // RFC 6238's default, and the only hash every authenticator app supports
	"crypto/subtle"
	"encoding/base32"
	"encoding/binary"
	"errors"
	"fmt"
	"net/url"
	"strings"
	"time"
)

// Time-based one-time passwords (RFC 6238) with the parameters every
// authenticator app supports: SHA-1, six digits, a new code every 30 seconds.
const (
	totpPeriodSeconds = 30
	totpDigits        = 6
	totpModulus       = 1_000_000
	// totpWindow accepts the code before and after the current one, for a
	// phone whose clock is off and for the time typing takes.
	totpWindow      = 1
	totpSecretBytes = 20
)

var totpEncoding = base32.StdEncoding.WithPadding(base32.NoPadding)

// newTOTPSecret returns a random shared secret in base32, as authenticator
// apps take it.
func newTOTPSecret() string {
	raw := make([]byte, totpSecretBytes)
	_, _ = rand.Read(raw) // never fails (crypto/rand)
	return totpEncoding.EncodeToString(raw)
}

func totpCode(key []byte, step int64) string {
	mac := hmac.New(sha1.New, key)
	mac.Write(binary.BigEndian.AppendUint64(nil, uint64(step))) //nolint:gosec // steps are positive
	sum := mac.Sum(nil)
	offset := sum[len(sum)-1] & 0x0f
	value := binary.BigEndian.Uint32(sum[offset:]) & 0x7fffffff
	return fmt.Sprintf("%0*d", totpDigits, value%totpModulus)
}

// matchTOTP returns the time step code belongs to, looking only at the steps
// around now that are newer than lastStep, so an accepted code and every
// older one never match again. ok is false when none matches.
func matchTOTP(secret, code string, now time.Time, lastStep int64) (step int64, ok bool, err error) {
	key, err := totpEncoding.DecodeString(secret)
	if err != nil || len(key) == 0 {
		// Not the decoder's error, which quotes nothing but is about a secret.
		return 0, false, errors.New("stored authenticator secret is malformed")
	}
	current := now.Unix() / totpPeriodSeconds
	for candidate := max(current-totpWindow, lastStep+1); candidate <= current+totpWindow; candidate++ {
		if subtle.ConstantTimeCompare([]byte(totpCode(key, candidate)), []byte(code)) == 1 {
			return candidate, true, nil
		}
	}
	return 0, false, nil
}

// totpURI is the otpauth address an authenticator app scans. Spaces are %20
// throughout: apps show the + of form encoding as it is.
func totpURI(secret, issuer, account string) string {
	return "otpauth://totp/" + url.PathEscape(issuer) + ":" + url.PathEscape(account) +
		"?secret=" + secret + "&issuer=" + strings.ReplaceAll(url.QueryEscape(issuer), "+", "%20")
}
