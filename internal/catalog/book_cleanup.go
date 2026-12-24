package catalog

import (
	"context"
	"fmt"
	"iter"
	"maps"
	"strings"

	"github.com/jackc/pgx/v5"

	"github.com/Silo-Server/silo-server/internal/pathscope"
)

// BookCleanupScope describes the files a book scan can treat as absent.
// A full scan may also clean up rows left behind by removed library roots.
type BookCleanupScope struct {
	Full             bool
	Roots            []string
	ExactPath        string
	ProtectedRoots   []string
	WalkFailureRoots []string
	SeenPaths        map[string]bool
	// OtherFormat is the item type (audiobook or ebook) of the books library's
	// other format, whose files this scan did not look for. Its items and
	// files are never cleaned up here. Empty for none.
	OtherFormat string
}

// otherFormatSQL excludes rows whose item, named by contentIDExpr, has the
// other format.
func (scope *BookCleanupScope) otherFormatSQL(contentIDExpr string, firstArg int) (string, []any) {
	if scope == nil || scope.OtherFormat == "" {
		return "", nil
	}
	return fmt.Sprintf(` AND NOT EXISTS (
			SELECT 1 FROM media_items other_format
			WHERE other_format.content_id = %s AND other_format.type = $%d
		  )`, contentIDExpr, firstArg), []any{scope.OtherFormat}
}

// ReconcileBookCleanupTx stages the walk's observations and reconciles book
// memberships and orphans. Trash removal must use the same transaction when
// consulting the staged paths.
func (r *LibraryItemRepository) ReconcileBookCleanupTx(ctx context.Context, tx pgx.Tx, folderID int, scope *BookCleanupScope) (int, int, []string, error) {
	if len(scope.SeenPaths) > 0 {
		if _, err := tx.Exec(ctx, `CREATE TEMP TABLE book_scan_seen_paths (path text PRIMARY KEY) ON COMMIT DROP`); err != nil {
			return 0, 0, nil, fmt.Errorf("creating book scan observations: %w", err)
		}
		next, stop := iter.Pull(maps.Keys(scope.SeenPaths))
		defer stop()
		if _, err := tx.CopyFrom(ctx, pgx.Identifier{"pg_temp", "book_scan_seen_paths"}, []string{"path"}, pgx.CopyFromFunc(func() ([]any, error) {
			path, ok := next()
			if !ok {
				return nil, nil
			}
			return []any{path}, nil
		})); err != nil {
			return 0, 0, nil, fmt.Errorf("writing book scan observations: %w", err)
		}
	}
	return r.reconcileMembershipsTx(ctx, tx, folderID, nil, scope.ProtectedRoots, scope, reconcileMissingFiles)
}

// EligibleFilesSQL adds the scope for missing-file selection and trash. The
// caller supplies the missing_since check and aliases media_files as mf.
func (scope *BookCleanupScope) EligibleFilesSQL(firstArg int) (string, []any) {
	var sql string
	var args []any
	if !scope.Full {
		clauses, rootArgs := pathscope.RangeCoverageClauses("mf.file_path", scope.Roots, firstArg)
		args = rootArgs
		if scope.ExactPath != "" {
			clauses = append(clauses, fmt.Sprintf("mf.file_path = $%d", firstArg+len(args)))
			args = append(args, scope.ExactPath)
		}
		if len(clauses) == 0 {
			return " AND false", nil
		}
		sql += " AND (" + strings.Join(clauses, " OR ") + ")"
	}
	if clauses, rootArgs := pathscope.CoverageClauses("mf.file_path", scope.ProtectedRoots, firstArg+len(args)); len(clauses) > 0 {
		sql += " AND NOT (" + strings.Join(clauses, " OR ") + ")"
		args = append(args, rootArgs...)
	}
	if keep, keepArgs := scope.keepFilesSQL(firstArg + len(args)); keep != "" {
		sql += " AND NOT (" + keep + ")"
		args = append(args, keepArgs...)
	}
	other, otherArgs := scope.otherFormatSQL("mf.content_id", firstArg+len(args))
	return sql + other, append(args, otherArgs...)
}

// keepFilesSQL matches protected paths from the walk and from books that
// could not be reconciled, even when their rows are still marked missing.
func (scope *BookCleanupScope) keepFilesSQL(firstArg int) (string, []any) {
	clauses, args := pathscope.CoverageClauses("mf.file_path", scope.WalkFailureRoots, firstArg)
	if len(scope.SeenPaths) > 0 {
		clauses = append(clauses, `EXISTS (SELECT 1 FROM pg_temp.book_scan_seen_paths seen WHERE seen.path = mf.file_path)`)
	}
	return strings.Join(clauses, " OR "), args
}
