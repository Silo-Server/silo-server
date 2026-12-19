package libraryingest

import (
	"path/filepath"
	"strings"

	"github.com/Silo-Server/silo-server/internal/scanner"
)

// onlineScopes drops the scopes that lie under a root the scan found
// unreachable. Matching, retries and sidecar checks after the scan read the
// files under each scope, and on a hung mount those reads block until it
// answers; the scan has already left the files under such a root untouched.
func onlineScopes(scopes []string, result *scanner.ScanResult) []string {
	if result == nil || len(result.UnreachableRoots) == 0 {
		return scopes
	}
	online := make([]string, 0, len(scopes))
	for _, scope := range scopes {
		if !underAnyRoot(scope, result.UnreachableRoots) {
			online = append(online, scope)
		}
	}
	return online
}

func underAnyRoot(path string, roots []string) bool {
	path = filepath.Clean(path)
	for _, root := range roots {
		root = filepath.Clean(root)
		if path == root || strings.HasPrefix(path, strings.TrimSuffix(root, string(filepath.Separator))+string(filepath.Separator)) {
			return true
		}
	}
	return false
}
