package main

import (
	"context"
	"fmt"
	"log/slog"
	"os"

	"github.com/Silo-Server/silo-server/internal/logfilter"
)

// fatalf reports why startup failed and exits. Use it instead of log.Fatalf
// once main has installed its slog handler: slog.SetDefault turns log.Fatalf
// into an INFO record, which a WARN or ERROR server log level drops, and the
// process exits before the operational log is flushed.
func fatalf(format string, args ...any) {
	slog.ErrorContext(logfilter.BypassQuiet(context.Background()), "startup failed", "component", "app",
		"error", fmt.Sprintf(format, args...))
	os.Exit(1)
}
