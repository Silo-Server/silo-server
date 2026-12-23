package httpstream

import (
	"bytes"
	"io"
	"os"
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

func TestCopyChunkedLimitedReaderPreservesSendfileShape(t *testing.T) {
	file, err := os.CreateTemp(t.TempDir(), "copy-chunked-")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = file.Close() }()
	if _, err := file.Write(make([]byte, 10)); err != nil {
		t.Fatal(err)
	}
	if _, err := file.Seek(0, io.SeekStart); err != nil {
		t.Fatal(err)
	}

	fake := &recordingReaderFrom{}
	n, err := CopyChunked(fake, io.LimitReader(file, 10), 4, nil)
	if err != nil || n != 10 || len(fake.readers) != 3 {
		t.Fatalf("CopyChunked = n=%d err=%v calls=%d", n, err, len(fake.readers))
	}
	for i, reader := range fake.readers {
		lr, ok := reader.(*io.LimitedReader)
		if !ok || lr.R != file {
			t.Fatalf("reader %d = %T %+v; want one limiter over file", i, reader, reader)
		}
	}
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
