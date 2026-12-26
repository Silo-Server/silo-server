package handlers

import (
	"context"
	"errors"
	"testing"

	"github.com/Silo-Server/silo-server/internal/access"
)

type tvTimezoneSetting struct {
	zone string
	err  error
}

func (s tvTimezoneSetting) TVTimezone(context.Context, int, string) (string, error) {
	return s.zone, s.err
}

// TestTVTimezoneAlwaysNamesAZone pins what the guide tells a client to
// render instants in: the profile's setting when it names a zone the server
// has, and otherwise UTC. A setting that cannot be read, or a stored name
// the server's time zone database no longer holds, must not fail the guide
// or hand the client a name it cannot use.
func TestTVTimezoneAlwaysNamesAZone(t *testing.T) {
	scope := access.Scope{UserID: 1, ProfileID: "p1"}
	for name, c := range map[string]struct {
		source TVTimezoneSource
		scope  access.Scope
		want   string
	}{
		"the profile's zone":              {tvTimezoneSetting{zone: "Europe/Berlin"}, scope, "Europe/Berlin"},
		"a stored name of no zone":        {tvTimezoneSetting{zone: "Mars/Olympus_Mons"}, scope, "UTC"},
		"a setting that cannot be read":   {tvTimezoneSetting{zone: "Europe/Berlin", err: errors.New("store down")}, scope, "UTC"},
		"no settings store":               {nil, scope, "UTC"},
		"a request that names no profile": {tvTimezoneSetting{zone: "Europe/Berlin"}, access.Scope{UserID: 1}, "UTC"},
	} {
		if got := NewTVViewerHandler(nil, c.source).TVTimezone(t.Context(), c.scope); got != c.want {
			t.Errorf("%s: timezone = %q, want %q", name, got, c.want)
		}
	}
}
