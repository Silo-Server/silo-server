package pgstore

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strconv"
	"strings"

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
// none. One the reader would refuse is left out: it would make the whole
// document unreadable.
func exportSectionFreeze(ctx context.Context, tx pgx.Tx, owner userdata.Owner) (*userstore.SectionFreeze, error) {
	freeze, _, err := storedSectionFreeze(ctx, tx, owner)
	if err != nil || freeze == nil || userdata.CheckBounds(freeze) != nil || validateSectionFreeze(freeze) != nil {
		return nil, err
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

func validateSectionFreeze(freeze *userstore.SectionFreeze) error {
	if freeze == nil {
		return nil
	}
	if freeze.Version != userstore.SectionFreezeVersion {
		return fmt.Errorf("a section freeze has unknown version %d", freeze.Version)
	}
	if _, ok := freeze.Pages[scopeHome]; !ok {
		return errors.New("a section freeze has no home page")
	}
	for key, rows := range freeze.Pages {
		if _, ok := frozenPage(key); !ok {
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

// frozenPage is the page a freeze record's key names.
func frozenPage(key string) (sectionPage, bool) {
	if key == scopeHome {
		return sectionPage{scope: scopeHome}, true
	}
	library, ok := strings.CutPrefix(key, scopeLibrary+":")
	id, err := strconv.Atoi(library)
	return sectionPage{scope: scopeLibrary, library: id}, ok && err == nil && id > 0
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
		page, _ := frozenPage(key)
		if page.library > 0 {
			local, ok := target.MapLibrary(page.library)
			if !ok {
				leftOut++
				continue
			}
			key = sectionPage{scopeLibrary, local}.freezeKey()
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
