package httpstream

import (
	"bytes"
	"context"
	"errors"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"testing"
)

type recordingReaderFrom struct {
	readers []io.Reader
	errAt   int
	err     error
}

func (f *recordingReaderFrom) ReadFrom(r io.Reader) (int64, error) {
	f.readers = append(f.readers, r)
	n, err := io.Copy(io.Discard, r)
	if f.errAt == len(f.readers) {
		return n, f.err
	}
	return n, err
}

func TestCopyChunkedAccounting(t *testing.T) {
	tests := []struct {
		name        string
		size        int
		limit       int64
		chunk       int64
		wantCalls   int
		wantRecords int
	}{
		{name: "limited shorter than chunk", size: 3, limit: 3, chunk: 4, wantCalls: 1, wantRecords: 1},
		{name: "limited exact multiple", size: 8, limit: 8, chunk: 4, wantCalls: 2, wantRecords: 2},
		{name: "unlimited shorter than chunk", size: 3, limit: -1, chunk: 4, wantCalls: 1, wantRecords: 1},
		{name: "unlimited exact multiple", size: 8, limit: -1, chunk: 4, wantCalls: 3, wantRecords: 3},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			src := io.Reader(bytes.NewReader(make([]byte, test.size)))
			if test.limit >= 0 {
				src = io.LimitReader(src, test.limit)
			}
			fake := &recordingReaderFrom{}
			var records []int64
			n, err := CopyChunked(fake, src, test.chunk, func(n int64, _ error) { records = append(records, n) })
			if err != nil || n != int64(test.size) || len(fake.readers) != test.wantCalls || len(records) != test.wantRecords {
				t.Fatalf("CopyChunked = n=%d err=%v calls=%d records=%v", n, err, len(fake.readers), records)
			}
		})
	}
}

type plainResponseWriter struct {
	header     http.Header
	buf        bytes.Buffer
	writeCalls int
}

func (w *plainResponseWriter) Header() http.Header {
	if w.header == nil {
		w.header = make(http.Header)
	}
	return w.header
}

func (w *plainResponseWriter) WriteHeader(int) {}

func (w *plainResponseWriter) Write(p []byte) (int, error) {
	w.writeCalls++
	return w.buf.Write(p)
}

type readerFromResponseWriter struct {
	plainResponseWriter
	readFromCalls int
}

func (w *readerFromResponseWriter) ReadFrom(r io.Reader) (int64, error) {
	w.readFromCalls++
	return io.Copy(&w.buf, r)
}

// unwrappingResponseWriter wraps an inner ResponseWriter that may implement
// io.ReaderFrom, exposes Unwrap, and deliberately does not implement
// io.ReaderFrom itself.
type unwrappingResponseWriter struct {
	inner      http.ResponseWriter
	writeCalls int
}

func (w *unwrappingResponseWriter) Header() http.Header { return w.inner.Header() }
func (w *unwrappingResponseWriter) WriteHeader(c int)   { w.inner.WriteHeader(c) }
func (w *unwrappingResponseWriter) Write(p []byte) (int, error) {
	w.writeCalls++
	return w.inner.Write(p)
}
func (w *unwrappingResponseWriter) Unwrap() http.ResponseWriter { return w.inner }

type selfWrapper struct {
	inner         http.ResponseWriter
	writeCalls    int
	maxWrite      int
	readFromCalls int
	writeHook     func(call int, p []byte) (int, error)
}

func (w *selfWrapper) Write(p []byte) (int, error) {
	w.writeCalls++
	if len(p) > w.maxWrite {
		w.maxWrite = len(p)
	}
	if w.writeHook != nil {
		return w.writeHook(w.writeCalls, p)
	}
	return w.inner.Write(p)
}

func (w *selfWrapper) ReadFrom(r io.Reader) (int64, error) {
	w.readFromCalls++
	return ForwardReadFrom(w.inner, w, r, ReadFromChunkDefault, nil)
}

type writerToReader struct {
	data          []byte
	pos           int
	writeToCalled bool
	readCalls     int
	readBufLens   []int
}

func (r *writerToReader) Read(p []byte) (int, error) {
	r.readCalls++
	r.readBufLens = append(r.readBufLens, len(p))
	if r.pos >= len(r.data) {
		return 0, io.EOF
	}
	n := copy(p, r.data[r.pos:])
	r.pos += n
	return n, nil
}

