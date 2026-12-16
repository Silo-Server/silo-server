package nodesource

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"path"
	"strings"

	"github.com/Silo-Server/silo-server/internal/fspath"
)

// PathMapping places a folder of the catalog's paths somewhere else on one
// transcode node, for a node whose library mount does not sit at the API
// servers' paths: a Mac that mounts the library's SMB share under /Volumes,
// for example. It applies to local source access only; a node that reads
// through the core opens no catalog path.
type PathMapping struct {
	// ServerPath is a folder as the API servers' catalog names it.
	ServerPath string `json:"server_path" minLength:"1" maxLength:"1024" doc:"A folder of the library as the API servers' paths name it, such as /mnt/media."`
	// NodePath is the same folder on the node.
	NodePath string `json:"node_path" minLength:"1" maxLength:"1024" doc:"The same folder on the transcode node, such as /Volumes/media."`
}

// MaxPathMappings bounds how many mappings one node holds.
const MaxPathMappings = 32

// MaxMappedPathLength bounds each path of a mapping, in bytes: macOS's
// PATH_MAX. With MaxPathMappings it keeps the mappings, even with every byte
// escaped in JSON, well inside the configuration document a node reads
// (nodecontrol's 1 MiB).
const MaxMappedPathLength = 1024

// NormalizePathMappings trims each path and cleans it as a slash-separated
// path, so "/Volumes/media/" and "/Volumes/media" store alike. It drops rows
// whose paths are both empty, which a form leaves behind, and returns nil for
// an empty list.
func NormalizePathMappings(mappings []PathMapping) []PathMapping {
	var out []PathMapping
	for _, m := range mappings {
		server, node := cleanMappedPath(m.ServerPath), cleanMappedPath(m.NodePath)
		if server == "" && node == "" {
			continue
		}
		out = append(out, PathMapping{ServerPath: server, NodePath: node})
	}
	return out
}

// PathMappingsFingerprint names a list of mappings, normalized, without
// naming its paths: the first 16 hex digits of the SHA-256 of its JSON. A
// node's health report of its mapped folders, which lists them by position,
// carries the fingerprint of the list it checked, so the core keeps a report
// only for the list it describes.
func PathMappingsFingerprint(mappings []PathMapping) string {
	encoded, _ := json.Marshal(NormalizePathMappings(mappings)) // strings only: cannot fail
	sum := sha256.Sum256(encoded)
	return hex.EncodeToString(sum[:8])
}

func cleanMappedPath(p string) string {
	p = strings.TrimSpace(p)
	if p == "" {
		return ""
	}
	return path.Clean(p)
}

// ValidatePathMappings checks normalized mappings: at most MaxPathMappings,
// both paths of each absolute, not the root, at most MaxMappedPathLength
// bytes and without the code points fspath reserves for bytes that are not
// UTF-8, and no server path twice. The error names the row.
//
// Catalog paths are fspath-encoded, and the encoding escapes a reserved code
// point that is really in a name, so a server path holding one would not
// match its folder's catalog path, and the node would decode a node path
// holding one to other bytes. Without them a mapping's paths are the same
// encoded and raw. A folder whose name holds one can still lie below a
// mapping, which passes it through encoded.
func ValidatePathMappings(mappings []PathMapping) error {
	if len(mappings) > MaxPathMappings {
		return fmt.Errorf("a node holds at most %d path mappings", MaxPathMappings)
	}
	seen := make(map[string]bool, len(mappings))
	for i, m := range mappings {
		for _, p := range []struct{ field, value string }{{"server_path", m.ServerPath}, {"node_path", m.NodePath}} {
			if !path.IsAbs(p.value) || p.value == "/" || strings.ContainsRune(p.value, 0) {
				return fmt.Errorf("path_mappings[%d].%s must be an absolute path to a folder other than /", i, p.field)
			}
			if len(p.value) > MaxMappedPathLength {
				return fmt.Errorf("path_mappings[%d].%s is longer than %d bytes", i, p.field, MaxMappedPathLength)
			}
			if fspath.IsEncoded(p.value) {
				return fmt.Errorf("path_mappings[%d].%s must not contain U+10FE80 to U+10FEFF, which Silo reserves for file names that are not UTF-8", i, p.field)
			}
		}
		if seen[m.ServerPath] {
			return fmt.Errorf("path_mappings[%d] maps %s again", i, m.ServerPath)
		}
		seen[m.ServerPath] = true
	}
	return nil
}

// MapPath returns p with the server path of the longest mapping that covers
// it replaced by that mapping's node path, or p unchanged when none does. A
// mapping covers its folder and everything under it, so /mnt/media does not
// cover /mnt/media2. Paths are fspath-encoded; the encoding never produces
// '/', so folders match as they would on raw paths, and validated mappings
// are the same encoded and raw (ValidatePathMappings).
func MapPath(p string, mappings []PathMapping) string {
	var best *PathMapping
	for i := range mappings {
		m := &mappings[i]
		if (p == m.ServerPath || strings.HasPrefix(p, m.ServerPath+"/")) &&
			(best == nil || len(m.ServerPath) > len(best.ServerPath)) {
			best = m
		}
	}
	if best == nil {
		return p
	}
	return best.NodePath + p[len(best.ServerPath):]
}
