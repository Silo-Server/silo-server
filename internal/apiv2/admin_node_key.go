package apiv2

import (
	"context"
	"errors"
	"net/http"

	"github.com/Silo-Server/silo-server/internal/nodepool"
)

// AdminNodeKeysService issues node keys.
type AdminNodeKeysService interface {
	IssueAdminNodeKey(ctx context.Context, id int) (string, error)
}

type AdminNodeKey struct {
	NodeKey string `json:"node_key" doc:"The node's new key, for a transcode node's SILO_NODE_KEY setting. Shown only in this response; it is never returned again."`
}

// adminNodeKeyCacheControl keeps the one response that carries a node key out
// of every cache, whatever the listener default becomes.
const adminNodeKeyCacheControl = "no-store"

type AdminNodeKeyOutput struct {
	CacheControl string `header:"Cache-Control"`
	Body         AdminNodeKey
}

func registerAdminNodeKey(reg *Registry) {
	op := Operation{Operation: humaOp("POST", Prefix+"/admin/nodes/{id}/key", "issueAdminNodeKey", "admin-nodes", "Issue a new key for a transcode node or a proxy and return it once. Each call rotates: the previous key stops working on this server at once and on other servers and proxies within seconds. A transcode node's running streams fail until it restarts with the new key; drain the node first to avoid that. A proxy needs no key: one that has none keeps working with the shared secret. Once a proxy has a key, API servers sign their calls to it with that key only, and a key cannot be taken off a node again, so a running proxy whose build cannot verify with its own key is refused with 409 (upgrade it first). A proxy that still reads the database picks its key up by itself. A disabled node can take a key. Never replay an uncertain issue; issue again instead."), Class: ClassActingAdmin, DemoRestricted: true, ServiceBacked: true, RetrySafety: RetrySafetyNonRetryable}
	op.DefaultStatus = http.StatusCreated
	// A running proxy too old to verify with its own key is refused, and a
	// node the deployment configuration owns takes its key from there.
	op.Errors = []int{http.StatusConflict}
	Register(reg, op, func(ctx context.Context, in *AdminNodeCommandInput) (*AdminNodeKeyOutput, error) {
		id, err := adminNodeCommandID(in)
		if err != nil {
			return nil, err
		}
		if reg.deps.AdminNodeKeys == nil {
			return nil, unavailable("administrator nodes")
		}
		key, err := reg.deps.AdminNodeKeys.IssueAdminNodeKey(ctx, id)
		if errors.Is(err, nodepool.ErrNodeDeploymentManaged) {
			return nil, nodeDeploymentManagedProblem()
		}
		if errors.Is(err, nodepool.ErrProxyKeyUnsupported) {
			return nil, NewProblem(TypeConflict, "This proxy cannot verify requests signed with its own key: it runs an older build, or it has not found its own node row. Upgrade it, or make its URL or name match the row, then issue the key.")
		}
		if errors.Is(err, nodepool.ErrNodeKeyNotIssuable) {
			return nil, NewProblem(TypeConflict, "This node takes no node key.")
		}
		if err != nil {
			return nil, adminNodeCommandProblem(err)
		}
		return &AdminNodeKeyOutput{CacheControl: adminNodeKeyCacheControl, Body: AdminNodeKey{NodeKey: key}}, nil
	})
}

// nodeDeploymentManagedProblem refuses an admin key issue or delete on a node
// the API servers' deployment configuration owns.
func nodeDeploymentManagedProblem() *Problem {
	return NewProblem(TypeNodeDeploymentManaged, "This node is set by the server's deployment configuration. Remove it there and restart the API servers to manage it here.")
}
