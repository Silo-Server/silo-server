package handlers

import (
	"encoding/json"
	"maps"
	"slices"
	"strings"
	"time"

	"github.com/Silo-Server/silo-server/internal/profileedits"
	"github.com/Silo-Server/silo-server/internal/settingscontract"
)

// ProfileSetFieldChange is a field edited on this server outside a set.
type ProfileSetFieldChange struct {
	Field string
	At    time.Time
	By    string
}

// ProfileSetDeletion is a profile of the set deleted on this server outside
// a set.
type ProfileSetDeletion struct {
	SyncID string
	At     time.Time
	By     string
}

// ProfileSetOverride is a value the owner set on this server, which a set
// leaves alone. Value is the profile's live value as a set item encodes it;
// nil for a setting the owner reset, which then has no value here.
type ProfileSetOverride struct {
	SyncID string
	Field  string
	Value  json.RawMessage
}

// profileSetEdits is the account's edit rows as a set reads them.
type profileSetEdits struct {
	rows []profileedits.Edit
	// overrides holds each profile's owner-set fields, by sync ID or detached local key.
	overrides map[string]map[string]bool
	// hidden holds the sync IDs the owner removed on this server.
	hidden map[string]bool
}

func newProfileSetEdits(rows []profileedits.Edit) profileSetEdits {
	e := profileSetEdits{rows: rows, overrides: map[string]map[string]bool{}, hidden: map[string]bool{}}
	for _, row := range rows {
		switch {
		case row.Hidden():
			e.hidden[row.SyncID] = true
		case row.Override():
			if e.overrides[row.Key()] == nil {
				e.overrides[row.Key()] = map[string]bool{}
			}
			e.overrides[row.Key()][row.Field] = true
		}
	}
	return e
}

// overridden reports whether the owner set field on the profile syncID.
func (e profileSetEdits) overridden(syncID, field string) bool {
	return e.overrides[syncID][field]
}

// settingOverridden reports whether the owner set key, or the key it
// mirrors, on the profile syncID: a set writes the pair together or not
// at all.
func (e profileSetEdits) settingOverridden(syncID, key string) bool {
	if e.overridden(syncID, profileedits.FieldSettingsPrefix+key) {
		return true
	}
	mirror, ok := settingscontract.MirrorKey(key)
	return ok && e.overridden(syncID, profileedits.FieldSettingsPrefix+mirror)
}

// itemEdits indexes owner changes by the selected profile’s current edit key.
type itemEdits struct {
	profileSetEdits
	// ids holds, per item, the key its profile’s edits are under.
	ids []string
}

func (e profileSetEdits) forItems(doc *profileSetDoc, plan *profileSetPlan) itemEdits {
	out := itemEdits{profileSetEdits: e, ids: make([]string, len(doc.Items))}
	for i, item := range doc.Items {
		out.ids[i] = item.SyncID
		if row := plan.rowOf[i]; row != nil && row.SyncID == "" {
			out.ids[i] = profileedits.LocalKey(row.ID)
		}
	}
	return out
}

// itemOverridden reports whether the owner set field on item i's profile.
func (e itemEdits) itemOverridden(i int, field string) bool {
	return e.overridden(e.ids[i], field)
}

// finalNames is the name each item's profile will have: the item's, or the
// name the owner gave the profile here, which the set keeps.
func (e itemEdits) finalNames(doc *profileSetDoc, plan *profileSetPlan) []string {
	final := make([]string, len(doc.Items))
	for i, item := range doc.Items {
		final[i] = item.Name
		if row, mapped := plan.rowOf[i]; mapped && e.itemOverridden(i, profileedits.FieldName) {
			final[i] = row.Name
		}
	}
	return final
}

// withoutOverrides is an item's settings plan without the keys the owner
// set on this server. applied, the set's value of every key it sent, stays
// whole.
func (e profileSetEdits) withoutOverrides(syncID string, plan profileSetSettings) profileSetSettings {
	if len(e.overrides[syncID]) == 0 {
		return plan
	}
	out := plan
	out.write = maps.Clone(plan.write)
	maps.DeleteFunc(out.write, func(key string, _ json.RawMessage) bool { return e.settingOverridden(syncID, key) })
	out.reset = slices.DeleteFunc(slices.Clone(plan.reset), func(key string) bool { return e.settingOverridden(syncID, key) })
	return out
}

// changedHere lists the open edits of one profile's fields, by field.
func (e profileSetEdits) changedHere(syncID string) []ProfileSetFieldChange {
	var out []ProfileSetFieldChange
	for _, row := range e.rows {
		if row.Key() == syncID && row.Field != profileedits.FieldRemoval && row.Open() {
			out = append(out, ProfileSetFieldChange{Field: row.Field, At: row.At, By: row.By})
		}
	}
	return out
}

// deletedHere lists the profiles of the set deleted on this server.
func (e profileSetEdits) deletedHere() []ProfileSetDeletion {
	var out []ProfileSetDeletion
	for _, row := range e.rows {
		if row.Field == profileedits.FieldRemoval && row.Open() {
			out = append(out, ProfileSetDeletion{SyncID: row.SyncID, At: row.At, By: row.By})
		}
	}
	return out
}

// hiddenByOwner lists the sync IDs the owner removed on this server.
func (e profileSetEdits) hiddenByOwner() []string {
	out := slices.Collect(maps.Keys(e.hidden))
	slices.Sort(out)
	return out
}

// overridesOf lists the owner's field rows of the held items, each with the
// item's live value, ordered by sync ID and field.
func (e profileSetEdits) overridesOf(items []ProfileSetHeldItem) []ProfileSetOverride {
	bySyncID := map[string]*ProfileSetHeldItem{}
	for i := range items {
		bySyncID[items[i].SyncID] = &items[i]
	}
	var out []ProfileSetOverride
	for _, row := range e.rows {
		item := bySyncID[row.Key()]
		if !row.Override() || item == nil {
			continue
		}
		out = append(out, ProfileSetOverride{SyncID: row.SyncID, Field: row.Field, Value: overrideValue(item, row.Field)})
	}
	return out
}

// overrideValue is a held item's value of field, encoded as a set item
// encodes it. A PIN is "set" or "clear", never a hash; a setting with no
// profile value is nil.
func overrideValue(item *ProfileSetHeldItem, field string) json.RawMessage {
	var value any
	switch field {
	case profileedits.FieldName:
		value = item.Name
	case profileedits.FieldPicture:
		if item.pictureUnknown {
			// An upload this answer can't name without reading it.
			return nil
		}
		value = item.Picture
	case profileedits.FieldPIN:
		value = profileSetPINClear
		if item.HasPIN {
			value = profileSetPINSet
		}
	case profileedits.FieldIsChild:
		value = item.IsChild
	case profileedits.FieldMaxContentRating:
		value = item.MaxContentRating
	case profileedits.FieldMaxAdvisoryAge:
		if item.MaxAdvisoryAge != 0 {
			value = item.MaxAdvisoryAge
		}
	case profileedits.FieldRequireAdvisoryAge:
		value = item.RequireAdvisoryAge
	case profileedits.FieldRequestsBlocked:
		value = item.RequestsBlocked
	default:
		key, isSetting := strings.CutPrefix(field, profileedits.FieldSettingsPrefix)
		if !isSetting {
			return nil
		}
		return item.Settings[key]
	}
	encoded, err := json.Marshal(value)
	if err != nil {
		return nil
	}
	return encoded
}
