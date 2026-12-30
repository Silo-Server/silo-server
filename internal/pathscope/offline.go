package pathscope

import (
	"context"
	"strings"
)

type offlineKey struct{}

// WithOffline marks directories that did not answer when a scan probed them.
// A library root can hold another one on its own mount, so a step that covers
// the outer root has to leave these out: reading below a hung mount blocks
// until the mount answers. The walk and every query that picks titles by scope
// to read their files after the scan must honor it (see ExcludeOffline).
func WithOffline(ctx context.Context, dirs []string) context.Context {
	if len(dirs) == 0 {
		return ctx
	}
	return context.WithValue(ctx, offlineKey{}, dirs)
}

// Offline returns the directories WithOffline marked.
func Offline(ctx context.Context) []string {
	if ctx == nil {
		return nil
	}
	dirs, _ := ctx.Value(offlineKey{}).([]string)
	return dirs
}

// ExcludeOffline returns a condition, starting with AND, that drops the rows
// whose column lies at or under an offline directory. It is empty when none is
// marked. Placeholders are numbered from firstArg.
func ExcludeOffline(ctx context.Context, column string, firstArg int) (string, []any) {
	clauses, args := CoverageClauses(column, Offline(ctx), firstArg)
	if len(clauses) == 0 {
		return "", nil
	}
	return " AND NOT (" + strings.Join(clauses, " OR ") + ")", args
}
