package pathscope

import (
	"context"
	"path/filepath"
	"strings"

	"github.com/Silo-Server/silo-server/internal/fspath"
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

// OfflineTarget returns where path leads when that is at or under one of the
// offline directories, without touching anything there: path itself, or the
// target of the link it is. Only the link's own target is compared, not links
// behind it. The directory holding path must be one that answers.
func OfflineTarget(path string, offline []string) (string, bool) {
	if len(offline) == 0 {
		return "", false
	}
	if within(path, offline) {
		return path, true
	}
	target, err := fspath.Readlink(path)
	if err != nil {
		return "", false
	}
	if !filepath.IsAbs(target) {
		dir := filepath.Dir(path)
		if resolved, err := fspath.EvalSymlinks(dir); err == nil {
			dir = resolved
		}
		target = filepath.Join(dir, target)
	}
	return target, within(target, offline)
}

func within(path string, dirs []string) bool {
	for _, dir := range dirs {
		if rel, err := filepath.Rel(dir, path); err == nil && filepath.IsLocal(rel) {
			return true
		}
	}
	return false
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
