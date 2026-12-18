package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"slices"
	"time"

	"github.com/Silo-Server/silo-server/internal/auth"
	"github.com/Silo-Server/silo-server/internal/config"
	"github.com/Silo-Server/silo-server/internal/database"
	"github.com/Silo-Server/silo-server/internal/secret"
	"github.com/Silo-Server/silo-server/internal/serversettings"
)

const (
	streamKeysRotateCommand = "rotate"
	streamKeysCommandUsage  = "usage: silo stream-keys " + streamKeysRotateCommand + " [-now] [-env .env] " +
		"(rotate publishes a new stream signing key that every API server signs with 10 minutes later, the key it replaces staying accepted for 25 hours more; " +
		"-now replaces every key at once instead, for a key that leaked: tokens already handed out stop working and clients start playback again)"
)

// streamKeysCommand is one parsed `silo stream-keys` invocation.
type streamKeysCommand struct {
	envFile string
	// now replaces the keys at once instead of rotating them.
	now bool
}

// runStreamKeysCommand rotates the core's Ed25519 stream signing keys from
// the server's command line. It reads DATABASE_URL and SECRET_KEY as the
// server does (the keys are encrypted at rest), so it runs on a host that
// has the server's environment, against the database every API server
// shares; the servers read the stored keys at least every 30 seconds, and
// proxies their configuration as often, so none needs a restart.
//
//   - `silo stream-keys rotate` begins an ordinary rotation
//     (auth.BeginStreamSigningRotation): the new key is published at once,
//     signs once an API server applies it 10 minutes later, and the
//     replaced key is accepted 25 hours more, so no token that was handed
//     out stops working. A rotation already under way is reported, not
//     started again.
//   - `silo stream-keys rotate -now` replaces every key with a new one that
//     signs at once (auth.ReplaceStreamSigningKeys), for a signing key that
//     leaked: tokens signed with the old keys stop verifying within about 30
//     seconds, as each proxy reads the new set.
func runStreamKeysCommand(ctx context.Context, args []string, out io.Writer) error {
	cmd, err := parseStreamKeysCommand(args)
	if err != nil {
		return err
	}
	bootstrap, err := config.LoadBootstrap(cmd.envFile)
	if err != nil {
		return err
	}
	cipher, err := secret.New(bootstrap.SecretKey)
	if err != nil {
		return err
	}
	pool, err := database.NewPoolForRole(ctx, config.DatabaseConfig{URL: bootstrap.DatabaseURL, MaxConnections: 2}, "application")
	if err != nil {
		return fmt.Errorf("database pool: %w", err)
	}
	defer database.ClosePool(pool)
	store := serversettings.NewEncryptedSettingsRepo(serversettings.NewServerSettingsRepo(pool), cipher)
	return rotateStreamKeys(ctx, store, cmd, time.Now(), out)
}

// rotateStreamKeys applies cmd to the stored keys and says what it did.
func rotateStreamKeys(ctx context.Context, store auth.StreamSigningKeysStore, cmd streamKeysCommand, now time.Time, out io.Writer) error {
	if cmd.now {
		_, kid, err := auth.ReplaceStreamSigningKeys(ctx, store, now)
		if err != nil {
			return streamKeysError(err)
		}
		_, err = fmt.Fprintf(out, "Replaced every stream signing key with %s, which signs now. Tokens signed with the old keys stop working once each proxy reads the new set, within about a minute (each API server reads the keys every 30 seconds, and each proxy its configuration every 30 seconds); clients start playback again.\n", kid)
		return err
	}
	before, err := auth.LoadStreamSigningKeys(ctx, store)
	if err != nil {
		return fmt.Errorf("%w; use -now to replace every key at once", err)
	}
	keys, kid, err := auth.BeginStreamSigningRotation(ctx, store, now)
	if err != nil {
		return streamKeysError(err)
	}
	for _, key := range keys.Keys() {
		if key.ID != kid {
			continue
		}
		pending := before != nil && slices.ContainsFunc(before.Keys(), func(old auth.StreamSigningKey) bool { return old.ID == kid })
		verb := "Published"
		if pending {
			verb = "A rotation is already under way:"
		}
		_, err = fmt.Fprintf(out, "%s %s. It signs from about %s (published %s, plus %s); the key it replaces stays accepted for %s after that.\n",
			verb, kid, key.CreatedAt.Add(auth.StreamSigningPublishLead).UTC().Format(time.RFC3339), key.CreatedAt.UTC().Format(time.RFC3339),
			auth.StreamSigningPublishLead, auth.StreamSigningIssuanceGrace+auth.StreamSigningOverlap)
		return err
	}
	return errors.New("stream-keys: the rotated set does not hold the new key")
}

// streamKeysError explains the refusals an operator can act on.
func streamKeysError(err error) error {
	switch {
	case errors.Is(err, auth.ErrNoStreamSigningKeys):
		return errors.New("there are no stream signing keys yet: an integrated or api server creates them when it starts, so start one first")
	case errors.Is(err, auth.ErrStreamSigningKeysFull):
		return fmt.Errorf("%w; or use -now to replace every key at once", err)
	}
	return err
}

// parseStreamKeysCommand reads `rotate [-now] [-env file]`.
func parseStreamKeysCommand(args []string) (streamKeysCommand, error) {
	if len(args) == 0 || args[0] != streamKeysRotateCommand {
		return streamKeysCommand{}, errors.New(streamKeysCommandUsage)
	}
	var cmd streamKeysCommand
	flags := flag.NewFlagSet("stream-keys rotate", flag.ContinueOnError)
	flags.SetOutput(io.Discard)
	flags.StringVar(&cmd.envFile, "env", ".env", "path to .env file")
	flags.BoolVar(&cmd.now, "now", false, "replace every key at once")
	if err := flags.Parse(args[1:]); err != nil || flags.NArg() != 0 {
		return streamKeysCommand{}, errors.New(streamKeysCommandUsage)
	}
	return cmd, nil
}
