package pluginsettings

import (
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"io"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"unicode"
	"unicode/utf8"

	"github.com/Silo-Server/silo-server/internal/logredact"
)

// MaxTextRunes bounds text a plugin wrote once it is stored or shown.
const MaxTextRunes = 256

// minEncodedSecretLen is the shortest secret whose encoded forms are masked
// too. An encoding of a short value is short enough to turn up in ordinary
// text, and masking it would garble messages for nothing.
const minEncodedSecretLen = 8

// RedactText makes text a plugin wrote (an error, a refusal, a send
// result) safe to store, return or log. Every such text goes through here.
//
// It is first made storable: valid UTF-8 without NUL or other control
// characters but newline and tab, at most MaxTextRunes runes, so
// PostgreSQL can't refuse it and a finalize can't fail over it. Then a
// plugin or its provider may quote a rejected credential, so every value of
// each settings map that may not be returned is masked (every text inside it,
// for an object or list), as written and, when
// long enough, base64 (standard and URL alphabets, padded or not), URL-escaped
// and hex encoded. That covers secret fields, fields saved as secret, and
// stored fields the current schema no longer declares. Last, credential
// assignments and URL userinfo are masked as everywhere else. Nil fields mask
// every value.
func RedactText(text string, f *Fields, settings ...Settings) string {
	return RedactTextLimit(text, MaxTextRunes, f, settings...)
}

// RedactTextLimit is RedactText keeping up to limit runes, for longer text a
// plugin relays, such as a tracker's message. The text is masked whole
// before it is cut, so a cut never splits a secret into a part that escapes
// the mask.
func RedactTextLimit(text string, limit int, f *Fields, settings ...Settings) string {
	text = StorableText(text)
	if text == "" {
		return text
	}
	text = maskAll(text, secretsIn(f, settings, minEncodedSecretLen))
	return truncateRunes(logredact.SanitizeText(text), limit)
}

// ContainsSecret reports whether text carries a value RedactText would mask,
// a short one's encodings included, or a credential assignment or URL
// userinfo. It is for text kept whole or not at all, such as a link.
func ContainsSecret(text string, f *Fields, settings ...Settings) bool {
	// Percent escapes have more than one spelling (%2f, %2F), so the text is
	// also checked decoded, as a path and as a query.
	variants := []string{text}
	for _, plusIsSpace := range []bool{false, true} {
		if decoded := percentDecoded(text, plusIsSpace); !slices.Contains(variants, decoded) {
			variants = append(variants, decoded)
		}
	}
	for _, secret := range secretsIn(f, settings, 1) {
		for _, variant := range variants {
			if strings.Contains(variant, secret) {
				return true
			}
		}
	}
	return logredact.SanitizeText(text) != text
}

// percentDecoded decodes every valid %XX escape in text and leaves anything
// else as written. url.PathUnescape gives up on the whole text at one bad
// escape, which would let a stray % hide an escaped secret elsewhere in it.
// With plusIsSpace, '+' reads as a space, as in a query.
func percentDecoded(text string, plusIsSpace bool) string {
	if !strings.ContainsAny(text, "%+") {
		return text
	}
	var out strings.Builder
	for i := 0; i < len(text); i++ {
		c := text[i]
		if c == '%' && i+2 < len(text) {
			if b, err := strconv.ParseUint(text[i+1:i+3], 16, 8); err == nil {
				out.WriteByte(byte(b))
				i += 2
				continue
			}
		}
		if c == '+' && plusIsSpace {
			c = ' '
		}
		out.WriteByte(c)
	}
	return out.String()
}

// secretsIn is every form of every value in settings that may not be
// returned, with encodings for values at least minEncoded bytes long.
func secretsIn(f *Fields, settings []Settings, minEncoded int) []string {
	var secrets []string
	for _, stored := range settings {
		for key, value := range stored.Values {
			if stored.isPublic(f, key) {
				continue
			}
			for _, text := range secretTexts(value) {
				secrets = append(secrets, secretForms(text, minEncoded)...)
			}
		}
	}
	return secrets
}

// maskAll puts one placeholder over each stretch of text that any secret
// covers. Every occurrence of every secret is found in the original text and
// marked byte by byte as it is found, so two secrets that overlap are masked
// together, nothing is matched inside a placeholder, and the work stays one
// mark per byte per secret however often a secret repeats.
func maskAll(text string, secrets []string) string {
	var masked []bool
	seen := make(map[string]bool, len(secrets))
	for _, secret := range secrets {
		if secret == "" || seen[secret] {
			continue
		}
		seen[secret] = true
		// One secret's occurrences come in order, so bytes an earlier,
		// overlapping occurrence marked are skipped.
		marked := 0
		for from := 0; from < len(text); {
			i := strings.Index(text[from:], secret)
			if i < 0 {
				break
			}
			start, end := from+i, from+i+len(secret)
			if masked == nil {
				masked = make([]bool, len(text))
			}
			for j := max(start, marked); j < end; j++ {
				masked[j] = true
			}
			marked = end
			from = start + 1
		}
	}
	if masked == nil {
		return text
	}
	var out strings.Builder
	for i := 0; i < len(text); {
		j := i
		for j < len(text) && masked[j] == masked[i] {
			j++
		}
		if masked[i] {
			out.WriteString(logredact.Placeholder)
		} else {
			out.WriteString(text[i:j])
		}
		i = j
	}
	return out.String()
}

