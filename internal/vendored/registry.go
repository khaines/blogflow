package vendored

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
)

// RegistryDefault is the npm registry used to look up the latest published
// version of a vendored package.
const RegistryDefault = "https://registry.npmjs.org"

// maxRegistryBody bounds how much of a registry response is read, so a hostile
// or broken endpoint cannot exhaust memory.
const maxRegistryBody = 1 << 20

// HTTPDoer is the subset of *http.Client the registry lookup needs, so tests can
// inject a fake without a real network.
type HTTPDoer interface {
	Do(req *http.Request) (*http.Response, error)
}

// FetchLatestVersion returns the version published under the registry's "latest"
// dist-tag for pkg. The "latest" tag only ever points at a stable release, so
// prereleases are not reported as newer.
func FetchLatestVersion(ctx context.Context, client HTTPDoer, registryBase, pkg string) (string, error) {
	if client == nil {
		return "", errors.New("vendored: nil HTTP client")
	}
	url := strings.TrimSuffix(registryBase, "/") + "/" + pkg + "/latest"

	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return "", fmt.Errorf("vendored: build registry request: %w", err)
	}
	req.Header.Set("Accept", "application/json")
	req.Header.Set("User-Agent", "blogflow-vendorcheck")

	resp, err := client.Do(req)
	if err != nil {
		return "", fmt.Errorf("vendored: query %s: %w", url, err)
	}
	defer resp.Body.Close() //nolint:errcheck // best-effort close of a read-only body

	if resp.StatusCode != http.StatusOK {
		return "", fmt.Errorf("vendored: query %s: unexpected status %s", url, resp.Status)
	}

	var payload struct {
		Version string `json:"version"`
	}
	if err := json.NewDecoder(io.LimitReader(resp.Body, maxRegistryBody)).Decode(&payload); err != nil {
		return "", fmt.Errorf("vendored: decode %s: %w", url, err)
	}
	if _, err := parseVersion(payload.Version); err != nil {
		return "", fmt.Errorf("vendored: %s reported an invalid version: %w", url, err)
	}
	return payload.Version, nil
}
