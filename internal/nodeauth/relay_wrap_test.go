package nodeauth

import (
	"bytes"
	"errors"
	"testing"
)

func TestRelayKeyWrapOpensOnlyForItsProxyAndPermit(t *testing.T) {
	encoded, key := mintForTest(t, transportPermit(RelayOpManifest))
	other, _ := mintForTest(t, transportPermit(RelayOpManifest, RelayOpRemux))
	wrapped, err := WrapRelayKey(relayProxyKey, encoded, key)
	if err != nil {
		t.Fatalf("wrap: %v", err)
	}
	again, err := WrapRelayKey(relayProxyKey, encoded, key)
	if err != nil {
		t.Fatalf("wrap: %v", err)
	}
	if wrapped == again {
		t.Fatal("two wraps of one key are identical: the nonce is not random")
	}
	got, err := UnwrapRelayKey(relayProxyKey, encoded, wrapped)
	if err != nil || !bytes.Equal(got, key) {
		t.Fatalf("unwrap = %x, %v, want the signing key", got, err)
	}

	flipped := []byte(wrapped)
	flipped[len(flipped)/2] ^= 1
	for _, tc := range []struct {
		name                      string
		proxyKey, permit, wrapped string
		want                      error
	}{
		{"another proxy's key", "snk1_4_another-proxy-key", encoded, wrapped, ErrRelayKeyWrap},
		// A wrapped key moved beside a permit that allows more.
		{"another permit", relayProxyKey, other, wrapped, ErrRelayKeyWrap},
		{"changed", relayProxyKey, encoded, string(flipped), ErrRelayKeyWrap},
		{"truncated", relayProxyKey, encoded, wrapped[:len(wrapped)-4], ErrRelayKeyWrap},
		{"not base64", relayProxyKey, encoded, "!" + wrapped[1:], ErrRelayKeyWrap},
		{"empty", relayProxyKey, encoded, "", ErrRelayKeyWrap},
		{"no proxy key", "", encoded, wrapped, ErrNoSecret},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if key, err := UnwrapRelayKey(tc.proxyKey, tc.permit, tc.wrapped); !errors.Is(err, tc.want) || key != nil {
				t.Fatalf("unwrap = %x, %v, want %v", key, err, tc.want)
			}
		})
	}

	if _, err := WrapRelayKey("", encoded, key); !errors.Is(err, ErrNoSecret) {
		t.Fatalf("wrap without a proxy key = %v, want ErrNoSecret", err)
	}
	if _, err := WrapRelayKey(relayProxyKey, encoded, key[:16]); !errors.Is(err, ErrNoSecret) {
		t.Fatalf("wrap of a short key = %v, want ErrNoSecret", err)
	}
}
