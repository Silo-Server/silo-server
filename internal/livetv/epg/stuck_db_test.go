package epg

import (
	"context"
	"errors"
	"io"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Silo-Server/silo-server/internal/livetv"
)

// hungMount opens bodies whose reads never return until it is let go, and
// whose Close does not end them: a file on a mount that hangs.
type hungMount struct {
	opens   atomic.Int32
	release chan struct{}
	ended   chan struct{}
}

func (h *hungMount) Open(context.Context, livetv.GuideSourceConfig) (io.ReadCloser, error) {
	h.opens.Add(1)
	return hungBody{h}, nil
}

type hungBody struct{ mount *hungMount }

func (b hungBody) Read([]byte) (int, error) {
	<-b.mount.release
	b.mount.ended <- struct{}{}
	return 0, io.EOF
}

func (hungBody) Close() error { return nil }

// TestAStuckReadHoldsItsSourcesNextRefreshDB times out a refresh whose read
// never returns: the next refresh of that source is refused without
// opening the document again, so one stuck read a source is the most that
// can be outstanding, and once that read returns the source is read again.
func TestAStuckReadHoldsItsSourcesNextRefreshDB(t *testing.T) {
	f := newGuideFixture(t)
	ctx := context.Background()
	source := f.guideSource("hung", "guide.xml")
	mount := &hungMount{release: make(chan struct{}), ended: make(chan struct{}, 1)}
	refresher := f.refresher()
	refresher.Reader = mount
	refresher.Parser = &Parser{Limits: Limits{ParseTime: 20 * time.Millisecond}}
	for range 3 {
		_, err := refresher.Refresh(ctx, source.ID, false)
		if failure, ok := errors.AsType[*livetv.RefreshError](err); !ok || failure.Code != livetv.FailureUnreachable {
			t.Fatalf("a refresh of a source whose read is stuck: %v; want unreachable", err)
		}
	}
	if n := mount.opens.Load(); n != 1 {
		t.Errorf("the document was opened %d times while its first read was stuck; want once", n)
	}
	close(mount.release)
	<-mount.ended
	_, _ = refresher.Refresh(ctx, source.ID, false)
	if n := mount.opens.Load(); n != 2 {
		t.Errorf("opened %d times after the stuck read returned; want it read again", n)
	}
}
