package userstore

// BookState maps the IDs whose favorite, watchlist entry, Not Interested mark
// and collection membership another item keeps to that item: an edition to its
// book, and an ID a book no longer has to the one it has now. IDs that keep
// their own state are left out.
type BookState map[string]string

// Of returns the item that keeps the state of id.
func (b BookState) Of(id string) string {
	if stateID, ok := b[id]; ok {
		return stateID
	}
	return id
}

// All maps ids and drops repeats, keeping the first of each: two editions of
// one book are one entry.
func (b BookState) All(ids []string) []string {
	if len(b) == 0 {
		return ids
	}
	out := make([]string, 0, len(ids))
	seen := make(map[string]struct{}, len(ids))
	for _, id := range ids {
		id = b.Of(id)
		if _, dup := seen[id]; !dup {
			seen[id] = struct{}{}
			out = append(out, id)
		}
	}
	return out
}

// Named returns the IDs of requested whose state is on one of the items in
// changed, so a caller hears about the IDs it used.
func (b BookState) Named(requested, changed []string) []string {
	if len(b) == 0 {
		return changed
	}
	in := make(map[string]struct{}, len(changed))
	for _, id := range changed {
		in[id] = struct{}{}
	}
	var out []string
	for _, id := range requested {
		if _, ok := in[b.Of(id)]; ok {
			out = append(out, id)
		}
	}
	return out
}
