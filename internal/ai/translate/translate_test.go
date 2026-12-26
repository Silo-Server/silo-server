package aitranslate

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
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

// The send cap must leave room for every batch to be halved down to one segment
// that the model answers only on its last attempt.
func TestTranslateSplitRecoversEveryBatch(t *testing.T) {
	alone := map[string]int{}
	out, err := Translate(t.Context(), func(_ context.Context, _, user string) (string, error) {
		var batch map[string]string
		if err := json.Unmarshal([]byte(user[strings.LastIndexByte(user, '\n')+1:]), &batch); err != nil {
			t.Fatal(err)
		}
		for key, text := range batch {
			switch text {
			case "line 40", "line 80", "line 120", "line 160":
				if len(batch) == 1 {
					alone[text]++
				}
				if alone[text] <= maxFormatRetries {
					delete(batch, key)
				}
			}
		}
		reply, err := json.Marshal(batch)
		return string(reply), err
	}, Request{Segments: segments(160), BatchSize: 40, SplitOnOmission: true}, nil)
	if err != nil || !slices.Equal(out, segments(160)) {
		t.Fatalf("err = %v, want every segment in place", err)
	}
}

// A model that drops something from every reply must not multiply what the
// provider bills, and canceling must stop the halving at once.
func TestTranslateSplitStops(t *testing.T) {
	const total = 1000
	for _, tt := range []struct {
		name     string
		cancelAt int
		maxSent  int
		wantErr  error
	}{
		{name: "send cap", maxSent: 3*total + 25*6, wantErr: ErrInvalidModelResponse},
		{name: "canceled", cancelAt: 2, maxSent: 40 + 20, wantErr: context.Canceled},
	} {
		t.Run(tt.name, func(t *testing.T) {
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			calls, sent := 0, 0
			_, err := Translate(ctx, func(_ context.Context, _, user string) (string, error) {
				var n int
				if _, err := fmt.Sscanf(user, "Translate these %d", &n); err != nil {
					t.Fatal(err)
				}
				sent += n
				if calls++; calls == tt.cancelAt {
					cancel()
				}
				if n == 1 {
					return `{"1":"ok"}`, nil
				}
				return `{}`, nil
			}, Request{Segments: segments(total), BatchSize: 40, SplitOnOmission: true}, nil)
			if !errors.Is(err, tt.wantErr) || sent > tt.maxSent {
				t.Errorf("err = %v after sending %d segments, want %v and at most %d", err, sent, tt.wantErr, tt.maxSent)
			}
		})
	}
}
