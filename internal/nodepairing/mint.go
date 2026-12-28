package nodepairing

import (
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"net/url"
	"os"
	"strings"
	"sync"
	"time"

	"github.com/Silo-Server/silo-server/internal/database/workpoll"
	"github.com/Silo-Server/silo-server/internal/lantls"
	"github.com/Silo-Server/silo-server/internal/nodepool"
)

// DarwinBinaryPath is where the server image keeps the macOS node binary
// (Dockerfile node_darwin stage).
const DarwinBinaryPath = "/usr/share/silo/nodes/silo-darwin-arm64"

// PairingTextPrefix starts the one line Admin shows for a pairing, which the
// installer (`silo node install --pair -`, on standard input) and the Silo
// Node app both take.
const PairingTextPrefix = "silo-pair:v1:"

var (
	// ErrNoDarwinBinary reports a server image without the macOS node binary
	// (local and development builds).
	ErrNoDarwinBinary = errors.New("this server has no macOS node binary to pair with")
	// ErrBinaryChanged reports a binary request for another build's digest:
	// an API server on a different build answered.
	ErrBinaryChanged = errors.New("this server has a different node binary")
)

// darwinBinary is the macOS node binary this server serves, hashed once.
type darwinBinary struct {
	path string
	once sync.Once
	sum  string
	size int64
	err  error
}

func (b *darwinBinary) digest() (string, int64, error) {
	b.once.Do(func() {
		f, err := os.Open(b.path)
		if err != nil {
			b.err = ErrNoDarwinBinary
			return
		}
		defer func() { _ = f.Close() }()
		h := sha256.New()
		n, err := io.Copy(h, f)
		if err != nil {
			b.err = err
			return
		}
		b.sum, b.size = hex.EncodeToString(h.Sum(nil)), n
	})
	return b.sum, b.size, b.err
}

// BinaryAvailable reports whether this server can pair a Mac: it has the
// macOS node binary.
func (s *Service) BinaryAvailable() bool {
	_, _, err := s.binary.digest()
	return err == nil
}

// OpenBinary opens this server's macOS node binary when its SHA-256 is
// wantSHA256, for the pairing download and the node update download.
func (s *Service) OpenBinary(wantSHA256 string) (*os.File, time.Time, error) {
	sum, _, err := s.binary.digest()
	if err != nil {
		return nil, time.Time{}, err
	}
	if !strings.EqualFold(sum, wantSHA256) {
		return nil, time.Time{}, ErrBinaryChanged
	}
	f, err := os.Open(s.binary.path)
	if err != nil {
		return nil, time.Time{}, ErrNoDarwinBinary
	}
	info, err := f.Stat()
	if err != nil {
		_ = f.Close()
		return nil, time.Time{}, err
	}
	return f, info.ModTime(), nil
}

// MintRequest is what Admin's "Add a Mac" sends.
type MintRequest struct {
	// CoreURL is the address the Mac uses for this server.
	CoreURL string
	// SPKISHA256 pins the key this server presents over TLS on its own port,
	// for a direct address; empty for a URL behind a reverse proxy.
	SPKISHA256 string
	// PinnedURL is the Mac's address an administrator typed (custom);
	// empty for an address the Mac reports.
	PinnedURL string
	Name      string
	Group     string
	MaxJobs   *int
	CreatedBy *int
}

// Minted is a new pairing with everything Admin shows once.
type Minted struct {
	Pairing     *nodepool.Pairing
	Secret      string
	PairingText string
	Command     string
}

// Mint creates a pairing for this server's macOS node binary.
func (s *Service) Mint(ctx context.Context, req MintRequest) (*Minted, error) {
	sum, _, err := s.binary.digest()
	if err != nil {
		return nil, err
	}
	core, err := url.Parse(req.CoreURL)
	if err != nil || (core.Scheme != "http" && core.Scheme != "https") || core.Host == "" || core.User != nil ||
		core.RawQuery != "" || core.Fragment != "" {
		return nil, errors.Join(nodepool.ErrInvalidNodeInput, errors.New("the server address must be an http or https URL"))
	}
	coreURL := strings.TrimRight(core.String(), "/")
	pairing, pairingSecret, err := s.store.Mint(ctx, nodepool.MintPairingInput{
		CoreURL: coreURL, SPKISHA256: req.SPKISHA256, PinnedURL: req.PinnedURL, Name: req.Name, Group: req.Group,
		MaxJobs: req.MaxJobs, BinarySHA256: sum, CreatedBy: req.CreatedBy,
	}, s.now())
	if err != nil {
		return nil, err
	}
	text, err := PairingText(coreURL, pairing.ID, sum, req.SPKISHA256, pairingSecret)
	if err != nil {
		return nil, err
	}
	return &Minted{Pairing: pairing, Secret: pairingSecret, PairingText: text,
		Command: InstallCommand(coreURL, pairing.ID, sum, req.SPKISHA256, text)}, nil
}

// pairingPayload is what the pairing text carries.
type pairingPayload struct {
	Core   string `json:"core"`
	ID     string `json:"id"`
	SHA256 string `json:"sha256"`
	SPKI   string `json:"spki,omitempty"`
	Secret string `json:"secret"`
}

