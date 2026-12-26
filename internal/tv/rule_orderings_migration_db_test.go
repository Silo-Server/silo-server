package tv

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"slices"
	"strings"
	"testing"

	"github.com/Silo-Server/silo-server/internal/catalog"
)

// rolledBackChannel is a channel's rule before a roll back and what the roll
// back leaves of it: the selector, or "" for no rule, and the order.
type rolledBackChannel struct {
	selector, ordering string
	left, leftOrdering string
}

// rolledBackChannels are rules of every kind a roll back meets.
func rolledBackChannels(t *testing.T, f *contentFixture) map[string]rolledBackChannel {
	t.Helper()
	manual := f.collection(t, "manual", "manual", "drama-85")
	smart := f.collection(t, "smart", "smart")
	show := f.prefix + "show-drama"
	stored := func(content Content) string {
		normal, err := NormalizeContent(content)
		if err != nil {
			t.Fatal(err)
		}
		return string(MarshalContent(normal))
	}
	genres := func(match string, names ...string) *catalog.QueryDefinition {
		group := catalog.QueryGroup{Match: match}
		for _, name := range names {
			group.Rules = append(group.Rules, catalog.QueryRule{Field: "genre", Op: "is", Value: name})
		}
		return &catalog.QueryDefinition{LibraryIDs: []int{f.folderID}, Groups: []catalog.QueryGroup{group}}
	}
	both := fmt.Sprintf(`{"genres": ["Drama", "Comedy"], "series_id": %q, "library_ids": [%d], "library_collection_id": %q}`, show, f.folderID, manual)
	return map[string]rolledBackChannel{
		"a selector":            {f.selector, "shuffle", f.selector, "shuffle"},
		"a selector, new order": {f.selector, "newest_first", f.selector, "aired"},
		"what a selector says": {stored(Content{Sources: ContentSources{Match: "all", SeriesIDs: []string{show}, LibraryCollectionIDs: []string{manual}},
			Filter: genres("any", "Drama", "Comedy")}), "shuffle_shows", both, "shuffle"},
		"one series":         {stored(Content{Sources: ContentSources{SeriesIDs: []string{show}}}), "oldest_first", fmt.Sprintf(`{"series_id": %q}`, show), "aired"},
		"an exclusion":       {stored(Content{Filter: filterOf(ScopeBoth, catalog.QueryRule{Field: "genre", Op: "is_not", Value: "Horror"})}), "added", "", ""},
		"genres, all":        {stored(Content{Filter: genres("all", "Drama", "Comedy")}), "shuffle", "", ""},
		"movies only":        {stored(Content{Sources: ContentSources{LibraryCollectionIDs: []string{manual}}, Filter: &catalog.QueryDefinition{MediaScope: ScopeMovies}}), "shuffle", "", ""},
		"a smart collection": {stored(Content{Sources: ContentSources{LibraryCollectionIDs: []string{smart}}}), "shuffle", "", ""},
		"two sources, any":   {stored(Content{Sources: ContentSources{SeriesIDs: []string{show}, LibraryCollectionIDs: []string{manual}}}), "shuffle", "", ""},
		"edited meanwhile":   {stored(Content{Sources: ContentSources{SeriesIDs: []string{show}}}), "shuffle", fmt.Sprintf(`{"series_id": %q}`, show), "shuffle"},
		"given a rule since": {stored(Content{Filter: genres("all", "Drama", "Comedy")}), "collection_order", "", ""},
	}
}

