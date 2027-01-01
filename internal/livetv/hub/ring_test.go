package hub

import (
	"context"
	"errors"
	"io"
	"testing"
	"time"

	"github.com/Silo-Server/silo-server/internal/livetv"
)

// packet is one transport stream packet of pid, with the payload unit start
// and random access flags as asked, and tag in its last byte so a test can
// tell blocks apart.
func packet(pid int, payloadStart, randomAccess bool, tag byte) []byte {
	p := make([]byte, livetv.TSPacketBytes)
	p[0] = tsSync
	p[1] = byte(pid >> 8 & 0x1f)
	if payloadStart {
		p[1] |= 0x40
	}
	p[2] = byte(pid)
	p[3] = 0x10 // payload only
	if randomAccess {
		p[3] = 0x30 // adaptation field and payload
		p[4], p[5] = 1, 0x40
	}
	p[livetv.TSPacketBytes-1] = tag
	return p
}

func tagOf(block []byte) byte { return block[len(block)-1] }

const videoPID = 0x100

func write(t *testing.T, r *Ring, packets ...[]byte) {
	t.Helper()
	var block []byte
	for _, p := range packets {
		block = append(block, p...)
	}
	if err := r.WriteBlocks(block); err != nil {
		t.Fatal(err)
	}
}

// TestRingKeepsItsBoundAndLapsASlowReader: the writer never waits, the ring
// never holds more than its bound, a reader that fell behind is told once
// and reads on from the oldest block held, and a reader that keeps up is not
// affected by the one that did not.
func TestRingKeepsItsBoundAndLapsASlowReader(t *testing.T) {
	r := NewRingOf(4 * livetv.TSPacketBytes)
	r.startWait = 0 // these blocks carry no start point: readers begin where the ring is
	slow, fast := r.Reader(), r.Reader()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	for tag := range byte(10) {
		write(t, r, packet(videoPID, false, false, tag))
		block, err := fast.Next(ctx)
		if err != nil || tagOf(block) != tag {
			t.Fatalf("the fast reader read %v, %v; want block %d", block, err, tag)
		}
	}
	r.mu.Lock()
	blocks, bytes := len(r.blocks), r.bytes
	r.mu.Unlock()
	if blocks != 4 || bytes != 4*livetv.TSPacketBytes {
		t.Fatalf("held %d blocks, %d bytes; want the bound", blocks, bytes)
	}
	if _, err := slow.Next(ctx); !errors.Is(err, livetv.ErrRingLapped) {
		t.Fatalf("the slow reader: %v, want lapped", err)
	}
	for want := byte(6); want < 10; want++ {
		block, err := slow.Next(ctx)
		if err != nil || tagOf(block) != want {
			t.Fatalf("after the lap: %v, %v; want block %d", block, err, want)
		}
	}
}

// TestRingCloseEndsReaders: a waiting reader and a later one get io.EOF,
// and the writer is refused.
func TestRingCloseEndsReaders(t *testing.T) {
	r := NewRingOf(livetv.RingBytes)
	reader := r.Reader()
	done := make(chan error, 1)
	go func() {
		_, err := reader.Next(context.Background())
		done <- err
	}()
	r.Close()
	if err := <-done; !errors.Is(err, io.EOF) {
		t.Fatalf("a waiting reader: %v", err)
	}
	if _, err := r.Reader().Next(context.Background()); !errors.Is(err, io.EOF) {
		t.Fatalf("a reader after close: %v", err)
	}
	if err := r.WriteBlocks(packet(videoPID, false, false, 1)); err == nil {
		t.Fatal("a write after close was taken")
	}
	if err := NewRingOf(livetv.RingBytes).WriteBlocks(make([]byte, 100)); !errors.Is(err, livetv.ErrInvalid) {
		t.Fatalf("a block that is not whole packets: %v", err)
	}
}
