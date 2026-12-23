package aitranslate

import (
	"context"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"testing"
)

func segments(n int) []Segment {
	out := make([]Segment, n)
	for i := range out {
		out[i] = Segment{ID: strconv.Itoa(i + 1), Text: fmt.Sprintf("line %d", i+1)}
	}
	return out
}

func TestTranslateRetriesOmittedKeysThenFails(t *testing.T) {
	calls := 0
	chat := func(_ context.Context, _, _ string) (string, error) {
		calls++
		return `{"1":"only one"}`, nil // always omits key "2"
	}
	_, err := Translate(context.Background(), chat, Request{
		Segments:  segments(2),
		BatchSize: 5,
	}, nil)
	if err == nil || !strings.Contains(err.Error(), "omitted") {
		t.Fatalf("err = %v, want omission failure", err)
	}
	if calls != maxFormatRetries+1 {
		t.Errorf("calls = %d, want %d", calls, maxFormatRetries+1)
	}
}

// A model that drops something from every reply must not cost a request per
// segment, and canceling must stop the halving at once.
func TestTranslateSplitStops(t *testing.T) {
	for _, tt := range []struct {
		name      string
		cancelAt  int
		wantCalls int
		wantErr   error
	}{
		// 25 batches of 3 attempts, plus 2 requests for each of 6 halvings.
		{name: "request cap", wantCalls: 87, wantErr: ErrInvalidModelResponse},
		{name: "canceled", cancelAt: 5, wantCalls: 5, wantErr: context.Canceled},
	} {
		t.Run(tt.name, func(t *testing.T) {
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			calls := 0
			_, err := Translate(ctx, func(_ context.Context, _, user string) (string, error) {
				calls++
				if calls == tt.cancelAt {
					cancel()
				}
				if strings.Contains(user, "Translate these 1 ") {
					return `{"1":"ok"}`, nil
				}
				return `{}`, nil
			}, Request{Segments: segments(1000), BatchSize: 40, SplitOnOmission: true}, nil)
			if !errors.Is(err, tt.wantErr) || calls != tt.wantCalls {
				t.Errorf("err = %v after %d calls, want %v after %d", err, calls, tt.wantErr, tt.wantCalls)
			}
		})
	}
}
