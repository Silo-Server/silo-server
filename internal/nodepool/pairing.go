package nodepool

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/Silo-Server/silo-server/internal/secret"
)

// A pairing is one "Add a Mac" from Admin: a single-use credential a Mac
// trades for a transcode node and its key (docs/architecture/transcode-nodes.md,
// "Pairing a Mac"). Admin shows its public ID and secret once; the secret is
// stored only as its SHA-256.

// PairingTTL is how long a pairing can be redeemed and confirmed.
const PairingTTL = 60 * time.Minute

// pairingMaxBadAttempts revokes a pairing after this many wrong secrets.
const pairingMaxBadAttempts = 10

// Address modes of a transcode node (stream_nodes.address_mode).
const (
	// AddressModePinned keeps the URL an administrator or the node's
	// environment set; the server never changes it.
	AddressModePinned = "pinned"
	// AddressModeAutomatic follows the address a paired Mac reports, once the
	// server has checked it reaches that node.
	AddressModeAutomatic = "automatic"
)

// Pairing states, as Admin shows them.
const (
	PairingPending   = "pending"
	PairingRedeemed  = "redeemed"
	PairingConfirmed = "confirmed"
	PairingFailed    = "failed"
	PairingExpired   = "expired"
	PairingRevoked   = "revoked"
)

var (
	// ErrPairingNotFound reports an unknown pairing ID.
	ErrPairingNotFound = errors.New("pairing not found")
	// ErrPairingClosed reports a pairing that expired, was revoked, or was
	// already confirmed.
	ErrPairingClosed = errors.New("pairing is no longer open")
	// ErrPairingSecret reports a wrong secret.
	ErrPairingSecret = errors.New("pairing secret does not match")
	// ErrPairingClaimed reports a redeem from another install than the one
	// that redeemed the pairing first.
	ErrPairingClaimed = errors.New("pairing was redeemed by another install")
	// ErrPairingRedeemedAgain refuses a confirmation whose node the same
	// install redeemed again during the check: the node is back on its
	// placeholder URL with a new key, and its next report checks it again.
	ErrPairingRedeemedAgain = errors.New("the node was redeemed again while it was checked")
)

// errPairingSecretRevoked is ErrPairingSecret for the wrong secret that
// closed the pairing and deleted the node it had created.
var errPairingSecretRevoked = fmt.Errorf("%w; the pairing is now revoked", ErrPairingSecret)

// PairingRevokedNode reports whether err is the wrong secret that revoked its
// pairing and deleted the node the pairing had created, which the caller
// announces.
func PairingRevokedNode(err error) bool {
	return errors.Is(err, errPairingSecretRevoked)
}

// Pairing is one node_pairings row.
type Pairing struct {
	ID           string
	CoreURL      string
	SPKISHA256   string
	AddressMode  string
	PinnedURL    string
	Name         string
	Group        string
	MaxJobs      *int
	BinarySHA256 string
	CreatedBy    *int
	CreatedAt    time.Time
	ExpiresAt    time.Time
	RevokedAt    *time.Time
	InstallID    string
	NodeID       *int
	RedeemedAt   *time.Time
	ConfirmedAt  *time.Time
	Failure      string
}

// State is the pairing's state at now.
func (p *Pairing) State(now time.Time) string {
	switch {
	case p.ConfirmedAt != nil:
		return PairingConfirmed
	case p.RevokedAt != nil:
		return PairingRevoked
	case !now.Before(p.ExpiresAt):
		return PairingExpired
	case p.Failure != "":
		return PairingFailed
	case p.RedeemedAt != nil:
		return PairingRedeemed
	default:
		return PairingPending
	}
}

// open reports whether the pairing can still be redeemed or confirmed.
func (p *Pairing) open(now time.Time) bool {
	return p.ConfirmedAt == nil && p.RevokedAt == nil && now.Before(p.ExpiresAt)
}

