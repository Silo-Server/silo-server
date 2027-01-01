package httpstream

import (
	"bytes"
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
	header http.Header
	buf    bytes.Buffer
}

func (w *plainResponseWriter) Header() http.Header {
	if w.header == nil {
		w.header = make(http.Header)
	}
	return w.header
}

func (w *plainResponseWriter) WriteHeader(int) {}

func (w *plainResponseWriter) Write(p []byte) (int, error) {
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
	inner      http.ResponseWriter
	writeCalls int
	maxWrite   int
}

func (w *selfWrapper) Write(p []byte) (int, error) {
	w.writeCalls++
	if len(p) > w.maxWrite {
		w.maxWrite = len(p)
	}
	return w.inner.Write(p)
}

func (w *selfWrapper) ReadFrom(r io.Reader) (int64, error) {
	return ForwardReadFrom(w.inner, w, r, ReadFromChunkDefault, nil)
}

func makePattern(n int) []byte {
	b := make([]byte, n)
	for i := range b {
		b[i] = byte(i*31 + 7)
	}
	return b
}

// TestForwardReadFromDoesNotTraverseUnwrap guards the accounting of a wrapper
// that lacks ReadFrom: reaching the writer below it would skip its Write.
func TestForwardReadFromDoesNotTraverseUnwrap(t *testing.T) {
	payload := makePattern(32<<10 + 512)
	terminal := &readerFromResponseWriter{}
	middle := &unwrappingResponseWriter{inner: terminal}
	self := &selfWrapper{inner: middle}
	n, err := ForwardReadFrom(middle, self, bytes.NewReader(payload), 16<<10, nil)
	if err != nil || n != int64(len(payload)) || !bytes.Equal(terminal.buf.Bytes(), payload) {
		t.Fatalf("ForwardReadFrom = %d, %v; want %d intact bytes", n, err, len(payload))
	}
	if terminal.readFromCalls != 0 || middle.writeCalls == 0 || self.writeCalls == 0 {
		t.Fatalf("terminal ReadFrom calls = %d, middle writes = %d, self writes = %d; want 0, >0, >0",
			terminal.readFromCalls, middle.writeCalls, self.writeCalls)
	}
}

func TestForwardReadFromFallbackMasksWriterTo(t *testing.T) {
	payload := makePattern(2*(32<<10) + 77)
	inner := &plainResponseWriter{}
	self := &selfWrapper{inner: inner}
	// bytes.Reader.WriteTo would pass the whole payload to one Write.
	n, err := ForwardReadFrom(inner, self, bytes.NewReader(payload), ReadFromChunkDefault, nil)
	if err != nil || n != int64(len(payload)) || !bytes.Equal(inner.buf.Bytes(), payload) {
		t.Fatalf("ForwardReadFrom = %d, %v; want %d intact bytes", n, err, len(payload))
	}
	if self.maxWrite > 32<<10 {
		t.Fatalf("largest Write = %d bytes, want at most %d", self.maxWrite, 32<<10)
	}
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
			n, err := ForwardReadFrom(inner, self, src, ReadFromChunkDefault, nil)
			if err != nil || n != int64(len(payload)) {
				b.Fatalf("ForwardReadFrom = %d, %v; want %d, nil", n, err, len(payload))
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
			// http.ServeContent passes a limited file.
			n, err := ForwardReadFrom(inner, self, io.LimitReader(f, int64(len(payload))), ReadFromChunkDefault, nil)
			if err != nil || n != int64(len(payload)) {
				b.Fatalf("ForwardReadFrom = %d, %v; want %d, nil", n, err, len(payload))
			}
		}
	})
}
