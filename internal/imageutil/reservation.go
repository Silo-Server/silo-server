//go:build !silo_node

package imageutil

import (
	"bytes"
	"context"
	"fmt"
	"slices"

	"github.com/h2non/bimg"
)

// ProcessingAvailable reports that this build processes images. A transcode
// node build (tag silo_node) links no libvips and processes none: a caller
// that cannot work without it checks this once instead of failing on each
// image.
const ProcessingAvailable = true

// Size reads the width and height data declares, from its header alone,
// without decoding or reserving anything. Bytes it cannot read wrap
// ErrInvalidImage.
func Size(data []byte) (width, height int, err error) {
	size, err := bimg.NewImage(data).Size()
	if err != nil {
		return 0, 0, fmt.Errorf("%w: %w", ErrInvalidImage, err)
	}
	return size.Width, size.Height, nil
}

// Reservation is a source's place in the process's decode budget, taken
// before any of its pixels are decoded. It splits waiting for room from
// decoding, so a caller can bound the two apart: the wait by its context,
// the decode by a timer of its own. Release it once its last encode has
// returned.
type Reservation struct {
	data    []byte
	size    bimg.ImageSize
	release func()
}

// Reserve checks data as the other functions here do (a format the budget
// can bound, a size this node accepts) and waits for room in the decode
// budget until ctx ends or maxDecodeWait passes. A wait that ends first is
// ErrBusy, which is never the source's fault.
func Reserve(ctx context.Context, data []byte) (*Reservation, error) {
	if err := checkFormat(data); err != nil {
		return nil, err
	}
	size, err := bimg.NewImage(data).Size()
	if err != nil {
		return nil, fmt.Errorf("%w: %w", ErrInvalidImage, err)
	}
	release, err := decodes().reserveContext(ctx, size)
	if err != nil {
		return nil, err
	}
	return &Reservation{data: data, size: size, release: release}, nil
}

// Release gives the reservation's room back. It may be called more than once.
func (r *Reservation) Release() {
	if r != nil && r.release != nil {
		r.release()
		r.release = nil
	}
}

// EncodeWebPLadder encodes the source as WebP, with transparency kept and
// metadata stripped, once for each edge: fitted inside a square of that
// edge, aspect kept, never enlarged. The answers are in the order of edges.
// The source is decoded once, for the largest edge; each smaller rung is
// made from the rung above it, which is small.
func (r *Reservation) EncodeWebPLadder(edges []int) ([][]byte, error) {
	order := slices.Clone(edges)
	slices.Sort(order)
	slices.Reverse(order)
	made := make(map[int][]byte, len(order))
	from, fromSize := r.data, r.size
	for _, edge := range order {
		if _, ok := made[edge]; ok {
			continue
		}
		if len(made) > 0 && fromSize.Width <= edge && fromSize.Height <= edge {
			// The rung above already fits: nothing to shrink.
			made[edge] = bytes.Clone(from)
			continue
		}
		opts := bimg.Options{Type: bimg.WEBP, Quality: webpQuality, StripMetadata: true}
		fitWithin(&opts, fromSize, edge)
		out, err := bimg.NewImage(from).Process(opts)
		if err != nil {
			return nil, fmt.Errorf("imageutil: encode within %d: %w", edge, err)
		}
		size, err := bimg.NewImage(out).Size()
		if err != nil {
			return nil, fmt.Errorf("imageutil: read encoded size: %w", err)
		}
		made[edge], from, fromSize = out, out, size
	}
	answers := make([][]byte, len(edges))
	for i, edge := range edges {
		answers[i] = made[edge]
	}
	return answers, nil
}
