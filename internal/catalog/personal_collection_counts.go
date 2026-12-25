package catalog

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"strings"
	"sync"

	"github.com/jackc/pgx/v5/pgxpool"
)

// personalMembershipSourceWhere limits a query to one personal collection's
// hand-picked or imported members in the Postgres user store. Its SourceArgs
// are the account ID and the collection ID.
const personalMembershipSourceWhere = "EXISTS (SELECT 1 FROM user_personal_collection_items cursor_membership WHERE cursor_membership.user_id=$1 AND cursor_membership.collection_id=$2 AND cursor_membership.sub_item_id='' AND cursor_membership.media_item_id=mi.content_id)"

// PersonalCollectionDefinition is the part of a personal collection that
// decides which items it shows.
type PersonalCollectionDefinition struct {
	ID                     string
	CollectionType         string
	QueryDefinition        string
	DisplayQueryDefinition string
}

// personalCollectionCountQuery uses the catalog view's predicates for visible
// members or smart matches, including its display filter and item limit.
func personalCollectionCountQuery(userID int, c PersonalCollectionDefinition, access AccessFilter) (string, []any, error) {
	if !IsLiveQueryType(c.CollectionType) {
		// Hand-picked members are the profile's own record (userCollectionAccess).
		access = access.ForPersonalRecords()
		return displayedMemberCountQuery(personalMembershipSourceWhere, []any{userID, c.ID}, nil, c.DisplayQueryDefinition, access, access)
	}
	def, err := parseCatalogCollectionQueryDefinition([]byte(c.QueryDefinition))
	if err != nil {
		return "", nil, err
	}
	def = ApplySmartCollectionItemLimit(def)
	return displayedMemberCountQuery("", nil, &def, c.DisplayQueryDefinition, access, access)
}

// displayedMemberCountQuery counts a collection's members, as its catalog
// page lists them for access, less those display hides: stored members
// admitted by storedWhere (with storedArgs), or the matches of live, read
// with memberAccess.
func displayedMemberCountQuery(storedWhere string, storedArgs []any, live *QueryDefinition, display string, memberAccess, access AccessFilter) (string, []any, error) {
	if live == nil {
		executor := QueryExecutor{BaseRelationSQL: catalogBaseRelationForScope(""), SourceWhere: storedWhere, SourceArgs: storedArgs}
		outer, err := displayFilterDefinition(display)
		if err != nil {
			return "", nil, err
		}
		return executor.buildCountQuery(outer, access)
	}
	base := QueryExecutor{Scope: live.MediaScope, BaseRelationSQL: catalogBaseRelationForScope(live.MediaScope)}
	if strings.TrimSpace(display) == "" {
		return base.buildCountQuery(*live, memberAccess)
	}
	executor, outer, err := displayedMembersExecutor(base, *live, display, QuerySort{}, true, memberAccess)
	if err != nil {
		return "", nil, err
	}
	return executor.buildCountQuery(outer, access)
}

// Collection counts run as at most collectionCountConcurrency concurrent
// statements of at most collectionCountBatchSize definitions each. One
// statement evaluates its counts one after another, so a single batch makes
// the list wait for the sum of every smart definition; splitting it bounds the
// wait by the slowest batch while keeping round trips per call small.
const (
	collectionCountConcurrency = 4
	collectionCountBatchSize   = 32
)

// maxStatementArgs is the most parameters PostgreSQL accepts in a statement.
const maxStatementArgs = 65535

type collectionCountStatement struct {
	id, sql string
	args    []any
}

