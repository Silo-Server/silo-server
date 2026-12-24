package transcodenode

import (
	"context"
	"errors"
	"io/fs"
	"slices"
	"sync"
	"time"

	"github.com/Silo-Server/silo-server/internal/fspath"
	"github.com/Silo-Server/silo-server/internal/nodesource"
)

// PathMappingsStatus is a node's last look at the folders its path mappings
// name: how many mappings it reads with, and the positions, in the order the
// configuration lists them, of the folders it could not open. Positions, not
// paths, because /health takes no credential. Every job whose file lies under
// such a folder is refused here and runs elsewhere.
type PathMappingsStatus struct {
	Count int `json:"count"`
	// Fingerprint names the list checked (nodesource.PathMappingsFingerprint).
	// The core stores the report only while the node's row holds that list:
	// in another, the positions name other folders.
	Fingerprint string `json:"fingerprint"`
	// Missing folders are absent, not folders, or did not answer in time:
	// usually a share the node's host has not mounted, or a hung one. A
	// folder is also missing while the check's earlier opens on hung mounts
	// have not returned to open another (maxPathMappingsOpens).
	Missing []int `json:"missing,omitempty"`
	// Denied folders exist but the node may not read them: file permissions
	// or, on a Mac, a network volume the user has not allowed the node to
	// read (System Settings > Privacy & Security > Files & Folders).
	Denied []int `json:"denied,omitempty"`
}

// pathMappingsCheckInterval is how old a check health answers with before it
// starts the next one. The core reads health every 30 seconds. A check opens
// the folders one after another, so with hung folders it takes longer, and
// health answers with the previous one meanwhile.
const pathMappingsCheckInterval = 30 * time.Second

// pathMappingsOpenTimeout bounds one folder's open, so a hung network mount,
// or macOS waiting for the user to allow the node to read it, reads as
// missing instead of holding the check.
const pathMappingsOpenTimeout = 5 * time.Second

// maxPathMappingsOpens bounds the check's opens that have not returned. An
// open of a folder that does not answer outlasts the check, and checks of
// other lists, after the mappings change, each leave more. The check holds
// its own bound, apart from the job opener's (nodesource's maxLocalChecks),
// so its opens never refuse a job. It fits one full list (MaxPathMappings):
// a list whose folders all hang still has each checked, and only opens left
// by earlier lists make the check report a folder missing unopened
// (fspath.ErrOpensBusy).
const maxPathMappingsOpens = nodesource.MaxPathMappings

// pathMappingsCheck answers health from its last check and starts the next
// one in the background when the last is due, as artifactUsage does: health
// must answer at once whatever the mounts do.
type pathMappingsCheck struct {
	mappings func() []nodesource.PathMapping
	opens    *fspath.OpenLimit

	mu     sync.Mutex
	status *PathMappingsStatus
	// checkedFor is the list status describes: its positions mean nothing
	// for another one.
	checkedFor []nodesource.PathMapping
	checked    time.Time
	running    bool
}

// CheckPathMappings has health report the folders mappings names (see
// PathMappingsStatus). mappings returns the mappings the node reads with now,
// and none while it reads through the core. Call it before serving.
func (s *Server) CheckPathMappings(mappings func() []nodesource.PathMapping) {
	s.pathMappings = &pathMappingsCheck{mappings: mappings, opens: fspath.NewOpenLimit(maxPathMappingsOpens)}
}

// current is the last check, starting the next when it is due or the
// mappings changed; nil before the first finishes, while the node has no
// mappings to read with, and until a check of the current mappings finishes.
func (c *pathMappingsCheck) current() *PathMappingsStatus {
	if c == nil {
		return nil
	}
	mappings := c.mappings()
	c.mu.Lock()
	defer c.mu.Unlock()
	stale := !slices.Equal(mappings, c.checkedFor)
	if !c.running && (stale || time.Since(c.checked) >= pathMappingsCheckInterval) {
		c.running = true
		go c.run(mappings)
	}
	if stale {
		return nil
	}
	return c.status
}

func (c *pathMappingsCheck) run(mappings []nodesource.PathMapping) {
	status := c.check(mappings)
	c.mu.Lock()
	c.status, c.checkedFor, c.checked, c.running = status, mappings, time.Now(), false
	c.mu.Unlock()
}

func (c *pathMappingsCheck) check(mappings []nodesource.PathMapping) *PathMappingsStatus {
	if len(mappings) == 0 {
		return nil
	}
	status := &PathMappingsStatus{Count: len(mappings), Fingerprint: nodesource.PathMappingsFingerprint(mappings)}
	for i, m := range mappings {
		// Opened, not only stated: macOS lets a program stat a network volume
		// it may not read, and opening the folder is also what asks the user
		// for that permission soon after the mapping is saved, rather than at
		// the first play.
		ctx, cancel := context.WithTimeout(context.Background(), pathMappingsOpenTimeout)
		info, err := c.opens.StatOpenContext(ctx, m.NodePath)
		cancel()
		switch {
		case errors.Is(err, fs.ErrPermission):
			status.Denied = append(status.Denied, i)
		case err != nil || !info.IsDir():
			status.Missing = append(status.Missing, i)
		}
	}
	return status
}
