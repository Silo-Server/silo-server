package appkeys

import (
	"testing"
)

// A v1 point cannot be enrolled as a v2 commitment.
func TestParsePublicKey(t *testing.T) {
	valid := make([]byte, PublicKeySize)
	enc := encoding.EncodeToString
	for _, tc := range []struct {
		name    string
		encoded string
		ok      bool
	}{
		{name: "commitment", encoded: enc(valid), ok: true},
		{name: "legacy point", encoded: enc(append([]byte{4}, make([]byte, 64)...))},
		{name: "truncated", encoded: enc(valid[:31])},
		{name: "one byte too long", encoded: enc(append(append([]byte(nil), valid...), 0))},
	} {
		t.Run(tc.name, func(t *testing.T) {
			key, err := ParsePublicKey(tc.encoded)
			if (err == nil) != tc.ok {
				t.Fatalf("err = %v, want ok=%v", err, tc.ok)
			}
			if tc.ok && (key.String() != tc.encoded || len(key.KeyID()) != 22) {
				t.Fatalf("round trip %q, key id %q", key.String(), key.KeyID())
			}
		})
	}
}
