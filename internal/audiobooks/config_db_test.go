package audiobooks

import (
	"bytes"
	"context"
	"fmt"
	"os"
	"sync"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/Silo-Server/silo-server/internal/secret"
	"github.com/Silo-Server/silo-server/internal/serversettings"
)

// firstReadBarrier holds a server's first read until every server has made
// its own, so all of them find no signing key.
type firstReadBarrier struct {
	*serversettings.EncryptedSettingsRepo
	once    sync.Once
	arrived *sync.WaitGroup
}

func (s *firstReadBarrier) Get(ctx context.Context, key string) (string, error) {
	value, err := s.EncryptedSettingsRepo.Get(ctx, key)
	s.once.Do(func() {
		s.arrived.Done()
		s.arrived.Wait()
	})
	return value, err
}

// Two servers that share a new database and take their first Audiobookshelf
// sign-ins at once sign with the same key, which is the stored one.
func TestJWTSecretIsSharedByServersOnANewDatabaseDB(t *testing.T) {
	dsn := os.Getenv("SILO_TEST_DATABASE_URL")
	if dsn == "" {
		t.Skip("SILO_TEST_DATABASE_URL is not set")
	}
	// A schema of its own, so the test never touches the database's real key.
	config, err := pgxpool.ParseConfig(dsn)
	if err != nil {
		t.Fatal(err)
	}
	schema := fmt.Sprintf("abs_signing_key_%d", time.Now().UnixNano())
	config.ConnConfig.RuntimeParams["search_path"] = schema
	pool, err := pgxpool.NewWithConfig(t.Context(), config)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(pool.Close)
	t.Cleanup(func() { _, _ = pool.Exec(context.Background(), `DROP SCHEMA IF EXISTS `+schema+` CASCADE`) })
	if _, err := pool.Exec(t.Context(), `CREATE SCHEMA `+schema+`;
		CREATE TABLE `+schema+`.server_settings (LIKE public.server_settings INCLUDING ALL)`); err != nil {
		t.Fatal(err)
	}
	cipher, err := secret.New(bytes.Repeat([]byte("k"), 32))
	if err != nil {
		t.Fatal(err)
	}
	newRepo := func() *serversettings.EncryptedSettingsRepo {
		return serversettings.NewEncryptedSettingsRepo(serversettings.NewServerSettingsRepo(pool), cipher)
	}

	var arrived, done sync.WaitGroup
	var keys [2][]byte
	var errs [2]error
	arrived.Add(len(keys))
	for i := range keys {
		provider := &ABSConfigProvider{Settings: &firstReadBarrier{EncryptedSettingsRepo: newRepo(), arrived: &arrived}}
		done.Go(func() { keys[i], errs[i] = provider.JWTSecret(t.Context()) })
	}
	done.Wait()
	for i, err := range errs {
		if err != nil {
			t.Fatalf("server %d: %v", i, err)
		}
	}
	if !bytes.Equal(keys[0], keys[1]) {
		t.Fatal("two servers on one database sign with different keys")
	}
	restarted, err := (&ABSConfigProvider{Settings: newRepo()}).JWTSecret(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(restarted, keys[0]) {
		t.Fatal("a restarted server signs with a different key")
	}
}
