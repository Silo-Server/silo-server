package auth

import (
	"testing"

	"github.com/Silo-Server/silo-server/internal/appkeys"
)

func newAppPublicKey(t *testing.T) appkeys.PublicKey {
	t.Helper()
	return newTestKey(t).pub
}
