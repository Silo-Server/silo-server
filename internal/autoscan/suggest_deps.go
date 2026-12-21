package autoscan

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"time"

	"github.com/Silo-Server/silo-server/internal/catalog"
)

// rootFolderTimeout is generous: Radarr/Sonarr compute unmappedFolders by
// scanning every root folder (often slow network shares), so a large library's
// /api/v3/rootfolder can take more than 30 seconds.
const rootFolderTimeout = 2 * time.Minute

type arrRootFolderClient struct{ httpClient *http.Client }

// NewArrRootFolderClient provides the two reads needed for autoscan setup.
// When no client is given it uses a long timeout, since the root-folder scan is slow.
func NewArrRootFolderClient(httpClient *http.Client) RootFolderClient {
	if httpClient == nil {
		httpClient = &http.Client{Timeout: rootFolderTimeout}
	}
	return &arrRootFolderClient{httpClient: httpClient}
}

func (c *arrRootFolderClient) RootFolders(ctx context.Context, baseURL, apiKey string) ([]string, error) {
	var folders []struct {
		Path string `json:"path"`
	}
	if err := getArrJSON(ctx, c.httpClient, baseURL, apiKey, "/api/v3/rootfolder", &folders); err != nil {
		return nil, err
	}
	paths := make([]string, 0, len(folders))
	for _, f := range folders {
		if f.Path != "" {
			paths = append(paths, f.Path)
		}
	}
	return paths, nil
}

// statusTimeout bounds the connection-test probe: /api/v3/system/status is a
// cheap call, so a short timeout keeps a misconfigured/unreachable target from
// hanging the request.
const statusTimeout = 10 * time.Second

// SystemStatus probes the arr /api/v3/system/status endpoint and returns the
// reported version. It satisfies ArrStatusProbe. A dedicated short-timeout
// client is used (the suggester's long root-folder timeout is inappropriate for
// a liveness probe).
func (c *arrRootFolderClient) SystemStatus(ctx context.Context, baseURL, apiKey string) (string, error) {
	httpClient := &http.Client{Timeout: statusTimeout}
	var status struct {
		Version string `json:"version"`
	}
	if err := getArrJSON(ctx, httpClient, baseURL, apiKey, "/api/v3/system/status", &status); err != nil {
		return "", err
	}
	return status.Version, nil
}

func getArrJSON(ctx context.Context, client *http.Client, baseURL, apiKey, path string, dest any) error {
	baseURL = strings.TrimRight(strings.TrimSpace(baseURL), "/")
	apiKey = strings.TrimSpace(apiKey)
	if baseURL == "" {
		return errors.New("arr: base url is required")
	}
	if apiKey == "" {
		return errors.New("arr: api key is required")
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, baseURL+path, http.NoBody)
	if err != nil {
		return fmt.Errorf("arr: create request: %w", err)
	}
	req.Header.Set("Accept", "application/json")
	req.Header.Set("X-Api-Key", apiKey)
	resp, err := client.Do(req)
	if err != nil {
		return fmt.Errorf("arr: request failed: %w", err)
	}
	defer func() { _ = resp.Body.Close() }()
	body := io.LimitReader(resp.Body, 1<<20)
	if resp.StatusCode >= http.StatusBadRequest {
		raw, _ := io.ReadAll(body)
		if message := strings.TrimSpace(string(raw)); message != "" {
			return fmt.Errorf("arr: HTTP %d: %s", resp.StatusCode, message)
		}
		return fmt.Errorf("arr: HTTP %d", resp.StatusCode)
	}
	if resp.StatusCode == http.StatusNoContent {
		return nil
	}
	if err := json.NewDecoder(body).Decode(dest); err != nil {
		return fmt.Errorf("arr: decode response: %w", err)
	}
	return nil
}

type catalogFolderLister struct{ repo *catalog.FolderRepository }

// NewCatalogFolderLister adapts catalog.FolderRepository to FolderLister.
func NewCatalogFolderLister(repo *catalog.FolderRepository) FolderLister {
	return &catalogFolderLister{repo: repo}
}

func (l *catalogFolderLister) ListFolderPaths(ctx context.Context) ([]string, error) {
	folders, err := l.repo.List(ctx)
	if err != nil {
		return nil, err
	}
	var paths []string
	for _, f := range folders {
		paths = append(paths, f.Paths...)
	}
	return paths, nil
}
