package nodesource

import (
	"context"
	"errors"
	"log/slog"
	"net/http"
	"os"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/Silo-Server/silo-server/internal/fspath"
)

// fakeCore answers open calls from a queue of outcomes; once the queue is
// empty it repeats the approved source.
type fakeCore struct {
	mu       sync.Mutex
	answer   OpenResponse
	outcomes []func() (*OpenResponse, error)
	calls    int
}

func (c *fakeCore) open(context.Context, string) (*OpenResponse, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.calls++
	if len(c.outcomes) > 0 {
		next := c.outcomes[0]
		c.outcomes = c.outcomes[1:]
		return next()
	}
	answer := c.answer
	return &answer, nil
}

func (c *fakeCore) then(outcomes ...func() (*OpenResponse, error)) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.outcomes = append(c.outcomes, outcomes...)
}

func (c *fakeCore) callCount() int {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.calls
}

func refuse(status int) func() (*OpenResponse, error) {
	return func() (*OpenResponse, error) { return nil, &StatusError{Op: "open", Status: status} }
}

func unreachable() (*OpenResponse, error) { return nil, errors.New("connection refused") }

// approvedCore is a core that approves the file at path as it is now.
func approvedCore(t *testing.T, path string) *fakeCore {
	t.Helper()
	info, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	revision := Revision{Kind: KindFile, ID: 42, Size: info.Size(), ModTimeUnixNano: info.ModTime().UnixNano()}
	return &fakeCore{answer: OpenResponse{Grant: "renewed", Path: path, Size: revision.Size, ModTimeUnixNano: revision.ModTimeUnixNano, ETag: revision.ETag()}}
}

func quietOpener(open OpenFunc) *Opener {
	return NewOpener(open, slog.New(slog.DiscardHandler))
}

// A node whose mount shows a file of another size, or none, refuses the job
// with an error naming both sides.
func TestOpenerRefusesAMountMismatch(t *testing.T) {
	path := writeSource(t, "movie.mkv", "movie")
	core := approvedCore(t, path)
	core.answer.Size++
	_, err := quietOpener(core.open).Open(t.Context(), "dispatched")
	mismatch, ok := errors.AsType[*MountMismatchError](err)
	if !ok || !errors.Is(err, ErrMountMismatch) || mismatch.CoreSize != 6 || mismatch.NodeSize != 5 {
		t.Fatalf("open = %v, want a mount mismatch of 6 against 5 bytes", err)
	}

	core = approvedCore(t, path)
	core.answer.Path = path + ".missing"
	if _, err := quietOpener(core.open).Open(t.Context(), "dispatched"); !errors.Is(err, ErrMountMismatch) || !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("missing on the node: %v", err)
	}
}

// A mount that does not answer, as a hung one or one macOS is asking someone
// about, says nothing about the file: an open that waits out
// localCheckTimeout, or one that earlier opens leave no room for, refuses the
// job as ErrMountUnresponsive, never as a mount mismatch, which a core holds
// against the file. The file opens once the mount answers.
func TestOpenerRefusesAMountThatDoesNotAnswerAsUnresponsive(t *testing.T) {
	movie := writeSource(t, "movie.mkv", "movie")
	synctest.Test(t, func(t *testing.T) {
		opener := quietOpener(func(_ context.Context, grant string) (*OpenResponse, error) {
			// The grant names the file the core approves.
			return &OpenResponse{Grant: "renewed", Path: grant, Size: 5, ETag: "etag-" + grant}, nil
		})
		defer func() { _ = opener.Close() }()
		statOpen := opener.statOpen
		answering := false
		opener.statOpen = func(ctx context.Context, name string) (os.FileInfo, error) {
			switch {
			case answering:
				return statOpen(ctx, name)
			case name == "/hung.mkv":
				<-ctx.Done()
				return nil, ctx.Err()
			default:
				return nil, fspath.ErrOpensBusy
			}
		}
		for _, grant := range []string{"/hung.mkv", movie} {
			_, err := opener.Open(t.Context(), grant)
			if !errors.Is(err, ErrMountUnresponsive) || errors.Is(err, ErrMountMismatch) {
				t.Fatalf("open of %s = %v, want ErrMountUnresponsive and no mount mismatch", grant, err)
			}
		}

		answering = true
		source, err := opener.Open(t.Context(), movie)
		if err != nil {
			t.Fatalf("open once the mount answers: %v", err)
		}
		_ = source.Close()
	})
}

// Renewal survives a core outage shorter than the grant's life and ends the
// input on the core's lasting refusal.
func TestOpenerRenewal(t *testing.T) {
	path := writeSource(t, "movie.mkv", "movie")
	synctest.Test(t, func(t *testing.T) {
		core := approvedCore(t, path)
		opener := quietOpener(core.open)
		defer func() { _ = opener.Close() }()
		source, err := opener.Open(t.Context(), "dispatched")
		if err != nil {
			t.Fatal(err)
		}

		// The core is unreachable for a few retries at the first renewal,
		// then answers.
		core.then(unreachable, unreachable, unreachable)
		time.Sleep(RenewInterval + 10*time.Second) //nolint:forbidigo // synctest: advances the bubble's fake clock
		synctest.Wait()
		if source.Err() != nil || core.callCount() != 5 {
			t.Fatalf("after a short outage: err %v, %d open calls, want 5", source.Err(), core.callCount())
		}

		// At the next renewal the core says the file is gone.
		core.then(refuse(http.StatusGone))
		time.Sleep(RenewInterval) //nolint:forbidigo // synctest: advances the bubble's fake clock
		synctest.Wait()
		if refusal, ok := errors.AsType[*StatusError](source.Err()); !ok || refusal.Status != http.StatusGone || source.Context().Err() == nil {
			t.Fatalf("after a refusal: %v", source.Err())
		}
	})
}