// MintPairingInput is what Admin's "Add a Mac" sets.
type MintPairingInput struct {
	CoreURL      string
	SPKISHA256   string
	PinnedURL    string // set for a custom address; empty for automatic
	Name         string
	Group        string
	MaxJobs      *int
	BinarySHA256 string
	CreatedBy    *int
}

// RedeemInput is a Mac's redeem request.
type RedeemInput struct {
	ID          string
	Secret      string
	InstallID   string
	NodeVersion string
	Port        int
}

// RedeemResult is the node a redeem created or reused, and its fresh key.
type RedeemResult struct {
	NodeID  int
	NodeKey string
	Pairing *Pairing
}

// PairingStore reads and writes pairings.
type PairingStore struct {
	pool   *pgxpool.Pool
	cipher *secret.Cipher
}

// NewPairingStore returns a store that seals node keys with cipher.
func NewPairingStore(pool *pgxpool.Pool, cipher *secret.Cipher) *PairingStore {
	return &PairingStore{pool: pool, cipher: cipher}
}

const pairingColumns = `id, core_url, coalesce(spki_sha256, ''), address_mode, coalesce(pinned_url, ''), name,
	coalesce(node_group, ''), max_jobs, binary_sha256, created_by, created_at, expires_at, revoked_at,
	coalesce(install_id, ''), node_id, redeemed_at, confirmed_at, coalesce(failure, '')`

func scanPairing(row pgx.Row) (*Pairing, error) {
	var p Pairing
	err := row.Scan(&p.ID, &p.CoreURL, &p.SPKISHA256, &p.AddressMode, &p.PinnedURL, &p.Name, &p.Group, &p.MaxJobs,
		&p.BinarySHA256, &p.CreatedBy, &p.CreatedAt, &p.ExpiresAt, &p.RevokedAt, &p.InstallID, &p.NodeID,
		&p.RedeemedAt, &p.ConfirmedAt, &p.Failure)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, ErrPairingNotFound
	}
	if err != nil {
		return nil, err
	}
	return &p, nil
}

func randomToken(bytes int) (string, error) {
	b := make([]byte, bytes)
	if _, err := rand.Read(b); err != nil {
		return "", err
	}
	return base64.RawURLEncoding.EncodeToString(b), nil
}

func hashPairingSecret(secret string) []byte {
	sum := sha256.Sum256([]byte(secret))
	return sum[:]
}

// Mint creates a pairing and returns it with its secret, which is shown once.
func (s *PairingStore) Mint(ctx context.Context, in MintPairingInput, now time.Time) (*Pairing, string, error) {
	if strings.TrimSpace(in.Name) == "" || in.CoreURL == "" || in.BinarySHA256 == "" {
		return nil, "", fmt.Errorf("%w: name, core URL and binary digest are required", ErrInvalidNodeInput)
	}
	idBytes := make([]byte, 16)
	if _, err := rand.Read(idBytes); err != nil {
		return nil, "", err
	}
	// Hex, not base64url: the ID is part of the placeholder URL's host name.
	id := hex.EncodeToString(idBytes)
	pairingSecret, err := randomToken(32)
	if err != nil {
		return nil, "", err
	}
	mode := AddressModeAutomatic
	if in.PinnedURL != "" {
		mode = AddressModePinned
	}
	row := s.pool.QueryRow(ctx, `INSERT INTO node_pairings
		(id, secret_hash, core_url, spki_sha256, address_mode, pinned_url, name, node_group, max_jobs, binary_sha256,
		 created_by, created_at, expires_at)
		VALUES ($1, $2, $3, nullif($4, ''), $5, nullif($6, ''), $7, nullif($8, ''), $9, $10, $11, $12, $13)
		RETURNING `+pairingColumns,
		id, hashPairingSecret(pairingSecret), in.CoreURL, in.SPKISHA256, mode, in.PinnedURL, strings.TrimSpace(in.Name),
		in.Group, normalizeCap(in.MaxJobs), in.BinarySHA256, in.CreatedBy, now, now.Add(PairingTTL))
	p, err := scanPairing(row)
	if err != nil {
		return nil, "", err
	}
	return p, pairingSecret, nil
}

