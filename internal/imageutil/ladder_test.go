//go:build !silo_node

package imageutil

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/h2non/bimg"
)

// A caller that bounds its own wait for the decode budget gets ErrBusy when
// its context ends first, not after maxDecodeWait: the wait is not the
// decode, and a caller timing the decode must not be charged for it.
func TestReserveWaitsForTheBudgetOnlyAsLongAsItsContext(t *testing.T) {
	budget := useDecodeBudget(t, int64(1)<<30)
	release, err := budget.reserve(bimg.ImageSize{Width: int(budget.pixels), Height: 1})
	if err != nil {
		t.Fatal(err)
	}
	data := largeTestJPEG(t, 320, 180)
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Millisecond)
	defer cancel()
	start := time.Now()
	if _, err := Reserve(ctx, data); !errors.Is(err, ErrBusy) {
		t.Fatalf("with the budget held: %v, want ErrBusy", err)
	}
	if waited := time.Since(start); waited > 5*time.Second {
		t.Errorf("waited %v for a context of 20ms", waited)
	}
	release()
	held, err := Reserve(context.Background(), data)
	if err != nil {
		t.Fatalf("after release: %v", err)
	}
	held.Release()
}

// One reservation makes every rung, each fitted inside its square and never
// enlarged, from a single decode of the source.
func TestEncodeWebPLadderFitsEachSquare(t *testing.T) {
	for _, tc := range []struct {
		name          string
		width, height int
		want          map[int][2]int
	}{
		{"wide", 600, 300, map[int][2]int{256: {256, 128}, 128: {128, 64}, 64: {64, 32}}},
		{"tall", 90, 300, map[int][2]int{256: {77, 256}, 128: {39, 128}, 64: {20, 64}}},
		{"small", 40, 20, map[int][2]int{256: {40, 20}, 128: {40, 20}, 64: {40, 20}}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r, err := Reserve(context.Background(), largeTestJPEG(t, tc.width, tc.height))
			if err != nil {
				t.Fatal(err)
			}
			defer r.Release()
			edges := []int{64, 256, 128}
			out, err := r.EncodeWebPLadder(edges)
			if err != nil {
				t.Fatal(err)
			}
			for i, edge := range edges {
				size, err := bimg.NewImage(out[i]).Size()
				if err != nil || bimg.DetermineImageType(out[i]) != bimg.WEBP {
					t.Fatalf("%d: not a WebP: %v", edge, err)
				}
				if got := [2]int{size.Width, size.Height}; got != tc.want[edge] {
					t.Errorf("%d: %v, want %v", edge, got, tc.want[edge])
				}
			}
		})
	}
}

func TestReserveRefusesWhatTheBudgetCannotBound(t *testing.T) {
	svg := []byte(`<svg xmlns="http://www.w3.org/2000/svg" width="10" height="10"/>`)
	if _, err := Reserve(context.Background(), svg); !errors.Is(err, ErrInvalidImage) {
		t.Fatalf("svg: %v, want ErrInvalidImage", err)
	}
}
