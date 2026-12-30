package livetv

import (
	"errors"
	"fmt"
	"testing"
)

// A start an administrator stopped, one whose source sends a repeating clip,
// and one this server could not convert are refusals of their own: a repeat of
// the attempt is answered the same. To a caller that knows nothing more, a
// repeating clip is still a source that is unavailable, and what is too large to
// convert a source that is unsupported. A conversion that was too slow is not: it
// may work a little later.
func TestRefusalsOfTheirOwnAreKeptApart(t *testing.T) {
	for err, want := range map[error]Refusal{
		ErrStreamStopped: RefusedStopped,
		fmt.Errorf("start: %w", ErrRepeatingClip): RefusedRepeatingClip,
		ErrTooLargeToConvert:                      RefusedTooLarge,
		ErrConversionTooSlow:                      RefusedTooSlow,
	} {
		got := RefusalOf(err)
		if got != want {
			t.Errorf("%v recorded as %q, want %q", err, got, want)
		}
		if back := got.Err(); RefusalOf(back) != want {
			t.Errorf("%q answered again as %v", got, back)
		}
	}
	if !errors.Is(ErrRepeatingClip, ErrUpstreamUnavailable) {
		t.Error("a repeating clip is not an unavailable source to a caller that knows nothing more")
	}
	if !errors.Is(ErrTooLargeToConvert, ErrUnsupportedSource) || errors.Is(ErrConversionTooSlow, ErrUnsupportedSource) {
		t.Error("too large to convert must be an unsupported source to a caller that knows nothing more, and too slow must not")
	}
}
