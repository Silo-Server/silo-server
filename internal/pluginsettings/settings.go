// Package pluginsettings keeps settings a plugin's config schema shapes for
// records that store them encrypted and return only their public fields:
// profiles' notification destinations and issue tracker connections. It owns
// how a write merges over stored settings, which stored values may be read
// back, and how text a plugin wrote is cleaned of them.
package pluginsettings

import (
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
)

// Fields splits the top-level fields a settings schema declares into those
// that may be returned and those that are secret, by the plugin runtime's
// rules (plugins.ConfigSchemaFieldSets): a secret or password form control,
// or a writeOnly or password-format JSON Schema property, makes a field
// secret.
type Fields struct {
	Public []string
	Secret []string
}

func (f Fields) declared() map[string]struct{} {
	out := make(map[string]struct{}, len(f.Public)+len(f.Secret))
	for _, key := range f.Public {
		out[key] = struct{}{}
	}
	for _, key := range f.Secret {
		out[key] = struct{}{}
	}
	return out
}

// Settings is a record's stored settings: the values, and the keys that were
// saved as secret. It is what the record encrypts, as JSON.
type Settings struct {
	Values map[string]any `json:"settings"`
	// WriteOnly names the keys saved as secret. They stay write-only whatever a
	// later manifest says, until the owner replaces or clears them, so a
	// plugin upgrade that drops a field's secret marking can't expose a
	// saved credential.
	WriteOnly []string `json:"write_only"`
	// unrecorded marks settings stored without a write_only record (a bare
	// settings object, or an envelope from a build that named the record
	// differently). Nothing tells which of their values were secret, so every
	// one is write-only. A save writes the record: what it replaced is
	// classified by the schema then current, and every other value stays
	// write-only.
	unrecorded bool
}

// IsSecret reports whether key is write-only: the schema marks it secret, it
// was saved as secret, or the settings carry no record of which were.
func (s Settings) IsSecret(f Fields, key string) bool {
	return s.unrecorded || slices.Contains(f.Secret, key) || slices.Contains(s.WriteOnly, key)
}

// isPublic reports whether key may be returned: the schema declares it public
// and it wasn't saved as secret. Nil fields have no public keys, and neither
// do settings without a write_only record.
func (s Settings) isPublic(f *Fields, key string) bool {
	return f != nil && !s.unrecorded && slices.Contains(f.Public, key) && !slices.Contains(s.WriteOnly, key)
}

// Decode reads decrypted settings. Ones written before the secret record are
// the bare settings object; its fields are flat scalars, so a top-level
// "settings" object marks the envelope. Settings without a write_only array
// are unrecorded (Settings.unrecorded).
func Decode(raw []byte) (Settings, error) {
	var envelope map[string]json.RawMessage
	if err := json.Unmarshal(raw, &envelope); err != nil {
		return Settings{}, err
	}
	if inner, ok := envelope["settings"]; ok && len(inner) > 0 && inner[0] == '{' {
		var out Settings
		if err := json.Unmarshal(raw, &out); err != nil {
			return Settings{}, err
		}
		if out.Values == nil {
			out.Values = map[string]any{}
		}
		if out.WriteOnly == nil {
			out.unrecorded = true
			out.WriteOnly = []string{}
		}
		return out, nil
	}
	values := map[string]any{}
	if err := json.Unmarshal(raw, &values); err != nil {
		return Settings{}, err
	}
	return Settings{Values: values, WriteOnly: []string{}, unrecorded: true}, nil
}

// UnknownFieldsError names written fields the schema doesn't declare, sorted.
type UnknownFieldsError struct {
	Fields []string
}

func (e *UnknownFieldsError) Error() string {
	return "pluginsettings: not declared by the settings form: " + strings.Join(e.Fields, ", ")
}

// ErrNotSecret means a clear named a setting that isn't secret.
var ErrNotSecret = errors.New("pluginsettings: not a secret setting")

// Merge applies a settings write over stored settings: a non-secret field is
// set, or removed when sent as null; a secret field is set only when sent
// non-empty, so leaving it blank keeps the stored value; clearSecrets
// removes secrets. A field saved as secret counts as secret even when the current
// schema no longer marks it, until a write replaces it, which then takes the
// current schema's classification. Fields the schema doesn't declare are
// refused in the write (*UnknownFieldsError) and dropped from the stored
// settings: a plugin update that removed or renamed a setting would otherwise
// keep sending the old key, which the owner can't see or remove.
func Merge(f Fields, stored Settings, write map[string]any, clearSecrets []string) (Settings, error) {
	declared := f.declared()
	merged := make(map[string]any, len(stored.Values)+len(write))
	for key, value := range stored.Values {
		if _, ok := declared[key]; ok {
			merged[key] = value
		}
	}
	var unknown []string
	for key := range write {
		if _, ok := declared[key]; !ok {
			unknown = append(unknown, key)
		}
	}
	if len(unknown) > 0 {
		slices.Sort(unknown)
		return Settings{}, &UnknownFieldsError{Fields: unknown}
	}
	replaced := make(map[string]bool, len(write))
	for key, value := range write {
		if stored.IsSecret(f, key) && blank(value) {
			continue
		}
		replaced[key] = true
		if value == nil {
			delete(merged, key)
			continue
		}
		merged[key] = value
	}
	for _, key := range clearSecrets {
		if !stored.IsSecret(f, key) {
			return Settings{}, fmt.Errorf("%w: %q", ErrNotSecret, key)
		}
		delete(merged, key)
	}
	secret := []string{}
	for key := range merged {
		// A value the save didn't replace keeps its record; settings without
		// one keep every such value write-only.
		if slices.Contains(f.Secret, key) || (stored.IsSecret(f, key) && !replaced[key]) {
			secret = append(secret, key)
		}
	}
	slices.Sort(secret)
	return Settings{Values: merged, WriteOnly: secret}, nil
}

// Typed reports whether a write sets key to a value of its own rather than
// leaving a stored secret as it is.
func Typed(write map[string]any, key string) bool {
	value, ok := write[key]
	return ok && !blank(value)
}

func blank(value any) bool {
	text, isString := value.(string)
	return value == nil || (isString && text == "")
}

// Public returns the stored settings the owner may read (the fields the
// current schema declares public and that weren't saved as secret) and the
// names of the secret fields that hold a value. A stored field the schema no
// longer declares is neither returned nor named.
func (s Settings) Public(f Fields) (map[string]any, []string) {
	declared := f.declared()
	public := make(map[string]any, len(s.Values))
	set := []string{}
	for key, value := range s.Values {
		if _, ok := declared[key]; !ok {
			continue
		}
		if s.isPublic(&f, key) {
			public[key] = value
		} else {
			set = append(set, key)
		}
	}
	slices.Sort(set)
	return public, set
}