// Get reads one pairing.
func (s *PairingStore) Get(ctx context.Context, id string) (*Pairing, error) {
	return scanPairing(s.pool.QueryRow(ctx, `SELECT `+pairingColumns+` FROM node_pairings WHERE id = $1`, id))
}

// ForNode reads the pairing that created node nodeID, if any.
func (s *PairingStore) ForNode(ctx context.Context, nodeID int) (*Pairing, error) {
	return scanPairing(s.pool.QueryRow(ctx, `SELECT `+pairingColumns+` FROM node_pairings
		WHERE node_id = $1 ORDER BY created_at DESC LIMIT 1`, nodeID))
}

// Revoke closes an unconfirmed pairing and deletes the node it created, which
// never served anything: a node is enabled only on confirmation. A confirmed
// pairing is left alone: its node is removed in Admin like any other. It
// reports whether it deleted a node.
func (s *PairingStore) Revoke(ctx context.Context, id string, now time.Time) (bool, error) {
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return false, err
	}
	defer func() { _ = tx.Rollback(context.WithoutCancel(ctx)) }()
	var nodeID *int
	err = tx.QueryRow(ctx, `UPDATE node_pairings SET revoked_at = coalesce(revoked_at, $2)
		WHERE id = $1 AND confirmed_at IS NULL RETURNING node_id`, id, now).Scan(&nodeID)
	if errors.Is(err, pgx.ErrNoRows) {
		// Read on tx, which holds a connection already: a second one from the
		// pool could wait forever on a pool this revoke helped exhaust.
		_, err = scanPairing(tx.QueryRow(ctx, `SELECT `+pairingColumns+` FROM node_pairings WHERE id = $1`, id))
		return false, err
	}
	if err != nil {
		return false, err
	}
	removed := false
	if nodeID != nil {
		tag, err := tx.Exec(ctx, `DELETE FROM stream_nodes WHERE id = $1 AND enabled = false`, *nodeID)
		if err != nil {
			return false, err
		}
		removed = tag.RowsAffected() > 0
	}
	return removed, tx.Commit(ctx)
}

// PlaceholderURL is the URL a redeemed node holds until the server confirms
// its address. The .invalid name never resolves, so nothing reaches it.
func PlaceholderURL(pairingID string, port int) string {
	return "http://pairing-" + pairingID + ".invalid:" + strconv.Itoa(port)
}

// IsPlaceholderURL reports whether nodeURL is a pairing placeholder.
func IsPlaceholderURL(nodeURL string) bool {
	return strings.HasPrefix(nodeURL, "http://pairing-") && strings.Contains(nodeURL, ".invalid:")
}

