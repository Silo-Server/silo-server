package clientip

import (
	"context"
	"errors"
	"net/http/httptest"
	"testing"
)

type failedTrustStore struct{ SettingsStore }

func (failedTrustStore) Get(context.Context, string) (string, error) {
	return "", errors.New("read unavailable")
}

func TestReloadTrustedCIDRsKeepsLastValidStateOnFailure(t *testing.T) {
	cidrs, _ := ParseCIDRs("192.0.2.0/24")
	r := NewResolver(cidrs)
	if r.ReloadTrustedCIDRs(t.Context(), failedTrustStore{}) == nil {
		t.Fatal("failure hidden")
	}
	request := httptest.NewRequest("GET", "/", nil)
	request.RemoteAddr = "192.0.2.2:1234"
	request.Header.Set("X-Forwarded-For", "203.0.113.1")
	if got := r.ClientIP(request); got != "203.0.113.1" {
		t.Fatal("last valid trust lost", got)
	}
}
