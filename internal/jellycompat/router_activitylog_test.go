package jellycompat

import (
	"context"
	"net/http"
)

// activityLoginResolver accepts one password and signs in to account 42.
type activityLoginResolver struct{}

func (activityLoginResolver) Resolve(_ context.Context, username, password, _, _ string) (*Session, error) {
	if password != "right" {
		return nil, &HTTPError{StatusCode: http.StatusUnauthorized, Message: "invalid credentials"}
	}
	return &Session{Token: "login-token", Username: username, StreamAppUserID: 42, ProfileID: "p1", PseudoUserID: PseudoUserID(42, "p1")}, nil
}
