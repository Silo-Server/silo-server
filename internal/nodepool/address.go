package nodepool

import (
	"context"
	"errors"
	"strconv"
	"time"

	"github.com/jackc/pgx/v5"
)

// ErrNodeKeyChanged refuses an address commit for a node whose key changed
// after the server checked the address: the check proved the old key's
// holder answers there, not the new one's.
var ErrNodeKeyChanged = errors.New("the node's key changed while its address was checked")

// ErrNodeAddressChanged refuses an address commit for a node whose URL or
// address mode changed after the server decided to check it, so a URL an
// administrator or the node set meanwhile stands.
var ErrNodeAddressChanged = errors.New("the node's address changed while it was checked")

// NodeAddress is a node's address mode and URL, and whether its environment
// manages the URL, as one read found them.
type NodeAddress struct {
	Mode          string
	URL           string
	EnvManagedURL bool
}

// parkedURL is where a node whose automatic address another node now holds
// is moved: it never resolves, and its next report brings it back.
func parkedURL(nodeID int) string {
	return "http://node-" + strconv.Itoa(nodeID) + "-moved.invalid:1"
}

// AddressCommit is an address the server checked and is about to give node
// NodeID.
type AddressCommit struct {
	NodeID int
	URL    string
	// KeyCiphertext is the ciphertext of the key the check proved
	// (NodeCheckKey); the commit is refused when it changed since
	// (ErrNodeKeyChanged).
	KeyCiphertext string
	// Seen is the node's address when the server decided to check it; the
	// commit is refused when its URL, its mode, or whether its environment
	// manages the URL changed since (ErrNodeAddressChanged).
	Seen NodeAddress
	// Park names automatic nodes that held URL and failed their own check
	// there (two Macs that traded DHCP addresses); each moves to a parked URL
	// if it still holds the URL it was checked at and its URL is not managed
	// by its environment.
	Park []AddressHolder
}

// NodeCheckKey reads node nodeID's key for an address check from its row,
// with the ciphertext it opened, the fence for CommitAddress. Both come from
// one read, so a commit goes through only while the key the check proved is
// still the node's; a key cached from before a rotation cannot prove an
// address for the new one.
func (s *PairingStore) NodeCheckKey(ctx context.Context, nodeID int) (key, ciphertext string, err error) {
	var stored *string
	err = s.pool.QueryRow(ctx, `SELECT node_key_ciphertext FROM stream_nodes WHERE id = $1 AND type = $2`,
		nodeID, NodeTypeTranscode).Scan(&stored)
	if errors.Is(err, pgx.ErrNoRows) {
		return "", "", ErrNodeNotFound
	}
	if err != nil {
		return "", "", err
	}
	if stored == nil {
		return "", "", ErrNoNodeKey
	}
	key, err = DecryptNodeKey(s.cipher, nodeID, *stored)
	if err != nil {
		return "", "", err
	}
	return key, *stored, nil
}

// CommitAddress gives a node the URL the server just checked, under the same
// lock and the same canonical-URL rule as a URL the node declares
// (checkDeclaredURLFree: no other row, proxy or transcode, may hold it). The
// caller announces the node change.
func (s *PairingStore) CommitAddress(ctx context.Context, c AddressCommit, now time.Time) error {
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback(context.WithoutCancel(ctx)) }()
	if err := lockTranscodeURLs(ctx, tx); err != nil {
		return err
	}
	var ciphertext *string
	var current NodeAddress
	if err := tx.QueryRow(ctx, `SELECT node_key_ciphertext, address_mode, url, $3 = ANY(env_managed) FROM stream_nodes
		WHERE id = $1 AND type = $2 FOR UPDATE`, c.NodeID, NodeTypeTranscode, FieldURL).Scan(&ciphertext, &current.Mode, &current.URL, &current.EnvManagedURL); err != nil {
		return ErrNodeNotFound
	}
	if ciphertext == nil || *ciphertext != c.KeyCiphertext {
		return ErrNodeKeyChanged
	}
	if current != c.Seen {
		return ErrNodeAddressChanged
	}
	for _, h := range c.Park {
		if _, err := tx.Exec(ctx, `UPDATE stream_nodes SET url = $2 WHERE id = $1 AND address_mode = $3 AND id <> $4
			AND url = $5 AND NOT ($6 = ANY(env_managed))`,
			h.NodeID, parkedURL(h.NodeID), AddressModeAutomatic, c.NodeID, h.URL, FieldURL); err != nil {
			return err
		}
	}
	if err := checkDeclaredURLFree(ctx, tx, c.NodeID, c.URL); err != nil {
		return err
	}
	if _, err := tx.Exec(ctx, `UPDATE stream_nodes SET url = $2, reported_url = $2, address_checked_at = $3,
		address_check_ok = true WHERE id = $1`, c.NodeID, c.URL, now); err != nil {
		return err
	}
	return tx.Commit(ctx)
}

// RecordAddressCheck stores the last address a node reported and whether the
// server reached the node there, for Admin.
func (s *PairingStore) RecordAddressCheck(ctx context.Context, nodeID int, reportedURL string, ok bool, now time.Time) error {
	_, err := s.pool.Exec(ctx, `UPDATE stream_nodes SET reported_url = $2, address_checked_at = $3,
		address_check_ok = $4 WHERE id = $1`, nodeID, reportedURL, now, ok)
	return err
}

// HoldersOf lists the transcode nodes other than nodeID whose URL has
// nodeURL's canonical form, with their address mode.
func (s *PairingStore) HoldersOf(ctx context.Context, nodeID int, nodeURL string) ([]AddressHolder, error) {
	rows, err := s.pool.Query(ctx, `SELECT id, url, address_mode FROM stream_nodes WHERE id <> $1`, nodeID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	canonical := CanonicalNodeURL(nodeURL)
	var holders []AddressHolder
	for rows.Next() {
		var h AddressHolder
		if err := rows.Scan(&h.NodeID, &h.URL, &h.AddressMode); err != nil {
			return nil, err
		}
		if CanonicalNodeURL(h.URL) == canonical {
			holders = append(holders, h)
		}
	}
	return holders, rows.Err()
}

// AddressHolder is a node that holds a URL another node reported.
type AddressHolder struct {
	NodeID      int
	URL         string
	AddressMode string
}

// NodeAddressMode reads a node's address mode and its current URL.
func (s *PairingStore) NodeAddressMode(ctx context.Context, nodeID int) (mode, nodeURL string, envManagedURL bool, err error) {
	var envManaged []string
	err = s.pool.QueryRow(ctx, `SELECT address_mode, url, env_managed FROM stream_nodes WHERE id = $1 AND type = $2`,
		nodeID, NodeTypeTranscode).Scan(&mode, &nodeURL, &envManaged)
	if err != nil {
		return "", "", false, ErrNodeNotFound
	}
	for _, f := range envManaged {
		if f == FieldURL {
			envManagedURL = true
		}
	}
	return mode, nodeURL, envManagedURL, nil
}
