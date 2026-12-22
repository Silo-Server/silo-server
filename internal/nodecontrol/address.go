package nodecontrol

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"

	"github.com/Silo-Server/silo-server/internal/nodepool"
)

// maxAddressBodyBytes bounds an address report: one URL.
const maxAddressBodyBytes = 2 << 10

// AddressReport is the address a node reports for itself: the local address
// of its own route to the core, with its port. A node that cannot work out
// its address while its pairing waits reports none, which still lets the core
// check a pinned pairing's URL.
type AddressReport struct {
	URL string `json:"url,omitempty" doc:"http://<address>:<port> the node listens at, as seen from its own route to the core; absent when the node cannot work it out"`
}

// AddressState answers an address report and a pairing read.
type AddressState struct {
	State   string `json:"state" doc:"A pairing state (pending, redeemed, confirmed, failed, expired, revoked) for a paired node being set up; ok for a node in service"`
	Checked bool   `json:"checked,omitempty" doc:"A check of the node's address is under way on this server: this report started it, or one already running held this report's off. The node reports the same address again after 1, 2, 4 and 8 minutes while answers say so."`
	Reason  string `json:"reason,omitempty" enum:"unreachable,not_this_node,address_taken,address_not_allowed,no_videotoolbox,capabilities_unreadable" doc:"Why the last check failed"`
}

// Pairing checks and follows the addresses nodes report (nodepairing.Service).
type Pairing interface {
	ReportAddress(ctx context.Context, nodeID int, reported string) (AddressState, error)
	PairingState(ctx context.Context, nodeID int) (AddressState, error)
}

// HandleAddress serves POST /api/internal/nodes/self/address: the calling
// node's own address. A check runs in the background; the answer is the
// state before it, and the node reports again to learn the result.
func (s *Server) HandleAddress(w http.ResponseWriter, r *http.Request) {
	id, ok := NodeID(r.Context())
	if !ok {
		http.Error(w, "unauthorized", http.StatusUnauthorized)
		return
	}
	if s.opts.Pairing == nil {
		http.Error(w, "address reports unavailable", http.StatusServiceUnavailable)
		return
	}
	var report AddressReport
	if err := json.NewDecoder(io.LimitReader(r.Body, maxAddressBodyBytes)).Decode(&report); err != nil {
		http.Error(w, "invalid address report", http.StatusBadRequest)
		return
	}
	state, err := s.opts.Pairing.ReportAddress(r.Context(), id, report.URL)
	if err != nil {
		writeAddressError(w, err)
		return
	}
	writeAddressState(w, http.StatusAccepted, state)
}

// HandlePairing serves GET /api/internal/nodes/self/pairing: the state of the
// pairing that created the calling node, which its installer waits on.
func (s *Server) HandlePairing(w http.ResponseWriter, r *http.Request) {
	id, ok := NodeID(r.Context())
	if !ok {
		http.Error(w, "unauthorized", http.StatusUnauthorized)
		return
	}
	if s.opts.Pairing == nil {
		http.Error(w, "pairing unavailable", http.StatusServiceUnavailable)
		return
	}
	state, err := s.opts.Pairing.PairingState(r.Context(), id)
	if err != nil {
		writeAddressError(w, err)
		return
	}
	writeAddressState(w, http.StatusOK, state)
}

func writeAddressError(w http.ResponseWriter, err error) {
	if errors.Is(err, nodepool.ErrNodeNotFound) || errors.Is(err, nodepool.ErrPairingNotFound) {
		http.Error(w, "not found", http.StatusNotFound)
		return
	}
	http.Error(w, "unavailable", http.StatusServiceUnavailable)
}

func writeAddressState(w http.ResponseWriter, status int, state AddressState) {
	body, _ := json.Marshal(state)
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(status)
	_, _ = w.Write(body)
}
