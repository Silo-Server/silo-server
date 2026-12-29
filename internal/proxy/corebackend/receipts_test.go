package corebackend

import (
	"errors"
	"testing"
	"time"

	"github.com/Silo-Server/silo-server/internal/streamtoken"
)

// TestReceiptsSignAsTheProxy: a key-only proxy's receipt carries its own kid
// and verifies with its own key at the core, and none is signed before the
// proxy knows its row and key.
func TestReceiptsSignAsTheProxy(t *testing.T) {
	const key = "snk1_11_proxy-eleven-key"
	receipts := NewReceipts(func() (int, bool) { return 11, true }, func() string { return key })
	claims := streamtoken.Claims{PlayMethod: streamtoken.PlayMethodConnectionReceipt, UserID: 7, DeviceID: "tv-1", Host: "node:11", ConnectionClass: streamtoken.ConnectionClassRegular}
	receipt, err := receipts.SignReceipt(claims, 2*time.Minute)
	if err != nil {
		t.Fatal(err)
	}
	if kid, _ := streamtoken.ReceiptKeyID(receipt); kid != "node:11" {
		t.Fatalf("kid = %q", kid)
	}
	if _, err := streamtoken.VerifyNodeReceipt(receipt, func(id int) (string, error) {
		if id != 11 {
			return "", errors.New("unknown")
		}
		return key, nil
	}); err != nil {
		t.Fatalf("core refused the proxy's receipt: %v", err)
	}
	for name, r := range map[string]*Receipts{
		"no row":  NewReceipts(func() (int, bool) { return 0, false }, func() string { return key }),
		"no key":  NewReceipts(func() (int, bool) { return 11, true }, func() string { return "" }),
		"nothing": nil,
	} {
		if _, err := r.SignReceipt(claims, time.Minute); err == nil {
			t.Fatalf("%s: signed a receipt", name)
		}
	}
}
