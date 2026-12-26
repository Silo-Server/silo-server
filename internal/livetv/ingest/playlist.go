package ingest

import (
	"context"
	"io"
	"maps"
	"net/http"
	"net/url"
	"time"

	"github.com/Silo-Server/silo-server/internal/livetv"
	"github.com/Silo-Server/silo-server/internal/tv"
)

// Playlist is the playlist source's adapter: a document of channels, each
// an HTTP address that answers with a transport stream or with an HLS
// playlist of transport stream segments, read from an address or from a
// file of the import directory. It reaches public addresses only, unless the
// source's AllowPrivate is set.
type Playlist struct {
	// ImportDir is the server's TV import directory (livetv.ImportDirEnv);
	// empty when none is configured, and a source that names a file then
	// fails with file_not_found.
	ImportDir string

	clients     *clientPool
	openTimeout time.Duration
	// now and sleep are a segmented channel's clock (hlsSource); the real
	// one when nil.
	now   func() time.Time
	sleep func(ctx context.Context, d time.Duration) error
	// hlsTimeout, when set, bounds each of a segmented channel's requests
	// in place of their own bounds: tests.
	hlsTimeout time.Duration
}

var _ livetv.Adapter = (*Playlist)(nil)

// NewPlaylist returns the playlist adapter reading files from importDir.
func NewPlaylist(importDir string) *Playlist {
	return &Playlist{ImportDir: importDir, clients: newClientPool(), openTimeout: OpenTimeout}
}

func (a *Playlist) Kind() tv.SourceKind { return tv.SourceKindPlaylist }

func playlistPolicy(config *livetv.PlaylistConfig) livetv.AddressPolicy {
	base, _ := url.Parse(config.Location.URL.Reveal())
	return livetv.AddressPolicy{AllowPrivate: config.AllowPrivate}.ForSource(base)
}

// Lineup reads the document, parses it and keys it: every channel it
// lists. A document past the playlist bounds is refused whole (ErrTooLarge).
func (a *Playlist) Lineup(ctx context.Context, ref livetv.SourceRef, config livetv.SourceConfig) (livetv.Lineup, error) {
	pc := config.Playlist
	if pc == nil {
		return livetv.Lineup{}, livetv.ErrInvalid
	}
	body, err := a.document(ctx, ref, pc)
	if err != nil {
		return livetv.Lineup{}, err
	}
	defer func() { _ = body.Close() }()
	doc, err := ParseDocument(body)
	if err != nil {
		return livetv.Lineup{}, documentFailure(err)
	}
	channels, keyRejected := livetv.ChannelKeys(doc.Entries)
	if keyRejected[livetv.RejectConflictingID] > 0 {
		// An arbitrary first entry could move a favorite to another station.
		return livetv.Lineup{}, livetv.ErrUnsupportedSource
	}
	rejected := maps.Clone(doc.Rejected)
	for reason, n := range keyRejected {
		rejected[reason] += n
	}
	lineup := livetv.Lineup{Channels: channels, Rejected: rejected}
	if len(lineup.Channels) == 0 {
		return lineup, ErrNoChannels
	}
	return lineup, nil
}

// document opens the playlist: a file of the import directory, or the
// address, fetched through the source's guarded client.
func (a *Playlist) document(ctx context.Context, ref livetv.SourceRef, pc *livetv.PlaylistConfig) (io.ReadCloser, error) {
	if pc.Location.File != "" {
		file, err := livetv.OpenImportFile(ctx, a.ImportDir, pc.Location.File)
		if err != nil {
			return nil, err
		}
		return file, nil
	}
	u, err := parseAddress(pc.Location.URL)
	if err != nil {
		return nil, err
	}
	c, draft := a.clients.get(ref, playlistPolicy(pc))
	resp, err := get(ctx, c.document, u, pc.Headers)
	if err != nil {
		if draft {
			c.closeIdle()
		}
		return nil, err
	}
	if !draft {
		return resp.Body, nil
	}
	return closeWith(resp.Body, c.closeIdle), nil
}

// Test reads the lineup and says what it found. It opens no stream.
func (a *Playlist) Test(ctx context.Context, ref livetv.SourceRef, config livetv.SourceConfig) (livetv.TestResult, error) {
	lineup, err := a.Lineup(ctx, ref, config)
	if err != nil && err != ErrNoChannels { //nolint:errorlint // the sentinel is returned unwrapped
		if err == livetv.ErrInvalid { //nolint:errorlint // the sentinel is returned unwrapped
			return livetv.TestResult{}, err
		}
		if ctx.Err() != nil {
			// The caller ended the test: that says nothing of the source.
			return livetv.TestResult{}, ctx.Err()
		}
		return livetv.TestResult{OK: false, Failure: FailureCode(err)}, nil
	}
	result := livetv.TestResult{OK: err == nil, Channels: len(lineup.Channels), Rejected: lineup.Rejected}
	if err == nil {
		// The document is read; its streams are held to the rule a tune
		// is, so that the test does not pass a source whose channels the
		// server may not reach.
		return withStreamCheck(ctx, result, playlistPolicy(config.Playlist), lineup.Channels)
	}
	result.Failure = livetv.FailureNoChannels
	return result, nil
}

// Open connects to one channel's address and returns once its transport
// stream is valid. What the address answers decides how it is read, not
// its name: a transport stream is passed on as it comes, and an HLS
// playlist is read segment by segment into one (hlsSource).
func (a *Playlist) Open(ctx context.Context, ref livetv.SourceRef, config livetv.SourceConfig, locator livetv.Secret) (livetv.Stream, error) {
	pc := config.Playlist
	if pc == nil {
		return nil, livetv.ErrInvalid
	}
	u, err := parseAddress(locator)
	if err != nil {
		return nil, err
	}
	c, _ := a.clients.get(ref, playlistPolicy(pc))
	return openStream(ctx, c.stream, func(ctx context.Context) (*http.Request, error) {
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, u.String(), nil)
		if err != nil {
			return nil, err
		}
		setSourceHeaders(req, pc.Headers)
		return req, nil
	}, a.openTimeout, statusError, &hlsSource{origin: u, headers: pc.Headers, now: a.now, sleep: a.sleep, timeout: a.hlsTimeout})
}

func (a *Playlist) Forget(ref livetv.SourceRef) { a.clients.forget(ref) }

// closeWith runs after once the body is closed.
func closeWith(body io.ReadCloser, after func()) io.ReadCloser {
	return &afterClose{ReadCloser: body, after: after}
}

type afterClose struct {
	io.ReadCloser
	after func()
}

func (a *afterClose) Close() error {
	err := a.ReadCloser.Close()
	a.after()
	return err
}
