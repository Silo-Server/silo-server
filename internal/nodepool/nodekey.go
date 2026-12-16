package nodepool

import (
	"context"
	"crypto/rand"
	"encoding/base64"
	"errors"
	"fmt"
	"math"
	"strconv"
	"strings"

	"github.com/Silo-Server/silo-server/internal/nodeauth"
	"github.com/Silo-Server/silo-server/internal/secret"
)

// A node key is a stream node's own credential: the input key for the
// requests the core signs to it and for the requests it signs to the core.
// Its format is snk1_<node id>_<base64url of 32 random bytes>. The node id is
// part of the key, so a node needs nothing else to name its row. A transcode
// node cannot work without one. A proxy takes one only when an administrator
// issues it: until then it is signed for with the shared secret.
const (
	nodeKeyPrefix      = "snk1_"
	nodeKeyRandomBytes = 32
	// MaxNodeID is the largest stream_nodes id: the column is a PostgreSQL
	// integer.
	MaxNodeID = math.MaxInt32
)

var (
	// ErrInvalidNodeKey reports a string that is not a well-formed node key.
	ErrInvalidNodeKey = errors.New("invalid node key")
	// ErrNodeKeyNotIssuable reports a key request for a node whose type takes
	// no key. Transcode nodes and proxies both take one, so it guards only a
	// type this build does not know.
	ErrNodeKeyNotIssuable = errors.New("this node type takes no node key")
	// ErrProxyKeyUnsupported refuses a key for a proxy that answers its health
	// check without saying it verifies requests signed with its own key: it
	// runs an older build, or it has not found its own row and so cannot look
	// its key up. Either would refuse every request the core signs for it
	// once its row holds a key.
	ErrProxyKeyUnsupported = errors.New("this proxy cannot verify requests signed with its own key")
	// ErrNodeDeploymentManaged refuses an admin key issue or delete on a node
	// the API servers' deployment configuration (SILO_TRANSCODE_NODES) owns.
	ErrNodeDeploymentManaged = errors.New("this node is managed by the server's deployment configuration")
	// ErrNoNodeKey reports a node with no usable key: none was issued, or the
	// stored one does not decrypt under this SECRET_KEY. It is
	// nodeauth.ErrNoNodeKey, so a caller tests one sentinel whether the
	// registry or a signer reported it.
	ErrNoNodeKey = nodeauth.ErrNoNodeKey
)

var nodeKeyEncoding = base64.RawURLEncoding.Strict()

// GenerateNodeKey returns a fresh key for node nodeID.
func GenerateNodeKey(nodeID int) (string, error) {
	if nodeID <= 0 || nodeID > MaxNodeID {
		return "", fmt.Errorf("%w: node id must be between 1 and %d", ErrInvalidNodeKey, MaxNodeID)
	}
	random := make([]byte, nodeKeyRandomBytes)
	if _, err := rand.Read(random); err != nil {
		return "", fmt.Errorf("generate node key: %w", err)
	}
	return nodeKeyPrefix + strconv.Itoa(nodeID) + "_" + nodeKeyEncoding.EncodeToString(random), nil
}

// ParseNodeKey validates a node key and returns the node id it names. Only the
// canonical form passes: no surrounding whitespace, a positive decimal id
// without leading zeros, and exactly 32 bytes of unpadded base64url.
func ParseNodeKey(key string) (int, error) {
	rest, ok := strings.CutPrefix(key, nodeKeyPrefix)
	if !ok {
		return 0, fmt.Errorf("%w: missing %q prefix", ErrInvalidNodeKey, nodeKeyPrefix)
	}
	// The id is digits only, so the first underscore ends it even though the
	// base64url alphabet contains underscores.
	idPart, encoded, ok := strings.Cut(rest, "_")
	if !ok {
		return 0, fmt.Errorf("%w: missing node id", ErrInvalidNodeKey)
	}
	nodeID, err := strconv.Atoi(idPart)
	if err != nil || nodeID <= 0 || nodeID > MaxNodeID || strconv.Itoa(nodeID) != idPart {
		return 0, fmt.Errorf("%w: malformed node id", ErrInvalidNodeKey)
	}
	random, err := nodeKeyEncoding.DecodeString(encoded)
	// The decoder skips newlines, so re-encoding is what pins the exact text.
	if err != nil || len(random) != nodeKeyRandomBytes || nodeKeyEncoding.EncodeToString(random) != encoded {
		return 0, fmt.Errorf("%w: malformed key material", ErrInvalidNodeKey)
	}
	return nodeID, nil
}

