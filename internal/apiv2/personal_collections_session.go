package apiv2

import "context"

// collectionWritesForSession makes each member that offers a collection
// write, or the profile's own MDBList lists, describe the session asking:
// false, or no import source, for a session to which every operation the
// member governs is refused (capabilityMembers). A person's own session
// reads the server's answer.
func (reg *Registry) collectionWritesForSession(ctx context.Context, c *CollectionCapabilities) {
	permitted := func(member string) bool { return reg.memberPermitted(ctx, "getCollectionCapabilities "+member) }
	c.Imports = c.Imports && permitted("imports")
	if !permitted("import_sources") {
		c.ImportSources = []string{}
	}
	c.SyncScheduleEditable = c.SyncScheduleEditable && permitted("sync_schedule_editable")
	c.ItemReorder = c.ItemReorder && permitted("item_reorder")
	c.ItemsBatch = c.ItemsBatch && permitted("items_batch")
	if !permitted("max_items_per_patch") {
		c.MaxItemsPerPatch = 0
	}
	c.CreateDescription = c.CreateDescription && permitted("create_description")
	c.Artwork = c.Artwork && permitted("artwork")
	c.CollectionSortPreferences = c.CollectionSortPreferences && permitted("collection_sort_preferences")
	c.MDBListAccountLists = c.MDBListAccountLists && permitted("mdblist_account_lists")
	c.MDBListConnectable = c.MDBListConnectable && permitted("mdblist_account_lists_connectable")
	if !permitted("sort_preference_kinds") {
		c.SortPreferenceKinds = []string{}
	}
}
