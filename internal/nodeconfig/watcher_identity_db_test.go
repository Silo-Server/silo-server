package nodeconfig

import (
	"context"
	"os"
	"strconv"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/Silo-Server/silo-server/internal/nodepool"
)

// A proxy takes only a proxy's row for its own. Its URL can equal a transcode
// node's and its name defaults to "proxy", so without the type it could
// resolve a transcode node's row, serve under that node's id and read that
// node's key as its own. A process in another mode matches as before.
func TestProxyWatcherTakesOnlyAProxyRowDB(t *testing.T) {
	dsn := os.Getenv("SILO_TEST_DATABASE_URL")
	if dsn == "" {
		t.Skip("SILO_TEST_DATABASE_URL is not set")
	}
	ctx := t.Context()
	pool, err := pgxpool.New(ctx, dsn)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(pool.Close)
	repo := nodepool.NewRepository(pool)
	suffix := strconv.FormatInt(time.Now().UnixNano(), 36)
	name, sharedURL := "identity-"+suffix, "http://identity-shared-"+suffix
	create := func(nodeType, nodeURL string) *nodepool.Node {
		t.Helper()
		node, err := repo.Create(ctx, nodepool.CreateNodeInput{Name: name, Type: nodeType, URL: nodeURL})
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = repo.Delete(context.Background(), node.ID) })
		return node
	}
	transcode := create(nodepool.NodeTypeTranscode, sharedURL)
	resolve := func(mode string) (int, bool) {
		t.Helper()
		w := NewWatcher(pool, nil, nil, BootstrapOverrides{Mode: mode, NodeURL: sharedURL, NodeName: name})
		if _, _, err := w.queryNodeHWOverrides(ctx, sharedURL, name); err != nil {
			t.Fatal(err)
		}
		return w.NodeRowID()
	}

	if id, ok := resolve(modeProxy); ok {
		t.Fatalf("a proxy resolved row %d, the transcode node at its URL and name, as its own", id)
	}
	if id, ok := resolve(""); !ok || id != transcode.ID {
		t.Fatalf("a process that is not a proxy resolved row %d (%v), want the row at its URL, %d", id, ok, transcode.ID)
	}

	// The proxy's own row, registered under another URL: the name finds it,
	// although the transcode node carries the same name.
	proxyRow := create(nodepool.NodeTypeProxy, "http://identity-proxy-"+suffix)
	if id, ok := resolve(modeProxy); !ok || id != proxyRow.ID {
		t.Fatalf("a proxy resolved row %d (%v), want its own row %d", id, ok, proxyRow.ID)
	}
}
