package librarycombine

import (
	"bytes"
	"encoding/json"
	"fmt"
	"maps"
	"reflect"
	"slices"
	"strconv"
	"strings"
)

// mapping is what stored JSON has to say after the combine: the library that
// stays in place of the one that goes, and what took the place of collections
// and rows that both libraries had.
type mapping struct {
	source, target int
	targetName     string
	collections    map[string]string
	sections       map[string]string
}

// replaced returns the IDs that the combine replaces with others.
func (m mapping) replaced() []string {
	ids := []string{strconv.Itoa(m.source)}
	ids = slices.AppendSeq(ids, maps.Keys(m.collections))
	return slices.AppendSeq(ids, maps.Keys(m.sections))
}

// concerned returns those and the library that stays, whose own rules widen.
func (m mapping) concerned() []string { return append(m.replaced(), strconv.Itoa(m.target)) }

// decode returns nil for text that is no JSON. What nobody can read names no
// library, and must not keep the rest from moving.
func decode(raw []byte) (v any) {
	d := json.NewDecoder(bytes.NewReader(raw))
	d.UseNumber()
	if d.Decode(&v) != nil {
		return nil
	}
	return v
}

func encode(v any) []byte {
	raw, err := json.Marshal(v)
	if err != nil {
		panic(err) // v is plain data
	}
	return raw
}

// isSource reports whether a stored value is the ID of the library that goes.
// People store some of this JSON, so any value can have any shape. Go panics when
// it compares two objects or two lists as interfaces: compare numbers and text.
func (m mapping) isSource(v any) bool {
	n, ok := v.(json.Number)
	return ok && n.String() == strconv.Itoa(m.source)
}

// library returns the library that takes the place of a stored ID.
func (m mapping) library(v any) any {
	if m.isSource(v) {
		return json.Number(strconv.Itoa(m.target))
	}
	return v
}

// replace gives a member the ID that took the place of its own, if one did.
func replace(entry map[string]any, member string, twins map[string]string) {
	if id, ok := entry[member].(string); ok && twins[id] != "" {
		entry[member] = twins[id]
	}
}

// list maps a stored list of libraries and names each one once.
func (m mapping) list(ids []any) []any {
	out := make([]any, 0, len(ids))
	seen := make(map[json.Number]bool)
	for _, id := range ids {
		id = m.library(id)
		if n, ok := id.(json.Number); ok {
			if seen[n] {
				continue
			}
			seen[n] = true
		}
		out = append(out, id)
	}
	return out
}

// names tells which of the two libraries a stored list has.
func (m mapping) names(ids []any) (source, target bool) {
	return slices.Contains(ids, any(json.Number(strconv.Itoa(m.source)))), slices.Contains(ids, any(json.Number(strconv.Itoa(m.target))))
}

// definition maps a query definition or a row's or collection's configuration.
// widened reports that it was limited to one of the two libraries, so it will
// show the books of the other as well.
func (m mapping) definition(raw string) (out string, changed, widened bool) {
	doc, ok := decode([]byte(raw)).(map[string]any)
	if !ok {
		return raw, false, false
	}
	before := encode(doc)
	var filter []any
	for _, key := range []string{"library_ids", "filter_library_ids"} {
		if ids, ok := doc[key].([]any); ok {
			filter = append(filter, ids...)
			doc[key] = m.list(ids)
		}
	}
	if id, ok := doc["filter_library_id"]; ok {
		filter = append(filter, id)
	}
	for _, key := range []string{"filter_library_id", "library_id", "generated_library_id"} {
		if id, ok := doc[key]; ok {
			doc[key] = m.library(id)
		}
	}
	// A row of collections has a list of them.
	replace(doc, "library_collection_id", m.collections)
	if entries, ok := doc["collections"].([]any); ok {
		doc["collections"] = m.collectionList(entries)
	}
	source, target := m.names(filter)
	after := encode(doc)
	return string(after), !bytes.Equal(before, after), source != target
}

