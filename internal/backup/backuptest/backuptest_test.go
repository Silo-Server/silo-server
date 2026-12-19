package backuptest

import "testing"

func TestWithDatabaseDropsDatabaseQueryOverrides(t *testing.T) {
	for _, key := range []string{"dbname", "database"} {
		dsn := "postgres://u:p@localhost:5432/ignored?" + key + "=silo_test&sslmode=disable"
		got, err := withDatabase(dsn, "postgres")
		if err != nil {
			t.Fatalf("%s: withDatabase: %v", key, err)
		}
		const want = "postgres://u:p@localhost:5432/postgres?sslmode=disable"
		if got != want {
			t.Fatalf("%s: withDatabase = %q, want %q", key, got, want)
		}
	}
}