// Redeem trades a pairing's secret for a node and a fresh key in one
// transaction: the first redeem claims the pairing for its install and
// creates the node, disabled, on a placeholder URL, reading its media
// through the API servers and pinned to VideoToolbox. A redeem from the same
// install before confirmation (a rerun after a crash) rotates the key of the
// same node. A wrong secret counts against the pairing, which closes after
// pairingMaxBadAttempts of them. The caller announces the node change.
func (s *PairingStore) Redeem(ctx context.Context, in RedeemInput, now time.Time) (*RedeemResult, error) {
	if in.Port < 1 || in.Port > 65535 || strings.TrimSpace(in.InstallID) == "" {
		return nil, fmt.Errorf("%w: install ID and a port are required", ErrInvalidNodeInput)
	}
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return nil, err
	}
	defer func() { _ = tx.Rollback(context.WithoutCancel(ctx)) }()
	var stored []byte
	p, err := scanPairingWithHash(tx.QueryRow(ctx, `SELECT `+pairingColumns+`, secret_hash FROM node_pairings
		WHERE id = $1 FOR UPDATE`, in.ID), &stored)
	if err != nil {
		return nil, err
	}
	if !p.open(now) {
		return nil, ErrPairingClosed
	}
	if subtle.ConstantTimeCompare(stored, hashPairingSecret(in.Secret)) != 1 {
		return nil, countWrongSecret(ctx, tx, p, now)
	}
	if p.InstallID != "" && p.InstallID != in.InstallID {
		return nil, ErrPairingClaimed
	}
	nodeID := 0
	if p.NodeID != nil {
		nodeID = *p.NodeID
		if _, err := tx.Exec(ctx, `UPDATE stream_nodes SET url = $2 WHERE id = $1 AND enabled = false`,
			nodeID, PlaceholderURL(p.ID, in.Port)); err != nil {
			return nil, err
		}
	} else {
		if err := tx.QueryRow(ctx, `INSERT INTO stream_nodes
			(name, type, url, enabled, node_group, max_jobs, source_access, hw_accel_override, address_mode)
			VALUES ($1, $2, $3, false, $4, $5, $6, $7, $8) RETURNING id`,
			p.Name, NodeTypeTranscode, PlaceholderURL(p.ID, in.Port), normalizeGroup(p.Group), p.MaxJobs,
			SourceAccessCore, "videotoolbox", p.AddressMode).Scan(&nodeID); err != nil {
			return nil, fmt.Errorf("create paired node: %w", err)
		}
	}
	key, err := NewTransactionalRepository(tx).IssueNodeKey(ctx, s.cipher, nodeID)
	if err != nil {
		return nil, err
	}
	p, err = scanPairing(tx.QueryRow(ctx, `UPDATE node_pairings SET install_id = $2, node_id = $3,
		redeemed_at = coalesce(redeemed_at, $4), failure = NULL WHERE id = $1 RETURNING `+pairingColumns,
		in.ID, in.InstallID, nodeID, now))
	if err != nil {
		return nil, err
	}
	if err := tx.Commit(ctx); err != nil {
		return nil, err
	}
	return &RedeemResult{NodeID: nodeID, NodeKey: key, Pairing: p}, nil
}

// countWrongSecret records a wrong secret and commits tx. The attempt that
// reaches pairingMaxBadAttempts revokes the pairing and, as Revoke does,
// deletes the disabled node it created (errPairingSecretRevoked).
func countWrongSecret(ctx context.Context, tx pgx.Tx, p *Pairing, now time.Time) error {
	var revoked bool
	if err := tx.QueryRow(ctx, `UPDATE node_pairings SET bad_attempts = bad_attempts + 1,
		revoked_at = CASE WHEN bad_attempts + 1 >= $2 THEN $3 ELSE revoked_at END WHERE id = $1
		RETURNING revoked_at IS NOT NULL`, p.ID, pairingMaxBadAttempts, now).Scan(&revoked); err != nil {
		return err
	}
	removed := false
	if revoked && p.NodeID != nil {
		tag, err := tx.Exec(ctx, `DELETE FROM stream_nodes WHERE id = $1 AND enabled = false`, *p.NodeID)
		if err != nil {
			return err
		}
		removed = tag.RowsAffected() > 0
	}
	if err := tx.Commit(ctx); err != nil {
		return err
	}
	if removed {
		return errPairingSecretRevoked
	}
	return ErrPairingSecret
}

func scanPairingWithHash(row pgx.Row, hash *[]byte) (*Pairing, error) {
	var p Pairing
	err := row.Scan(&p.ID, &p.CoreURL, &p.SPKISHA256, &p.AddressMode, &p.PinnedURL, &p.Name, &p.Group, &p.MaxJobs,
		&p.BinarySHA256, &p.CreatedBy, &p.CreatedAt, &p.ExpiresAt, &p.RevokedAt, &p.InstallID, &p.NodeID,
		&p.RedeemedAt, &p.ConfirmedAt, &p.Failure, hash)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, ErrPairingNotFound
	}
	if err != nil {
		return nil, err
	}
	return &p, nil
}

