package usage

import (
	"encoding/json"
	"testing"
)

func TestCountReadsLeniently(t *testing.T) {
	for _, test := range []struct {
		raw  string
		want Count
	}{
		{`42`, 42},
		{`3.0`, 3},
		{`12.7`, 12},
		{`0.9`, 0},
		{`"12"`, 0},
		{`"abc"`, 0},
		{`{}`, 0},
		{`[1]`, 0},
		{`true`, 0},
		{`null`, 0},
		{`-5`, 0},
		{`1e30`, 0},
	} {
		var got struct {
			N Count `json:"n"`
		}
		got.N = 99
		if err := json.Unmarshal([]byte(`{"n":`+test.raw+`}`), &got); err != nil {
			t.Fatalf("%s: unmarshal failed: %v", test.raw, err)
		}
		if got.N != test.want {
			t.Errorf("%s: got %d, want %d", test.raw, got.N, test.want)
		}
	}
}
