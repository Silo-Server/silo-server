package handlers

import (
	"errors"
	"fmt"
	"maps"
	"slices"
	"strings"

	"github.com/Silo-Server/silo-server/internal/userstore"
)

// profileSetPlan is how a set lands on a household: which profile each item
// becomes, which profiles are created and which detach or are deleted.
type profileSetPlan struct {
	// rowOf maps an item's index to the row it updates; an item not in it
	// is created or hidden.
	rowOf map[int]*userstore.ProfileSetRow
	// create and hidden are item indexes, in set order. A hidden
	// item names a profile the owner removed on this server: it is neither
	// created nor paired, and does not count against the limit.
	create []int
	hidden []int
	// removed is the rows the set removes, in ID order.
	removed  []*userstore.ProfileSetRow
	detached []*userstore.ProfileSetRow
	// localOnly is the rows outside the set, in creation order.
	localOnly []*userstore.ProfileSetRow
	// refusal is why the set can't be applied to this household as it
	// stands (a name clash, the main profile taking a sync ID the owner
	// removed), nil when it can. It counts only for a set that will write:
	// the caller checks it after the version and edits checks.
	refusal error
}

// ErrProfileSetNoPrimary is a household with profiles and no primary, which
// the set cannot place its first item on: stored data a set can't apply to.
var ErrProfileSetNoPrimary = errors.New("the household has profiles but no primary profile")

// checkProfileSetItemNames refuses a set two of whose items have one name,
// judged on the names the set gives. An item hidden by the owner
// counts, and so does one whose
// profile keeps a name the owner gave it here, since clearing that name
// would bring the clash back with nobody sending anything. The later item is
// the one refused.
func checkProfileSetItemNames(doc *profileSetDoc) error {
	for i, item := range doc.Items {
		for _, earlier := range doc.Items[:i] {
			if sameProfileName(earlier.Name, item.Name) {
				return &ProfileSetFieldError{Location: fmt.Sprintf("set.selected[%d].name", i), Code: "name_conflict",
					Message: "Two items of the set have this name; rename one."}
			}
		}
	}
	return nil
}

// planProfileSet matches the main profile first and the others by sync ID
// or confirmed pairs. Unselected profiles keep their place in the household
// unless the update explicitly names them for deletion.
func planProfileSet(doc *profileSetDoc, rows []userstore.ProfileSetRow, limit int, edits profileSetEdits) (*profileSetPlan, error) {
	hidden := edits.hidden
	plan := &profileSetPlan{rowOf: map[int]*userstore.ProfileSetRow{}}
	bySyncID := map[string]*userstore.ProfileSetRow{}
	byID := map[string]*userstore.ProfileSetRow{}
	var primary *userstore.ProfileSetRow
	for i := range rows {
		row := &rows[i]
		byID[row.ID] = row
		if row.SyncID != "" {
			bySyncID[row.SyncID] = row
		}
		if row.IsPrimary {
			primary = row
		}
	}
	if primary == nil && len(rows) > 0 {
		return nil, ErrProfileSetNoPrimary
	}
	pairOf := map[string]int{}
	for j, pair := range doc.Pairs {
		pairOf[pair.SyncID] = j
	}
	deleting := map[string]bool{}
	for i, id := range doc.DeleteIDs {
		row := bySyncID[id]
		if row == nil || row.IsPrimary {
			return nil, profileSetFieldError(fmt.Sprintf("set.delete_ids[%d]", i), "Only a participating profile other than the main profile can be deleted.")
		}
		deleting[id] = true
	}
	claimed := map[string]bool{}
	isHidden := func(i int) bool { return i > 0 && hidden[doc.Items[i].SyncID] && bySyncID[doc.Items[i].SyncID] == nil }
	// Two items of one name are refused first: that is about the set alone.
	plan.refusal = checkProfileSetItemNames(doc)
	// The main profile can't take a sync ID the owner removed here: the
	// removal would stop hiding it, and a later set could bring it back.
	if plan.refusal == nil && len(doc.Items) > 0 && hidden[doc.Items[0].SyncID] && bySyncID[doc.Items[0].SyncID] == nil {
		plan.refusal = profileSetFieldError("set.selected[0].sync_id", "The owner of this server removed the profile with this sync_id here; the main profile can't take it.")
	}
	for i, item := range doc.Items {
		if isHidden(i) {
			plan.hidden = append(plan.hidden, i)
			continue
		}
		row, err := planProfileSetRow(doc, i, item, primary, bySyncID, byID, pairOf)
		if err != nil {
			return nil, err
		}
		if row != nil {
			plan.rowOf[i] = row
			claimed[row.ID] = true
		}
	}
	plan.classifyUnselected(rows, claimed, deleting)
	occupied := len(plan.localOnly) + len(plan.rowOf)
	for i := range doc.Items {
		if _, mapped := plan.rowOf[i]; mapped || isHidden(i) {
			continue
		}
		if limit < 1 || occupied < limit || (i == 0 && primary == nil) {
			plan.create = append(plan.create, i)
			occupied++
		} else if plan.refusal == nil {
			plan.refusal = &ProfileSetFieldError{Location: "set.selected", Code: "profile_limit",
				Message: "The selected profiles exceed this account's profile limit. Choose fewer profiles."}
		}
	}
	if plan.refusal == nil {
		plan.refusal = checkProfileSetNames(doc, plan, edits.forItems(doc, plan).finalNames(doc, plan))
	}
	return plan, nil
}

