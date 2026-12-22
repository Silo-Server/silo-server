package signinlinks

import (
	"strings"
	"testing"
	"time"

	"github.com/Silo-Server/silo-server/internal/mail"
)

func TestRecoveryMailOffersPassword(t *testing.T) {
	now := time.Now()
	email := composeEmail(mail.Brand{}, "viewer", "Example", "https://media.example.test/sign-in-link", now.Add(time.Hour), now)
	for _, body := range []string{email.Text, email.HTML} {
		if !strings.Contains(body, "password") || strings.Contains(body, "code for the Silo app") {
			t.Error("recovery email promises an unavailable sign-in method")
		}
	}
}
