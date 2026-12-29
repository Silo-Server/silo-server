// Package nodepairing adds a Mac as a transcode node from one "Add a Mac" in
// Admin: it mints pairings, redeems them for a node and its key, and checks
// and keeps the address the Mac reports (docs/architecture/transcode-nodes.md,
// "Pairing a Mac"). The rows and their transactions live in nodepool; this
// package runs the checks, which take seconds to minutes, off the request.
package nodepairing

import (
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"sync"
	"time"

	"github.com/Silo-Server/silo-server/internal/nodecontrol"
	"github.com/Silo-Server/silo-server/internal/nodepool"
)

// confirmTimeout bounds one confirmation: the address check, the commit, and
// the paired node's first capability probe, which can take minutes on a cold
// Mac (nodepool.CapabilityRefreshTimeout).
const confirmTimeout = nodepool.CapabilityRefreshTimeout + time.Minute

// Keys reads node keys and reloads them after a change.
type Keys interface {
	NodeKey(nodeID int) (string, error)
	Refresh(ctx context.Context) error
}

// Capabilities fetches one node's capabilities now.
type Capabilities interface {
	RefreshNodeCapabilities(ctx context.Context, n *nodepool.Node) error
}

// Nodes reads a node row.
type Nodes interface {
	GetByID(ctx context.Context, id int) (*nodepool.Node, error)
}

// Service runs pairings and address checks on one API server.
type Service struct {
	store        *nodepool.PairingStore
	checker      *nodepool.AddressChecker
	keys         Keys
	capabilities Capabilities
	nodes        Nodes
	changed      func(ctx context.Context, nodeID int)
	appCtx       context.Context //nolint:containedctx // Detached checks must stop with the server, not with the request that started them.
	now          func() time.Time
	binary       *darwinBinary

	inflight sync.Map // node id -> struct{}: one check per node at a time on this server
}

// Options wires a Service.
type Options struct {
	Store        *nodepool.PairingStore
	Checker      *nodepool.AddressChecker
	Keys         Keys
	Capabilities Capabilities
	Nodes        Nodes
	// Changed does the post-commit work of a node change (reload and announce).
	Changed func(ctx context.Context, nodeID int)
	// AppContext ends the detached checks at shutdown.
	AppContext context.Context //nolint:containedctx // See Service.appCtx.
	// BinaryPath is the macOS node binary this server serves; empty means
	// DarwinBinaryPath.
	BinaryPath string
}

// New returns a Service.
func New(o Options) *Service {
	if o.AppContext == nil {
		o.AppContext = context.Background()
	}
	if o.Changed == nil {
		o.Changed = func(context.Context, int) {}
	}
	if o.BinaryPath == "" {
		o.BinaryPath = DarwinBinaryPath
	}
	return &Service{store: o.Store, checker: o.Checker, keys: o.Keys, capabilities: o.Capabilities,
		nodes: o.Nodes, changed: o.Changed, appCtx: o.AppContext, now: time.Now,
		binary: &darwinBinary{path: o.BinaryPath}}
}

// AddressState answers a node's address report and pairing read. It goes
// only to the node's key holder, who can answer the check anyway.
type AddressState = nodecontrol.AddressState

