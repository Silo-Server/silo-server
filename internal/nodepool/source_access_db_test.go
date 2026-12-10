package nodepool

import (
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"testing"

	"github.com/Silo-Server/silo-server/internal/nodesource"
)

// source_access is stored configuration: a transcode node takes local or
// core, a change moves the admin revision and the pool generation, and a
// proxy can only hold local, which the store refuses before the database's
// check constraint would.
func TestSourceAccessIsTranscodeConfigurationDB(t *testing.T) {
	pool := nodeKeyTestPool(t)
	ctx := t.Context()
	repo, store := NewRepository(pool), NewAdminConfigurationStore(pool)
	accept := func(int64) error { return nil }

	node := createNodeKeyTestNode(t, store, repo, NodeTypeTranscode, nodeKeyTestURL("source-access"))
	if node.SourceAccess != SourceAccessLocal {
		t.Fatalf("new transcode node source_access = %q, want %q", node.SourceAccess, SourceAccessLocal)
	}
	versions := func() (revision, generation int64) {
		t.Helper()
		if err := pool.QueryRow(ctx, `SELECT admin_revision, (SELECT generation FROM stream_node_pool_generation WHERE singleton) FROM stream_nodes WHERE id = $1`, node.ID).Scan(&revision, &generation); err != nil {
			t.Fatal(err)
		}
		return revision, generation
	}
	revision, generation := versions()
	core := "CORE"
	updated, previous, err := store.Update(ctx, node.ID, UpdateNodeInput{SourceAccess: &core}, accept)
	if err != nil {
		t.Fatal(err)
	}
	if updated.SourceAccess != SourceAccessCore || previous.SourceAccess != SourceAccessLocal {
		t.Fatalf("update: now %q, before %q", updated.SourceAccess, previous.SourceAccess)
	}
	if r, g := versions(); r == revision || g == generation {
		t.Fatalf("source_access change moved revision %v and generation %v, want both", r != revision, g != generation)
	}
	revision, generation = versions()
	if _, _, err := store.Update(ctx, node.ID, UpdateNodeInput{SourceAccess: &core}, accept); err != nil {
		t.Fatal(err)
	}
	if r, g := versions(); r != revision || g != generation {
		t.Fatal("a no-change update moved the revision or the generation")
	}
	bogus := "nfs"
	if _, _, err := store.Update(ctx, node.ID, UpdateNodeInput{SourceAccess: &bogus}, accept); !errors.Is(err, ErrInvalidNodeInput) {
		t.Fatalf("unknown mode: %v, want ErrInvalidNodeInput", err)
	}

	// Path mappings are the same kind of configuration: stored normalized,
	// moved by a change, cleared by an empty list. A change drops the node's
	// last look at its mapped folders, which names them by position.
	revision, generation = versions()
	if _, err := pool.Exec(ctx, `UPDATE stream_nodes SET last_stats = '{"active_jobs": 0, "path_mappings": {"count": 1, "denied": [0]}}' WHERE id = $1`, node.ID); err != nil {
		t.Fatal(err)
	}
	mappings := []nodesource.PathMapping{{ServerPath: " /mnt/media/ ", NodePath: "/Volumes/media/"}}
	if updated, _, err = store.Update(ctx, node.ID, UpdateNodeInput{PathMappings: &mappings}, accept); err != nil {
		t.Fatal(err)
	}
	var folders, jobs *string
	if err := pool.QueryRow(ctx, `SELECT last_stats->>'path_mappings', last_stats->>'active_jobs' FROM stream_nodes WHERE id = $1`, node.ID).Scan(&folders, &jobs); err != nil || folders != nil || jobs == nil {
		t.Fatalf("after a mappings change last_stats path_mappings %v, active_jobs %v (%v); want only path_mappings dropped", folders, jobs, err)
	}
	if want := []nodesource.PathMapping{{ServerPath: "/mnt/media", NodePath: "/Volumes/media"}}; !slices.Equal(updated.PathMappings, want) {
		t.Fatalf("path mappings stored as %+v, want %+v", updated.PathMappings, want)
	}
	// Health names the folders by position in the list the node checked,
	// which its fingerprint names. The report is stored only for the row's
	// list, with the rest of the sample either way: not from a node that has
	// yet to read a change, nor from a check that read the row before one.
	reportFolders := func(read *Node, checked []nodesource.PathMapping) *string {
		t.Helper()
		hr := healthResponse{Build: json.RawMessage(`{"version":"test"}`), PathMappings: json.RawMessage(fmt.Sprintf(
			`{"count": %d, "denied": [0], "fingerprint": %q}`, len(checked), nodesource.PathMappingsFingerprint(checked)))}
		report := HealthReport{Healthy: true, LastStats: marshalLastStats(ctx, read, hr), PathMappingsFor: read.PathMappings}
		if err := repo.UpdateHealthReport(ctx, node.ID, node.URL, report); err != nil {
			t.Fatal(err)
		}
		var folders, build *string
		if err := pool.QueryRow(ctx, `SELECT last_stats->>'path_mappings', last_stats->>'build' FROM stream_nodes WHERE id = $1`, node.ID).Scan(&folders, &build); err != nil || build == nil {
			t.Fatalf("last_stats build %v (%v), want the sample stored", build, err)
		}
		return folders
	}
	other := []nodesource.PathMapping{{ServerPath: "/mnt/other", NodePath: "/Volumes/other"}}
	earlier := *updated
	earlier.PathMappings = other
	if reportFolders(updated, updated.PathMappings) == nil || reportFolders(updated, other) != nil || reportFolders(&earlier, other) != nil {
		t.Fatal("stored a folder report of another list than the row's, or dropped one of its own")
	}
	if r, g := versions(); r == revision || g == generation {
		t.Fatalf("path_mappings change moved revision %v and generation %v, want both", r != revision, g != generation)
	}
	if updated, _, err = store.Update(ctx, node.ID, UpdateNodeInput{PathMappings: &[]nodesource.PathMapping{}}, accept); err != nil || updated.PathMappings != nil {
		t.Fatalf("clearing path mappings: %+v, %v", updated.PathMappings, err)
	}

	created, err := store.Create(ctx, CreateNodeInput{Name: "source-access-core", Type: NodeTypeTranscode, URL: nodeKeyTestURL("source-access-core"), SourceAccess: SourceAccessCore})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = repo.Delete(ctx, created.ID) })
	if created.SourceAccess != SourceAccessCore {
		t.Fatalf("created with core, stored %q", created.SourceAccess)
	}

	proxy := createNodeKeyTestNode(t, store, repo, NodeTypeProxy, nodeKeyTestURL("source-access-proxy"))
	if _, _, err := store.Update(ctx, proxy.ID, UpdateNodeInput{SourceAccess: &core}, accept); !errors.Is(err, ErrInvalidNodeInput) {
		t.Fatalf("proxy set to core: %v, want ErrInvalidNodeInput", err)
	}
	local := SourceAccessLocal
	if _, _, err := store.Update(ctx, proxy.ID, UpdateNodeInput{SourceAccess: &local}, accept); err != nil {
		t.Fatalf("proxy set to local: %v", err)
	}
	if _, err := store.Create(ctx, CreateNodeInput{Name: "proxy-core", Type: NodeTypeProxy, URL: nodeKeyTestURL("proxy-core"), SourceAccess: SourceAccessCore}); !errors.Is(err, ErrInvalidNodeInput) {
		t.Fatalf("proxy created with core: %v, want ErrInvalidNodeInput", err)
	}
	if _, _, err := store.Update(ctx, proxy.ID, UpdateNodeInput{PathMappings: &mappings}, accept); !errors.Is(err, ErrInvalidNodeInput) {
		t.Fatalf("proxy given path mappings: %v, want ErrInvalidNodeInput", err)
	}
	// The constraints hold without the store's checks.
	if _, err := pool.Exec(ctx, `UPDATE stream_nodes SET source_access = 'core' WHERE id = $1`, proxy.ID); err == nil {
		t.Fatal("the database let a proxy read sources through the core")
	}
	if _, err := pool.Exec(ctx, `UPDATE stream_nodes SET path_mappings = '[{"server_path":"/a","node_path":"/b"}]' WHERE id = $1`, proxy.ID); err == nil {
		t.Fatal("the database let a proxy hold path mappings")
	}
}
