package auth

import (
	"os"
	"testing"

	"golang.org/x/crypto/bcrypt"
)

// Every fixture account has its own row; only the password hash is shared.
var externalSignInPasswordHash string

func TestMain(m *testing.M) {
	passwordHashCost = bcrypt.MinCost
	hash, err := bcrypt.GenerateFromPassword([]byte("correct horse battery"), passwordHashCost)
	if err != nil {
		panic(err)
	}
	externalSignInPasswordHash = string(hash)
	os.Exit(m.Run())
}
