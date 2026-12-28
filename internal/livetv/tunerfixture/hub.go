package tunerfixture

import (
	"context"
	"errors"
	"io"
	"log/slog"
	"slices"
	"sync"
)

// Source makes one channel's stream: a transport stream that runs until ctx
// ends. Close releases what it holds and waits for it.
type Source func(ctx context.Context, ch Channel) (io.ReadCloser, error)

// packetBytes is a transport stream packet's size; the hub hands readers
// whole packets only.
const packetBytes = 188

// readerQueue is how many chunks a reader may fall behind before it is cut,
// as a device cuts a client that does not keep up. At the encoders' rates it
// is several seconds.
const readerQueue = 1024

// errClosed is a subscribe after the fixture closed.
var errClosed = errors.New("the fixture is closing")

// errPlaylistCap is a playlist reader of a channel that would start one
// more playlist channel than the cap allows.
var errPlaylistCap = errors.New("too many playlist channels running")

// hub runs one encoder per channel for all of the channel's readers: the
// first reader starts it and it stops when the last leaves.
type hub struct {
	open Source
	log  *slog.Logger
	// maxPlaylist caps the channels with a playlist reader; 0 is no cap.
	maxPlaylist int

	mu     sync.Mutex
	feeds  map[int]*feed
	starts int
	// playlistFeeds counts the feeds with a playlist reader.
	playlistFeeds int
	closed        bool
	// pumps counts the running pumps; closeAll waits for them, and each
	// closes its encoder (which waits for the process) before it ends.
	pumps sync.WaitGroup
}

type feed struct {
	ch      Channel
	cancel  context.CancelFunc
	readers map[*reader]struct{}
	// playlistReaders counts the readers that came by a playlist address.
	playlistReaders int
}

// reader is one client of a channel's feed. done is closed when the feed
// ends or the reader is cut; chunks are whole packets.
type reader struct {
	h      *hub
	f      *feed
	chunks chan []byte
	done   chan struct{}
	once   sync.Once
	// playlist is a reader that came by a playlist address.
	playlist bool
}

func newHub(open Source, log *slog.Logger, maxPlaylist int) *hub {
	return &hub{open: open, log: log, maxPlaylist: maxPlaylist, feeds: map[int]*feed{}}
}

// subscribe joins the channel's feed, starting its encoder when none runs.
// A playlist reader that would make one more channel with playlist readers
// than the cap is errPlaylistCap; after closeAll every subscribe is
// errClosed.
func (h *hub) subscribe(ch Channel, playlist bool) (*reader, error) {
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.closed {
		return nil, errClosed
	}
	f := h.feeds[ch.Index]
	if playlist && h.maxPlaylist > 0 && (f == nil || f.playlistReaders == 0) && h.playlistFeeds >= h.maxPlaylist {
		return nil, errPlaylistCap
	}
	if f == nil {
		ctx, cancel := context.WithCancel(context.Background())
		body, err := h.open(ctx, ch)
		if err != nil {
			cancel()
			return nil, err
		}
		f = &feed{ch: ch, cancel: cancel, readers: map[*reader]struct{}{}}
		h.feeds[ch.Index] = f
		h.starts++
		h.log.Info("encoder started", "channel", ch.Index, "profile", string(ch.Profile))
		h.pumps.Go(func() { h.pump(f, body) })
	}
	rd := &reader{h: h, f: f, chunks: make(chan []byte, readerQueue), done: make(chan struct{}), playlist: playlist}
	f.readers[rd] = struct{}{}
	if playlist {
		if f.playlistReaders == 0 {
			h.playlistFeeds++
		}
		f.playlistReaders++
	}
	return rd, nil
}

// end closes the reader's done channel once.
func (rd *reader) end() { rd.once.Do(func() { close(rd.done) }) }

// leave takes the reader off its feed; the feed stops when it was the last.
func (rd *reader) leave() {
	rd.h.mu.Lock()
	defer rd.h.mu.Unlock()
	rd.h.removeLocked(rd)
}

func (h *hub) removeLocked(rd *reader) {
	f := rd.f
	rd.end()
	if _, ok := f.readers[rd]; !ok {
		// Taken off already: cut, then left.
		return
	}
	delete(f.readers, rd)
	if rd.playlist {
		f.playlistReaders--
		if f.playlistReaders == 0 {
			h.playlistFeeds--
		}
	}
	if len(f.readers) == 0 && h.feeds[f.ch.Index] == f {
		delete(h.feeds, f.ch.Index)
		f.cancel()
		h.log.Info("encoder stopped: no readers left", "channel", f.ch.Index)
	}
}

// pump reads the encoder and hands each reader whole packets. A reader that
// falls readerQueue chunks behind is cut. When the encoder ends, every
// reader is cut.
func (h *hub) pump(f *feed, body io.ReadCloser) {
	defer func() {
		h.mu.Lock()
		for rd := range f.readers {
			h.removeLocked(rd)
		}
		if h.feeds[f.ch.Index] == f {
			delete(h.feeds, f.ch.Index)
		}
		h.mu.Unlock()
		f.cancel()
		_ = body.Close()
	}()
	buf := make([]byte, 0, 128*packetBytes)
	for {
		n, err := body.Read(buf[len(buf):cap(buf)])
		buf = buf[:len(buf)+n]
		if whole := len(buf) - len(buf)%packetBytes; whole > 0 {
			chunk := slices.Clone(buf[:whole])
			buf = buf[:copy(buf, buf[whole:])]
			h.mu.Lock()
			for rd := range f.readers {
				select {
				case rd.chunks <- chunk:
				default:
					h.log.Info("reader cut: it fell behind", "channel", f.ch.Index)
					h.removeLocked(rd)
				}
			}
			stopped := h.feeds[f.ch.Index] != f
			h.mu.Unlock()
			if stopped {
				return
			}
		}
		if err != nil {
			h.mu.Lock()
			live := h.feeds[f.ch.Index] == f
			h.mu.Unlock()
			if live {
				h.log.Info("encoder ended by itself; its readers are cut", "channel", f.ch.Index)
			}
			return
		}
	}
}

// cut ends every reader of a channel and stops its encoder.
func (h *hub) cut(index int) int {
	h.mu.Lock()
	defer h.mu.Unlock()
	f := h.feeds[index]
	if f == nil {
		return 0
	}
	n := len(f.readers)
	for rd := range f.readers {
		h.removeLocked(rd)
	}
	return n
}

// running lists the channels whose encoder runs, and how many encoders have
// started.
func (h *hub) running() ([]int, int) {
	h.mu.Lock()
	defer h.mu.Unlock()
	out := make([]int, 0, len(h.feeds))
	for index := range h.feeds {
		out = append(out, index)
	}
	slices.Sort(out)
	return out, h.starts
}

// closeAll ends every reader, refuses every later subscribe, and returns
// once every encoder has been closed and waited for.
func (h *hub) closeAll() {
	h.mu.Lock()
	h.closed = true
	for _, f := range h.feeds {
		for rd := range f.readers {
			h.removeLocked(rd)
		}
	}
	h.mu.Unlock()
	h.pumps.Wait()
}
