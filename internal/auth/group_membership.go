package auth

import (
	"context"
	"encoding/json"
	"fmt"
	"time"

	pluginv1 "github.com/Silo-Server/silo-plugin-sdk/pkg/pluginproto/silo/plugin/v1"
)

// ProviderGroup is one group a sign-in provider reported a person in: the
// plugin's canonical id, compared byte for byte, and a name for operators.
type ProviderGroup struct {
	ID   string `json:"id"`
	Name string `json:"name,omitempty"`
}

// GroupMembership is a complete membership a provider reported. Source
// fingerprints the provider's group namespace; ids from different sources
// can't be compared.
type GroupMembership struct {
	Groups []ProviderGroup
	Source string
}

// Has reports whether the membership holds a group with exactly this id.
func (m *GroupMembership) Has(id string) bool {
	if m == nil {
		return false
	}
	for _, g := range m.Groups {
		if g.ID == id {
			return true
		}
	}
	return false
}

// membershipFromResponse converts a plugin's group_membership. Unset means
// the plugin could not establish the membership this time, and so does a
// group without an id: the plugin contract requires ids, and a list missing
// one can't be trusted to be complete. Duplicate ids collapse.
func membershipFromResponse(m *pluginv1.AuthGroupMembership) *GroupMembership {
	if m == nil {
		return nil
	}
	out := &GroupMembership{Source: m.GetSource(), Groups: make([]ProviderGroup, 0, len(m.GetGroups()))}
	seen := make(map[string]struct{}, len(m.GetGroups()))
	for _, g := range m.GetGroups() {
		id := g.GetId()
		if id == "" {
			return nil
		}
		if _, dup := seen[id]; dup {
			continue
		}
		seen[id] = struct{}{}
		out.Groups = append(out.Groups, ProviderGroup{ID: id, Name: g.GetName()})
	}
	return out
}

// storedMembership is the latest membership recorded for an identity.
type storedMembership struct {
	Membership *GroupMembership
	SeenAt     *time.Time
	// Seq is the answer sequence value it was recorded under.
	Seq int64
}

// recordGroupMembership stores a provider's membership on the identity
// unless a newer answer already recorded one. seq orders answers: a
// sign-in passes the fence it took before asking the provider, so an answer
// that the provider gave earlier never replaces a later one; 0 takes the
// next sequence value, for an answer recorded as soon as it arrives under the
// subject lock. A nil membership records nothing: unknown is not news.
func recordGroupMembership(ctx context.Context, db dbQuerier, identityID int64, m *GroupMembership, seq int64) error {
	if m == nil {
		return nil
	}
	// A slice of string-only structs always encodes.
	groups, _ := json.Marshal(m.Groups)
	if _, err := db.Exec(ctx, `
		WITH answer AS (SELECT CASE WHEN $4::bigint > 0 THEN $4::bigint ELSE `+answerSeq+` END AS seq)
		UPDATE plugin_auth_identities i
		SET group_membership = $2::jsonb, group_membership_source = $3,
			group_membership_seen_at = NOW(), group_membership_seq = answer.seq
		FROM answer
		WHERE i.id = $1 AND i.group_membership_seq <= answer.seq`,
		identityID, string(groups), m.Source, seq); err != nil {
		return fmt.Errorf("recording group membership: %w", err)
	}
	return nil
}

// readGroupMembership reads the membership recorded for an identity.
func readGroupMembership(ctx context.Context, db dbQuerier, identityID int64) (storedMembership, error) {
	var (
		raw    []byte
		source string
		out    storedMembership
	)
	if err := db.QueryRow(ctx, `SELECT group_membership, group_membership_source, group_membership_seen_at, group_membership_seq
		FROM plugin_auth_identities WHERE id = $1`, identityID).Scan(&raw, &source, &out.SeenAt, &out.Seq); err != nil {
		return storedMembership{}, fmt.Errorf("reading group membership: %w", err)
	}
	m, err := decodeMembership(raw, source)
	if err != nil {
		return storedMembership{}, err
	}
	out.Membership = m
	return out, nil
}

// decodeMembership decodes a stored group_membership; nil when none.
func decodeMembership(raw []byte, source string) (*GroupMembership, error) {
	if raw == nil {
		return nil, nil
	}
	m := &GroupMembership{Source: source}
	if err := json.Unmarshal(raw, &m.Groups); err != nil {
		return nil, fmt.Errorf("decoding group membership: %w", err)
	}
	return m, nil
}