// ReportAddress takes the address node nodeID reports for itself and, when it
// needs checking, checks it in the background; it never waits for the check.
// An unconfirmed pairing checks its pinned URL or the reported address and,
// on success, confirms the node. A confirmed node in automatic mode that
// reports a new address keeps its current URL while that still answers and
// moves only when it does not. An empty report is a node that cannot work
// out its own address: only a pinned pairing's check runs for it.
func (s *Service) ReportAddress(ctx context.Context, nodeID int, reported string) (AddressState, error) {
	mode, currentURL, envManagedURL, err := s.store.NodeAddressMode(ctx, nodeID)
	if err != nil {
		return AddressState{}, err
	}
	pairing, err := s.store.ForNode(ctx, nodeID)
	if err != nil && !errors.Is(err, nodepool.ErrPairingNotFound) {
		return AddressState{}, err
	}
	// A check this report starts commits only while the node keeps this mode
	// and URL, so an administrator's URL set during the check stands.
	seen := nodepool.NodeAddress{Mode: mode, URL: currentURL, EnvManagedURL: envManagedURL}
	if pairing != nil && pairing.ConfirmedAt == nil {
		return s.reportWhilePairing(ctx, nodeID, pairing, reported, seen), nil
	}
	reportedURL, rangeErr := nodepool.ParseReportedAddress(reported)
	inRange := rangeErr == nil
	now := s.now()
	if mode != nodepool.AddressModeAutomatic || envManagedURL || !inRange || reportedURL == currentURL {
		if inRange {
			_ = s.store.RecordAddressCheck(ctx, nodeID, reportedURL, reportedURL == currentURL, now)
		}
		return AddressState{State: "ok"}, nil
	}
	s.startCheck(nodeID, func(ctx context.Context) { s.follow(ctx, nodeID, seen, reportedURL) })
	return AddressState{State: "ok", Checked: true}, nil
}

// reportWhilePairing answers a report from a node whose pairing is not
// confirmed yet, starting a check of its pinned URL or of the reported
// address while the pairing can still confirm. A pinned pairing ignores the
// report, which may be empty. seen is the node's address as the report found
// it.
func (s *Service) reportWhilePairing(ctx context.Context, nodeID int, pairing *nodepool.Pairing, reported string, seen nodepool.NodeAddress) AddressState {
	state := AddressState{State: pairing.State(s.now()), Reason: pairing.Failure}
	if state.State != nodepool.PairingRedeemed && state.State != nodepool.PairingFailed {
		return state
	}
	if target := pinnedCheckTarget(pairing, seen); target != "" {
		s.startCheck(nodeID, func(ctx context.Context) { s.confirm(ctx, nodeID, pairing, target, false, seen) })
		state.Checked = true
		return state
	}
	if reported == "" {
		return state
	}
	reportedURL, err := nodepool.ParseReportedAddress(reported)
	if err != nil {
		_ = s.store.MarkFailed(ctx, pairing.ID, FailureAddressNotAllowed)
		return AddressState{State: nodepool.PairingFailed, Reason: FailureAddressNotAllowed}
	}
	s.startCheck(nodeID, func(ctx context.Context) { s.confirm(ctx, nodeID, pairing, reportedURL, true, seen) })
	state.Checked = true
	return state
}

// pinnedCheckTarget is the URL an unconfirmed pairing's check confirms the
// node at without looking at its report: the node's own URL once it is pinned
// there (an administrator's URL, or the pinned URL an earlier check
// committed) or its environment declares it (SILO_NODE_URL), otherwise a
// pinned pairing's URL; "" for an automatic pairing, which checks the address
// the node reports.
func pinnedCheckTarget(pairing *nodepool.Pairing, seen nodepool.NodeAddress) string {
	if (seen.Mode == nodepool.AddressModePinned || seen.EnvManagedURL) && !nodepool.IsPlaceholderURL(seen.URL) {
		return seen.URL
	}
	if pairing.AddressMode == nodepool.AddressModePinned {
		return pairing.PinnedURL
	}
	return ""
}

// PairingState is the state of the pairing that created node nodeID.
func (s *Service) PairingState(ctx context.Context, nodeID int) (AddressState, error) {
	pairing, err := s.store.ForNode(ctx, nodeID)
	if err != nil {
		return AddressState{}, err
	}
	return AddressState{State: pairing.State(s.now()), Reason: pairing.Failure}, nil
}

// startCheck runs check detached from the request, at most one per node on
// this server. A report while one runs is answered from the stored state, as
// checked all the same: the node then reports again within minutes, after
// the running check ends, rather than at its 10-minute resend.
func (s *Service) startCheck(nodeID int, check func(ctx context.Context)) {
	if _, running := s.inflight.LoadOrStore(nodeID, struct{}{}); running {
		return
	}
	go func() {
		defer s.inflight.Delete(nodeID)
		ctx, cancel := context.WithTimeout(s.appCtx, confirmTimeout)
		defer cancel()
		check(ctx)
	}()
}

