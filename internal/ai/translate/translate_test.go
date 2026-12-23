package aitranslate

import (
	"context"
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
