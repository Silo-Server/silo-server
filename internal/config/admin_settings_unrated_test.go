package config

import (
	"context"
	"errors"
	"testing"
)

type stubSettingReader struct {
	value string
	err   error
}

func (s stubSettingReader) Get(context.Context, string) (string, error) { return s.value, s.err }

// TestUnratedContentPolicyFailsClosed: only an explicit "allow" loosens a
// ceiling. An unset row, a nil reader, or a read that fails before any read
// has ever succeeded keeps titles hidden.
func TestUnratedContentPolicyFailsClosed(t *testing.T) {
	cases := []struct {
		name   string
		policy *UnratedContentPolicy
		want   bool
	}{
		{"allow", NewUnratedContentPolicy(stubSettingReader{value: "allow"}), true},
		{"allow with whitespace and case", NewUnratedContentPolicy(stubSettingReader{value: " Allow "}), true},
		{"hide", NewUnratedContentPolicy(stubSettingReader{value: "hide"}), false},
		{"unset", NewUnratedContentPolicy(stubSettingReader{}), false},
		{"read failure with nothing cached", NewUnratedContentPolicy(stubSettingReader{value: "allow", err: errors.New("boom")}), false},
		{"no reader", NewUnratedContentPolicy(nil), false},
		{"nil policy", nil, false},
	}
	for _, tc := range cases {
		if got := tc.policy.AllowUnratedContent(context.Background()); got != tc.want {
			t.Errorf("%s: AllowUnratedContent = %v, want %v", tc.name, got, tc.want)
		}
	}
}
