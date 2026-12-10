package nodepool

import (
	"encoding/json"
	"fmt"

	"github.com/Silo-Server/silo-server/internal/nodesource"
)

// A transcode node's path_mappings column: nodesource.PathMapping rows,
// stored normalized as a jsonb array, '[]' for none.

// validatePathMappings checks mappings, normalized, for a node of nodeType.
func validatePathMappings(nodeType string, mappings []nodesource.PathMapping) error {
	normalized := nodesource.NormalizePathMappings(mappings)
	if err := nodesource.ValidatePathMappings(normalized); err != nil {
		return fmt.Errorf("%w: %w", ErrInvalidNodeInput, err)
	}
	if len(normalized) > 0 && nodeType != NodeTypeTranscode {
		return fmt.Errorf("%w: path_mappings are for transcode nodes only", ErrInvalidNodeInput)
	}
	return nil
}

// pathMappingsColumn is the stored path_mappings of mappings, normalized.
func pathMappingsColumn(mappings []nodesource.PathMapping) []byte {
	normalized := nodesource.NormalizePathMappings(mappings)
	if normalized == nil {
		return []byte("[]")
	}
	encoded, _ := json.Marshal(normalized) // strings only: cannot fail
	return encoded
}

// decodePathMappings reads node id's stored path_mappings; nil when it has
// none.
func decodePathMappings(id int, stored []byte) ([]nodesource.PathMapping, error) {
	if len(stored) == 0 {
		return nil, nil
	}
	var mappings []nodesource.PathMapping
	if err := json.Unmarshal(stored, &mappings); err != nil {
		return nil, fmt.Errorf("decode node %d path_mappings: %w", id, err)
	}
	if len(mappings) == 0 {
		return nil, nil
	}
	return mappings, nil
}

// reportedPathMappings is a node's health report of its mapped folders when
// it describes mappings, the row's list as the health check read it, and nil
// otherwise: a node that has not yet read a change, or a check that read the
// row before it, reports positions in another list, which name other
// folders. The write keeps it only while the row still holds mappings
// (Repository.UpdateHealthReport).
func reportedPathMappings(report json.RawMessage, mappings []nodesource.PathMapping) json.RawMessage {
	var view struct {
		Fingerprint string `json:"fingerprint"`
	}
	if json.Unmarshal(report, &view) != nil || view.Fingerprint != nodesource.PathMappingsFingerprint(mappings) {
		return nil
	}
	return report
}