// VerifiedNode is what a confirmation proved: the URL the node answered at
// and the ciphertext of the key it answered with (NodeCheckKey).
type VerifiedNode struct {
	URL           string
	KeyCiphertext string
}

// ConfirmAndEnable records that the server reached the paired node and
// enables the node, in one transaction and only while the pairing is still
// open: a pairing revoked or expired during the check (which can take
// minutes) stays closed, and its node stays disabled (ErrPairingClosed). It
// also requires the node to still have the URL and key the check verified: a
// URL an administrator set after the check, or a key rotated since, refuses
// the confirmation (ErrNodeAddressChanged, ErrNodeKeyChanged), and the node's
// next report checks it again. The secret stops working.
func (s *PairingStore) ConfirmAndEnable(ctx context.Context, id string, nodeID int, verified VerifiedNode, now time.Time) error {
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback(context.WithoutCancel(ctx)) }()
	tag, err := tx.Exec(ctx, `UPDATE node_pairings SET confirmed_at = $2, failure = NULL
		WHERE id = $1 AND node_id = $3 AND confirmed_at IS NULL AND revoked_at IS NULL AND expires_at > $2`, id, now, nodeID)
	if err != nil {
		return err
	}
	if tag.RowsAffected() != 1 {
		return ErrPairingClosed
	}
	// A redeem from the same install during the check put the node back on
	// its placeholder with a new key; that redeem holds the pairing row until
	// it commits, so the URL read here is current.
	var nodeURL string
	var ciphertext *string
	if err := tx.QueryRow(ctx, `SELECT url, node_key_ciphertext FROM stream_nodes WHERE id = $1 AND type = $2 FOR UPDATE`,
		nodeID, NodeTypeTranscode).Scan(&nodeURL, &ciphertext); err != nil {
		return ErrNodeNotFound
	}
	switch {
	case IsPlaceholderURL(nodeURL):
		return ErrPairingRedeemedAgain
	case nodeURL != verified.URL:
		return ErrNodeAddressChanged
	case ciphertext == nil || *ciphertext != verified.KeyCiphertext:
		return ErrNodeKeyChanged
	}
	if _, err := tx.Exec(ctx, `UPDATE stream_nodes SET enabled = true WHERE id = $1`, nodeID); err != nil {
		return err
	}
	return tx.Commit(ctx)
}

// MarkFailed records why the last confirmation attempt failed, for Admin and
// the installer. A later attempt can still confirm the pairing before it
// expires.
func (s *PairingStore) MarkFailed(ctx context.Context, id, reason string) error {
	_, err := s.pool.Exec(ctx, `UPDATE node_pairings SET failure = $2 WHERE id = $1 AND confirmed_at IS NULL`, id, reason)
	return err
}

// SweepExpired deletes pairings that expired unconfirmed, with the nodes they
// created, which never served anything: a node is enabled only on
// confirmation. It reports how many pairings it removed.
func (s *PairingStore) SweepExpired(ctx context.Context, now time.Time) (int, error) {
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return 0, err
	}
	defer func() { _ = tx.Rollback(context.WithoutCancel(ctx)) }()
	rows, err := tx.Query(ctx, `DELETE FROM node_pairings WHERE confirmed_at IS NULL AND expires_at <= $1
		RETURNING node_id`, now)
	if err != nil {
		return 0, err
	}
	nodeIDs, err := pgx.CollectRows(rows, pgx.RowTo[*int])
	if err != nil {
		return 0, err
	}
	for _, id := range nodeIDs {
		if id == nil {
			continue
		}
		if _, err := tx.Exec(ctx, `DELETE FROM stream_nodes WHERE id = $1 AND enabled = false`, *id); err != nil {
			return 0, err
		}
	}
	if err := tx.Commit(ctx); err != nil {
		return 0, err
	}
	return len(nodeIDs), nil
}
