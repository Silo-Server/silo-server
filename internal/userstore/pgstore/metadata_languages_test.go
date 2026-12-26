package pgstore

import (
	"os"
	"slices"
	"testing"

	"github.com/jackc/pgx/v5/pgxpool"
)

// Every profile's choice counts, the targets of its per-language exceptions
// among them, and a cleared choice doesn't.
func TestListMetadataLanguagesDB(t *testing.T) {
	dsn := os.Getenv("SILO_TEST_DATABASE_URL")
	if dsn == "" {
		t.Skip("SILO_TEST_DATABASE_URL is not set")
	}
	config, err := pgxpool.ParseConfig(dsn)
	if err != nil {
		t.Fatal(err)
	}
	// One connection, which holds the temporary table.
	config.MaxConns = 1
	pool, err := pgxpool.NewWithConfig(t.Context(), config)
	if err != nil {
		t.Fatal(err)
	}
	defer pool.Close()
	if _, err := pool.Exec(t.Context(), `
		CREATE TEMP TABLE user_setting_values (LIKE public.user_setting_values INCLUDING DEFAULTS);
		INSERT INTO user_setting_values (id, user_id, profile_id, scope, key, value) VALUES
			(1, 1, 'a', 'profile', 'catalog.metadata_language', '"fr"'),
			(2, 1, 'b', 'profile', 'catalog.metadata_language', 'null'),
			(3, 2, 'c', 'profile', 'catalog.metadata_language', '"fr"'),
			(4, 2, 'c', 'profile', 'catalog.metadata_language_overrides', '{"ja": "x-silo-original", "en": "pt-BR"}'),
			(5, 2, 'd', 'profile', 'catalog.metadata_language_overrides', '{}'),
			(6, 2, 'd', 'profile', 'ui.language', '"de"');
	`); err != nil {
		t.Fatal(err)
	}
	languages, err := ListMetadataLanguages(t.Context(), pool)
	if err != nil {
		t.Fatal(err)
	}
	slices.Sort(languages)
	if want := []string{"fr", "pt-BR", "x-silo-original"}; !slices.Equal(languages, want) {
		t.Fatalf("languages = %q, want %q", languages, want)
	}
}
