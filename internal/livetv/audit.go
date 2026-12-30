package livetv

import (
	"context"
	"net/http"

	"github.com/jackc/pgx/v5"

	"github.com/Silo-Server/silo-server/internal/auditmutation"
)

// AuditFieldAddress is the audit field that says a source's or a guide
// source's address was entered or replaced. Its value is the count of
// addresses the row has had (its config generation), never the address, a
// header or anything made from them.
const AuditFieldAddress = "address_revision"

// sourceAuditValues are the fields of a source an audit row may show. The
// list is closed: a field is audited by being added here, and nothing of a
// SourceConfig can be, since this function is not given one.
func sourceAuditValues(source *Source) map[string]any {
	if source == nil {
		return nil
	}
	return map[string]any{
		"kind": string(source.Kind), "name": source.Name, "enabled": source.Enabled,
		"stream_limit": source.StreamLimit, "number_mode": string(source.NumberMode), "number_start": source.NumberStart,
		"refresh_interval_seconds":   int(source.RefreshInterval.Seconds()),
		"device_id":                  source.DeviceID,
		"new_channels":               string(source.NewChannels),
		fieldFollowedGroups:          source.FollowedGroups,
		"remove_unlisted_after_days": source.RemoveUnlistedAfterDays,
		"changes_heavily":            source.ChangesHeavily,
		"infer_program_kinds":        source.InferProgramKinds,
		// Turning many of its channels on or off at once is recorded as
		// one update of the source, by this count.
		"enabled_channels": source.EnabledCount,
		AuditFieldAddress:  source.ConfigGeneration,
	}
}

func guideSourceAuditValues(source *GuideSource) map[string]any {
	if source == nil {
		return nil
	}
	scope := "all"
	if source.Scope.Limited {
		scope = "sources"
	}
	return map[string]any{
		"name": source.Name, "enabled": source.Enabled,
		"refresh_interval_seconds": int(source.RefreshInterval.Seconds()),
		"scope":                    scope,
		"source_ids":               append([]string{}, source.Scope.SourceIDs...),
		AuditFieldAddress:          source.ConfigGeneration,
	}
}

// RecordSource writes the audit row of a source an administrator created
// (before nil), edited or deleted (after nil), in the transaction that made
// the change. An edit that changed no audited field writes nothing, and so
// does a change no administrator made: a refresh's status is not audited.
//
// The row holds the fields of sourceAuditValues and nothing else. A device
// id is the tuner's own identifier, which discovery already answers; it is
// not an address.
func RecordSource(ctx context.Context, tx pgx.Tx, before, after *Source) (*auditmutation.Entry, error) {
	action, status, target := auditmutation.ActionTVSourceUpdated, http.StatusOK, before
	if before == nil {
		action, status, target = auditmutation.ActionTVSourceCreated, http.StatusCreated, after
	}
	if after == nil {
		action, status = auditmutation.ActionTVSourceDeleted, http.StatusNoContent
	}
	if target == nil {
		return nil, nil
	}
	return auditmutation.RecordMutation(ctx, tx, action, auditmutation.TargetTVSource, target.ID, status,
		auditmutation.Changes(sourceAuditValues(before), sourceAuditValues(after)))
}

// RecordGuideSource is RecordSource for a guide source.
func RecordGuideSource(ctx context.Context, tx pgx.Tx, before, after *GuideSource) (*auditmutation.Entry, error) {
	action, status, target := auditmutation.ActionTVGuideSourceUpdated, http.StatusOK, before
	if before == nil {
		action, status, target = auditmutation.ActionTVGuideSourceCreated, http.StatusCreated, after
	}
	if after == nil {
		action, status = auditmutation.ActionTVGuideSourceDeleted, http.StatusNoContent
	}
	if target == nil {
		return nil, nil
	}
	return auditmutation.RecordMutation(ctx, tx, action, auditmutation.TargetTVGuideSource, target.ID, status,
		auditmutation.Changes(guideSourceAuditValues(before), guideSourceAuditValues(after)))
}
