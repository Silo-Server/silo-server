package auth

import (
	"testing"
	"time"
)

func TestDecideAccessGroup(t *testing.T) {
	m := &groupMapping{FallbackGroupID: 1, Rules: []groupRule{
		{ID: 10, ProviderGroupID: "patreon_4_diamond", AccessGroupID: 4},
		{ID: 11, ProviderGroupID: "patreon_3_gold", AccessGroupID: 3},
	}}
	now := time.Now()
	recent, old := now.Add(-time.Hour), now.Add(-31*24*time.Hour)
	in := func(ids ...string) *GroupMembership {
		g := &GroupMembership{}
		for _, id := range ids {
			g.Groups = append(g.Groups, ProviderGroup{ID: id})
		}
		return g
	}
	tests := []struct {
		name       string
		membership *GroupMembership
		seenAt     *time.Time
		want       groupDecision
	}{
		{"first matching rule wins", in("patreon_3_gold", "patreon_4_diamond"), &recent, groupDecision{GroupID: 4, RuleID: 10, Reason: groupReasonRule}},
		{"ids compare exactly", in("Patreon_3_Gold"), &recent, groupDecision{GroupID: 1, Reason: groupReasonNoMatch}},
		{"no groups", in(), &recent, groupDecision{GroupID: 1, Reason: groupReasonNoMatch}},
		{"unknown membership", nil, nil, groupDecision{GroupID: 1, Reason: groupReasonUnknown}},
		{"membership older than the session age", in("patreon_4_diamond"), &old, groupDecision{GroupID: 1, Reason: groupReasonStale}},
	}
	for _, tt := range tests {
		if got := decideAccessGroup(m, tt.membership, tt.seenAt, now, 30*24*time.Hour); got != tt.want {
			t.Errorf("%s: decision = %+v, want %+v", tt.name, got, tt.want)
		}
	}
}
