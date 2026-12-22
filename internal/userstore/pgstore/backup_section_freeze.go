package pgstore

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"

	"github.com/jackc/pgx/v5"

	"github.com/Silo-Server/silo-server/internal/backup/userdata"
	"github.com/Silo-Server/silo-server/internal/userstore"
)

// A profile that turned off updates has a freeze record: the server's pages as
// they were then. The record and the server rows behind its locks
// hold rows the profile may not be allowed to see, and only the server writes
// them. So they travel in a server backup, not in the profile's own export, and
// are restored only on the server they come from. Anywhere else the profile
// gets the server's updates, and its changes are compared with the pages there.

// keepsServerCopies reports whether an import restores locks and the freeze.
func keepsServerCopies(target userdata.Target) bool { return target.SameServer && !target.Untrusted }

// exportSectionFreeze returns the profile's freeze record, nil when it has
// none. One the reader would refuse is left out, with a warning: it would make
// the whole document unreadable.
func exportSectionFreeze(ctx context.Context, tx pgx.Tx, owner userdata.Owner) (*userstore.SectionFreeze, error) {
	freeze, exists, err := storedSectionFreeze(ctx, tx, owner)
	if err != nil || !exists {
		return nil, err
	}
	if !restorableSectionFreeze(freeze) {
		slog.WarnContext(ctx, "left a profile's kept pages out of its backup: they cannot be read", "component", "backup",
			"user_id", owner.UserID, "profile_id", owner.ProfileID)
		return nil, nil //nolint:nilnil // the document then has no freeze
	}
	return freeze, nil
}

// storedSectionFreeze reads a profile's freeze record. exists is true for one
// that does not decode, too.
func storedSectionFreeze(ctx context.Context, tx pgx.Tx, owner userdata.Owner) (freeze *userstore.SectionFreeze, exists bool, err error) {
	value, err := getSetting(ctx, tx, owner.UserID, userstore.SectionFreezeKey(owner.ProfileID))
	if err != nil || value == "" {
		return nil, false, err
	}
	if json.Unmarshal([]byte(value), &freeze) != nil {
		freeze = nil
	}
	return freeze, true, nil
}

// restorableSectionFreeze reports whether an import accepts the record.
func restorableSectionFreeze(freeze *userstore.SectionFreeze) bool {
	return freeze != nil && userdata.CheckBounds(freeze) == nil && validateSectionFreeze(freeze) == nil
}

func validateSectionFreeze(freeze *userstore.SectionFreeze) error {
	if freeze == nil {
		return nil
	}
	if err := userstore.CheckSectionFreeze(freeze.Version, freeze.Pages); err != nil {
		return err
	}
	for key, rows := range freeze.Pages {
		if library, ok := userstore.ParseSectionFreezePageKey(key); !ok || (library != nil && *library <= 0) {
			return errors.New("a section freeze names no valid page")
		}
		for _, row := range rows {
			if row.ID == "" || !userdata.ValidText(row.ID, 128) || !validSectionDefinition(row.SectionDefinition) {
				return errors.New("a section freeze holds an invalid section")
			}
		}
	}
	return nil
}

// validSectionDefinition checks a stored copy of an admin section.
func validSectionDefinition(d userstore.SectionDefinition) bool {
	return d.SectionType != "" && userdata.ValidText(d.SectionType, 128) && userdata.ValidText(d.Title, 512) &&
		d.ItemLimit >= 0 && userdata.ValidText(string(d.Config), 64<<10) && (len(d.Config) == 0 || json.Valid(d.Config))
}

// mapSectionFreeze maps a freeze record's libraries and the libraries and
// collections its rows name to the ones here. leftOut counts the pages and rows
// with no counterpart. A row keeps its id: it may be one the server no longer
// has, and the profile's overrides name it.
func mapSectionFreeze(ctx context.Context, target userdata.Target, freeze *userstore.SectionFreeze) (mapped *userstore.SectionFreeze, leftOut int, err error) {
	if freeze == nil || !keepsServerCopies(target) {
		return nil, 0, nil
	}
	mapped = &userstore.SectionFreeze{Version: freeze.Version, FrozenAt: freeze.FrozenAt, Pages: map[string][]userstore.FrozenSection{}}
	for key, rows := range freeze.Pages {
		if library, _ := userstore.ParseSectionFreezePageKey(key); library != nil {
			local, ok := target.MapLibrary(*library)
			if !ok {
				leftOut++
				continue
			}
			key = userstore.SectionFreezePageKey(&local)
		}
		kept := make([]userstore.FrozenSection, 0, len(rows))
		for _, row := range rows {
			config, ok, err := remapConfig(ctx, string(row.Config), target)
			if err != nil {
				return nil, 0, err
			}
			if !ok {
				leftOut++
				continue
			}
			row.Config = json.RawMessage(config)
			kept = append(kept, row)
		}
		mapped.Pages[key] = kept
	}
	return mapped, leftOut, nil
}

// planSectionFreeze maps the document's freeze and compares it with the
// profile's own. value is what the import stores, empty when it changes
// nothing.
func planSectionFreeze(ctx context.Context, tx pgx.Tx, target userdata.Target, freeze *userstore.SectionFreeze, res *userdata.Result) (value string, err error) {
	if freeze == nil || target.Untrusted {
		return "", nil
	}
	mapped, leftOut, err := mapSectionFreeze(ctx, target, freeze)
	if err != nil {
		return "", err
	}
	if mapped == nil {
		res.LeftOut++
		res.Notes = append(res.Notes, "The profile had updates to its pages turned off on another server. The pages it kept were left out, so it gets this server's updates.")
		return "", nil
	}
	if leftOut > 0 {
		res.LeftOut += leftOut
		res.Notes = append(res.Notes, fmt.Sprintf("%d parts of the pages the profile kept name libraries or collections that are not on this server and were left out.", leftOut))
	}
	stored, exists, err := storedSectionFreeze(ctx, tx, target.Owner)
	if err != nil {
		return "", err
	}
	// The profile's own record may hold the parts that were left out.
	own := stored
	if stored != nil && validateSectionFreeze(stored) == nil {
		if own, _, err = mapSectionFreeze(ctx, target, stored); err != nil {
			return "", err
		}
	}
	data, err := json.Marshal(mapped)
	if err != nil {
		return "", fmt.Errorf("encoding section freeze: %w", err)
	}
	for _, same := range []*userstore.SectionFreeze{stored, own} {
		if have, err := json.Marshal(same); same != nil && err == nil && canonicalJSON(string(have)) == canonicalJSON(string(data)) {
			res.Unchanged++
			return "", nil
		}
	}
	if len(data) > userstore.MaxSectionFreezeBytes {
		res.LeftOut++
		res.Notes = append(res.Notes, "The pages the profile kept were left out: they are too large.")
		return "", nil
	}
	if exists {
		res.Updated++
	} else {
		res.Added++
	}
	return string(data), nil
}

// keepSameLocks gives each override saved without a lock the lock of the one it
// repeats. A document that carries none, such as a profile's own export, then
// changes nothing where the layout is the same.
func keepSameLocks(live, next []userstore.SectionOverride) {
	for i := range next {
		if next[i].SectionID == "" || next[i].Lock != nil {
			continue
		}
		for _, o := range live {
			lock := o.Lock
			o.Lock = nil
			if o.SectionID == next[i].SectionID && sameOverrides([]userstore.SectionOverride{o}, next[i:i+1]) {
				next[i].Lock = lock
				break
			}
		}
	}
}
