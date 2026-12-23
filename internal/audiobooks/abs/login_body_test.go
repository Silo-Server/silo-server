package abs

import (
	"context"
)

type refusingValidator struct{ err error }

func (v refusingValidator) Validate(context.Context, string, string) (Principal, error) {
	return Principal{}, v.err
}
