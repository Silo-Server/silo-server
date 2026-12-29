package libraryingest

import (
	"slices"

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
	return slices.ContainsFunc(roots, func(root string) bool { return isSameOrDescendant(root, path) })
}
