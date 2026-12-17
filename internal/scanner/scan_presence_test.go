package scanner

import (
	"errors"
	"fmt"
	"testing"

	"github.com/jackc/pgx/v5/pgconn"
)

func TestRetryPresentState(t *testing.T) {
	membershipFK := fmt.Errorf("restoring folder memberships: %w", &pgconn.PgError{
		Code: "23503", ConstraintName: "media_item_libraries_content_id_fkey",
	})
	folderFK := &pgconn.PgError{Code: "23503", ConstraintName: "media_item_libraries_media_folder_id_fkey"}

	for _, tc := range []struct {
		name  string
		first error
		next  error
		calls int
		want  error
	}{
		{name: "membership rebind", first: membershipFK, calls: 2},
		{name: "persistent membership error", first: membershipFK, next: membershipFK, calls: 3, want: membershipFK},
		{name: "folder deleted", first: folderFK, calls: 1, want: folderFK},
	} {
		t.Run(tc.name, func(t *testing.T) {
			calls := 0
			err := retryPresentState(t.Context(), func() error {
				calls++
				if calls == 1 {
					return tc.first
				}
				return tc.next
			})
			if !errors.Is(err, tc.want) || calls != tc.calls {
				t.Fatalf("repair returned %v after %d attempts, want %v after %d", err, calls, tc.want, tc.calls)
			}
		})
	}
}
