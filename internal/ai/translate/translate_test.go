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

func TestTranslateStopsOnCancelledContext(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	calls := 0
	chat := func(_ context.Context, _, _ string) (string, error) {
		calls++
		cancel() // cancel after the first batch completes
		return `{"1":"a"}`, nil
	}
	_, err := Translate(ctx, chat, Request{
		Segments:  segments(3),
		BatchSize: 1,
	}, nil)
	if err == nil || !strings.Contains(err.Error(), "context canceled") {
		t.Fatalf("err = %v, want context cancellation", err)
	}
	if calls != 1 {
		t.Errorf("calls = %d, want 1", calls)
	}
}

func TestTranslateSplitOnOmissionFailure(t *testing.T) {
	providerErr := errors.New("provider unavailable")
	tests := []struct {
		name      string
		replies   []string
		chatError error
		cancel    bool
		wantError error
		wantText  string
	}{
		{
			name: "irrecoverable single cue",
			replies: []string{
				"{}", "{}", "{}", // original range
				`{"1":"translated"}`, // first cue
				"{}", "{}", "{}",     // remaining pair
				"{}", "{}", "{}", // second cue
			},
			wantError: ErrInvalidModelResponse,
			wantText:  "translate cues 2-2: invalid model response after 3 attempts: model omitted one or more cues",
		},
		{
			name:      "malformed final response",
			replies:   []string{"{}", "{}", "{invalid}"},
			wantError: ErrInvalidModelResponse,
			wantText:  "translate cues 1-3: invalid model response after 3 attempts: decode translation JSON",
		},
		{
			name:      "provider error",
			replies:   []string{"{}", "{}"},
			chatError: providerErr,
			wantError: providerErr,
			wantText:  "translate cues 1-3: provider unavailable",
		},
		{
			name:      "canceled before split",
			replies:   []string{"{}", "{}", "{}"},
			cancel:    true,
			wantError: context.Canceled,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			calls := 0
			chat := func(_ context.Context, _, _ string) (string, error) {
				calls++
				if calls == len(tt.replies) && tt.cancel {
					cancel()
				}
				if calls <= len(tt.replies) {
					return tt.replies[calls-1], nil
				}
				if calls == len(tt.replies)+1 && tt.chatError != nil {
					return "", tt.chatError
				}
				t.Fatalf("unexpected chat call %d", calls)
				return "", nil
			}
			out, err := Translate(ctx, chat, Request{
				Segments:        segments(3),
				EntryNoun:       "cues",
				BatchSize:       3,
				SplitOnOmission: true,
			}, func([]Segment, int, int) {
				t.Fatal("published a batch with a failed range")
			})
			if out != nil || !errors.Is(err, tt.wantError) || !strings.Contains(err.Error(), tt.wantText) {
				t.Fatalf("output = %v, error = %v, want failure %v containing %q", out, err, tt.wantError, tt.wantText)
			}
			wantCalls := len(tt.replies)
			if tt.chatError != nil {
				wantCalls++
			}
			if calls != wantCalls {
				t.Errorf("calls = %d, want %d", calls, wantCalls)
			}
		})
	}
}
