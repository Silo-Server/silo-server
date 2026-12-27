package ingest

import (
	"errors"
	"io"
	"time"
)

// A lateReader is a stream whose read can be left when it takes too long. What the
// read brings after all is what the next one gives.
type lateReader struct {
	io.ReadCloser
	// left is a read that nobody waits for, nil when there is none.
	left chan lateRead
	// had is what it brought.
	had lateRead
}

type lateRead struct {
	bytes []byte
	err   error
}

// errLate is a read that was left.
var errLate = errors.New("ingest: nothing came in time")

// readWithin is Read, or errLate when nothing came within wait.
func (l *lateReader) readWithin(p []byte, wait time.Duration) (int, error) {
	if len(l.had.bytes) > 0 || l.had.err != nil {
		return l.give(p)
	}
	if l.left == nil {
		left := make(chan lateRead, 1)
		into := make([]byte, len(p))
		go func() {
			n, err := l.ReadCloser.Read(into)
			left <- lateRead{into[:n], err}
		}()
		l.left = left
	}
	enough := time.NewTimer(wait)
	defer enough.Stop()
	select {
	case l.had = <-l.left:
		l.left = nil
		return l.give(p)
	case <-enough.C:
		return 0, errLate
	}
}

func (l *lateReader) Read(p []byte) (int, error) {
	if l.left != nil {
		l.had, l.left = <-l.left, nil
	}
	if len(l.had.bytes) > 0 || l.had.err != nil {
		return l.give(p)
	}
	return l.ReadCloser.Read(p)
}

// rest is what is still to be read: the stream itself, unless a read was left.
func (l *lateReader) rest() io.ReadCloser {
	if l.left == nil && len(l.had.bytes) == 0 && l.had.err == nil {
		return l.ReadCloser
	}
	return l
}

// give gives what a read brought, its error last.
func (l *lateReader) give(p []byte) (int, error) {
	n := copy(p, l.had.bytes)
	if l.had.bytes = l.had.bytes[n:]; len(l.had.bytes) > 0 {
		return n, nil
	}
	err := l.had.err
	l.had = lateRead{}
	return n, err
}
