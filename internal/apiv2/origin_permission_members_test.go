package apiv2

import (
	"slices"
	"strings"
	"testing"
)

// permissionMemberName reports whether a member names a permission: allowed,
// a name ending in _allowed, or one starting can_ or self_can_.
func permissionMemberName(name string) bool {
	return name == "allowed" || strings.HasSuffix(name, "_allowed") ||
		strings.HasPrefix(name, "can_") || strings.HasPrefix(name, "self_can_")
}

// schemaMembers lists every member of a schema, at any depth, as paths
// ("allowed", "items[].requests_allowed"), each marked true when it is a
// boolean permission member (permissionMemberName).
func schemaMembers(schemas map[string]any, schema any, path string, seen map[string]bool, out map[string]bool) {
	node, _ := schema.(map[string]any)
	if node == nil {
		return
	}
	if ref, ok := node["$ref"].(string); ok {
		name := ref[strings.LastIndex(ref, "/")+1:]
		if seen[name] {
			return
		}
		next := map[string]bool{name: true}
		for k := range seen {
			next[k] = true
		}
		schemaMembers(schemas, schemas[name], path, next, out)
		return
	}
	props, _ := node["properties"].(map[string]any)
	for name, prop := range props {
		member := strings.TrimPrefix(path+"."+name, ".")
		resolved, _ := prop.(map[string]any)
		if ref, ok := resolved["$ref"].(string); ok {
			resolved, _ = schemas[ref[strings.LastIndex(ref, "/")+1:]].(map[string]any)
		}
		out[member] = out[member] || permissionMemberName(name) && isBooleanSchema(resolved)
		schemaMembers(schemas, prop, member, seen, out)
	}
	if items, ok := node["items"]; ok {
		schemaMembers(schemas, items, path+"[]", seen, out)
	}
	for _, key := range []string{"allOf", "oneOf", "anyOf"} {
		subs, _ := node[key].([]any)
		for _, sub := range subs {
			schemaMembers(schemas, sub, path, seen, out)
		}
	}
}

func isBooleanSchema(s map[string]any) bool {
	switch t := s["type"].(type) {
	case string:
		return t == "boolean"
	case []any:
		return slices.Contains(t, any("boolean"))
	}
	return false
}

// callableMembers is every member of a success response of an operation a
// session another app's key opened may call, keyed as capabilityMembers is,
// each marked true when it is a boolean permission member.
func callableMembers(t *testing.T) map[string]bool {
	t.Helper()
	doc := generatedDocument(t)
	schemas, _ := doc["components"].(map[string]any)["schemas"].(map[string]any)
	found := map[string]bool{}
	for _, op := range documentOperations(t) {
		d := documentedDecision(t, op)
		if d == nil || d.Verdict == VerdictRefused {
			continue
		}
		responses, _ := op.Raw["responses"].(map[string]any)
		for code, r := range responses {
			if !strings.HasPrefix(code, "2") {
				continue
			}
			content, _ := r.(map[string]any)["content"].(map[string]any)
			for _, media := range content {
				members := map[string]bool{}
				schemaMembers(schemas, media.(map[string]any)["schema"], "", map[string]bool{}, members)
				for m, permission := range members {
					found[op.ID+" "+m] = found[op.ID+" "+m] || permission
				}
			}
		}
	}
	return found
}

// TestPermissionMembersStateTheirCase: a capability read never reports as
// allowed an action whose operations are all refused to the session asking.
// Every boolean permission member (permissionMemberName), at any depth, of a
// success response a session another app's key opened may read, and every
// member a row names under another name, either governs (names the
// operations it answers for) or is exempt with a reason saying what the app
// would do if it believed it. A member with neither fails here by name, as an
// operation with no decision fails the decisions test; so does a governed
// operation that does not exist, and a table row no response has. Catches a
// new capability read, or a new permission flag, that tells the app it may do
// what the gate refuses without anyone deciding.
func TestPermissionMembersStateTheirCase(t *testing.T) {
	found := callableMembers(t)
	ids := map[string]bool{}
	for _, op := range documentOperations(t) {
		ids[op.ID] = true
	}
	for key, permission := range found {
		entry, ok := capabilityMembers[key]
		switch {
		case !ok && !permission:
			continue
		case !ok:
			t.Errorf("%s: a permission member with no row in capabilityMembers: govern it or exempt it with a reason", key)
		case len(entry.governs) == 0 && strings.TrimSpace(entry.exempt) == "":
			t.Errorf("%s: neither governs nor is exempt", key)
		case len(entry.governs) > 0 && entry.exempt != "":
			t.Errorf("%s: both governs and is exempt", key)
		}
		for _, id := range entry.governs {
			if !ids[id] {
				t.Errorf("%s governs %s, which is not an operation", key, id)
			}
		}
	}
	for key := range capabilityMembers {
		if _, ok := found[key]; !ok {
			t.Errorf("%s: no response such a session may read has this member; remove the row", key)
		}
	}
}