// TestRuleOrderingsMigrationRoundTripDB runs the migration's own Down and Up
// statements, in a transaction it rolls back, over channels of every kind,
// and pins what a roll back leaves and what coming back up restores:
//
//   - after Down every rule left is one the older server reads (a selector
//     of its four members, an order of its three), a rule it could not have
//     read is gone, and a rule that was a selector all along is untouched;
//   - after Up every rule is back as it was, order included, except where an
//     administrator changed the channel's rule on the older server.
func TestRuleOrderingsMigrationRoundTripDB(t *testing.T) {
	f := newContentFixture(t)
	ctx := context.Background()
	raw, err := os.ReadFile("../../migrations/sql/20261205184749_add_tv_rule_orderings.sql")
	if err != nil {
		t.Fatal(err)
	}
	up, down, ok := strings.Cut(string(raw), "-- +goose Down")
	if !ok {
		t.Fatal("the migration has no Down section")
	}
	channels := rolledBackChannels(t, f)
	ids := map[string]string{}
	for name, c := range channels {
		ids[name] = f.addChannel(t, name, false, c.selector)
		f.exec(t, `UPDATE tv_virtual_rules SET ordering = $2, seed = 41 WHERE channel_id = $1`, ids[name], c.ordering)
	}

	tx, err := f.pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = tx.Rollback(ctx) }()
	run := func(name, statements string) {
		t.Helper()
		if _, err := tx.Conn().PgConn().Exec(ctx, statements).ReadAll(); err != nil {
			t.Fatalf("%s: %v", name, err)
		}
	}
	type rule struct {
		selector, ordering string
		seed               int64
		found              bool
	}
	read := func(name string) rule {
		t.Helper()
		var r rule
		err := tx.QueryRow(ctx, `SELECT selector::text, ordering, seed FROM tv_virtual_rules WHERE channel_id = $1`, ids[name]).Scan(&r.selector, &r.ordering, &r.seed)
		r.found = err == nil
		return r
	}
	same := func(a, b string) bool {
		var x, y any
		return json.Unmarshal([]byte(a), &x) == nil && json.Unmarshal([]byte(b), &y) == nil && fmt.Sprint(x) == fmt.Sprint(y)
	}

	run("Down", down)
	for name, c := range channels {
		got := read(name)
		if c.left == "" {
			if got.found {
				t.Errorf("after Down, %s still has the rule %s; the older server cannot read it", name, got.selector)
			}
			continue
		}
		if !got.found || !same(got.selector, c.left) || got.ordering != c.leftOrdering {
			t.Errorf("after Down, %s has %+v; want the selector %s in the order %s", name, got, c.left, c.leftOrdering)
		}
		// Only the four members the older server reads.
		var members map[string]json.RawMessage
		_ = json.Unmarshal([]byte(got.selector), &members)
		for member := range members {
			if !slices.Contains([]string{"library_ids", "genres", "series_id", "library_collection_id"}, member) {
				t.Errorf("after Down, %s has a rule with the member %q", name, member)
			}
		}
	}
	// On the older server an administrator edits one channel's rule and
	// gives another, left without one, a new rule.
	if _, err := tx.Exec(ctx, `UPDATE tv_virtual_rules SET selector = '{"genres": ["News"]}' WHERE channel_id = $1`, ids["edited meanwhile"]); err != nil {
		t.Fatal(err)
	}
	if _, err := tx.Exec(ctx, `INSERT INTO tv_virtual_rules (channel_id, selector, ordering, seed, anchor_at) VALUES ($1, '{"genres": ["News"]}', 'added', 1, now())`, ids["given a rule since"]); err != nil {
		t.Fatal(err)
	}

	run("Up", up)
	for name, c := range channels {
		got := read(name)
		switch name {
		case "edited meanwhile", "given a rule since":
			if !got.found || !same(got.selector, `{"genres": ["News"]}`) {
				t.Errorf("after Up, %s has %+v; want the rule its administrator gave it on the older server", name, got)
			}
		default:
			if !got.found || !same(got.selector, c.selector) || got.ordering != c.ordering || got.seed != 41 {
				t.Errorf("after Up, %s has %+v; want its rule back: %s in the order %s, seed 41", name, got, c.selector, c.ordering)
			}
		}
	}
	var kept bool
	if err := tx.QueryRow(ctx, `SELECT to_regclass('tv_virtual_rules_rolled_back') IS NOT NULL`).Scan(&kept); err != nil || kept {
		t.Errorf("after Up the table of set-aside rules is still there (%t, %v)", kept, err)
	}
}