// StorableText drops what PostgreSQL text can't hold or a reader shouldn't
// see: invalid UTF-8, NUL and other control characters.
func StorableText(text string) string {
	text = strings.ToValidUTF8(text, "")
	return strings.Map(func(r rune) rune {
		if r == '\n' || r == '\t' || !unicode.IsControl(r) {
			return r
		}
		return -1
	}, text)
}

func truncateRunes(text string, limit int) string {
	if utf8.RuneCountInString(text) <= limit {
		return text
	}
	return string([]rune(text)[:limit])
}

// secretForms is how a secret can appear in text: as stored and
// without its surrounding whitespace and, for each of those that is at least
// minEncoded bytes, in the encodings a provider or plugin is likely to quote
// them in. A credential pasted with a stray space is sent with it, and a
// plugin may trim it first.
func secretForms(secret string, minEncoded int) []string {
	trimmed := strings.TrimSpace(secret)
	if trimmed == "" {
		return nil
	}
	plain := []string{secret}
	if trimmed != secret {
		plain = append(plain, trimmed)
	}
	// The text is made storable before masking, which drops control
	// characters, so a secret holding one is matched as stored too.
	for _, value := range slices.Clone(plain) {
		if storable := StorableText(value); storable != value && strings.TrimSpace(storable) != "" && !slices.Contains(plain, storable) {
			plain = append(plain, storable)
		}
	}
	forms := slices.Clone(plain)
	for _, value := range plain {
		// Each spelling is judged on its own length: the stored one can
		// reach the minimum when the trimmed one doesn't.
		if len(value) < minEncoded {
			continue
		}
		raw := []byte(value)
		for _, form := range []string{
			base64.StdEncoding.EncodeToString(raw),
			base64.RawStdEncoding.EncodeToString(raw),
			base64.URLEncoding.EncodeToString(raw),
			base64.RawURLEncoding.EncodeToString(raw),
			url.QueryEscape(value),
			url.PathEscape(value),
			hex.EncodeToString(raw),
			strings.ToUpper(hex.EncodeToString(raw)),
		} {
			if !slices.Contains(forms, form) {
				forms = append(forms, form)
			}
		}
	}
	return forms
}

// jsonSecretTexts is the texts inside a secret pasted as a JSON object or
// list, such as a service account key, which a plugin may quote one field
// of. Each is masked like a secret setting of its own.
func jsonSecretTexts(value string) []string {
	trimmed := strings.TrimSpace(value)
	if !strings.HasPrefix(trimmed, "{") && !strings.HasPrefix(trimmed, "[") {
		return nil
	}
	// Numbers keep their written spelling: a long one read as a float64
	// would print differently from how a plugin quotes it.
	decoder := json.NewDecoder(strings.NewReader(trimmed))
	decoder.UseNumber()
	// Only a value that is wholly JSON: "[42]suffix" is a string, not a list.
	var decoded any
	if decoder.Decode(&decoded) != nil || decoder.Decode(new(any)) != io.EOF {
		return nil
	}
	return secretTexts(decoded)
}

// secretTexts is how a setting value can appear in text: a scalar as
// written, and an object or list as each value inside it, since a schema can
// mark a field nested in an object secret. A boolean can't be a credential,
// and masking "true" would only garble messages.
func secretTexts(value any) []string {
	switch v := value.(type) {
	case string:
		return append([]string{v}, jsonSecretTexts(v)...)
	case float64:
		return []string{strconv.FormatFloat(v, 'f', -1, 64)}
	case int64:
		return []string{strconv.FormatInt(v, 10)}
	case int:
		return []string{strconv.Itoa(v)}
	case json.Number:
		// As written, and as a plugin that parsed it would print it.
		out := []string{v.String()}
		if f, err := v.Float64(); err == nil {
			for _, form := range []string{strconv.FormatFloat(f, 'f', -1, 64), strconv.FormatFloat(f, 'g', -1, 64)} {
				if !slices.Contains(out, form) {
					out = append(out, form)
				}
			}
		}
		return out
	case map[string]any:
		var out []string
		for _, child := range v {
			out = append(out, secretTexts(child)...)
		}
		return out
	case []any:
		var out []string
		for _, child := range v {
			out = append(out, secretTexts(child)...)
		}
		return out
	}
	return nil
}
