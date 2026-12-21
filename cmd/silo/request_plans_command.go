package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"time"

	"github.com/Silo-Server/silo-server/internal/config"
	"github.com/Silo-Server/silo-server/internal/database"
	"github.com/Silo-Server/silo-server/internal/requests"
)

const requestPlansStatus = "status"
const requestPlansRetire = "retire-order"

const requestPlansUsage = `usage: silo request-plans status [-env file]
       silo request-plans enable|pause -media movie|series -revision N -drained [-env file]
       silo request-plans retire-order -request ID -target N -attempt N -connection ID -confirm-stopped [-env file]
Retire an accepted order only after independently confirming external work
has stopped. This records a local failure without contacting the provider.

Read the routing revision with status. Before changing it, stop all request
writers and verify every node understands stored plans. Mixed writers can
duplicate orders. Pass -drained to confirm this coordinated cutover.
Pausing affects new work only. Keep plan-aware workers for existing jobs`

func runRequestPlansCommand(ctx context.Context, args []string, out io.Writer) error {
	if len(args) == 0 {
		return errors.New(requestPlansUsage)
	}
	flags := flag.NewFlagSet("request-plans", flag.ContinueOnError)
	flags.SetOutput(io.Discard)
	env := flags.String("env", "", "database bootstrap file")
	var retirement requests.OrderRetirement
	var media string
	var expected int64
	var drained bool
	if args[0] == requestPlansRetire {
		flags.StringVar(&retirement.RequestID, "request", "", "request ID")
		flags.Int64Var(&retirement.TargetID, "target", 0, "target ID")
		flags.IntVar(&retirement.Attempt, "attempt", 0, "accepted attempt number")
		flags.StringVar(&retirement.ConnectionID, "connection", "", "original connection ID")
		flags.BoolVar(&retirement.ConfirmStopped, "confirm-stopped", false, "external work has definitively stopped")
	} else {
		flags.StringVar(&media, "media", "", "movie or series")
		flags.Int64Var(&expected, "revision", 0, "routing revision from status")
		flags.BoolVar(&drained, "drained", false, "all request writers have stopped")
	}
	if err := flags.Parse(args[1:]); err != nil || flags.NArg() != 0 {
		return errors.New(requestPlansUsage)
	}
	kind := requests.MediaType(media)
	switch args[0] {
	case requestPlansRetire:
		if !retirement.Valid() {
			return errors.New(requestPlansUsage)
		}
	case requestPlansStatus:
		if media != "" || expected != 0 || drained {
			return errors.New(requestPlansUsage)
		}
	case "enable", "pause":
		if !drained || expected <= 0 || (kind != requests.MediaTypeMovie && kind != requests.MediaTypeSeries) {
			return errors.New(requestPlansUsage)
		}
	default:
		return errors.New(requestPlansUsage)
	}
	if *env != "" {
		if _, err := os.Stat(*env); err != nil {
			return err
		}
		if os.Getenv("DATABASE_URL") != "" || os.Getenv("DATABASE_URL_FILE") != "" {
			return errors.New("choose either -env or the database environment, not both")
		}
	}
	url, err := config.LoadDatabaseURL(*env)
	if err != nil {
		return err
	}
	ctx, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()
	pool, err := database.NewPoolForRole(ctx, config.DatabaseConfig{URL: url, MaxConnections: 2}, "application")
	if err != nil {
		return fmt.Errorf("database pool: %w", err)
	}
	defer database.ClosePool(pool)
	repo := requests.NewRepository(pool, nil)
	if args[0] == requestPlansRetire {
		if err := repo.RetireOrder(ctx, retirement); err != nil {
			return err
		}
		_, err = fmt.Fprintf(out, "order=%d attempt=%d status=failed\n", retirement.TargetID, retirement.Attempt)
		return err
	}
	var cfg requests.RoutingSettings
	if args[0] == requestPlansStatus {
		cfg, err = repo.GetRoutingSettings(ctx)
	} else {
		cfg, err = repo.ChangePlanActivation(ctx, kind, args[0] == "enable", expected)
	}
	if err != nil {
		return err
	}
	_, err = fmt.Fprintf(out, "revision=%d mode=%s movie=%t series=%t\n", cfg.Revision, cfg.Mode, cfg.PlanMovies, cfg.PlanSeries)
	return err
}
