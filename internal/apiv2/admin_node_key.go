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
	op := Operation{Operation: humaOp("POST", Prefix+"/admin/nodes/{id}/key", "issueAdminNodeKey", "admin-nodes", "Issue a new key for a transcode node or a proxy and return it once. A node cannot start without its key: set it as SILO_NODE_KEY on the node. Each call rotates: the previous key stops working on this server at once and on other servers within seconds, and the node needs a restart with the new key. A transcode node's running streams fail until then; drain the node first to avoid that. A proxy's outstanding stream URLs end with its key, so its viewers restart playback. A key cannot be taken off a node again. A disabled node can take a key. Never replay an uncertain issue; issue again instead."), Class: ClassActingAdmin, DemoRestricted: true, ServiceBacked: true, RetrySafety: RetrySafetyNonRetryable}
	op.DefaultStatus = http.StatusCreated
	// A node the deployment configuration owns takes its key from there.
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
