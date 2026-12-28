package worker

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"regexp"
	"strconv"
	"syscall"
	"time"

	"github.com/Silo-Server/silo-server/internal/livetv"
	"github.com/Silo-Server/silo-server/internal/nodeauth"
	"github.com/Silo-Server/silo-server/internal/nodepool"
	"github.com/Silo-Server/silo-server/internal/transcodeproxy"
)

var validID = regexp.MustCompile("^[a-zA-Z0-9_-]{1,128}$")

// Failures of a call to a worker that say more than livetv.ErrNotAvailable,
// which they are to everybody else.
var (
	// errNotNext is a batch the worker did not wait for: it has one of that
	// number already.
	errNotNext = fmt.Errorf("%w: the worker expects another batch", livetv.ErrNotAvailable)
	// errWorkerGone is a worker nothing answers for at its address. Its jobs
	// went with it.
	errWorkerGone = fmt.Errorf("%w: the worker is gone", livetv.ErrNotAvailable)
)

type endpoint struct {
	url   string
	keys  nodeauth.Keyring
	nodes *nodepool.Planner
}

func (e endpoint) do(ctx context.Context, method, path string, body []byte, offset int64) (*http.Response, error) {
	req, err := http.NewRequestWithContext(ctx, method, nodepool.NodeEndpoint(e.url, path), bytes.NewReader(body))
	if err != nil {
		return nil, livetv.ErrNotAvailable
	}
	if method == http.MethodPost {
		content := "application/octet-stream"
		if path == "/live/start" {
			content = "application/json"
		}
		req.Header.Set("Content-Type", content)
	}
	if offset > 0 {
		req.Header.Set("Range", fmt.Sprintf("bytes=%d-", offset))
	}
	if err = nodeauth.SignTranscode(req, e.url, e.keys); err != nil {
		return nil, livetv.ErrNotAvailable
	}
	resp, err := transcodeproxy.DoNode(transcodeproxy.NodeClient(), req, e.url, "live_tv")
	if err != nil {
		nodepool.ReportConnectFailure(e.nodes, e.url, err)
		if errors.Is(err, syscall.ECONNREFUSED) {
			return nil, errWorkerGone
		}
		return nil, livetv.ErrNotAvailable
	}
	if resp.StatusCode == http.StatusOK || resp.StatusCode == http.StatusPartialContent || resp.StatusCode == http.StatusNoContent {
		return resp, nil
	}
	defer func() { _ = resp.Body.Close() }()
	if nodepool.RefusedAtCapacity(resp) {
		nodepool.ReportAtCapacity(e.nodes, e.url)
	}
	switch resp.StatusCode {
	case http.StatusGone:
		return nil, livetv.ErrEpochRetired
	case http.StatusNotFound:
		return nil, livetv.ErrNotFound
	case http.StatusConflict:
		return nil, errNotNext
	default:
		return nil, livetv.ErrNotAvailable
	}
}

func (e endpoint) json(ctx context.Context, method, path string, body []byte, out any) error {
	resp, err := e.do(ctx, method, path, body, 0)
	if err != nil {
		return err
	}
	defer func() { _ = resp.Body.Close() }()
	if out == nil {
		return nil
	}
	if resp.StatusCode != http.StatusOK || json.NewDecoder(io.LimitReader(resp.Body, 2<<20)).Decode(out) != nil {
		return livetv.ErrNotAvailable
	}
	return nil
}

func (r *remote) Playlist(ctx context.Context, epoch int64, window time.Duration) (livetv.Playlist, error) {
	ctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	var list livetv.Playlist
	err := r.link.json(ctx, http.MethodGet, fmt.Sprintf("%s/playlist?epoch=%d&window=%d", r.path, epoch, window), nil, &list)
	return list, err
}

// ServeContent seeks to the end to determine size and then back to the
// beginning. Keep the original response open across those seeks. Only an
// actual disjoint read needs another request. Never buffer a segment per viewer.
type segment struct {
	link              endpoint
	path              string
	body              io.ReadCloser
	size, pos, offset int64
	ctx               context.Context //nolint:containedctx // the segment lease ends with the viewer request or Close
	cancel            context.CancelFunc
}

