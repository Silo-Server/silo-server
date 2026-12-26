package livetv

import (
	"fmt"
	"log/slog"
)

// Redacted is what a Secret shows wherever it is printed.
const Redacted = "[redacted]"

// Secret is text that must never reach a log, an error, a metric label, a
// problem detail, an API response or a diagnostics bundle: a source's
// address, a channel's stream or logo address, a request header's value. A
// playlist's addresses commonly carry an account's credentials in their
// path, so the whole address is secret, not only a password.
//
// Every way of printing a Secret gives Redacted: the fmt verbs, slog, and
// the JSON and text encoders. The text is held behind a pointer, so even a
// printer that ignores those methods (fmt does, for a value nested under a
// pointer and printed with a verb the pointer does not take) reaches an
// address in memory and never the text. Only Reveal gives the text, and
// only an Adapter's implementation, a Grants implementation and the code
// that encrypts a Secret for storage call it. A Secret is stored encrypted
// (secret.Cipher under secret.RowAAD of its table, column and row id) and is
// never decrypted for an API answer: an administrator replaces an address,
// and never reads one back.
//
// The zero Secret is an absent one. Two Secrets are compared with Equal.
type Secret struct {
	text *string
}

// NewSecret wraps text; empty text is the absent Secret.
func NewSecret(text string) Secret {
	if text == "" {
		return Secret{}
	}
	return Secret{text: &text}
}

// Reveal returns the secret's text.
func (s Secret) Reveal() string {
	if s.text == nil {
		return ""
	}
	return *s.text
}

// IsZero reports an absent secret.
func (s Secret) IsZero() bool { return s.text == nil }

// Equal reports the same text.
func (s Secret) Equal(other Secret) bool { return s.Reveal() == other.Reveal() }

func (s Secret) String() string   { return s.shown() }
func (s Secret) GoString() string { return s.shown() }

// Format covers every verb, %x and %q included, which String alone does not.
func (s Secret) Format(f fmt.State, _ rune) { _, _ = fmt.Fprint(f, s.shown()) }

func (s Secret) LogValue() slog.Value { return slog.StringValue(s.shown()) }

func (s Secret) MarshalText() ([]byte, error) { return []byte(s.shown()), nil }

func (s Secret) MarshalJSON() ([]byte, error) { return []byte(`"` + s.shown() + `"`), nil }

func (s Secret) shown() string {
	if s.text == nil {
		return ""
	}
	return Redacted
}
