package historyimport

import (
	"bytes"
	"crypto/rand"
	"encoding/json"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/Silo-Server/silo-server/internal/secret"
)

// newTestRepo builds a Repository with a real cipher for scan-method tests.
func newTestRepo(t *testing.T) *Repository {
	t.Helper()
	key := make([]byte, 48)
	if _, err := rand.Read(key); err != nil {
		t.Fatalf("rand: %v", err)
	}
	c, err := secret.New(key)
	if err != nil {
		t.Fatalf("secret.New: %v", err)
	}
	return &Repository{cipher: c}
}

type connectSessionScannerStub struct {
	accessToken string
	servers     []ConnectServer
	serversRaw  []byte
}

func (s connectSessionScannerStub) Scan(dest ...any) error {
	if len(dest) != 9 {
		return fmt.Errorf("unexpected scan dest count: %d", len(dest))
	}

	id, ok := dest[0].(*string)
	if !ok {
		return fmt.Errorf("dest[0] type = %T, want *string", dest[0])
	}
	*id = "connect-session-1"

	userID, ok := dest[1].(*int)
	if !ok {
		return fmt.Errorf("dest[1] type = %T, want *int", dest[1])
	}
	*userID = 42

	connectUserID, ok := dest[2].(*string)
	if !ok {
		return fmt.Errorf("dest[2] type = %T, want *string", dest[2])
	}
	*connectUserID = "connect-user-1"

	accessToken, ok := dest[3].(*string)
	if !ok {
		return fmt.Errorf("dest[3] type = %T, want *string", dest[3])
	}
	*accessToken = s.accessToken

	serversJSON := s.serversRaw
	if serversJSON == nil {
		var err error
		serversJSON, err = json.Marshal(s.servers)
		if err != nil {
			return err
		}
	}
	serversDest, ok := dest[4].(*[]byte)
	if !ok {
		return fmt.Errorf("dest[4] type = %T, want *[]byte", dest[4])
	}
	*serversDest = serversJSON

	expiresAt, ok := dest[5].(*time.Time)
	if !ok {
		return fmt.Errorf("dest[5] type = %T, want *time.Time", dest[5])
	}
	*expiresAt = time.Date(2026, time.April, 1, 13, 0, 0, 0, time.UTC)

	consumedAt, ok := dest[6].(**time.Time)
	if !ok {
		return fmt.Errorf("dest[6] type = %T, want **time.Time", dest[6])
	}
	*consumedAt = nil

	createdAt, ok := dest[7].(*time.Time)
	if !ok {
		return fmt.Errorf("dest[7] type = %T, want *time.Time", dest[7])
	}
	*createdAt = time.Date(2026, time.April, 1, 12, 0, 0, 0, time.UTC)

	updatedAt, ok := dest[8].(*time.Time)
	if !ok {
		return fmt.Errorf("dest[8] type = %T, want *time.Time", dest[8])
	}
	*updatedAt = time.Date(2026, time.April, 1, 12, 30, 0, 0, time.UTC)

	return nil
}

func TestConnectSessionServersEncryptedAtRestAndDecryptedOnRead(t *testing.T) {
	t.Parallel()

	repo := newTestRepo(t)
	servers := []ConnectServer{{
		ID:           "emby-server-1",
		Name:         "Emby Server",
		AccessKey:    "server-access-key",
		URL:          "https://emby.example",
		HasRemoteURL: true,
	}}
	raw, err := repo.marshalConnectServersForWrite("connect-session-1", servers)
	if err != nil {
		t.Fatalf("marshalConnectServersForWrite: %v", err)
	}
	if bytes.Contains(raw, []byte("server-access-key")) {
		t.Fatalf("stored connect servers JSON leaked access key: %s", raw)
	}

	session, err := repo.scanConnectSession(connectSessionScannerStub{
		accessToken: "connect-token",
		serversRaw:  raw,
	})
	if err != nil {
		t.Fatalf("scanConnectSession: %v", err)
	}
	if got := session.Servers[0].AccessKey; got != "server-access-key" {
		t.Fatalf("session.Servers[0].AccessKey = %q, want server-access-key", got)
	}
}

func TestSourceAdminTokenEncryptionUsesSourceAAD(t *testing.T) {
	t.Parallel()

	repo := newTestRepo(t)
	ciphertext, err := repo.encryptSourceAdminToken(42, "admin-token")
	if err != nil {
		t.Fatalf("encryptSourceAdminToken: %v", err)
	}
	if strings.Contains(ciphertext, "admin-token") {
		t.Fatalf("encrypted admin token leaked plaintext: %q", ciphertext)
	}
	plaintext, err := repo.cipher.Decrypt(ciphertext, sourceAdminTokenAAD(42))
	if err != nil {
		t.Fatalf("decrypt with matching source AAD: %v", err)
	}
	if plaintext != "admin-token" {
		t.Fatalf("decrypted admin token = %q, want admin-token", plaintext)
	}
	if _, err := repo.cipher.Decrypt(ciphertext, sourceAdminTokenAAD(43)); err == nil {
		t.Fatalf("decrypt with different source AAD succeeded, want authentication failure")
	}
}
