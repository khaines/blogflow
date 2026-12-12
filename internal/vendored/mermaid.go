package vendored

import (
	"errors"
	"fmt"
	"regexp"
)

// mermaidVersionRE matches the version literal Mermaid's generated info module
// exposes, which esbuild emits as `{version:"11.13.0"}`. Matching the minified
// property form rather than a package.json-style literal keeps this stable
// across releases while still being specific enough to have a single meaning.
var mermaidVersionRE = regexp.MustCompile(`\{version:"([^"]+)"`)

// ExtractMermaidVersion returns the version literal embedded in a minified
// Mermaid bundle. Every version literal in the bundle must agree, so a partially
// replaced or hand-patched bundle is rejected rather than trusted.
func ExtractMermaidVersion(bundle []byte) (string, error) {
	matches := mermaidVersionRE.FindAllSubmatch(bundle, -1)
	if len(matches) == 0 {
		return "", errors.New("vendored: no version literal found in the Mermaid bundle")
	}

	found := string(matches[0][1])
	for _, m := range matches[1:] {
		if v := string(m[1]); v != found {
			return "", fmt.Errorf("vendored: Mermaid bundle has conflicting version literals: %q and %q", found, v)
		}
	}
	if _, err := parseVersion(found); err != nil {
		return "", fmt.Errorf("vendored: Mermaid bundle version: %w", err)
	}
	return found, nil
}
