package fspath

import (
	"path/filepath"
	"strings"
)

// Clean is filepath.Clean, but cheap for a path that is clean already, as nearly
// every path of a scan is.
func Clean(path string) string {
	if isClean(path) {
		return path
	}
	return filepath.Clean(path)
}

// RelWithin returns path relative to dir, as filepath.Rel does, and whether path
// is dir or lies below it. It returns "" for a path outside dir.
func RelWithin(dir, path string) (string, bool) {
	if isClean(path) && path[0] == '/' && isClean(dir) && dir[0] == '/' {
		switch rest, ok := strings.CutPrefix(path, dir); {
		case !ok:
			return "", false
		case rest == "":
			return ".", true
		case dir == "/":
			return rest, true
		case rest[0] == '/':
			return rest[1:], true
		default:
			return "", false
		}
	}
	rel, err := filepath.Rel(dir, path)
	if err != nil || rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
		return "", false
	}
	return rel, true
}

// isClean reports whether filepath.Clean would surely return path as it is. It
// says no for some clean paths, such as those with a hidden folder.
func isClean(path string) bool {
	if filepath.Separator != '/' || path == "" || path[0] == '.' {
		return false
	}
	if path == "/" {
		return true
	}
	for {
		slash := strings.IndexByte(path, '/')
		if slash < 0 {
			return true
		}
		// A slash at the end, before another slash or before a dot.
		if path = path[slash+1:]; path == "" || path[0] == '/' || path[0] == '.' {
			return false
		}
	}
}
