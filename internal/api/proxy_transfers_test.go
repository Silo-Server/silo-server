package api

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/Silo-Server/silo-server/internal/downloads"
	"github.com/Silo-Server/silo-server/internal/nodecontrol"
	"github.com/Silo-Server/silo-server/internal/proxy/corebackend"
	"github.com/Silo-Server/silo-server/internal/streamtoken"
)

const heldDownloadSecret = "held-download-secret"

// oneSlot admits one transfer at a time, as an account limited to one does.
type oneSlot struct {
	keys     []downloads.TransferKey
	live     bool
	released []downloads.TransferHold
}

func (o *oneSlot) HoldTransfer(_ context.Context, key downloads.TransferKey) (downloads.TransferHold, error) {
	if o.live {
		return downloads.TransferHold{}, downloads.ErrConcurrentLimitReached
	}
	o.live = true
	o.keys = append(o.keys, key)
	return downloads.TransferHold{ID: "transfer", Until: time.Now().Add(time.Minute), Charged: true, Expires: time.UnixMicro(7)}, nil
}

func (o *oneSlot) ContinueTransfer(_ context.Context, id string) (downloads.TransferHold, error) {
	if id != "transfer" || !o.live {
		return downloads.TransferHold{}, downloads.ErrTransferSlotLost
	}
	return downloads.TransferHold{ID: id, Until: time.Now().Add(time.Minute), Expires: time.UnixMicro(8)}, nil
}

func (o *oneSlot) ReleaseTransfer(_ context.Context, hold downloads.TransferHold, _ bool) error {
	o.live = false
	o.released = append(o.released, hold)
	return nil
}

// coreCall is a proxy's call, answered by the core's authority as the route
// answers it.
type coreCall struct {
	authority *proxyDownloadTransfers
	proxyID   int
}

func (c coreCall) HoldDownloadTransfer(ctx context.Context, req nodecontrol.DownloadTransferRequest) (*nodecontrol.DownloadTransferResponse, error) {
	answer, err := c.authority.HoldDownloadTransfer(ctx, c.proxyID, req)
	if refusal, ok := errors.AsType[*nodecontrol.ProxyRouteError](err); ok {
		return nil, &nodecontrol.StatusError{Status: refusal.Status, Reason: refusal.Reason}
	}
	return answer, err
}

// A proxy sends a limited download only while the core holds a slot for it,
// so downloading through a proxy is no way around the account's limits.
func TestProxiedDownloadHoldsItsSlotOnTheCore(t *testing.T) {
	tokens := streamtoken.NewHMAC(func() string { return heldDownloadSecret })
	token := func(ttl time.Duration) string {
		signed, err := streamtoken.Sign(streamtoken.Claims{SessionID: "d", PlayMethod: streamtoken.PlayMethodHeldDownload, ProxyNodeID: 2,
			UserID: 7, ProfileID: "p", MediaFileID: 42, DownloadID: "dl", DownloadClient: "tv"}, heldDownloadSecret, ttl)
		if err != nil {
			t.Fatal(err)
		}
		return signed
	}
	account := &oneSlot{}
	slots := func(proxyID int) func(string) downloads.TransferSlot {
		return corebackend.DownloadSlots(coreCall{&proxyDownloadTransfers{tokens: tokens, transfers: account}, proxyID})
	}
	path := filepath.Join(t.TempDir(), "film.mkv")
	if err := os.WriteFile(path, []byte("0123456789"), 0o600); err != nil {
		t.Fatal(err)
	}
	get := func(slot downloads.TransferSlot, during func()) (*httptest.ResponseRecorder, error) {
		w, r := httptest.NewRecorder(), httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/", nil)
		return w, downloads.SendHeld(t.Context(), w, r, slot, func(w http.ResponseWriter) error {
			during()
			http.ServeFile(w, r, path)
			return nil
		})
	}

	slot := slots(2)(token(time.Minute))
	sent, err := get(slot, func() {
		if w, err := get(slots(2)(token(time.Minute)), func() { t.Error("a refused download was sent") }); !errors.Is(err, downloads.ErrConcurrentLimitReached) || w.Body.Len() != 0 {
			t.Errorf("a second download = %v", err)
		}
		// The renewal names the transfer, because the token runs out first.
		if hold, err := slot.Hold(t.Context()); err != nil || !hold.Expires.Equal(time.UnixMicro(8)) {
			t.Errorf("renewal = %+v, %v", hold, err)
		}
	})
	if err != nil || sent.Body.String() != "0123456789" {
		t.Fatalf("download = %q, %v", sent.Body, err)
	}
	want := downloads.TransferKey{UserID: 7, ProfileID: "p", ClientKey: "tv", MediaFileID: 42, DownloadID: "dl"}
	if len(account.keys) != 1 || account.keys[0] != want {
		t.Fatalf("held for %+v, want %+v", account.keys, want)
	}
	if len(account.released) != 1 || !account.released[0].Expires.Equal(time.UnixMicro(7)) || !account.released[0].Charged {
		t.Fatalf("released %+v, want the slot as it was taken", account.released)
	}

	if _, err := slot.Hold(t.Context()); !errors.Is(err, downloads.ErrTransferSlotLost) {
		t.Fatalf("renewing a released slot = %v", err)
	}
	for name, slot := range map[string]downloads.TransferSlot{
		"another proxy's token": slots(3)(token(time.Minute)), "an expired token": slots(2)(token(-time.Minute)),
	} {
		if _, err := slot.Hold(t.Context()); nodecontrol.Status(err) != http.StatusForbidden {
			t.Errorf("%s = %v, want 403", name, err)
		}
	}
}
