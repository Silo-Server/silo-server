package apiv2

import (
	"context"
)

type fakeServerIdentity struct {
	id  string
	err error
}

func (f fakeServerIdentity) ServerID(context.Context) (string, error) { return f.id, f.err }

const fixtureServerID = "3f2a9d5e-6b1c-4c7e-9a0d-2f4b8c1e7a35"