func (r *writerToReader) WriteTo(w io.Writer) (int64, error) {
	r.writeToCalled = true
	n, err := w.Write(r.data[r.pos:])
	r.pos += n
	return int64(n), err
}

type scriptedChunk struct {
	data []byte
	err  error
}

type scriptedReader struct {
	chunks []scriptedChunk
	idx    int
}

func (r *scriptedReader) Read(p []byte) (int, error) {
	if r.idx >= len(r.chunks) {
		return 0, io.EOF
	}
	c := r.chunks[r.idx]
	r.idx++
	n := copy(p, c.data)
	return n, c.err
}

func makePattern(n int) []byte {
	b := make([]byte, n)
	for i := range b {
		b[i] = byte(i*31 + 7)
	}
	return b
}

func TestForwardReadFromDelegation(t *testing.T) {
	payload := makePattern(fallbackCopyBufSize + 512)

	t.Run("direct ReaderFrom delegates to inner without calling self.Write", func(t *testing.T) {
		inner := &readerFromResponseWriter{}
		self := &selfWrapper{inner: inner}
		var recorded int64
		var recordCalls int
		n, err := ForwardReadFrom(inner, self, bytes.NewReader(payload), 16<<10, func(n int64, _ error) {
			recorded += n
			recordCalls++
		})
		if err != nil {
			t.Fatalf("ForwardReadFrom error: %v", err)
		}
		if n != int64(len(payload)) || recorded != n {
			t.Fatalf("copied=%d recorded=%d, want %d", n, recorded, len(payload))
		}
		if inner.readFromCalls == 0 || recordCalls != inner.readFromCalls {
			t.Fatalf("readFromCalls=%d recordCalls=%d, want >0 and equal", inner.readFromCalls, recordCalls)
		}
		if self.writeCalls != 0 {
			t.Fatalf("self.writeCalls = %d, want 0", self.writeCalls)
		}
		if !bytes.Equal(inner.buf.Bytes(), payload) {
			t.Fatal("payload mismatch")
		}
	})

	t.Run("unwrapping inner without ReaderFrom does not bypass wrapper", func(t *testing.T) {
		terminal := &readerFromResponseWriter{}
		middle := &unwrappingResponseWriter{inner: terminal}
		self := &selfWrapper{inner: middle}
		var recordCalls int
		n, err := ForwardReadFrom(middle, self, bytes.NewReader(payload), 16<<10, func(int64, error) {
			recordCalls++
		})
		if err != nil {
			t.Fatalf("ForwardReadFrom error: %v", err)
		}
		if n != int64(len(payload)) {
			t.Fatalf("copied = %d, want %d", n, len(payload))
		}
		if terminal.readFromCalls != 0 {
			t.Fatalf("terminal.readFromCalls = %d, want 0 (must not traverse Unwrap)", terminal.readFromCalls)
		}
		if middle.writeCalls == 0 || self.writeCalls == 0 {
			t.Fatalf("expected writes through self (%d) and middle (%d)", self.writeCalls, middle.writeCalls)
		}
		if self.readFromCalls != 0 {
			t.Fatalf("self.readFromCalls = %d, want 0 (must not recurse)", self.readFromCalls)
		}
		if recordCalls != 0 {
			t.Fatalf("recordCalls = %d, want 0 on fallback path", recordCalls)
		}
		if !bytes.Equal(terminal.buf.Bytes(), payload) {
			t.Fatal("payload mismatch")
		}
	})
}