// confirm checks a paired node's address, gives it the address, probes its
// capabilities, and enables it once they show VideoToolbox working.
func (s *Service) confirm(ctx context.Context, nodeID int, pairing *nodepool.Pairing, target string, ranged bool, seen nodepool.NodeAddress) {
	log := slog.With("component", "nodepairing", "node_id", nodeID, "pairing", pairing.ID)
	keyCiphertext, err := s.moveTo(ctx, nodeID, target, ranged, seen)
	if err != nil {
		if errors.Is(err, nodepool.ErrNodeAddressChanged) {
			log.InfoContext(ctx, "paired Mac's address changed during the check; its next report checks it again")
			return
		}
		log.InfoContext(ctx, "paired Mac not reached at its address", "address", target, "error", err)
		_ = s.store.MarkFailed(ctx, pairing.ID, failureCode(err))
		return
	}
	node, err := s.nodes.GetByID(ctx, nodeID)
	if err == nil {
		err = s.capabilities.RefreshNodeCapabilities(ctx, node)
	}
	if err == nil {
		node, err = s.nodes.GetByID(ctx, nodeID)
	}
	if err != nil {
		log.WarnContext(ctx, "paired Mac's capabilities not read", "error", err)
		_ = s.store.MarkFailed(ctx, pairing.ID, FailureCapabilitiesUnreadable)
		return
	}
	if !videoToolboxVerified(node.StoredCapabilities()) {
		log.InfoContext(ctx, "paired Mac's capabilities show no VideoToolbox probe that passed")
		_ = s.store.MarkFailed(ctx, pairing.ID, FailureNoVideoToolbox)
		return
	}
	verified := nodepool.VerifiedNode{URL: target, KeyCiphertext: keyCiphertext}
	if err := s.store.ConfirmAndEnable(ctx, pairing.ID, nodeID, verified, s.now()); err != nil {
		if errors.Is(err, nodepool.ErrPairingRedeemedAgain) || errors.Is(err, nodepool.ErrNodeAddressChanged) ||
			errors.Is(err, nodepool.ErrNodeKeyChanged) {
			log.InfoContext(ctx, "paired Mac's URL or key changed during the check; its next report checks it again", "error", err)
			return
		}
		// Revoked or expired while it was checked: revoking deleted the node,
		// or the sweep deletes it with the pairing.
		log.InfoContext(ctx, "paired Mac reached, but its pairing closed meanwhile; node left disabled", "error", err)
		return
	}
	s.changed(ctx, nodeID)
	log.InfoContext(ctx, "paired Mac confirmed and enabled", "address", target)
}

// follow keeps an automatic node's URL: it moves to reported only when the
// URL it was seen at no longer answers as this node and reported does.
func (s *Service) follow(ctx context.Context, nodeID int, seen nodepool.NodeAddress, reportedURL string) {
	key, err := s.keys.NodeKey(nodeID)
	if err != nil {
		return
	}
	if !nodepool.IsPlaceholderURL(seen.URL) && s.checker.Check(ctx, seen.URL, nodeID, key, false) == nil {
		_ = s.store.RecordAddressCheck(ctx, nodeID, reportedURL, false, s.now())
		return
	}
	if _, err := s.moveTo(ctx, nodeID, reportedURL, true, seen); err != nil {
		slog.InfoContext(ctx, "node's new address not reached; keeping its URL", "component", "nodepairing",
			"node_id", nodeID, "address", reportedURL, "error", err)
		_ = s.store.RecordAddressCheck(ctx, nodeID, reportedURL, false, s.now())
	}
}

