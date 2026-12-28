package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"slices"

	"github.com/Silo-Server/silo-server/internal/config"
	"github.com/Silo-Server/silo-server/internal/database"
	"github.com/Silo-Server/silo-server/internal/policy"
)

const (
	policyDisableCommand = "disable"
	policyCommandUsage   = "usage: silo policy " + policyDisableCommand + " [-env .env] <permission|scope|action>"
)

// runPolicyCommand turns off a policy override from the server's command line,
// for an administrator whose override denies the requests that would turn it
// off. Like `silo owner set` it needs shell access to a node and the
// DATABASE_URL the server uses, so it has no API route. The override and its
// versions stay saved.
func runPolicyCommand(ctx context.Context, args []string, out io.Writer) error {
	envFile, domain, err := parsePolicyCommand(args)
	if err != nil {
		return err
	}
	dbURL, err := config.LoadDatabaseURL(envFile)
	if err != nil {
		return err
	}
	pool, err := database.NewPoolForRole(ctx, config.DatabaseConfig{URL: dbURL, MaxConnections: 2}, "application")
	if err != nil {
		return fmt.Errorf("database pool: %w", err)
	}
	defer database.ClosePool(pool)

	document, err := policy.NewPolicyStore(pool).DisableDomain(ctx, domain)
	if errors.Is(err, policy.ErrDocumentNotFound) {
		_, err := fmt.Fprintf(out, "No %s override is on.\n", domain)
		return err
	}
	if errors.Is(err, policy.ErrDocumentRevisionMismatch) {
		return fmt.Errorf("the %s override changed while this ran; run the command again", domain)
	}
	if err != nil {
		return err
	}
	_, err = fmt.Fprintf(out, "Turned off the %s override %q. Running servers apply this within a minute. If you are still locked out after that, restart Silo.\n", domain, document.Name)
	return err
}

// parsePolicyCommand reads `disable [-env file] <domain>`.
func parsePolicyCommand(args []string) (envFile, domain string, err error) {
	if len(args) == 0 || args[0] != policyDisableCommand {
		return "", "", errors.New(policyCommandUsage)
	}
	flags := flag.NewFlagSet("policy disable", flag.ContinueOnError)
	flags.SetOutput(io.Discard)
	env := flags.String("env", ".env", "path to .env bootstrap file")
	if err := flags.Parse(args[1:]); err != nil || flags.NArg() != 1 || !slices.Contains(policy.DecisionTypes(), flags.Arg(0)) {
		return "", "", errors.New(policyCommandUsage)
	}
	return *env, flags.Arg(0), nil
}