// CountPersonalCollections batches dynamic counts, runs the batches
// concurrently, and evaluates identical smart definitions once per call.
// Counts remain scoped to this viewer and request; catalog/watch changes are
// never hidden behind a cross-request cache. Failed definitions are absent
// from the returned map so callers can preserve their existing fallback.
func CountPersonalCollections(ctx context.Context, pool *pgxpool.Pool, userID int, collections []PersonalCollectionDefinition, access AccessFilter) (map[string]int, error) {
	counts := make(map[string]int, len(collections))
	seen := make(map[PersonalCollectionDefinition]string, len(collections))
	aliases := make(map[string][]string)
	var queries []collectionCountStatement
	var failures []error
	for _, c := range collections {
		key := c
		if IsLiveQueryType(c.CollectionType) {
			key.ID = ""
		}
		if id, ok := seen[key]; ok {
			aliases[id] = append(aliases[id], c.ID)
			continue
		}
		sql, args, err := personalCollectionCountQuery(userID, c, access)
		if err != nil {
			failures = append(failures, fmt.Errorf("collection %s: %w", c.ID, err))
			continue
		}
		seen[key] = c.ID
		queries = append(queries, collectionCountStatement{id: c.ID, sql: sql, args: args})
	}
	batchCounts, batchFailures := runCollectionCountStatements(ctx, pool, queries)
	maps.Copy(counts, batchCounts)
	failures = append(failures, batchFailures...)
	for id, copies := range aliases {
		if count, ok := counts[id]; ok {
			for _, copyID := range copies {
				counts[copyID] = count
			}
		}
	}
	return counts, errors.Join(failures...)
}

// runCollectionCountStatements runs count statements in batches, as the
// constants above describe, and returns each statement's count keyed by its
// id. A statement that fails is absent from the counts and listed in the
// failures.
func runCollectionCountStatements(ctx context.Context, pool *pgxpool.Pool, queries []collectionCountStatement) (map[string]int, []error) {
	counts := make(map[string]int, len(queries))
	if len(queries) == 0 {
		return counts, nil
	}
	var (
		mu       sync.Mutex
		wg       sync.WaitGroup
		failures []error
		sem      = make(chan struct{}, collectionCountConcurrency)
	)
	for _, batch := range collectionCountBatches(queries) {
		wg.Go(func() {
			sem <- struct{}{}
			defer func() { <-sem }()
			batchCounts, batchFailures := countCollectionBatch(ctx, pool, batch)
			mu.Lock()
			defer mu.Unlock()
			maps.Copy(counts, batchCounts)
			failures = append(failures, batchFailures...)
		})
	}
	wg.Wait()
	return counts, failures
}

// collectionCountBatches splits queries into the batches the constants above
// describe, ending one early when its parameters would not fit a statement.
func collectionCountBatches(queries []collectionCountStatement) [][]collectionCountStatement {
	size := min(collectionCountBatchSize, (len(queries)+collectionCountConcurrency-1)/collectionCountConcurrency)
	var batches [][]collectionCountStatement
	start, args := 0, 0
	for i, q := range queries {
		queryArgs := len(q.args) + 1 // and the collection's ID
		if i > start && (i-start == size || args+queryArgs > maxStatementArgs) {
			batches = append(batches, queries[start:i])
			start, args = i, 0
		}
		args += queryArgs
	}
	return append(batches, queries[start:])
}

// countCollectionBatch evaluates one batch in a single statement. A
// bad persisted definition must not suppress unrelated counts in its batch, so
// a failed batch is retried one definition at a time.
func countCollectionBatch(ctx context.Context, pool *pgxpool.Pool, batch []collectionCountStatement) (map[string]int, []error) {
	counts := make(map[string]int, len(batch))
	parts := make([]string, 0, len(batch))
	var args []any
	for _, q := range batch {
		idArg := len(args) + 1
		args = append(args, q.id)
		parts = append(parts, fmt.Sprintf("SELECT $%d::text, (%s)", idArg, rebindSQLPlaceholders(q.sql, len(args))))
		args = append(args, q.args...)
	}
	batchSQL := strings.Join(parts, " UNION ALL ")
	rows, err := pool.Query(ctx, batchSQL, ruleQueryArgs(pool, batchSQL, args)...)
	if err == nil {
		for rows.Next() {
			var id string
			var count int
			if err = rows.Scan(&id, &count); err != nil {
				break
			}
			counts[id] = count
		}
		rows.Close()
		if err == nil {
			err = rows.Err()
		}
	}
	if err == nil {
		return counts, nil
	}
	if ctx.Err() != nil {
		return nil, []error{ctx.Err()}
	}
	clear(counts)
	var failures []error
	for _, q := range batch {
		var count int
		if err := pool.QueryRow(ctx, q.sql, ruleQueryArgs(pool, q.sql, q.args)...).Scan(&count); err != nil {
			failures = append(failures, fmt.Errorf("collection %s: %w", q.id, err))
			continue
		}
		counts[q.id] = count
	}
	return counts, failures
}
