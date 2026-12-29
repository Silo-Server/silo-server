package corebackend

import (
	"errors"
	"time"

	"github.com/Silo-Server/silo-server/internal/streamtoken"
)

// errNoIdentity reports a proxy that does not yet know its row id or holds no
// key, so it cannot name itself in a receipt.
var errNoIdentity = errors.New("corebackend: proxy identity or key unknown")

// Receipts signs a key-only proxy's probe receipts with the proxy's own node
// key (kid node:<id>), so the core checks them against that proxy's key
// instead of the shared secret the proxy does not hold. It implements
// proxy.ReceiptSigner.
type Receipts struct {
	nodeID func() (int, bool)
	key    func() string
}

// NewReceipts returns the signer. nodeID is the proxy's row id as its
// configuration names it (RuntimeConfig.NodeRowID) and key its own node key,
// both read on every receipt so a reloaded key signs the next one.
func NewReceipts(nodeID func() (int, bool), key func() string) *Receipts {
	return &Receipts{nodeID: nodeID, key: key}
}

// SignReceipt signs claims as this proxy. claims must be a regular receipt of
// this proxy's host, "node:<id>"; the core refuses any other a proxy signs.
func (r *Receipts) SignReceipt(claims streamtoken.Claims, ttl time.Duration) (string, error) {
	if r == nil || r.nodeID == nil || r.key == nil {
		return "", errNoIdentity
	}
	id, ok := r.nodeID()
	key := r.key()
	if !ok || id <= 0 || key == "" {
		return "", errNoIdentity
	}
	return streamtoken.SignNodeReceipt(claims, ttl, id, key) //nolint:wrapcheck // The proxy logs it as a receipt not signed.
}
