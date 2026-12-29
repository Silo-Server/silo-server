package corebackend

import (
	"context"
	"crypto/sha256"
	"net/http"
	"sync"
	"time"

	"github.com/Silo-Server/silo-server/internal/nodecontrol"
)

// artifactMissQuiet is how long a reported token is not reported again. The
// core's requeue is idempotent, so a repeat only spends the proxy's
// background budget; clients retrying a missing download would otherwise
// send one report per attempt.
const artifactMissQuiet = 30 * time.Second

// ArtifactMissReporter is the part of nodecontrol.ProxyCore an artifact miss
// needs.
type ArtifactMissReporter interface {
	ReportArtifactMissing(ctx context.Context, downloadToken string) error
}

// Artifacts reports download artifacts gone from their origin node to the
// core, with the client's download token as the authority
// (POST self/proxy/artifact-missing). Its Report fits
// proxy.Server.SetArtifactMissCallback.
type Artifacts struct {
	core ArtifactMissReporter
	now  func() time.Time

	mu       sync.Mutex
	reported map[[sha256.Size]byte]time.Time
}

// NewArtifacts returns the reporter over core.
func NewArtifacts(core ArtifactMissReporter) *Artifacts {
	return &Artifacts{core: core, now: time.Now, reported: make(map[[sha256.Size]byte]time.Time)}
}

// Report sends one report per token and artifactMissQuiet: the 404 path and
// the failed-attestation path of a download, and every retry of it, share
// it. A report that failed in transit is sent again on the next miss. A
// refusal (the token is no longer valid, or not this proxy's) is final for
// the token and is not an error the proxy needs to log.
func (a *Artifacts) Report(ctx context.Context, downloadToken string) error {
	if a == nil || a.core == nil || downloadToken == "" {
		return nil
	}
	key := sha256.Sum256([]byte(downloadToken))
	now := a.now()
	a.mu.Lock()
	for token, at := range a.reported {
		if now.Sub(at) >= artifactMissQuiet {
			delete(a.reported, token)
		}
	}
	if _, recent := a.reported[key]; recent {
		a.mu.Unlock()
		return nil
	}
	a.reported[key] = now
	a.mu.Unlock()

	err := a.core.ReportArtifactMissing(ctx, downloadToken)
	switch nodecontrol.Status(err) {
	case 0:
		if err != nil {
			a.forget(key)
		}
		return err
	case http.StatusForbidden, http.StatusNotFound, http.StatusGone:
		return nil
	}
	a.forget(key)
	return err
}

func (a *Artifacts) forget(key [sha256.Size]byte) {
	a.mu.Lock()
	delete(a.reported, key)
	a.mu.Unlock()
}
