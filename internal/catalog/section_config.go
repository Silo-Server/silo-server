package catalog

import (
	"encoding/json"
	"errors"
	"fmt"
	"strings"
)

// SectionConfigScope is the media scope and libraries a stored section config
// limits a row to. A row and its See All page both read it through
// ParseSectionConfigScope, so the two keep to the same titles.
type SectionConfigScope struct {
	// MediaScope is the config's media_scope, or its legacy filter_type,
	// lowercased. Empty means every type.
	MediaScope string
	LibraryIDs []int
}

// ParseSectionConfigScope reads the media scope and libraries from a stored
// section config. A library choice holds the libraries when there is one; else
// flat filter_library_id(s) keys take precedence; otherwise the scope and
// libraries come from the config's query definition.
func ParseSectionConfigScope(config json.RawMessage) SectionConfigScope {
	var flat struct {
		FilterType       string `json:"filter_type"`
		FilterLibraryID  *int   `json:"filter_library_id"`
		FilterLibraryIDs []int  `json:"filter_library_ids"`
	}
	if len(config) > 0 {
		_ = json.Unmarshal(config, &flat)
	}
	scope := SectionConfigScope{
		MediaScope: flat.FilterType,
		LibraryIDs: normalizeCatalogSectionLibraryIDs(flat.FilterLibraryID, flat.FilterLibraryIDs),
	}
	if len(scope.LibraryIDs) == 0 {
		if def, err := parseSectionQueryDefinition(config); err == nil {
			scope.MediaScope = def.MediaScope
			scope.LibraryIDs = append([]int(nil), def.LibraryIDs...)
		}
	}
	if choice, _ := ParseLibraryChoice(config); choice != nil {
		scope.LibraryIDs = choice.included()
	}
	scope.MediaScope = strings.ToLower(strings.TrimSpace(scope.MediaScope))
	return scope
}

// ParseSectionQueryDefinition parses a stored section config as a query
// definition. A config is legacy when a legacy key holds a value
// (filter_type, filter_library_id(s), a flat order, or a string sort);
// otherwise it is a structured query definition. A library choice in the config
// replaces the definition's libraries and nothing else.
func ParseSectionQueryDefinition(config json.RawMessage) (QueryDefinition, error) {
	def, err := parseSectionQueryDefinition(config)
	if err != nil {
		return def, err
	}
	if choice, _ := ParseLibraryChoice(config); choice != nil {
		def.LibraryIDs = normalizeLibraryIDs(choice.included())
	}
	return def, nil
}

func parseSectionQueryDefinition(config json.RawMessage) (QueryDefinition, error) {
	if len(config) == 0 {
		return QueryDefinition{}.Normalize(), nil
	}

	var legacy struct {
		FilterType       string          `json:"filter_type"`
		FilterLibraryID  *int            `json:"filter_library_id"`
		FilterLibraryIDs []int           `json:"filter_library_ids"`
		Sort             json.RawMessage `json:"sort"`
		Order            string          `json:"order"`
	}
	if err := json.Unmarshal(config, &legacy); err != nil {
		return QueryDefinition{}, ConfigDecodeError(err, invalidQueryDefinitionText)
	}

	if legacy.FilterType != "" || legacy.FilterLibraryID != nil || len(legacy.FilterLibraryIDs) > 0 || legacy.Order != "" || isLegacySectionSort(legacy.Sort) {
		return NormalizeLegacySectionFilter(config)
	}

	var def QueryDefinition
	if err := json.Unmarshal(config, &def); err != nil {
		return QueryDefinition{}, ConfigDecodeError(err, invalidQueryDefinitionText)
	}
	def = def.Normalize()
	return def, def.Validate()
}

// ConfigDecodeError describes a config that failed to decode without
// repeating it, since the message reaches API responses. The decoder's own
// text carries the rejected number, a character of the input and Go type
// names. A wrong-typed value names its top-level config key: that key is
// always a field of the target struct, while deeper path segments can be map
// keys the client wrote. Any other failure gets generic.
func ConfigDecodeError(err error, generic string) error {
	var typeErr *json.UnmarshalTypeError
	if errors.As(err, &typeErr) && typeErr.Field != "" {
		key, _, _ := strings.Cut(typeErr.Field, ".")
		return fmt.Errorf("%s has the wrong type", key)
	}
	return errors.New(generic)
}

const invalidQueryDefinitionText = "config is not a valid query definition"

func isLegacySectionSort(raw json.RawMessage) bool {
	return len(raw) > 0 && raw[0] == '"'
}
