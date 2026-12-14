package signinlinks

import (
	"context"
	"testing"
)

type committedPasswordStore struct {
	store
	disconnect context.CancelFunc
}

func (s committedPasswordStore) SetPasswordWithSignInLink(context.Context, string, string) (int, error) {
	s.disconnect()
	return 42, nil
}

func TestSetPasswordCleansUpAfterDisconnect(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	s := Service{links: committedPasswordStore{disconnect: cancel}}
	var cleanup context.Context
	s.OnSessionsRevoked(func(c context.Context, userID int) {
		cleanup = c
		if _, bounded := c.Deadline(); !bounded || c.Err() != nil || userID != 42 {
			t.Fatalf("cleanup for %d: bounded=%t error=%v", userID, bounded, c.Err())
		}
	})
	if err := s.SetPassword(ctx, "token", "new password"); err != nil {
		t.Fatal(err)
	}
	if cleanup == nil || cleanup.Err() != context.Canceled {
		t.Fatal("expected completed cleanup with its timer released")
	}
}
