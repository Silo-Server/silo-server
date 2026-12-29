package chapterthumbs

import (
	"errors"
	"net/http"
	"sync"
	"time"

	"github.com/Silo-Server/silo-server/internal/nodepool"
)

// mountRefusalTTL is how long frames of a file go local after a node's mount
// refused its source. It bounds how long a mount the admin has fixed stays
// unused for that file; the frames are extracted locally meanwhile.
const mountRefusalTTL = time.Hour

// chapterThumbnailNodeMountRefusedReason is reserveRemoteNode's reason when
// every node that could take the frame has refused the file's mount, so the
// frame goes local without the info log a missing node gets.
const chapterThumbnailNodeMountRefusedReason = "transcode_node_mount_refused"

// remoteStatusError is a node's answer other than 200, with its status.
type remoteStatusError struct {
	status  int
	message string
}

func (e *remoteStatusError) Error() string {
	return "chapter thumbnail remote extract: " + e.message
}

// isMountRefusal reports a node's 409: its mount does not show the source the
// core granted (nodesource.MountMismatchError).
func isMountRefusal(err error) bool {
	var statusErr *remoteStatusError
	return errors.As(err, &statusErr) && statusErr.status == http.StatusConflict
}

// mountRefusals remembers the nodes whose mount refused a file's source, so the
// file's later frames are not sent to them. A mount mismatch is a fact about
// the node's mount, not about one frame: asking again for every chapter only
// repeats the refusal, and the warning it logs on both sides. An entry lapses
// after mountRefusalTTL.
type mountRefusals struct {
	mu    sync.Mutex
	until map[mountRefusalKey]time.Time
	// nextSweep is when the next note or without drops lapsed entries.
	// Sweeping once per mountRefusalTTL keeps a node refusing a whole library
	// from scanning every entry on each refusal.
	nextSweep time.Time
}

type mountRefusalKey struct {
	node string
	path string
}

func refusalKey(node *nodepool.Node, path string) mountRefusalKey {
	return mountRefusalKey{node: nodepool.NormalizeNodeURL(node.URL), path: path}
}

// note records that node refused path's source at now.
func (m *mountRefusals) note(node *nodepool.Node, path string, now time.Time) {
	if node == nil {
		return
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.until == nil {
		m.until = make(map[mountRefusalKey]time.Time)
	}
	m.sweep(now)
	m.until[refusalKey(node, path)] = now.Add(mountRefusalTTL)
}

// sweep drops the entries that have lapsed at now, at most once per
// mountRefusalTTL. The caller holds mu.
func (m *mountRefusals) sweep(now time.Time) {
	if now.Before(m.nextSweep) {
		return
	}
	for key, until := range m.until {
		if !now.Before(until) {
			delete(m.until, key)
		}
	}
	m.nextSweep = now.Add(mountRefusalTTL)
}

// without returns nodes less the ones whose refusal of path has not lapsed at
// now, and whether it left any out.
func (m *mountRefusals) without(nodes []*nodepool.Node, path string, now time.Time) ([]*nodepool.Node, bool) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if len(m.until) == 0 {
		return nodes, false
	}
	m.sweep(now)
	kept := make([]*nodepool.Node, 0, len(nodes))
	refused := false
	for _, node := range nodes {
		if node != nil {
			if until, ok := m.until[refusalKey(node, path)]; ok && now.Before(until) {
				refused = true
				continue
			}
		}
		kept = append(kept, node)
	}
	return kept, refused
}
