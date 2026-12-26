package mediaartifact

import (
	"errors"
	"log/slog"
	"os"
	"strings"

	"github.com/google/uuid"
)

// Recorder names this server for failures that can be local to one replica.
// Use the same explicit names as the heartbeat. Both Docker layouts persist
// the plugin cache on the server even when its container hostname changes.
// Replicas sharing that directory need distinct node names.
func Recorder() string {
	for _, key := range []string{"SILO_NODE_NAME", "NODE_NAME"} {
		if name := strings.TrimSpace(os.Getenv(key)); name != "" {
			return name
		}
	}
	if dir := strings.TrimSpace(os.Getenv("SILO_PLUGIN_CACHE_DIR")); dir != "" {
		id, err := localRecorder(dir)
		if err == nil {
			return id
		}
		slog.Warn("media analysis: falling back to the hostname for retry delays", "error", err)
	}
	if host, _ := os.Hostname(); host != "" {
		return host
	}
	return uuid.NewString()
}

func localRecorder(dir string) (string, error) {
	if err := os.MkdirAll(dir, 0o700); err != nil { //nolint:gosec // G703: the operator selects the plugin cache root.
		return "", err
	}
	root, err := os.OpenRoot(dir)
	if err != nil {
		return "", err
	}
	defer func() { _ = root.Close() }()

	// Plugin directory names cannot contain @.
	const state = "@media-analysis"
	const path = state + "/id"
	info, err := root.Lstat(path)
	if errors.Is(err, os.ErrNotExist) {
		// Rename a populated directory so a concurrent start cannot replace
		// the winner's ID, even on filesystems without hard links.
		id := uuid.NewString()
		tmp := state + "-" + id
		if err := root.Mkdir(tmp, 0o700); err != nil {
			return "", err
		}
		defer func() { _ = root.RemoveAll(tmp) }()
		if err := root.WriteFile(tmp+"/id", []byte(id), 0o600); err != nil {
			return "", err
		}
		if err := root.Rename(tmp, state); err == nil {
			return id, nil
		} else if !errors.Is(err, os.ErrExist) {
			return "", err
		}
		info, err = root.Lstat(path)
	}
	if err != nil {
		return "", err
	}
	if !info.Mode().IsRegular() || info.Size() != 36 {
		return "", errors.New("invalid media analysis ID file")
	}
	data, err := root.ReadFile(path)
	if err != nil {
		return "", err
	}
	id, err := uuid.ParseBytes(data)
	if err != nil || id == uuid.Nil {
		return "", errors.New("invalid media analysis ID")
	}
	return id.String(), nil
}
