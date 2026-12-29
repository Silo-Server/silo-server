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
	var done <-chan struct{}
	s.OnSessionsRevoked(func(c context.Context, userID int) {
		done = c.Done()
		if _, bounded := c.Deadline(); !bounded || c.Err() != nil || userID != 42 {
			t.Fatalf("cleanup for %d: bounded=%t error=%v", userID, bounded, c.Err())
		}
	})
	if err := s.SetPassword(ctx, "token", "new password"); err != nil {
		t.Fatal(err)
	}
	select {
	case <-done:
	default:
		t.Fatal("expected completed cleanup with its timer released")
	}
}