// SignedTranscodeNodeID is the id of the transcode node keys signs requests to
// nodeURL for: the node whose own key will verify them. Work for that node is
// granted to this id, so a grant always names the node that receives it. It
// fails as signing would (nodeauth.ErrNoNodeKey, nodeauth.ErrUnknownNode).
func SignedTranscodeNodeID(keys nodeauth.Keyring, nodeURL string) (int, error) {
	if keys == nil {
		return 0, nodeauth.ErrNoSecret
	}
	key, err := keys.KeyFor(nodeauth.TargetTranscode, nodeURL)
	if err != nil {
		return 0, err
	}
	return ParseNodeKey(key)
}

// nodeKeyAAD binds a key ciphertext to its row, so a ciphertext copied onto
// another node's row fails to decrypt there.
func nodeKeyAAD(nodeID int) string {
	return secret.RowAAD("stream_nodes", "node_key_ciphertext", strconv.Itoa(nodeID))
}

// EncryptNodeKey seals node nodeID's key for its stream_nodes row.
func EncryptNodeKey(cipher *secret.Cipher, nodeID int, key string) (string, error) {
	if cipher == nil {
		return "", errors.New("encrypt node key: no data cipher")
	}
	if id, err := ParseNodeKey(key); err != nil || id != nodeID {
		return "", fmt.Errorf("encrypt node key: %w: not a key for node %d", ErrInvalidNodeKey, nodeID)
	}
	return cipher.Encrypt(key, nodeKeyAAD(nodeID))
}

// DecryptNodeKey opens the key stored on node nodeID's row. A plaintext value,
// a ciphertext from another row, and a key naming another node all fail.
func DecryptNodeKey(cipher *secret.Cipher, nodeID int, ciphertext string) (string, error) {
	if cipher == nil {
		return "", errors.New("decrypt node key: no data cipher")
	}
	key, err := cipher.Decrypt(ciphertext, nodeKeyAAD(nodeID))
	if err != nil {
		return "", fmt.Errorf("decrypt node key for node %d: %w", nodeID, err)
	}
	if id, err := ParseNodeKey(key); err != nil || id != nodeID {
		return "", fmt.Errorf("decrypt node key for node %d: %w", nodeID, ErrInvalidNodeKey)
	}
	return key, nil
}

// IssueNodeKey generates a new key for node id, a transcode node or a proxy,
// stores it encrypted, and returns it. This is the only time the key is
// returned: it is never read back out of the row except by the credential
// registry. Issuing again rotates the key, and the previous one stops working
// once the registries refresh. A node the deployment configuration owns gets
// ErrNodeDeploymentManaged, and a missing row ErrNodeNotFound.
//
// A proxy's first key changes how the core signs for it: from then on with
// that key and never with the shared secret (registryKeyring.KeyFor). This
// method does not ask whether the proxy can verify such a request; the admin
// handler does, before it calls this.
//
// The column is a credential, not configuration: the configuration trigger
// does not compare it, so issuing moves neither admin_revision nor the pool
// generation.
func (r *Repository) IssueNodeKey(ctx context.Context, cipher *secret.Cipher, id int) (string, error) {
	key, err := GenerateNodeKey(id)
	if err != nil {
		return "", err
	}
	ciphertext, err := EncryptNodeKey(cipher, id, key)
	if err != nil {
		return "", err
	}
	tag, err := r.pool.Exec(ctx,
		`UPDATE stream_nodes SET node_key_ciphertext = $2 WHERE id = $1 AND type IN ($3, $4) AND NOT deployment_managed`,
		id, ciphertext, NodeTypeTranscode, NodeTypeProxy)
	if err != nil {
		return "", fmt.Errorf("issue node key: %w", err)
	}
	if tag.RowsAffected() == 0 {
		node, err := r.GetByID(ctx, id)
		if err != nil {
			return "", err
		}
		if node.DeploymentManaged {
			return "", ErrNodeDeploymentManaged
		}
		return "", ErrNodeKeyNotIssuable
	}
	return key, nil
}

// Identity is the part of a stream node's row that names it.
type Identity struct {
	ID   int
	Name string
	Type string
	URL  string
}

// nodeCredentialRow is what the credential registry reads of one node.
type nodeCredentialRow struct {
	Identity
	Ciphertext *string
}

// listNodeCredentials reads every node, enabled or not, with its key
// ciphertext, in id order so the registry's URL index is built the same way
// on every replica.
func (r *Repository) listNodeCredentials(ctx context.Context) ([]nodeCredentialRow, error) {
	rows, err := r.pool.Query(ctx, `SELECT id, name, type, url, node_key_ciphertext FROM stream_nodes ORDER BY id`)
	if err != nil {
		return nil, fmt.Errorf("list node credentials: %w", err)
	}
	defer rows.Close()
	var out []nodeCredentialRow
	for rows.Next() {
		var row nodeCredentialRow
		if err := rows.Scan(&row.ID, &row.Name, &row.Type, &row.URL, &row.Ciphertext); err != nil {
			return nil, fmt.Errorf("list node credentials: %w", err)
		}
		out = append(out, row)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("list node credentials: %w", err)
	}
	return out, nil
}