func (plan *profileSetPlan) classifyUnselected(rows []userstore.ProfileSetRow, claimed, deleting map[string]bool) {
	for i := range rows {
		row := &rows[i]
		switch {
		case claimed[row.ID]:
		case deleting[row.SyncID]:
			plan.removed = append(plan.removed, row)
		default:
			plan.localOnly = append(plan.localOnly, row)
			if row.SyncID != "" {
				plan.detached = append(plan.detached, row)
			}
		}
	}
	slices.SortFunc(plan.removed, func(a, b *userstore.ProfileSetRow) int { return strings.Compare(a.ID, b.ID) })
}

// planProfileSetRow finds the row item i updates, nil for a new item.
func planProfileSetRow(
	doc *profileSetDoc, i int, item profileSetItem, primary *userstore.ProfileSetRow,
	bySyncID, byID map[string]*userstore.ProfileSetRow, pairOf map[string]int,
) (*userstore.ProfileSetRow, error) {
	syncAt := fmt.Sprintf("set.selected[%d].sync_id", i)
	holder := bySyncID[item.SyncID]
	j, paired := pairOf[item.SyncID]
	pairAt := fmt.Sprintf("pairs[%d].local_id", j)
	if i == 0 {
		if primary != nil && primary.SyncID != "" && primary.SyncID != item.SyncID {
			return nil, profileSetFieldError(syncAt, "The main profile must keep its sync_id.")
		}
		if holder != nil && !holder.IsPrimary {
			return nil, profileSetFieldError(syncAt, "The first item is the main profile, and another profile here holds its sync_id.")
		}
		if paired && (primary == nil || doc.Pairs[j].LocalID != primary.ID) {
			return nil, profileSetFieldError(pairAt, "The first item always pairs with the main profile.")
		}
		return primary, nil
	}
	if holder != nil && holder.IsPrimary {
		return nil, profileSetFieldError(syncAt, "This sync_id is the main profile's; the main profile is the first item.")
	}
	if paired {
		local := byID[doc.Pairs[j].LocalID]
		switch {
		case local == nil:
			return nil, profileSetFieldError(pairAt, "No profile on this account has this ID.")
		case local.IsPrimary:
			return nil, profileSetFieldError(pairAt, "The main profile pairs only with the first item.")
		case holder != nil && holder != local:
			return nil, profileSetFieldError(pairAt, "Another profile here already holds this sync_id.")
		case holder == nil && local.SyncID != "":
			return nil, profileSetFieldError(pairAt, "This profile is already part of the set.")
		}
		return local, nil
	}
	return holder, nil
}

// checkProfileSetNames refuses a set that would leave one name on two
// profiles, judged on final, the names the set's profiles will have (each
// item's name, or the name the owner gave its profile here): a profile of
// the set named like a profile outside it, or two profiles of the set named
// alike, which only an owner's rename can cause, since a set whose items'
// own names clash was refused before this (checkProfileSetItemNames). Of two items that clash, the one refused at its name is the one
// whose name comes from the set, since renaming the item the owner renamed
// changes nothing; the later one when both do. Duplicates among the profiles
// outside the set are not the set's to judge.
func checkProfileSetNames(doc *profileSetDoc, plan *profileSetPlan, final []string) error {
	held := slices.Concat(slices.Collect(maps.Keys(plan.rowOf)), plan.create)
	slices.Sort(held)
	clash := func(i int, message string) error {
		return &ProfileSetFieldError{Location: fmt.Sprintf("set.selected[%d].name", i), Code: "name_conflict", Message: message}
	}
	fromSet := func(i int) bool { return sameProfileName(final[i], doc.Items[i].Name) }
	for n, i := range held {
		for _, local := range plan.localOnly {
			if sameProfileName(local.Name, final[i]) {
				return clash(i, "A profile on this server that is not part of the set already has this name; pair it or rename one.")
			}
		}
		for _, j := range held[:n] {
			if sameProfileName(final[i], final[j]) {
				at := i
				if !fromSet(i) && fromSet(j) {
					at = j
				}
				return clash(at, "The owner of this server gave another profile in the set this name; rename this one.")
			}
		}
	}
	return nil
}