func (r *remote) OpenSegment(ctx context.Context, epoch int64, name string) (livetv.Segment, error) {
	ctx, cancel := context.WithTimeout(ctx, 45*time.Second)
	path := fmt.Sprintf("%s/segment?epoch=%d&name=%s", r.path, epoch, url.QueryEscape(name))
	resp, err := r.link.do(ctx, http.MethodGet, path, nil, 0)
	if err != nil {
		cancel()
		return livetv.Segment{}, err
	}
	if resp.StatusCode != http.StatusOK || resp.ContentLength <= 0 {
		cancel()
		_ = resp.Body.Close()
		return livetv.Segment{}, livetv.ErrNotAvailable
	}
	s := &segment{link: r.link, path: path, body: resp.Body, size: resp.ContentLength, ctx: ctx, cancel: cancel}
	return livetv.Segment{ReadSeekCloser: s, Size: s.size, ContentType: livetv.SegmentContentType(name)}, nil
}

func (s *segment) Close() error { s.cancel(); return s.body.Close() }
func (s *segment) Seek(off int64, whence int) (int64, error) {
	switch whence {
	case io.SeekStart:
	case io.SeekCurrent:
		off += s.pos
	case io.SeekEnd:
		off += s.size
	default:
		return 0, errors.New("invalid seek origin")
	}
	if off < 0 || off > s.size {
		return 0, errors.New("invalid segment offset")
	}
	s.pos = off
	return off, nil
}
func (s *segment) Read(p []byte) (int, error) {
	if s.pos == s.size {
		return 0, io.EOF
	}
	if s.offset != s.pos {
		_ = s.body.Close()
		body, err := s.openAtOffset()
		if err != nil {
			return 0, err
		}
		s.body = body
		s.offset = s.pos
	}
	n, err := s.body.Read(p)
	s.pos += int64(n)
	s.offset += int64(n)
	return n, err
}

func (s *segment) openAtOffset() (io.ReadCloser, error) {
	resp, err := s.link.do(s.ctx, http.MethodGet, s.path, nil, s.pos)
	if err != nil {
		return nil, err
	}
	expected := fmt.Sprintf("bytes %d-%d/%d", s.pos, s.size-1, s.size)
	if resp.ContentLength != s.size-s.pos || (s.pos > 0 && (resp.StatusCode != http.StatusPartialContent || resp.Header.Get("Content-Range") != expected)) {
		_ = resp.Body.Close()
		return nil, io.ErrUnexpectedEOF
	}
	return resp.Body, nil
}

// inputLease is how long a worker keeps a job without a batch.
const inputLease = 15 * time.Second

// retryPause is the wait before a batch is sent again.
const retryPause = 250 * time.Millisecond

// deliver gives the worker a batch. A call that fails, or is not answered in
// time, may be of a link that is gone for a moment: the batch is sent again for as
// long as the worker keeps the job without one. An answer that was lost shows in
// the next try, and the progress it had comes with the next batch.
func (r *remote) deliver(ctx context.Context, seq uint64, budget int64, b []byte) (*Progress, error) {
	until := time.Now().Add(inputLease)
	for again := false; ; again = true {
		st, err := r.push(ctx, seq, budget, b)
		switch {
		case err == nil:
			return st, nil
		case again && errors.Is(err, errNotNext):
			return r.state.Load(), nil
		case errors.Is(err, livetv.ErrEpochRetired), errors.Is(err, errNotNext), errors.Is(err, errWorkerGone), time.Now().After(until):
			// The worker does not have the job any more, or will not by now.
			return nil, livetv.ErrNotAvailable
		}
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-time.After(retryPause):
		}
	}
}

func (r *remote) push(ctx context.Context, seq uint64, budget int64, b []byte) (*Progress, error) {
	call, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	var st Progress
	path := r.path + "/feed?seq=" + strconv.FormatUint(seq, 10) + "&budget=" + strconv.FormatInt(budget, 10)
	if err := r.link.json(call, http.MethodPost, path, b, &st); err != nil {
		return nil, err
	}
	return &st, nil
}
