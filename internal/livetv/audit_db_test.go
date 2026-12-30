package livetv_test

import (
	"context"
	"net/http"
	"os"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/Silo-Server/silo-server/internal/auditmutation"
	"github.com/Silo-Server/silo-server/internal/auditmutation/audittest"
	"github.com/Silo-Server/silo-server/internal/livetv"
	"github.com/Silo-Server/silo-server/internal/tv"
)

type auditCtx struct {
	ctx context.Context //nolint:containedctx // a test's pair of a request context and its transaction
	tx  pgx.Tx
}

// TestSourceWritesAreAuditedWithoutAnAddressDB pins the audit rows of a
// source and a guide source: one for a creation, an edit and a deletion,
// none for an edit that changed nothing an administrator set, and in every
// row the fields of the closed list only. A replaced address shows as a
// count that moved.
func TestSourceWritesAreAuditedWithoutAnAddressDB(t *testing.T) {
	dsn := os.Getenv("SILO_TEST_DATABASE_URL")
	if dsn == "" {
		t.Skip("SILO_TEST_DATABASE_URL is not set")
	}
	pool, err := pgxpool.New(t.Context(), dsn)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(pool.Close)
	suffix := time.Now().Format("150405.000000000")
	sourceID, guideID := "audit-src-"+suffix, "audit-guide-"+suffix
	record := func(pattern string, write func(ctx auditCtx) error) {
		t.Helper()
		ctx, _ := audittest.Context(t, pool, audittest.Request{Method: http.MethodPost, Pattern: pattern, Path: pattern})
		tx, err := pool.Begin(ctx)
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = tx.Rollback(ctx) }()
		if err := write(auditCtx{ctx, tx}); err != nil {
			t.Fatal(err)
		}
		if err := tx.Commit(ctx); err != nil {
			t.Fatal(err)
		}
	}
	source := func(name string, generation int64, status livetv.SourceStatus) *livetv.Source {
		return &livetv.Source{Source: tv.Source{ID: sourceID, Kind: tv.SourceKindPlaylist, Name: name}, StreamLimit: 2,
			NumberMode: livetv.NumberModeSource, RefreshInterval: 6 * time.Hour, ConfigPresent: true, ConfigGeneration: generation, Status: status}
	}
	guide := func(name string, generation int64) *livetv.GuideSource {
		return &livetv.GuideSource{ID: guideID, Name: name, RefreshInterval: 12 * time.Hour, ConfigPresent: true, ConfigGeneration: generation, ProgramCount: int(generation) * 100}
	}
	const sources, guides = "/api/v2/admin/tv/sources", "/api/v2/admin/tv/guide-sources"
	record(sources, func(c auditCtx) error {
		_, err := livetv.RecordSource(c.ctx, c.tx, nil, source("Antenna", 1, livetv.SourceNeverRefreshed))
		return err
	})
	// A refresh changed the status: nothing an administrator set.
	record(sources, func(c auditCtx) error {
		_, err := livetv.RecordSource(c.ctx, c.tx, source("Antenna", 1, livetv.SourceNeverRefreshed), source("Antenna", 1, livetv.SourceOK))
		return err
	})
	record(sources, func(c auditCtx) error {
		_, err := livetv.RecordSource(c.ctx, c.tx, source("Antenna", 1, livetv.SourceOK), source("Roof antenna", 2, livetv.SourceOK))
		return err
	})
	record(sources, func(c auditCtx) error {
		_, err := livetv.RecordSource(c.ctx, c.tx, source("Roof antenna", 2, livetv.SourceOK), nil)
		return err
	})
	record(guides, func(c auditCtx) error {
		_, err := livetv.RecordGuideSource(c.ctx, c.tx, nil, guide("Guide", 1))
		return err
	})
	record(guides, func(c auditCtx) error {
		_, err := livetv.RecordGuideSource(c.ctx, c.tx, guide("Guide", 1), guide("Guide", 2))
		return err
	})
	record(guides, func(c auditCtx) error {
		_, err := livetv.RecordGuideSource(c.ctx, c.tx, guide("Guide", 2), nil)
		return err
	})
	record(guides, func(c auditCtx) error { _, err := livetv.RecordGuideSource(c.ctx, c.tx, nil, nil); return err })

	created := audittest.One(t, pool, auditmutation.ActionTVSourceCreated, auditmutation.TargetTVSource, sourceID)
	if created.StatusCode != http.StatusCreated || audittest.Value(created.Change(t, "name").After) != `"Antenna"` || audittest.Value(created.Change(t, "kind").After) != `"playlist"` {
		t.Errorf("the creation row: %+v", created)
	}
	updated := audittest.One(t, pool, auditmutation.ActionTVSourceUpdated, auditmutation.TargetTVSource, sourceID)
	if len(updated.Changes) != 2 || audittest.Value(updated.Change(t, "name").After) != `"Roof antenna"` ||
		audittest.Value(updated.Change(t, livetv.AuditFieldAddress).Before) != "1" || audittest.Value(updated.Change(t, livetv.AuditFieldAddress).After) != "2" {
		t.Errorf("the edit row, which must be the one edit an administrator made: %+v", updated.Changes)
	}
	audittest.One(t, pool, auditmutation.ActionTVSourceDeleted, auditmutation.TargetTVSource, sourceID)
	audittest.One(t, pool, auditmutation.ActionTVGuideSourceCreated, auditmutation.TargetTVGuideSource, guideID)
	replaced := audittest.One(t, pool, auditmutation.ActionTVGuideSourceUpdated, auditmutation.TargetTVGuideSource, guideID)
	if len(replaced.Changes) != 1 || replaced.Changes[0].Field != livetv.AuditFieldAddress {
		t.Errorf("a guide source whose address was replaced: %+v", replaced.Changes)
	}
	audittest.One(t, pool, auditmutation.ActionTVGuideSourceDeleted, auditmutation.TargetTVGuideSource, guideID)

	allowed := map[string]bool{"kind": true, "name": true, "enabled": true, "stream_limit": true, "number_mode": true, "number_start": true,
		"refresh_interval_seconds": true, "device_id": true, "enabled_channels": true, livetv.AuditFieldAddress: true,
		"new_channels": true, "followed_groups": true, "remove_unlisted_after_days": true, "changes_heavily": true, "scope": true, "source_ids": true, "infer_program_kinds": true}
	for _, action := range []string{auditmutation.ActionTVSourceCreated, auditmutation.ActionTVSourceUpdated, auditmutation.ActionTVSourceDeleted,
		auditmutation.ActionTVGuideSourceCreated, auditmutation.ActionTVGuideSourceUpdated, auditmutation.ActionTVGuideSourceDeleted} {
		for _, target := range []struct{ kind, id string }{{auditmutation.TargetTVSource, sourceID}, {auditmutation.TargetTVGuideSource, guideID}} {
			for _, row := range audittest.Rows(t, pool, action, target.kind, target.id) {
				for _, change := range row.Changes {
					if !allowed[change.Field] {
						t.Errorf("%s holds the field %q, which is not one an audit row of a source may hold", action, change.Field)
					}
				}
			}
		}
	}
}
