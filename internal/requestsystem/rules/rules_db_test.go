package rules_test

import (
	"errors"
	"os"
	"slices"
	"strconv"
	"sync"
	"testing"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"

	contract "github.com/Silo-Server/silo-plugin-sdk/pkg/pluginsdk/requestsystem"

	"github.com/Silo-Server/silo-server/internal/requests/conditions"
	"github.com/Silo-Server/silo-server/internal/requestsystem"
	"github.com/Silo-Server/silo-server/internal/requestsystem/rules"
)

func newStore(t *testing.T) (*rules.Store, requestsystem.Owner) {
	t.Helper()
	dsn := os.Getenv("SILO_TEST_DATABASE_URL")
	if dsn == "" {
		t.Skip("SILO_TEST_DATABASE_URL is not set")
	}
	pool, err := pgxpool.New(t.Context(), dsn)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(pool.Close)
	return rules.NewStore(pool), requestsystem.Owner{PluginID: "test." + uuid.NewString(), CapabilityID: "requests"}
}

func names(t *testing.T, store *rules.Store, owner requestsystem.Owner, mediaType string) (out []string) {
	t.Helper()
	all, err := store.List(t.Context(), owner, mediaType)
	if err != nil {
		t.Fatal(err)
	}
	for _, rule := range all {
		out = append(out, rule.Name)
	}
	return out
}

// Rules keep their order, one administrator's change does not undo another's,
// and a plugin reaches only its own.
func TestRulesDB(t *testing.T) {
	store, owner := newStore(t)
	ctx := t.Context()
	add := func(mediaType, name string) *rules.Rule {
		t.Helper()
		rule, err := store.Create(ctx, owner, rules.Rule{
			MediaType: mediaType, Name: name, Enabled: true, Conditions: conditions.Conditions{Anime: new(true), GenreIDs: []int{16}},
			Values: map[string]any{"server": "a", "tags": []any{"1"}, "skip": false},
		})
		if err != nil {
			t.Fatal(err)
		}
		return rule
	}
	first, second, third, series := add("movie", "first"), add("movie", "second"), add("movie", "third"), add("series", "series")
	got, err := store.Get(ctx, owner, first.ID)
	if err != nil || !*got.Conditions.Anime || got.Conditions.GenreIDs[0] != 16 || got.Values["server"] != "a" || got.Values["skip"] != false || got.Revision != first.Revision {
		t.Fatalf("read %+v, %v", got, err)
	}

	if err := store.Reorder(ctx, owner, "movie", []string{second.ID, first.ID, third.ID}); err != nil {
		t.Fatal(err)
	}
	if got := names(t, store, owner, ""); !slices.Equal(got, []string{"second", "first", "third", "series"}) {
		t.Errorf("in order: %v", got)
	}
	for _, wrong := range [][]string{{first.ID, second.ID}, {first.ID, first.ID, third.ID}, {first.ID, second.ID, series.ID}} {
		if err := store.Reorder(ctx, owner, "movie", wrong); !errors.Is(err, rules.ErrOrder) {
			t.Errorf("order %v = %v", wrong, err)
		}
	}

	third.Name = "renamed" // it kept its place, so its editor can save
	renamed, err := store.Update(ctx, owner, *third, third.Revision)
	if err != nil || renamed.Name != "renamed" || renamed.Revision == third.Revision {
		t.Fatalf("update = %+v, %v", renamed, err)
	}
	if _, err := store.Update(ctx, owner, *third, third.Revision); !errors.Is(err, rules.ErrStale) {
		t.Errorf("update from an older revision = %v", err)
	}
	if err := store.Delete(ctx, owner, third.ID, third.Revision); !errors.Is(err, rules.ErrStale) {
		t.Errorf("delete from an older revision = %v", err)
	}
	other := requestsystem.Owner{PluginID: owner.PluginID, CapabilityID: "other"}
	if err := store.Delete(ctx, other, third.ID, rules.AnyRevision); !errors.Is(err, rules.ErrNotFound) {
		t.Errorf("delete by another plugin = %v", err)
	}
	if _, err := store.Update(ctx, other, *third, rules.AnyRevision); !errors.Is(err, rules.ErrNotFound) {
		t.Errorf("update by another plugin = %v", err)
	}
	if err := store.Delete(ctx, owner, third.ID, renamed.Revision); err != nil {
		t.Error(err)
	}
	if got := names(t, store, owner, "movie"); !slices.Equal(got, []string{"second", "first"}) {
		t.Errorf("after the delete: %v", got)
	}
}

// Rules added at once each get a place of their own, up to the limit.
func TestRulesAddedAtOnceDB(t *testing.T) {
	store, owner := newStore(t)
	var all sync.WaitGroup
	added := make([]error, contract.MaxRules+5)
	for i := range added {
		all.Go(func() {
			_, added[i] = store.Create(t.Context(), owner, rules.Rule{MediaType: "movie", Name: strconv.Itoa(i), Values: map[string]any{}})
		})
	}
	all.Wait()
	refused := 0
	for _, err := range added {
		if errors.Is(err, rules.ErrTooMany) {
			refused++
		} else if err != nil {
			t.Fatal(err)
		}
	}
	if got := len(names(t, store, owner, "movie")); got != contract.MaxRules || refused != 5 {
		t.Errorf("%d rules, %d refused", got, refused)
	}
}