func TestForwardReadFromFallback(t *testing.T) {
	t.Run("full copy", func(t *testing.T) {
		payload := makePattern(3*fallbackCopyBufSize + 123)
		inner := &plainResponseWriter{}
		self := &selfWrapper{inner: inner}
		n, err := ForwardReadFrom(inner, self, bytes.NewReader(payload), ReadFromChunkDefault, nil)
		if err != nil {
			t.Fatalf("ForwardReadFrom error: %v", err)
		}
		if n != int64(len(payload)) {
			t.Fatalf("n = %d, want %d", n, len(payload))
		}
		if self.maxWrite > fallbackCopyBufSize {
			t.Fatalf("maxWrite = %d, want <= %d", self.maxWrite, fallbackCopyBufSize)
		}
		if !bytes.Equal(inner.buf.Bytes(), payload) {
			t.Fatal("payload mismatch")
		}
	})

	t.Run("short write returns ErrShortWrite", func(t *testing.T) {
		payload := makePattern(1024)
		inner := &plainResponseWriter{}
		self := &selfWrapper{
			inner: inner,
			writeHook: func(_ int, p []byte) (int, error) {
				half := len(p) / 2
				_, _ = inner.Write(p[:half])
				return half, nil
			},
		}
		n, err := ForwardReadFrom(inner, self, bytes.NewReader(payload), ReadFromChunkDefault, nil)
		if !errors.Is(err, io.ErrShortWrite) {
			t.Fatalf("err = %v, want %v", err, io.ErrShortWrite)
		}
		if n != 512 || !bytes.Equal(inner.buf.Bytes(), payload[:512]) {
			t.Fatalf("n = %d, written = %d, want 512", n, inner.buf.Len())
		}
	})

	t.Run("partial reads across chunks", func(t *testing.T) {
		p1 := makePattern(13)
		p2 := makePattern(4096)
		p3 := makePattern(7000)
		src := &scriptedReader{chunks: []scriptedChunk{{data: p1}, {data: p2}, {data: p3}}}
		inner := &plainResponseWriter{}
		self := &selfWrapper{inner: inner}
		n, err := ForwardReadFrom(inner, self, src, ReadFromChunkDefault, nil)
		if err != nil {
			t.Fatalf("ForwardReadFrom error: %v", err)
		}
		want := append(append(append([]byte(nil), p1...), p2...), p3...)
		if n != int64(len(want)) || !bytes.Equal(inner.buf.Bytes(), want) {
			t.Fatalf("copied %d bytes, want %d", n, len(want))
		}
	})

	t.Run("LimitedReader ranges", func(t *testing.T) {
		full := makePattern(3 * fallbackCopyBufSize)
		for _, limit := range []int64{4096, fallbackCopyBufSize + 517} {
			inner := &plainResponseWriter{}
			self := &selfWrapper{inner: inner}
			lr := &io.LimitedReader{R: bytes.NewReader(full), N: limit}
			n, err := ForwardReadFrom(inner, self, lr, ReadFromChunkDefault, nil)
			if err != nil {
				t.Fatalf("limit=%d error: %v", limit, err)
			}
			if n != limit || lr.N != 0 {
				t.Fatalf("limit=%d n=%d remaining=%d", limit, n, lr.N)
			}
			if !bytes.Equal(inner.buf.Bytes(), full[:limit]) {
				t.Fatalf("limit=%d payload mismatch", limit)
			}
		}
	})

	t.Run("mid-stream cancellation error", func(t *testing.T) {
		p1 := makePattern(2048)
		p2 := makePattern(512)
		src := &scriptedReader{chunks: []scriptedChunk{
			{data: p1},
			{data: p2, err: context.Canceled},
		}}
		inner := &plainResponseWriter{}
		self := &selfWrapper{inner: inner}
		n, err := ForwardReadFrom(inner, self, src, ReadFromChunkDefault, nil)
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("err = %v, want %v", err, context.Canceled)
		}
		want := append(append([]byte(nil), p1...), p2...)
		if n != int64(len(want)) || !bytes.Equal(inner.buf.Bytes(), want) {
			t.Fatalf("n = %d, written = %d, want %d", n, inner.buf.Len(), len(want))
		}
	})

	t.Run("mid-stream write error leaves pool reusable", func(t *testing.T) {
		writeErr := errors.New("client disconnected")
		payload := makePattern(2*fallbackCopyBufSize + 100)
		inner := &plainResponseWriter{}
		self := &selfWrapper{
			inner: inner,
			writeHook: func(call int, p []byte) (int, error) {
				if call == 2 {
					n, _ := inner.Write(p[:100])
					return n, writeErr
				}
				return inner.Write(p)
			},
		}
		n, err := ForwardReadFrom(inner, self, bytes.NewReader(payload), ReadFromChunkDefault, nil)
		if !errors.Is(err, writeErr) {
			t.Fatalf("err = %v, want %v", err, writeErr)
		}
		if n != fallbackCopyBufSize+100 {
			t.Fatalf("n = %d, want %d", n, fallbackCopyBufSize+100)
		}

		// A subsequent transfer still succeeds cleanly.
		inner2 := &plainResponseWriter{}
		self2 := &selfWrapper{inner: inner2}
		n2, err2 := ForwardReadFrom(inner2, self2, bytes.NewReader(payload), ReadFromChunkDefault, nil)
		if err2 != nil || n2 != int64(len(payload)) || !bytes.Equal(inner2.buf.Bytes(), payload) {
			t.Fatalf("follow-up copy failed: n=%d err=%v", n2, err2)
		}
	})

	t.Run("WriterTo source is masked and uses 32 KiB buffer", func(t *testing.T) {
		payload := makePattern(2*fallbackCopyBufSize + 77)
		src := &writerToReader{data: payload}
		inner := &plainResponseWriter{}
		self := &selfWrapper{inner: inner}
		n, err := ForwardReadFrom(inner, self, src, ReadFromChunkDefault, nil)
		if err != nil {
			t.Fatalf("ForwardReadFrom error: %v", err)
		}
		if src.writeToCalled {
			t.Fatal("src.WriteTo was called; fallback must mask io.WriterTo so pooled buffer and chunked Write semantics apply")
		}
		if src.readCalls < 3 {
			t.Fatalf("src.readCalls = %d, want >= 3", src.readCalls)
		}
		for i, l := range src.readBufLens {
			if l != fallbackCopyBufSize {
				t.Fatalf("read[%d] buffer len = %d, want %d", i, l, fallbackCopyBufSize)
			}
		}
		if self.maxWrite > fallbackCopyBufSize {
			t.Fatalf("maxWrite = %d, want <= %d", self.maxWrite, fallbackCopyBufSize)
		}
		if n != int64(len(payload)) || !bytes.Equal(inner.buf.Bytes(), payload) {
			t.Fatalf("n = %d, payload mismatch", n)
		}
	})

	t.Run("os.File source copies through chunked buffer", func(t *testing.T) {
		payload := makePattern(2*fallbackCopyBufSize + 19)
		path := filepath.Join(t.TempDir(), "sample.bin")
		if err := os.WriteFile(path, payload, 0o600); err != nil {
			t.Fatalf("WriteFile: %v", err)
		}
		f, err := os.Open(path)
		if err != nil {
			t.Fatalf("Open: %v", err)
		}
		defer func() { _ = f.Close() }()

		inner := &plainResponseWriter{}
		self := &selfWrapper{inner: inner}
		n, err := ForwardReadFrom(inner, self, f, ReadFromChunkDefault, nil)
		if err != nil {
			t.Fatalf("ForwardReadFrom error: %v", err)
		}
		if n != int64(len(payload)) || !bytes.Equal(inner.buf.Bytes(), payload) {
			t.Fatalf("n = %d, payload mismatch", n)
		}
		if self.maxWrite > fallbackCopyBufSize {
			t.Fatalf("maxWrite = %d, want <= %d", self.maxWrite, fallbackCopyBufSize)
		}
	})
}

