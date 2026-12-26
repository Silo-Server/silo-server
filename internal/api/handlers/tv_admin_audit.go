package handlers

import (
	"context"
	"encoding/json"
	"net/http"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/Silo-Server/silo-server/internal/artworkkey"
	"github.com/Silo-Server/silo-server/internal/auditmutation"
	"github.com/Silo-Server/silo-server/internal/tv"
)

// Audit fields of the TV admin writes that are not a column's own name.
const (
	// tvAuditFieldRule is a channel's schedule rule, on a tv_channel row.
	tvAuditFieldRule = "schedule_rule"
	// tvAuditFieldChannels is a collection's channel list, in order.
	tvAuditFieldChannels = "channel_ids"
	// tvAuditFieldGrants is the set of collections granted to a profile, on
	// a profile row.
	tvAuditFieldGrants = "tv_collection_grants"
	// tvAuditFieldLogo is the content revision of a channel's logo, empty
	// when it has none.
	tvAuditFieldLogo         = "logo"
	tvAuditFieldOnScreenLogo = "on_screen_logo_image"
)

func tvChannelAuditValues(channel *tv.Channel) map[string]any {
	if channel == nil {
		return nil
	}
	tags := channel.Tags
	if tags == nil {
		tags = []string{}
	}
	return map[string]any{
		"on_screen_logo": channel.OnScreenLogo,
		"number":         channel.Number, "name": channel.Name, "callsign": channel.Callsign,
		"enabled": channel.Enabled, "tags": tags, "content_rating": channel.ContentRating,
		"color": channel.Color, "guide_min_duration_seconds": channel.GuideMinSeconds, "program_kind": string(channel.ProgramKind),
		// The logo's content revision: it changes when the image does, and
		// names no storage location.
		tvAuditFieldLogo:         artworkkey.Revision(channel.ArtworkRef),
		tvAuditFieldOnScreenLogo: artworkkey.Revision(channel.OnScreenLogoRef),
	}
}

// recordTVChannel records a channel's creation (before nil), edit or deletion
// (after nil). An edit that changed no audited field records nothing.
func recordTVChannel(ctx context.Context, tx pgx.Tx, before, after *tv.Channel) ([]*auditmutation.Entry, error) {
	action, status, target := auditmutation.ActionTVChannelUpdated, http.StatusOK, before
	if before == nil {
		action, status, target = auditmutation.ActionTVChannelCreated, http.StatusCreated, after
	}
	if after == nil {
		action, status = auditmutation.ActionTVChannelDeleted, http.StatusNoContent
	}
	return tvAuditEntries(auditmutation.RecordMutation(ctx, tx, action, auditmutation.TargetTVChannel, target.ID, status,
		auditmutation.Changes(tvChannelAuditValues(before), tvChannelAuditValues(after))))
}

// tvRuleAuditValue is a rule as an audit row shows it.
type tvRuleAuditValue struct {
	Selector json.RawMessage `json:"selector"`
	Ordering tv.RuleOrdering `json:"ordering"`
	Seed     int64           `json:"seed"`
	AnchorAt time.Time       `json:"anchor_at"`
}

func tvRuleAuditValues(rule *tv.Rule) map[string]any {
	if rule == nil {
		return nil
	}
	return map[string]any{tvAuditFieldRule: tvRuleAuditValue{
		Selector: rule.Selector, Ordering: rule.Ordering, Seed: rule.Seed, AnchorAt: rule.AnchorAt.UTC(),
	}}
}

// recordTVRule records a rule write as an update of its channel.
func recordTVRule(ctx context.Context, tx pgx.Tx, channelID string, before, after *tv.Rule) ([]*auditmutation.Entry, error) {
	return tvAuditEntries(auditmutation.RecordMutation(ctx, tx, auditmutation.ActionTVChannelUpdated, auditmutation.TargetTVChannel,
		channelID, http.StatusOK, auditmutation.Changes(tvRuleAuditValues(before), tvRuleAuditValues(after))))
}

func tvCollectionAuditValues(collection *tv.AdminCollection) map[string]any {
	if collection == nil {
		return nil
	}
	channels := collection.ChannelIDs
	if channels == nil {
		channels = []string{}
	}
	groups, leftOut := collection.Groups, collection.LeftOut
	if groups == nil {
		groups = []tv.CollectionGroup{}
	}
	if leftOut == nil {
		leftOut = []string{}
	}
	return map[string]any{
		"name": collection.Name, "sort_order": collection.SortOrder, "channel_order": string(collection.ChannelOrder),
		"default_visible": collection.DefaultVisible, tvAuditFieldChannels: channels,
		// What it keeps in sync is a change even when the channels stay the same.
		"groups": groups, "left_out_channel_ids": leftOut,
	}
}

// recordTVCollection records a collection's creation (before nil), edit or
// deletion (after nil), its channel list included.
func recordTVCollection(ctx context.Context, tx pgx.Tx, before, after *tv.AdminCollection) ([]*auditmutation.Entry, error) {
	action, status, target := auditmutation.ActionTVCollectionUpdated, http.StatusOK, before
	if before == nil {
		action, status, target = auditmutation.ActionTVCollectionCreated, http.StatusCreated, after
	}
	if after == nil {
		action, status = auditmutation.ActionTVCollectionDeleted, http.StatusNoContent
	}
	return tvAuditEntries(auditmutation.RecordMutation(ctx, tx, action, auditmutation.TargetTVCollection, target.ID, status,
		auditmutation.Changes(tvCollectionAuditValues(before), tvCollectionAuditValues(after))))
}

// tvAuditEntries lists the row RecordMutation wrote, which is none on a
// request that records no domain action or when nothing changed.
func tvAuditEntries(entry *auditmutation.Entry, err error) ([]*auditmutation.Entry, error) {
	if err != nil || entry == nil {
		return nil, err
	}
	return []*auditmutation.Entry{entry}, nil
}

// grantedTVCollectionIDs is the id list an audit row shows for a profile's
// grants; the store returns them in id order.
func grantedTVCollectionIDs(grants []tv.CollectionGrant) []string {
	ids := make([]string, len(grants))
	for i, grant := range grants {
		ids[i] = grant.CollectionID
	}
	return ids
}