// moveTo checks node nodeID answers at target and gives it that URL, parking
// another automatic node that holds target but no longer answers there. The
// check proves the key on the node's row, not the key registry's copy, and
// the commit is fenced on that same key and on the address seen before the
// check (nodepool.ErrNodeAddressChanged). It returns the ciphertext of the key
// it proved.
func (s *Service) moveTo(ctx context.Context, nodeID int, target string, ranged bool, seen nodepool.NodeAddress) (string, error) {
	key, fence, err := s.store.NodeCheckKey(ctx, nodeID)
	if err != nil {
		return "", err
	}
	if err := s.checker.Check(ctx, target, nodeID, key, ranged); err != nil {
		_ = s.store.RecordAddressCheck(ctx, nodeID, target, false, s.now())
		return "", err
	}
	holders, err := s.store.HoldersOf(ctx, nodeID, target)
	if err != nil {
		return "", err
	}
	var park []nodepool.AddressHolder
	for _, h := range holders {
		holderKey, keyErr := s.keys.NodeKey(h.NodeID)
		if h.AddressMode != nodepool.AddressModeAutomatic || keyErr != nil ||
			s.checker.Check(ctx, h.URL, h.NodeID, holderKey, false) == nil {
			return "", nodepool.ErrTranscodeNodeURLTaken
		}
		park = append(park, h)
	}
	if err := s.store.CommitAddress(ctx, nodepool.AddressCommit{NodeID: nodeID, URL: target, KeyCiphertext: fence,
		Seen: seen, Park: park}, s.now()); err != nil {
		return "", err
	}
	if err := s.keys.Refresh(ctx); err != nil {
		slog.WarnContext(ctx, "node keys not reloaded after an address change", "component", "nodepairing", "error", err)
	}
	s.changed(ctx, nodeID)
	return fence, nil
}

// Why a pairing's last check failed (node_pairings.failure). Admin and the
// Silo Node app show their own words for each; FailureMessage is the
// installer's.
const (
	FailureUnreachable            = "unreachable"
	FailureNotThisNode            = "not_this_node"
	FailureAddressTaken           = "address_taken"
	FailureAddressNotAllowed      = "address_not_allowed"
	FailureNoVideoToolbox         = "no_videotoolbox"
	FailureCapabilitiesUnreadable = "capabilities_unreadable"
)

func failureCode(err error) string {
	switch {
	case errors.Is(err, nodepool.ErrAddressNotThisNode):
		return FailureNotThisNode
	case errors.Is(err, nodepool.ErrTranscodeNodeURLTaken):
		return FailureAddressTaken
	case errors.Is(err, nodepool.ErrAddressNotAllowed):
		return FailureAddressNotAllowed
	default:
		return FailureUnreachable
	}
}

// FailureMessage is the English sentence for a failure code, for the
// installer and the node's log.
func FailureMessage(code string) string {
	switch code {
	case FailureNotThisNode:
		return "something else answers at this Mac's address; check the port, or use custom addresses when you pair the Mac"
	case FailureAddressTaken:
		return "another node already uses this Mac's address"
	case FailureAddressNotAllowed:
		return "this Mac reported an address outside the local network or Tailscale; use custom addresses when you pair the Mac"
	case FailureNoVideoToolbox:
		return "this Mac's FFmpeg did not pass the VideoToolbox check; see the node log"
	case FailureCapabilitiesUnreadable:
		return "the server reached this Mac but could not read what it can do"
	case FailureUnreachable:
		return "the server cannot reach this Mac; if the Mac's firewall is on, allow incoming connections for the Silo node, or use custom addresses when you pair the Mac"
	default:
		return code
	}
}

// videoToolboxVerified reports whether a capability report resolved to
// VideoToolbox and its VideoToolbox probe passed. resolved alone does not
// say so: redeeming sets the node's acceleration to videotoolbox, and
// detection reports a configured backend as resolved even when its probe
// fails.
func videoToolboxVerified(capabilities json.RawMessage) bool {
	var view struct {
		Resolved         string `json:"resolved"`
		DetectedBackends []struct {
			Backend  string `json:"backend"`
			Verified bool   `json:"verified"`
		} `json:"detected_backends"`
	}
	if json.Unmarshal(capabilities, &view) != nil || view.Resolved != "videotoolbox" {
		return false
	}
	for _, b := range view.DetectedBackends {
		if b.Backend == "videotoolbox" && b.Verified {
			return true
		}
	}
	return false
}

var _ nodecontrol.Pairing = (*Service)(nil)