// PairingText renders the one-line pairing Admin shows.
func PairingText(core, id, sha256, spki, pairingSecret string) (string, error) {
	// The pairing text carries its secret by design: Admin shows it once, and
	// the Mac that pastes it redeems it.
	data, _ := json.Marshal(pairingPayload{Core: core, ID: id, SHA256: sha256, SPKI: spki, Secret: pairingSecret}) //nolint:gosec // G117: see above.
	return PairingTextPrefix + base64.RawURLEncoding.EncodeToString(data), nil
}

// ParsedPairing is a pairing text read back.
type ParsedPairing struct {
	Core, ID, SHA256, SPKI, Secret string
}

// ParsePairingText reads a pairing text.
func ParsePairingText(text string) (ParsedPairing, error) {
	encoded, ok := strings.CutPrefix(strings.TrimSpace(text), PairingTextPrefix)
	if !ok {
		return ParsedPairing{}, errors.New("not a Silo pairing (it should start with " + PairingTextPrefix + ")")
	}
	data, err := base64.RawURLEncoding.DecodeString(encoded)
	if err != nil {
		return ParsedPairing{}, errors.New("the pairing text is cut off or changed; copy it again from Admin")
	}
	var p pairingPayload
	if err := json.Unmarshal(data, &p); err != nil || p.Core == "" || p.ID == "" || p.Secret == "" || len(p.SHA256) != 64 {
		return ParsedPairing{}, errors.New("the pairing text is incomplete; copy it again from Admin")
	}
	return ParsedPairing(p), nil
}

// BinaryPath is the pairing download route under the API prefix.
func BinaryPath(id string) string {
	return "/api/v2/node-pairings/" + url.PathEscape(id) + "/binary"
}

// InstallCommand renders the Terminal command for a pairing: download the
// node binary, check it against the digest in the command, and run its
// installer with the pairing text. It runs in a subshell, so its trap and
// variables stay out of the user's shell. No secret is in any process's
// arguments, where another user of the Mac could read it and redeem the
// pairing first: the binary download needs only the pairing's public ID, and
// the pairing text reaches the installer on its standard input from printf,
// a builtin in zsh, bash and sh that runs no program. With a pin, curl
// downloads over the TLS the installer then uses, on core's host and port
// whatever its scheme (lantls.PinnedURL), from this server's own listener,
// whose certificate no CA signed: curl accepts it by the pinned key instead.
func InstallCommand(core, id, sha256, spki, pairingText string) string {
	base, curl := core, "curl -fsS"
	if spki != "" {
		if pinned, err := lantls.PinnedURL(core); err == nil {
			base = pinned
		}
		curl += " --insecure --pinnedpubkey " + shellQuote("sha256//"+spki)
	}
	binaryURL := base + BinaryPath(id) + "?sha256=" + sha256
	return "( d=$(mktemp -d) && trap 'rm -rf \"$d\"' EXIT && " +
		curl + " -o \"$d/silo\" " + shellQuote(binaryURL) + " && " +
		"echo " + shellQuote(sha256+"  ") + "\"$d/silo\" | shasum -a 256 -c - >/dev/null && " +
		"chmod +x \"$d/silo\" && printf %s " + shellQuote(pairingText) + " | \"$d/silo\" node install --pair - )"
}

// shellQuote quotes s for a POSIX shell.
func shellQuote(s string) string {
	return "'" + strings.ReplaceAll(s, "'", `'\''`) + "'"
}

// Redeem trades a pairing for a node and its key, and announces the new node.
func (s *Service) Redeem(ctx context.Context, in nodepool.RedeemInput) (*nodepool.RedeemResult, error) {
	result, err := s.store.Redeem(ctx, in, s.now())
	if nodepool.PairingRevokedNode(err) {
		s.changed(ctx, 0)
	}
	if err != nil {
		return nil, err
	}
	s.changed(ctx, result.NodeID)
	return result, nil
}

// Get reads a pairing for Admin.
func (s *Service) Get(ctx context.Context, id string) (*nodepool.Pairing, error) {
	return s.store.Get(ctx, id)
}

// Revoke closes an unconfirmed pairing and deletes the node it created.
func (s *Service) Revoke(ctx context.Context, id string) error {
	removed, err := s.store.Revoke(ctx, id, s.now())
	if removed {
		s.changed(ctx, 0)
	}
	return err
}

// StartSweep deletes expired unconfirmed pairings and their nodes every
// minute until ctx ends. Any API server may run it; the delete is idempotent.
func (s *Service) StartSweep(ctx context.Context, queues *workpoll.Poller) {
	unconfirmed := queues.Watch(workpoll.Queue{
		Name:    "node_pairings",
		HasWork: `EXISTS (SELECT 1 FROM node_pairings WHERE confirmed_at IS NULL)`,
		Every:   time.Minute,
	})
	go func() {
		for {
			select {
			case <-ctx.Done():
				return
			case <-unconfirmed.C:
			case <-time.After(unconfirmed.Interval):
			}
			if n, err := s.store.SweepExpired(ctx, s.now()); err == nil && n > 0 {
				s.changed(ctx, 0)
			}
		}
	}()
}
