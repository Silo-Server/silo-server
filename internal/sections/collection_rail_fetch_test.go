package sections

import (
	"slices"
	"testing"
)

func TestNarrowLibraryScopeNeverWidensAllowedLibraries(t *testing.T) {
	tests := []struct {
		name           string
		scope, allowed []int
		want           []int
	}{
		{name: "unrestricted", scope: nil, allowed: nil, want: nil},
		{name: "scope only", scope: []int{1, 2}, allowed: nil, want: []int{1, 2}},
		{name: "allowed only", scope: nil, allowed: []int{2}, want: []int{2}},
		{name: "overlap", scope: []int{1, 2}, allowed: []int{2, 3}, want: []int{2}},
		{name: "disjoint", scope: []int{1}, allowed: []int{2}, want: []int{}},
		{name: "nothing allowed", scope: []int{1}, allowed: []int{}, want: []int{}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := narrowLibraryScope(tt.scope, tt.allowed)
			if (got == nil) != (tt.want == nil) || !slices.Equal(got, tt.want) {
				t.Fatalf("narrowLibraryScope(%#v, %#v) = %#v, want %#v", tt.scope, tt.allowed, got, tt.want)
			}
		})
	}
}