type discardResponseWriter struct{}

func (discardResponseWriter) Header() http.Header         { return nil }
func (discardResponseWriter) WriteHeader(int)             {}
func (discardResponseWriter) Write(p []byte) (int, error) { return len(p), nil }

type resettableReader struct {
	data []byte
	pos  int
}

func (r *resettableReader) Read(p []byte) (int, error) {
	if r.pos >= len(r.data) {
		return 0, io.EOF
	}
	n := copy(p, r.data[r.pos:])
	r.pos += n
	return n, nil
}

func BenchmarkForwardReadFromFallback(b *testing.B) {
	payload := makePattern(256 << 10)
	inner := discardResponseWriter{}
	self := discardResponseWriter{}

	b.Run("plain_reader", func(b *testing.B) {
		src := &resettableReader{data: payload}
		b.SetBytes(int64(len(payload)))
		b.ReportAllocs()
		b.ResetTimer()
		for b.Loop() {
			src.pos = 0
			if _, err := ForwardReadFrom(inner, self, src, ReadFromChunkDefault, nil); err != nil {
				b.Fatal(err)
			}
		}
	})

	b.Run("os_file", func(b *testing.B) {
		path := filepath.Join(b.TempDir(), "bench.bin")
		if err := os.WriteFile(path, payload, 0o600); err != nil {
			b.Fatalf("WriteFile: %v", err)
		}
		f, err := os.Open(path)
		if err != nil {
			b.Fatalf("Open: %v", err)
		}
		defer func() { _ = f.Close() }()

		b.SetBytes(int64(len(payload)))
		b.ReportAllocs()
		b.ResetTimer()
		for b.Loop() {
			if _, err := f.Seek(0, io.SeekStart); err != nil {
				b.Fatal(err)
			}
			if _, err := ForwardReadFrom(inner, self, f, ReadFromChunkDefault, nil); err != nil {
				b.Fatal(err)
			}
		}
	})
}
