package recommendations

import "testing"

// A source's band keeps its titles above those of the next source, whatever
// their raw scores: a score below 0 must not fall out of the band.
func TestWatchTonightKeepsNegativeScoresInTheirBand(t *testing.T) {
	pool := newWatchTonightPool(2)
	pool.merge([]ScoredItem{{MediaItemID: "best", Score: 0.01}, {MediaItemID: "negative", Score: -0.10}}, 0.80, 1.00)
	if best, negative := pool.items[0].Score, pool.items[1].Score; best != 1 || negative != 0.80 {
		t.Fatalf("scores = %v and %v, want 1 and the band's floor of 0.8", best, negative)
	}
}