// collectionList maps the collections of a row and names each one once.
func (m mapping) collectionList(entries []any) []any {
	seen := make(map[string]bool)
	return slices.DeleteFunc(entries, func(entry any) bool {
		collection, ok := entry.(map[string]any)
		if !ok {
			return false
		}
		replace(collection, "library_collection_id", m.collections)
		id, _ := collection["library_collection_id"].(string)
		again := id != "" && seen[id]
		seen[id] = true
		return again
	})
}

// managementKey maps the libraries that the key of a managed collection names,
// as in "trakt:trending:movie:library:1".
func (m mapping) managementKey(key string) string {
	parts := strings.Split(key, ":")
	for i := 1; i < len(parts); i++ {
		if parts[i-1] == "library" && parts[i] == strconv.Itoa(m.source) {
			parts[i] = strconv.Itoa(m.target)
		}
	}
	return strings.Join(parts, ":")
}

// Settings whose values name libraries.
const (
	settingHiddenLibraries = "ui.disabled_library_ids"
	settingLibraryOrder    = "ui.library_order"
	settingPageState       = "ui.library_page_state"
	settingSidebarPins     = "ui.sidebar_pins"
	settingShortcuts       = "nav.shortcuts"
	settingPrimaryMenu     = "nav.primary_menu"
)

var librarySettings = []string{settingHiddenLibraries, settingLibraryOrder, settingPageState, settingSidebarPins, settingShortcuts, settingPrimaryMenu}

// setting maps the value of one of librarySettings.
func (m mapping) setting(key string, raw []byte) (out []byte, changed bool) {
	v := decode(raw)
	before := encode(v)
	switch value := v.(type) {
	case []any: // the list settings
		v = m.list(value)
	case map[string]any:
		switch key {
		case settingPageState:
			libraries, _ := value["libraries"].(map[string]any)
			m.rename(libraries, func(_, target any) any { return target })
		case settingSidebarPins:
			for _, group := range value {
				pins, _ := group.([]any)
				for _, pin := range pins {
					if pin, ok := pin.(map[string]any); ok {
						replace(pin, "id", map[string]map[string]string{"section": m.sections, "collection": m.collections}[fmt.Sprint(pin["type"])])
					}
				}
			}
			m.rename(value, func(source, target any) any {
				pins, _ := target.([]any)
				more, _ := source.([]any)
				for _, pin := range more {
					if !slices.ContainsFunc(pins, func(has any) bool { return reflect.DeepEqual(has, pin) }) {
						pins = append(pins, pin)
					}
				}
				return pins
			})
		default:
			if items, ok := value["items"].([]any); ok {
				value["items"] = m.menu(items)
			}
		}
	}
	after := encode(v)
	return after, !bytes.Equal(before, after)
}

// rename moves the entry of the source to the target. When both have one, both
// says what is left.
func (m mapping) rename(entries map[string]any, both func(source, target any) any) {
	from, to := strconv.Itoa(m.source), strconv.Itoa(m.target)
	source, ok := entries[from]
	if !ok {
		return
	}
	delete(entries, from)
	if target, ok := entries[to]; ok {
		source = both(source, target)
	}
	entries[to] = source
}

// menu maps the entries of a menu. An entry for a library, row or collection
// that both libraries had is kept once, where the first of them was.
func (m mapping) menu(items []any) []any {
	seen := make(map[string]bool)
	out := make([]any, 0, len(items))
	for _, item := range items {
		entry, ok := item.(map[string]any)
		if !ok {
			out = append(out, item)
			continue
		}
		if id, ok := entry["library_id"]; ok {
			if m.isSource(id) && entry["type"] == "library" {
				entry["label"] = m.targetName
			}
			entry["library_id"] = m.library(id)
		}
		replace(entry, "section_id", m.sections)
		replace(entry, "collection_id", m.collections)
		to := string(encode([]any{entry["type"], entry["library_id"], entry["section_id"], entry["collection_id"]}))
		if entry["type"] == "builtin" || !seen[to] {
			out = append(out, entry)
		}
		seen[to] = true
	}
	return out
}
