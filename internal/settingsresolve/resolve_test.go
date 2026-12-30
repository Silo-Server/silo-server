package settingsresolve

import (
	"context"
	"encoding/json"
	"testing"

	"github.com/Silo-Server/silo-server/internal/settingscontract"
	"github.com/Silo-Server/silo-server/internal/userstore"
)

// fakeStore records the query it was asked and replays fixed rows, so a test
// can assert both the answer and that only one read produced it.
type fakeStore struct {
	rows    []userstore.SettingValue
	queries []userstore.SettingResolutionQuery
	err     error
}

func (f *fakeStore) ListSettingValuesForResolution(
	_ context.Context, query userstore.SettingResolutionQuery,
) ([]userstore.SettingValue, error) {
	f.queries = append(f.queries, query)
	if f.err != nil {
		return nil, f.err
	}
	return f.rows, nil
}

func row(key string, scope settingscontract.Scope, value string, id userstore.SettingIdentity) userstore.SettingValue {
	id.Key = key
	id.Scope = scope
	return userstore.SettingValue{SettingIdentity: id, Value: json.RawMessage(value)}
}

func mustContract(t *testing.T) *settingscontract.Manifest {
	t.Helper()
	manifest, err := settingscontract.Load()
	if err != nil {
		t.Fatalf("loading contract: %v", err)
	}
	return manifest
}

func TestResolveContextsIssuesOneReadAndRanksEachContext(t *testing.T) {
	const key = "playback.subtitle_language"
	store := &fakeStore{rows: []userstore.SettingValue{
		row(key, settingscontract.ScopeProfile, `"en"`,
			userstore.SettingIdentity{ProfileID: "p1"}),
		row(key, settingscontract.ScopeProfileSeries, `"ja"`,
			userstore.SettingIdentity{ProfileID: "p1", SeriesID: "s1"}),
		row(key, settingscontract.ScopeProfileSeries, `"de"`,
			userstore.SettingIdentity{ProfileID: "p1", SeriesID: "s2"}),
	}}
	contexts := []Context{
		{ProfileID: "p1", DeviceID: "d1", LibraryIDs: []int{7}, SeriesIDs: []string{"s1"}},
		{ProfileID: "p1", DeviceID: "d1", LibraryIDs: []int{7}, SeriesIDs: []string{"s2"}},
	}

	got, err := New(mustContract(t)).ResolveContexts(
		context.Background(), store, contexts, []string{key}, nil,
	)
	if err != nil {
		t.Fatalf("ResolveContexts: %v", err)
	}
	if len(store.queries) != 1 {
		t.Fatalf("issued %d candidate reads, want 1", len(store.queries))
	}
	query := store.queries[0].Normalized()
	if len(query.SeriesIDs) != 2 || query.SeriesIDs[0] != "s1" || query.SeriesIDs[1] != "s2" {
		t.Fatalf("query series ids = %#v, want both contexts", query.SeriesIDs)
	}
	if len(got) != 2 || len(got[0]) != 1 || len(got[1]) != 1 {
		t.Fatalf("resolved shape = %#v", got)
	}
	if string(got[0][0].Value) != `"ja"` || string(got[1][0].Value) != `"de"` {
		t.Errorf("per-context values = %s, %s; want ja, de", got[0][0].Value, got[1][0].Value)
	}
}

// The production store must satisfy the narrow read interface declared here.
// The package takes an interface rather than the concrete store so tests can
// fake it, which is exactly the seam that lets an incompatible signature go
// unnoticed until a caller wires the two together.
var _ Store = (userstore.UserStore)(nil)
