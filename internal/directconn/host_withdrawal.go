package directconn

import (
	"context"
	"errors"
)

// deleteHost removes the API host entry and every confirmation under it,
// bounded by storeTimeout, and classifies the result as the store write what.
// On Redis the removal is fenced by the lease: while another process holds it,
// the removal is refused and that process's entries stay.
func (s *Service) deleteHost(c *Coordination, what string) error {
	ctx, cancel := context.WithTimeout(s.ctx, storeTimeout)
	defer cancel()
	err := c.srv.DeleteHost(ctx, coordinationHostLabel)
	if err == nil || errors.Is(err, errNotLeaseHolder) {
		// Gone, or left to the lease's new holder: this process has none to withdraw.
		s.setHostMayStand(false)
	}
	s.storeResult(ctx, what, err)
	return err //nolint:wrapcheck // The caller only branches on success; storeResult logged the error.
}

func (s *Service) setHostMayStand(stands bool) {
	l := s.lifecycle
	l.mu.Lock()
	l.hostMayStand = stands
	l.mu.Unlock()
}

// withdrawHost removes the host entry this process may have published and wakes
// the held netmaps, so devices stop being offered a host whose engine is off. It
// runs when direct connections are disabled, after the engine has closed and
// before the lease is released. A failure is classified and logged by
// deleteHost and blocks neither the release nor the lease's tombstone.
func (s *Service) withdrawHost() {
	l := s.lifecycle
	l.mu.Lock()
	stands := l.hostMayStand
	l.mu.Unlock()
	if !stands {
		return
	}
	coord, _ := s.coordination()
	if coord == nil {
		return
	}
	_ = s.deleteHost(coord, "host withdrawal")
	coord.srv.WakeAll()
}
