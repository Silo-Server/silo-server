package epg

import (
	"context"
	"errors"
	"io"
	"testing"
	"time"

	"github.com/Silo-Server/silo-server/internal/livetv"
)

// shutdownReader ends the refresh's context the way a server shutting down
// does: when the document is opened, or at its first read.
type shutdownReader struct {
	inner  GuideReader
	cancel context.CancelFunc
	atOpen bool
}

func (c shutdownReader) Open(ctx context.Context, cfg livetv.GuideSourceConfig) (io.ReadCloser, error) {
	if c.atOpen {
		c.cancel()
		// What a fetch whose request was canceled answers.
		return nil, livetv.ErrUpstreamUnavailable
	}
	body, err := c.inner.Open(ctx, cfg)
	if err != nil {
		return nil, err
	}
	return &cancelOnRead{ReadCloser: body, cancel: c.cancel}, nil
}

type cancelOnRead struct {
	io.ReadCloser
	cancel context.CancelFunc
}

func (c *cancelOnRead) Read(b []byte) (int, error) {
	c.cancel()
	return c.ReadCloser.Read(b)
}

// TestARefreshEndedByShutdownRecordsNothingDB ends a refresh of a healthy
// source mid-open and mid-parse, as a server shutting down does: the
// refresh answers the cancellation, and the source keeps its status and
// its last refresh time, so its schedule is as it was.
func TestARefreshEndedByShutdownRecordsNothingDB(t *testing.T) {
	f := newGuideFixture(t)
	hour := f.now.Truncate(time.Hour)
	f.channel("Healthy", "healthy.example")
	f.writeDoc("guide.xml", guideDoc(hour, "+0000", map[string][]string{"healthy.example": {"Healthy"}}))
	source := f.guideSource("healthy", "guide.xml")
	if _, err := f.refresher().Refresh(context.Background(), source.ID, false); err != nil {
		t.Fatal(err)
	}
	before, _ := f.store.GetGuideSource(context.Background(), source.ID)
	for name, atOpen := range map[string]bool{"mid-open": true, "mid-parse": false} {
		ctx, cancel := context.WithCancel(context.Background())
		refresher := f.refresher()
		refresher.Reader = shutdownReader{inner: refresher.Reader, cancel: cancel, atOpen: atOpen}
		_, err := refresher.Refresh(ctx, source.ID, false)
		cancel()
		if !errors.Is(err, context.Canceled) {
			t.Errorf("%s: %v; want the cancellation", name, err)
		}
		after, _ := f.store.GetGuideSource(context.Background(), source.ID)
		if after.Status != before.Status || after.StatusCode != before.StatusCode || !after.LastRefreshAt.Equal(*before.LastRefreshAt) {
			t.Errorf("%s: recorded %s %q at %v; want %s as at %v", name, after.Status, after.StatusCode, after.LastRefreshAt, before.Status, before.LastRefreshAt)
		}
	}
}
